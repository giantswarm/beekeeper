package local

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Fixtures shaped like the providers' logins; none is a credential.
const (
	oauthLogin  = "sk-ant-oat01-host"
	apiKeyLogin = "sk-ant-api03-host" // #nosec G101 -- fixture.
	hostToken   = "host-token"
)

// The host's login replaces whatever the session sent, in the form the
// provider expects: an Anthropic OAuth token as a bearer with the OAuth beta
// flag, an Anthropic API key as x-api-key, anything else as a bearer.
func TestCredentialTransportHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, provider, login, beta string
		wantAuth, wantKey, wantBeta string
	}{
		{"oauth", anthropic, oauthLogin, "", "Bearer " + oauthLogin, "", anthropicOAuthBeta},
		{"oauth keeps the session's flags", anthropic, oauthLogin, "claude-code-20250219, " + anthropicOAuthBeta, "Bearer " + oauthLogin, "", "claude-code-20250219," + anthropicOAuthBeta},
		{"api key", anthropic, apiKeyLogin, "claude-code-20250219", "", apiKeyLogin, "claude-code-20250219"},
		{"bearer", "openai", hostToken, "", "Bearer host-token", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ct := testCredentialTransport(tc.provider, tc.login, func(r *http.Request) (*http.Response, error) {
				if got := r.Header.Get("Authorization"); got != tc.wantAuth {
					t.Errorf("Authorization %q", got)
				}
				if got := r.Header.Get("X-Api-Key"); got != tc.wantKey {
					t.Errorf("X-Api-Key %q", got)
				}
				if got := r.Header.Get("Anthropic-Beta"); got != tc.wantBeta {
					t.Errorf("Anthropic-Beta %q", got)
				}
				return okResponse(), nil
			})
			r := httptest.NewRequest(http.MethodPost, "https://model.example.org/v1/messages", nil)
			r.Header.Set("Authorization", "Bearer session")
			r.Header.Set("X-Api-Key", "session")
			if tc.beta != "" {
				r.Header.Set("Anthropic-Beta", tc.beta)
			}
			if _, err := ct.RoundTrip(r); err != nil {
				t.Fatal(err)
			}
			if r.Header.Get("Authorization") != "Bearer session" {
				t.Error("RoundTrip changed the caller's request")
			}
		})
	}
}

// The login is read once per TTL, again after it expires, and again after the
// provider refuses it, so a rotated login takes effect without a restart.
func TestCredentialTransportCaches(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	status := http.StatusOK
	ct := testCredentialTransport(anthropic, oauthLogin, func(*http.Request) (*http.Response, error) {
		resp := okResponse()
		resp.StatusCode = status
		return resp, nil
	})
	reads := 0
	run := ct.run
	ct.run = func(ctx context.Context, command []string) (string, error) {
		reads++
		return run(ctx, command)
	}
	ct.now = func() time.Time { return now }
	send := func() {
		t.Helper()
		if _, err := ct.RoundTrip(httptest.NewRequest(http.MethodPost, "https://model.example.org/v1/messages", nil)); err != nil {
			t.Fatal(err)
		}
	}
	send()
	send()
	if reads != 1 {
		t.Fatalf("reads within the TTL: %d", reads)
	}
	now = now.Add(credentialTTL)
	send()
	if reads != 2 {
		t.Fatalf("reads after the TTL: %d", reads)
	}
	status = http.StatusUnauthorized
	send()
	status = http.StatusOK
	send()
	if reads != 3 {
		t.Fatalf("reads after a refused login: %d", reads)
	}
}

// Without a login the request never leaves the host, and the error does not
// carry the command's output.
func TestCredentialTransportFailure(t *testing.T) {
	calls := 0
	ct := testCredentialTransport(anthropic, "", func(*http.Request) (*http.Response, error) {
		calls++
		return okResponse(), nil
	})
	ct.run = func(context.Context, []string) (string, error) { return "", errors.New("host model login unavailable") }
	if _, err := ct.RoundTrip(httptest.NewRequest(http.MethodPost, "https://model.example.org/v1/messages", nil)); err == nil || calls != 0 {
		t.Fatalf("err %v, upstream calls %d", err, calls)
	}
}

func TestRunCredentialCommand(t *testing.T) {
	login, err := runCredentialCommand(t.Context(), []string{"printf", "  %s\n\nsecond line\n", oauthLogin})
	if err != nil || login != oauthLogin {
		t.Fatalf("login %q, %v", login, err)
	}
	for _, command := range [][]string{{"false"}, {"true"}, {filepath.Join(t.TempDir(), "missing")}} {
		if _, err := runCredentialCommand(t.Context(), command); err == nil {
			t.Errorf("%q: no error", command)
		}
	}
	if _, err := runCredentialCommand(t.Context(), []string{"sh", "-c", "echo leaked; exit 1"}); err == nil || strings.Contains(err.Error(), "leaked") {
		t.Errorf("error %v", err)
	}
}

// A profile with a credential gets the credential transport; a credential
// without a command, or beside another transport, is refused.
func TestNewProfileCredential(t *testing.T) {
	p := profile("https://model.example.org")
	p.Credential = []string{"printf", "%s", hostToken}
	e, err := New(Config{Directory: filepath.Join(t.TempDir(), "sessions"), Profiles: []Profile{p}})
	if err != nil {
		t.Fatal(err)
	}
	got := e.profiles[[3]string{p.Harness, p.Subscription, p.Provider}].Transport
	if ct, ok := got.(*credentialTransport); !ok || ct.provider != p.Provider || ct.command[2] != hostToken {
		t.Fatalf("transport %T", got)
	}
	for _, bad := range []Profile{
		func() Profile { q := p; q.Credential = []string{""}; return q }(),
		func() Profile { q := p; q.Transport = http.DefaultTransport; return q }(),
	} {
		if _, err := New(Config{Directory: filepath.Join(t.TempDir(), "sessions"), Profiles: []Profile{bad}}); err == nil {
			t.Errorf("accepted credential %q with transport %T", bad.Credential, bad.Transport)
		}
	}
}

func testCredentialTransport(provider, login string, upstream roundTrip) *credentialTransport {
	ct := newCredentialTransport(provider, []string{"host-login"})
	ct.base = upstream
	ct.run = func(context.Context, []string) (string, error) { return login, nil }
	return ct
}

func okResponse() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
}
