package login_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giantswarm/beekeeper/internal/runner/login"
	"github.com/giantswarm/beekeeper/internal/runner/login/logintest"
)

func TestValidate(t *testing.T) {
	valid := login.Config{
		IssuerURL: "https://dex.example.org", ClientID: "beekeeper-runner",
		RedirectURLs: []string{"http://localhost:8000", "http://127.0.0.1:18000/callback"}, File: "login.json",
	}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*login.Config){
		"no issuer":                     func(c *login.Config) { c.IssuerURL = "" },
		"an HTTP issuer":                func(c *login.Config) { c.IssuerURL = "http://dex.example.org" },
		"no client":                     func(c *login.Config) { c.ClientID = "" },
		"no redirect URL":               func(c *login.Config) { c.RedirectURLs = nil },
		"a redirect URL off-host":       func(c *login.Config) { c.RedirectURLs = []string{"http://example.org:8000"} },
		"a redirect URL over HTTPS":     func(c *login.Config) { c.RedirectURLs = []string{"https://localhost:8000"} },
		"a redirect URL without a port": func(c *login.Config) { c.RedirectURLs = []string{"http://localhost"} },
		"no file":                       func(c *login.Config) { c.File = "" },
	} {
		cfg := valid
		change(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: valid", name)
		}
	}
}

func TestLogin(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := issuer.Config(filepath.Join(t.TempDir(), "state", "login.json"))
	// The first redirect URL's port is taken: the login uses the next.
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	free := cfg.RedirectURLs[0]
	cfg.RedirectURLs = []string{"http://localhost:" + portOf(taken) + "/callback", free}

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := login.Login(ctx, cfg, login.Options{Out: &out, Open: issuer.Browser}); err != nil {
		t.Fatal(err)
	}
	if issuer.Redirect() != free {
		t.Errorf("redirected to %s, want %s", issuer.Redirect(), free)
	}
	if !strings.Contains(out.String(), issuer.URL+"/auth?") || strings.Contains(out.String(), issuer.IDToken()) {
		t.Errorf("output = %q", out.String())
	}
	if info, err := os.Stat(cfg.File); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("login file: %v, %v", info, err)
	}
	if info, err := os.Stat(filepath.Dir(cfg.File)); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("login directory: %v, %v", info, err)
	}
	source, err := login.NewSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The login refreshed itself once: the code's refresh token is spent.
	if got, err := source.Token(t.Context()); err != nil || got != issuer.IDToken() || issuer.Refreshes() != 1 {
		t.Errorf("token = %q, %v after %d refreshes", got, err, issuer.Refreshes())
	}
}

func TestALoginWhoseRefreshFailsSaysSo(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := issuer.Config(filepath.Join(t.TempDir(), "login.json"))
	issuer.Fail(true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := login.Login(ctx, cfg, login.Options{Out: io.Discard, Open: issuer.Browser})
	if !errors.Is(err, login.ErrRefreshFailed) || issuer.Failed() != 1 {
		t.Fatalf("login whose refresh fails: %v after %d failed refreshes", err, issuer.Failed())
	}
	// The login itself is kept: a later refresh may pass.
	if _, err := os.Stat(cfg.File); err != nil {
		t.Error(err)
	}
}

func TestAFailedRefreshIsNoLapse(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := issuer.Config(filepath.Join(t.TempDir(), "login.json"))
	issuer.SetLifetime(time.Minute)
	issuer.Login(cfg)
	issuer.Fail(true)
	source, err := login.NewSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Token(t.Context()); !errors.Is(err, login.ErrRefreshFailed) || errors.Is(err, login.ErrLoginRequired) {
		t.Fatalf("a refresh the issuer failed: %v", err)
	}
	issuer.Fail(false)
	if got, err := source.Token(t.Context()); err != nil || got != issuer.IDToken() {
		t.Errorf("token once the issuer refreshes again = %q, %v", got, err)
	}
}

func portOf(l net.Listener) string {
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func TestLoginChecksTheState(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := issuer.Config(filepath.Join(t.TempDir(), "login.json"))
	callback := func(authURL string, q url.Values) (int, error) {
		u, err := url.Parse(authURL)
		if err != nil {
			return 0, err
		}
		back := u.Query().Get("redirect_uri") + "?" + q.Encode()
		resp, err := http.Get(back) // #nosec G107 -- the test's loopback redirect.
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// A redirect of another login is refused, and the login waits on.
	err := login.Login(ctx, cfg, login.Options{Out: &bytes.Buffer{}, Open: func(authURL string) error {
		if code, err := callback(authURL, url.Values{"code": {"stolen"}, "state": {"another"}}); err != nil || code != http.StatusBadRequest {
			t.Errorf("another state: %d, %v", code, err)
		}
		return issuer.Browser(authURL)
	}})
	if err != nil {
		t.Fatal(err)
	}

	// The issuer refuses the login.
	err = login.Login(ctx, cfg, login.Options{Out: &bytes.Buffer{}, Open: func(authURL string) error {
		u, _ := url.Parse(authURL)
		_, err := callback(authURL, url.Values{"error": {"access_denied"}, "state": {u.Query().Get("state")}})
		return err
	}})
	if err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("a refused login: %v", err)
	}
}

func TestRefreshRotatesUnderTheLock(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := issuer.Config(filepath.Join(t.TempDir(), "login.json"))
	issuer.SetLifetime(time.Minute) // expires within five minutes: refresh it
	issuer.Login(cfg)
	issuer.SetLifetime(time.Hour)
	issuer.SetDelay(100 * time.Millisecond)

	// Two processes' sources share the file. One refreshes; the others wait
	// for the lock and read the rotated login. A spent refresh token would
	// be refused.
	var sources []*login.Source
	for range 2 {
		s, err := login.NewSource(cfg)
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, s)
	}
	tokens := make(chan string, 8)
	var wg sync.WaitGroup
	for n := range cap(tokens) {
		wg.Go(func() {
			got, err := sources[n%2].Token(t.Context())
			if err != nil {
				t.Error(err)
			}
			tokens <- got
		})
	}
	wg.Wait()
	close(tokens)
	for got := range tokens {
		if got != issuer.IDToken() {
			t.Errorf("token %q, want the refreshed %q", got, issuer.IDToken())
		}
	}
	// The login's own refresh, and one more.
	if n := issuer.Refreshes(); n != 2 {
		t.Errorf("%d refreshes, want 2", n)
	}

	// Each refresh spends the previous refresh token.
	issuer.SetDelay(0)
	issuer.SetLifetime(time.Minute)
	issuer.Login(cfg)
	base := issuer.Refreshes()
	for n := 1; n <= 3; n++ {
		if _, err := sources[n%2].Token(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := issuer.Refreshes() - base; got != n {
			t.Fatalf("%d refreshes, want %d", got, n)
		}
	}
}

func TestARefusedRefreshNeedsALogin(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := issuer.Config(filepath.Join(t.TempDir(), "login.json"))
	source, err := login.NewSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Token(t.Context()); !errors.Is(err, login.ErrLoginRequired) {
		t.Errorf("no login: %v", err)
	}
	issuer.SetLifetime(time.Minute)
	issuer.Login(cfg)
	issuer.Refuse(true)
	if _, err := source.Token(t.Context()); !errors.Is(err, login.ErrLoginRequired) || !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("a refused refresh: %v", err)
	}
	other := cfg
	other.ClientID = "another"
	if source, err := login.NewSource(other); err != nil {
		t.Fatal(err)
	} else if _, err := source.Token(t.Context()); !errors.Is(err, login.ErrLoginRequired) {
		t.Errorf("a login of another client: %v", err)
	}
}

func TestAnUnreachableIssuerIsNoLapse(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := issuer.Config(filepath.Join(t.TempDir(), "login.json"))
	issuer.SetLifetime(time.Minute)
	issuer.Login(cfg)
	source, err := login.NewSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	issuer.Close()
	if _, err := source.Token(t.Context()); !errors.Is(err, login.ErrRefreshFailed) || errors.Is(err, login.ErrLoginRequired) {
		t.Fatalf("an issuer that doesn't answer: %v", err)
	}
}
