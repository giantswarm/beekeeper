package local

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/beekeeper/internal/executor"
)

const (
	testWorkspace   = "project"
	testGitProvider = "github-personal"
	musterLogin     = "runner-login-for-muster"
	releasedToken   = "person-token"
	githubHost      = "github.com"
	grantedOutcome  = "granted"
	providerKey     = "provider"
	workspaceKey    = "workspace"
)

// fakeMuster answers call_tool with an authorize_workspace answer and
// releases the person's login, to the runner's muster login only.
type fakeMuster struct {
	srv *httptest.Server

	mu       sync.Mutex
	answer   map[string]any
	toolErr  string
	status   int
	expires  time.Time
	calls    []map[string]any
	releases []map[string]string
}

// grant is a workspace grant naming providers, unsigned: the runner only
// reads which provider to ask for.
func grant(providers ...map[string]string) string {
	payload, _ := json.Marshal(map[string]any{"providers": providers})
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".c2lnbmF0dXJl"
}

func gitProvider(name string) map[string]string {
	return map[string]string{"hostname": githubHost, "scheme": "basic", providerKey: name, "audience": name}
}

func newFakeMuster(t *testing.T) *fakeMuster {
	m := &fakeMuster{status: http.StatusOK, answer: map[string]any{
		workspaceKey: testWorkspace, "outcome": grantedOutcome, "repositories": []string{testRepo, "example/other"},
		"grant": grant(gitProvider(testGitProvider), map[string]string{"hostname": "api.github.com", "scheme": "bearer", providerKey: testGitProvider}),
	}}
	tools := server.NewMCPServer("muster", "1")
	tools.AddTool(mcp.NewTool("call_tool"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.calls = append(m.calls, req.GetArguments())
		if m.toolErr != "" {
			return mcp.NewToolResultError(m.toolErr), nil
		}
		return mcp.NewToolResultStructured(m.answer, "answer"), nil
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", server.NewStreamableHTTPServer(tools))
	mux.HandleFunc("POST "+localRunnerPath, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.releases = append(m.releases, body)
		if m.status != http.StatusOK {
			http.Error(w, "no grant: sign in with the core_auth_login tool", m.status)
			return
		}
		w.Header().Set("Content-Type", jsonMedia)
		_ = json.NewEncoder(w).Encode(map[string]any{
			providerKey: body[providerKey], "use": body["use"], "username": "x-access-token", "token": releasedToken, "expiresAt": m.expires,
		})
	})
	m.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+musterLogin {
			http.Error(w, "not the runner's muster login", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *fakeMuster) set(f func(*fakeMuster)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f(m)
}

func (m *fakeMuster) executor(t *testing.T) *Executor {
	t.Helper()
	p := profile("https://model.example.org")
	p.Workspace = testWorkspace
	e, err := New(Config{
		Directory: filepath.Join(t.TempDir(), "sessions"), Profiles: []Profile{p}, GitAccess: executor.GitWrite,
		Muster:          &Muster{URL: m.srv.URL + "/mcp", Audience: "muster"},
		MusterToken:     func(context.Context) (string, error) { return musterLogin, nil },
		MusterTransport: m.srv.Client().Transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestWorkspaceLoginReleasesThePersonsGrant(t *testing.T) {
	m := newFakeMuster(t)
	e := m.executor(t)
	login, err := e.workspaceLogin(t.Context(), testWorkspace, "task-1", testRepo)
	if err != nil {
		t.Fatal(err)
	}
	user, password, err := login(t.Context(), testRepo)
	if err != nil || user != "x-access-token" || password != releasedToken {
		t.Fatalf("login = %q, %v", user, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]any{"name": defaultAuthorizeTool, "arguments": map[string]any{workspaceKey: testWorkspace}}
	if len(m.calls) != 1 || !jsonEqual(m.calls[0], want) {
		t.Errorf("call_tool calls = %v", m.calls)
	}
	// The start fetched the login once; the push reused it.
	wantRelease := map[string]string{"session": "task-1", providerKey: testGitProvider, "use": "git"}
	if len(m.releases) != 1 || !jsonEqual(m.releases[0], wantRelease) {
		t.Errorf("releases = %v", m.releases)
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestReleasedLoginExpires(t *testing.T) {
	m := newFakeMuster(t)
	m.set(func(m *fakeMuster) { m.expires = time.Now().Add(30 * time.Second) })
	e := m.executor(t)
	login, err := e.workspaceLogin(t.Context(), testWorkspace, "task-1", testRepo)
	if err != nil {
		t.Fatal(err)
	}
	// Within a minute of its expiry, a login is fetched again.
	if _, _, err := login(t.Context(), testRepo); err != nil {
		t.Fatal(err)
	}
	m.set(func(m *fakeMuster) { m.status = http.StatusNotFound })
	if _, _, err := login(t.Context(), testRepo); err == nil || !strings.Contains(err.Error(), "core_auth_login") {
		t.Errorf("a grant disconnected since: %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.releases) != 3 {
		t.Errorf("%d releases, want 3", len(m.releases))
	}
}

func TestWorkspaceLoginRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakeMuster)
		repo   string
		want   string
	}{
		"not granted": {func(m *fakeMuster) {
			m.answer = map[string]any{workspaceKey: testWorkspace, "outcome": "connect_required", "reason": "grant the github-personal App first"}
		}, testRepo, "connect_required: grant the github-personal App first"},
		"a tool error":            {func(m *fakeMuster) { m.toolErr = "unknown tool" }, testRepo, "unknown tool"},
		"another workspace":       {func(m *fakeMuster) { m.answer[workspaceKey] = "other" }, testRepo, "not granted"},
		"a repository outside it": {nil, "example/elsewhere", "example/elsewhere is not in the workspace"},
		"two providers": {func(m *fakeMuster) {
			m.answer["grant"] = grant(gitProvider(testGitProvider), gitProvider("github"))
		}, testRepo, "2 providers"},
		"no provider":       {func(m *fakeMuster) { m.answer["grant"] = grant() }, testRepo, "0 providers"},
		"a malformed grant": {func(m *fakeMuster) { m.answer["grant"] = "grant" }, testRepo, "malformed grant"},
		"no grant to release": {func(m *fakeMuster) { m.status = http.StatusNotFound }, testRepo,
			"muster released no github-personal login: 404 Not Found: no grant: sign in with the core_auth_login tool"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newFakeMuster(t)
			if tc.change != nil {
				m.set(tc.change)
			}
			e := m.executor(t)
			if _, err := e.workspaceLogin(t.Context(), testWorkspace, "task-1", tc.repo); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestWorkspaceLoginWithoutTheRunnersLogin(t *testing.T) {
	m := newFakeMuster(t)
	lapsed := errors.New("the host's login lapsed")
	c, err := newMusterClient(Muster{URL: m.srv.URL + "/mcp"}, func(context.Context) (string, error) { return "", lapsed }, m.srv.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.release(t.Context(), "task-1", testGitProvider); !errors.Is(err, lapsed) {
		t.Errorf("release without the runner's login: %v", err)
	}
}

func TestNewMusterClientValidates(t *testing.T) {
	token := func(context.Context) (string, error) { return musterLogin, nil }
	for name, tc := range map[string]struct {
		url   string
		token func(context.Context) (string, error)
	}{
		"HTTP":           {"http://muster.example.org/mcp", token},
		"credentials":    {"https://user@muster.example.org/mcp", token},
		"a query":        {"https://muster.example.org/mcp?x=1", token},
		"no login token": {"https://muster.example.org/mcp", nil},
	} {
		if _, err := newMusterClient(Muster{URL: tc.url}, tc.token, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c, err := newMusterClient(Muster{URL: "https://muster.example.org/prefix/mcp"}, token, nil)
	if err != nil || c.credentials != "https://muster.example.org"+localRunnerPath || c.tool != defaultAuthorizeTool {
		t.Errorf("client = %+v, %v", c, err)
	}
}

func TestNewRequiresMusterForAWorkspace(t *testing.T) {
	p := profile("https://model.example.org")
	p.Workspace = testWorkspace
	if _, err := New(Config{Directory: filepath.Join(t.TempDir(), "sessions"), Profiles: []Profile{p}}); err == nil || !strings.Contains(err.Error(), "no muster") {
		t.Errorf("a workspace without muster: %v", err)
	}
}

// The session sees why muster released no login, never a token.
func TestProxySaysWhyTheLoginFailed(t *testing.T) {
	why := "muster released no github-personal login: 404 Not Found: no grant"
	h := sessionProxy{profile: profile("https://model.example.org"), repo: testRepo, branch: testBranch, access: executor.GitWrite,
		gitTransport: roundTrip(func(*http.Request) (*http.Response, error) {
			t.Error("git request without a login")
			return nil, errors.New("unreachable")
		}),
		login:  func(context.Context, string) (string, string, error) { return "", "", errors.New(why) },
		pushed: func() {}}
	r := httptest.NewRequest(http.MethodGet, "/git/"+testRepo+".git/info/refs?service="+uploadPack, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	body, _ := io.ReadAll(w.Result().Body)
	if w.Code != http.StatusForbidden || strings.TrimSpace(string(body)) != why {
		t.Errorf("%d %q", w.Code, body)
	}
}
