package local

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// anthropic is the provider whose logins take their own headers.
	anthropic = "anthropic"
	// anthropicOAuthBeta is the beta flag Anthropic's API requires with a
	// subscription's OAuth token.
	anthropicOAuthBeta = "oauth-2025-04-20"
	// credentialTTL bounds how long the runner keeps a login it read. A login
	// the provider refuses is read again on the next request.
	credentialTTL = 5 * time.Minute
	// credentialTimeout bounds one run of the host's credential command.
	credentialTimeout = 30 * time.Second
)

// credentialTransport sends a session's model request with the host's login
// for the profile's subscription, which the host's credential command prints
// (for example a lookup in the host's secret store). The login stays in the
// runner: the proxy never forwards the session's own credentials, and the
// container never sees this one.
type credentialTransport struct {
	provider string
	command  []string
	base     http.RoundTripper
	now      func() time.Time
	run      func(context.Context, []string) (string, error)

	mu      sync.Mutex
	login   string
	fetched time.Time
}

func newCredentialTransport(provider string, command []string) *credentialTransport {
	return &credentialTransport{
		provider: provider,
		command:  slices.Clone(command),
		base:     http.DefaultTransport,
		now:      time.Now,
		run:      runCredentialCommand,
	}
}

func (t *credentialTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	login, err := t.read(r.Context())
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Del("Authorization")
	r.Header.Del("X-Api-Key")
	switch {
	case t.provider == anthropic && strings.HasPrefix(login, "sk-ant-oat"):
		r.Header.Set("Authorization", "Bearer "+login)
		r.Header.Set("Anthropic-Beta", withBeta(r.Header.Get("Anthropic-Beta"), anthropicOAuthBeta))
	case t.provider == anthropic:
		r.Header.Set("X-Api-Key", login)
	default:
		r.Header.Set("Authorization", "Bearer "+login)
	}
	resp, err := t.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.forget()
	}
	return resp, err
}

func (t *credentialTransport) read(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.login != "" && t.now().Sub(t.fetched) < credentialTTL {
		return t.login, nil
	}
	ctx, cancel := context.WithTimeout(ctx, credentialTimeout)
	defer cancel()
	login, err := t.run(ctx, t.command)
	if err != nil {
		return "", err
	}
	t.login, t.fetched = login, t.now()
	return login, nil
}

func (t *credentialTransport) forget() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.login = ""
}

// runCredentialCommand runs the host's credential command outside any
// checkout and returns the first line it prints. Its output and stderr never
// appear in an error.
func runCredentialCommand(ctx context.Context, command []string) (string, error) {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...) // #nosec G204 G702 -- the host's own configuration names the command, without a shell.
	cmd.Dir = "/"
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("host model login unavailable")
	}
	login, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if login = strings.TrimSpace(login); login == "" {
		return "", errors.New("host model login empty")
	}
	return login, nil
}

// withBeta adds flag to a comma-separated Anthropic-Beta value once.
func withBeta(value, flag string) string {
	var flags []string
	for f := range strings.SplitSeq(value, ",") {
		if f = strings.TrimSpace(f); f != "" && f != flag {
			flags = append(flags, f)
		}
	}
	return strings.Join(append(flags, flag), ",")
}
