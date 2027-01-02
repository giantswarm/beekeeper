package local

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// A profile's workspace gives its sessions git the way a Session in the
// cluster gets it: workspace-manager, through muster, checks that the
// person reads every repository of the workspace, and muster releases the
// person's own grant of the workspace's provider to their runner. The
// runner's proxy adds it to the session's git requests, which never see it.

const (
	defaultAuthorizeTool = "x_workspace-manager_authorize_workspace"
	localRunnerPath      = "/local-runner/credentials"
	// releaseTTL is the longest a released token is reused, as the egress
	// gateway caches it: a grant disconnected in muster stops reaching
	// sessions within it.
	releaseTTL    = 5 * time.Minute
	musterTimeout = 30 * time.Second
	gitHost       = "github.com"
	maxMusterBody = 64 << 10
)

// Muster authorizes profiles' workspaces and releases the person's grants.
type Muster struct {
	// URL is muster's MCP endpoint, such as https://muster.example.org/mcp.
	URL string
	// Audience names the runner login's token for muster, one of
	// login.audiences. Beekeeper's token never reaches muster.
	Audience string
	// AuthorizeTool is workspace-manager's authorize_workspace as muster
	// names it, by default x_workspace-manager_authorize_workspace.
	AuthorizeTool string
}

type musterClient struct {
	endpoint, credentials, tool string
	http                        *http.Client
}

func newMusterClient(m Muster, token func(context.Context) (string, error), base http.RoundTripper) (*musterClient, error) {
	u, err := url.Parse(m.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("muster.url must be an HTTPS URL without credentials, query or fragment")
	}
	if token == nil {
		return nil, errors.New("muster needs the runner login's token for muster.audience")
	}
	if base == nil {
		base = http.DefaultTransport
	}
	credentials := *u
	credentials.Path, credentials.RawPath = localRunnerPath, ""
	return &musterClient{
		endpoint: u.String(), credentials: credentials.String(), tool: cmp.Or(m.AuthorizeTool, defaultAuthorizeTool),
		http: &http.Client{
			Transport:     bearer{token: token, base: base},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// bearer adds the runner login's muster token to each request.
type bearer struct {
	token func(context.Context) (string, error)
	base  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	t, err := b.token(r.Context())
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("the runner's login for muster: %w", err)
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t)
	return b.base.RoundTrip(r)
}

// workspaceGrant is what a granted workspace gives a session.
type workspaceGrant struct {
	repositories []string
	providers    []grantProvider
}

// grantProvider is a host the grant takes a provider instance's login on.
type grantProvider struct {
	Hostname   string `json:"hostname"`
	PathPrefix string `json:"pathPrefix"`
	Provider   string `json:"provider"`
}

// authorize asks workspace-manager, through muster as the person, for a
// grant of workspace.
func (m *musterClient) authorize(ctx context.Context, workspace string) (workspaceGrant, error) {
	ctx, cancel := context.WithTimeout(ctx, musterTimeout)
	defer cancel()
	c, err := client.NewStreamableHttpClient(m.endpoint, transport.WithHTTPBasicClient(m.http))
	if err != nil {
		return workspaceGrant{}, err
	}
	defer func() { _ = c.Close() }()
	if err := c.Start(ctx); err != nil {
		return workspaceGrant{}, fmt.Errorf("muster: %w", err)
	}
	var init mcp.InitializeRequest
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "beekeeper-runner", Version: "1"}
	if _, err := c.Initialize(ctx, init); err != nil {
		return workspaceGrant{}, fmt.Errorf("muster: %w", err)
	}
	result, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name:      "call_tool",
		Arguments: map[string]any{"name": m.tool, "arguments": map[string]any{"workspace": workspace}},
	}})
	if err != nil {
		return workspaceGrant{}, fmt.Errorf("authorize workspace %s: %w", workspace, err)
	}
	// muster's call_tool mirrors the tool's structured answer.
	var answer struct {
		Workspace, Outcome, Reason, Grant string
		Repositories                      []string
	}
	data := result.RawStructuredContent
	if len(data) == 0 && result.StructuredContent != nil {
		if data, err = json.Marshal(result.StructuredContent); err != nil {
			return workspaceGrant{}, err
		}
	}
	if len(data) == 0 || result.IsError {
		return workspaceGrant{}, fmt.Errorf("authorize workspace %s: %s", workspace, toolText(result))
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return workspaceGrant{}, fmt.Errorf("authorize workspace %s: %w", workspace, err)
	}
	if answer.Outcome != "granted" || answer.Grant == "" || answer.Workspace != workspace {
		return workspaceGrant{}, fmt.Errorf("workspace %s not granted: %s: %s", workspace, answer.Outcome, answer.Reason)
	}
	providers, err := grantProviders(answer.Grant)
	if err != nil {
		return workspaceGrant{}, fmt.Errorf("workspace %s: %w", workspace, err)
	}
	return workspaceGrant{repositories: answer.Repositories, providers: providers}, nil
}

// toolText is a tool result's text, shortened.
func toolText(result *mcp.CallToolResult) string {
	var text string
	if len(result.Content) > 0 {
		text = mcp.GetTextFromContent(result.Content[0])
	}
	if len(text) > 500 {
		text = text[:500] + "…"
	}
	return cmp.Or(text, "no answer")
}

// grantProviders reads the providers a grant names. The runner reads the
// grant without verifying it: muster answered the person's own login over
// TLS, and the provider only picks which of the person's grants muster
// releases to them.
func grantProviders(grant string) ([]grantProvider, error) {
	parts := strings.Split(grant, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed grant")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("malformed grant: %w", err)
	}
	var claims struct {
		Providers []grantProvider `json:"providers"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("malformed grant: %w", err)
	}
	return claims.Providers, nil
}

// provider is the provider instance whose login reaches repo on GitHub.
func (g workspaceGrant) provider(repo string) (string, error) {
	if !slices.ContainsFunc(g.repositories, func(r string) bool { return strings.EqualFold(r, repo) }) {
		return "", fmt.Errorf("repository %s is not in the workspace", repo)
	}
	path := "/" + repo + ".git/"
	var found []string
	for _, p := range g.providers {
		if strings.EqualFold(p.Hostname, gitHost) && strings.HasPrefix(path, p.PathPrefix) && !slices.Contains(found, p.Provider) {
			found = append(found, p.Provider)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("the workspace grants %d providers for %s/%s, not one", len(found), gitHost, repo)
	}
	return found[0], nil
}

// released is a login muster released for a session.
type released struct {
	Username  string    `json:"username"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// release asks muster for the person's git login of provider.
func (m *musterClient) release(ctx context.Context, session, provider string) (released, error) {
	ctx, cancel := context.WithTimeout(ctx, musterTimeout)
	defer cancel()
	body, err := json.Marshal(map[string]string{"session": session, "provider": provider, "use": "git"})
	if err != nil {
		return released{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.credentials, bytes.NewReader(body))
	if err != nil {
		return released{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.http.Do(req) // #nosec G704 -- the host-configured muster.
	if err != nil {
		return released{}, fmt.Errorf("muster: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxMusterBody))
	if err != nil {
		return released{}, fmt.Errorf("muster: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		reason := strings.TrimSpace(string(answer))
		if len(reason) > 500 {
			reason = reason[:500] + "…"
		}
		return released{}, fmt.Errorf("muster released no %s login: %s: %s", provider, resp.Status, reason)
	}
	var r released
	if err := json.Unmarshal(answer, &r); err != nil || r.Username == "" || r.Token == "" {
		return released{}, fmt.Errorf("muster released no complete %s login", provider)
	}
	return r, nil
}

// releasedLogin is a session's git login: the person's token muster
// releases, reused for at most releaseTTL and never past its expiry.
type releasedLogin struct {
	muster            *musterClient
	session, provider string

	mu          sync.Mutex
	user, token string
	until       time.Time
}

func (l *releasedLogin) login(ctx context.Context, _ string) (string, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Before(l.until) {
		return l.user, l.token, nil
	}
	r, err := l.muster.release(ctx, l.session, l.provider)
	if err != nil {
		l.until = time.Time{}
		return "", "", err
	}
	l.user, l.token, l.until = r.Username, r.Token, now.Add(releaseTTL)
	if expires := r.ExpiresAt.Add(-time.Minute); !r.ExpiresAt.IsZero() && expires.Before(l.until) {
		l.until = expires
	}
	return l.user, l.token, nil
}

// workspaceLogin authorizes the workspace for the offered repository and
// returns its session's git login. It fetches the login once: a session
// without the person's grant fails to start, not at its first push.
func (e *Executor) workspaceLogin(ctx context.Context, workspace, session, repo string) (func(context.Context, string) (string, string, error), error) {
	grant, err := e.muster.authorize(ctx, workspace)
	if err != nil {
		return nil, err
	}
	provider, err := grant.provider(repo)
	if err != nil {
		return nil, fmt.Errorf("workspace %s: %w", workspace, err)
	}
	l := &releasedLogin{muster: e.muster, session: session, provider: provider}
	if _, _, err := l.login(ctx, repo); err != nil {
		return nil, err
	}
	return l.login, nil
}
