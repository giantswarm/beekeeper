// Package login logs a runner's host in at their OIDC issuer and keeps the
// login. The runner is a public client: it uses the authorization code flow
// with PKCE on a loopback redirect. Its bearer for Beekeeper is the host's
// ID token, refreshed before it expires.
package login

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// DefaultScopes are the scopes a login requests when the configuration
// names none.
var DefaultScopes = []string{oidc.ScopeOpenID, oidc.ScopeOfflineAccess, "email", "profile", "groups"}

const (
	// timeout bounds a login, from discovery to the stored tokens.
	timeout = 5 * time.Minute
	// issuerTimeout bounds one request to the issuer.
	issuerTimeout = 30 * time.Second
)

// ErrLoginRequired is a host who has to log in: there is no login, or the
// issuer refused to refresh it.
var ErrLoginRequired = errors.New("the host has to log in")

// ErrRefreshFailed is a refresh the issuer didn't answer, or failed on its
// side, such as Dex when the upstream identity provider refuses to refresh
// the host's identity. It may pass; a new login ends it.
var ErrRefreshFailed = errors.New("refreshing the host's login failed")

// Config is the host's login at their issuer.
type Config struct {
	// IssuerURL is the issuer Beekeeper trusts, its oidc.issuerURL.
	IssuerURL string `json:"issuerURL"`
	// ClientID is a public client of the issuer: it has no secret.
	ClientID string `json:"clientID"`
	// Scopes default to DefaultScopes. Beekeeper's audience may need one
	// more, such as Dex's audience:server:client_id:<audience>.
	Scopes []string `json:"scopes,omitempty"`
	// RedirectURLs are the client's loopback redirect URLs, tried in order
	// until one's port is free.
	RedirectURLs []string `json:"redirectURLs"`
	// File keeps the login.
	File string `json:"file,omitempty"`
	// CAFile is a CA bundle trusted for the issuer besides the system's.
	CAFile string `json:"caFile,omitempty"`
}

// Validate checks the configuration without reading any file.
func (c Config) Validate() error {
	u, err := url.Parse(c.IssuerURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
		return errors.New("login.issuerURL must be an HTTPS URL, or HTTP on loopback")
	}
	if c.ClientID == "" {
		return errors.New("login.clientID is required")
	}
	if len(c.RedirectURLs) == 0 {
		return errors.New("login.redirectURLs is required")
	}
	for _, r := range c.RedirectURLs {
		if _, err := redirect(r); err != nil {
			return err
		}
	}
	if c.File == "" {
		return errors.New("login.file is required")
	}
	return nil
}

func loopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// redirect parses a loopback redirect URL.
func redirect(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err == nil && u.Scheme == "http" && loopback(u.Hostname()) && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		if port, err := strconv.Atoi(u.Port()); err == nil && port > 0 && port < 1<<16 {
			return u, nil
		}
	}
	return nil, fmt.Errorf("login.redirectURLs: %q must be an HTTP loopback URL with a port", raw)
}

// oauth2 is the client at the issuer's endpoint.
func (c Config) oauth2(endpoint oauth2.Endpoint) *oauth2.Config {
	// A public client sends its ID in the body, and no secret.
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	scopes := c.Scopes
	if len(scopes) == 0 {
		scopes = DefaultScopes
	}
	return &oauth2.Config{ClientID: c.ClientID, Endpoint: endpoint, Scopes: scopes}
}

// httpClient reaches the issuer, trusting CAFile besides the system's CAs.
func (c Config) httpClient() (*http.Client, error) {
	client := &http.Client{Timeout: issuerTimeout}
	if c.CAFile == "" {
		return client, nil
	}
	b, err := os.ReadFile(c.CAFile) // #nosec G304 -- the host configures this file.
	if err != nil {
		return nil, fmt.Errorf("login.caFile: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("login.caFile %s has no PEM certificate", c.CAFile)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	client.Transport = transport
	return client, nil
}

// Options are where a login shows its URL.
type Options struct {
	// Out shows the URL the host opens to log in.
	Out io.Writer
	// Open, if set, opens the URL in a browser. A failure is ignored: the
	// host can open the printed URL.
	Open func(url string) error
}

// Login logs the host in and stores the login in the configured file.
func Login(ctx context.Context, cfg Config, o Options) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	client, err := cfg.httpClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, client), timeout)
	defer cancel()
	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return fmt.Errorf("discover %s: %w", cfg.IssuerURL, err)
	}
	listeners, redirectURL, err := listen(cfg.RedirectURLs)
	if err != nil {
		return err
	}
	oc := cfg.oauth2(provider.Endpoint())
	oc.RedirectURL = redirectURL.String()
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	callbacks := make(chan callback, 1)
	srv := &http.Server{Handler: callbackHandler(redirectURL.Path, state, callbacks), ReadHeaderTimeout: 10 * time.Second}
	for _, l := range listeners {
		go func() { _ = srv.Serve(l) }()
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	authURL := oc.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier))
	_, _ = fmt.Fprintf(o.Out, "Log in at %s\n", authURL)
	if o.Open != nil {
		_ = o.Open(authURL)
	}
	var cb callback
	select {
	case cb = <-callbacks:
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("no login within %v", timeout)
		}
		return ctx.Err()
	}
	if cb.err != nil {
		return cb.err
	}
	token, err := oc.Exchange(ctx, cb.code, oauth2.VerifierOption(verifier))
	if err != nil {
		return fmt.Errorf("exchange the code: %w", err)
	}
	s, err := cfg.state(token, "")
	if err != nil {
		return err
	}
	// Refresh the new login once before keeping it. Dex keeps a new login's
	// upstream refresh token on the login itself until its first refresh,
	// and only then on the host's session that all their clients share. An
	// upstream identity provider that rotates refresh tokens, such as
	// Zitadel, refuses the login's copy once another client of the host
	// refreshed first, and the login could never be refreshed again.
	refreshed, err := oc.TokenSource(ctx, &oauth2.Token{RefreshToken: s.RefreshToken}).Token()
	if err != nil {
		// Keep the login: a later refresh may pass.
		if err := s.write(cfg.File); err != nil {
			return err
		}
		return fmt.Errorf("%w: refresh the new login: %w", ErrRefreshFailed, err)
	}
	if s, err = cfg.state(refreshed, s.RefreshToken); err != nil {
		return err
	}
	return s.write(cfg.File)
}

// listen binds the first redirect URL whose port is free.
func listen(redirects []string) ([]net.Listener, *url.URL, error) {
	var errs []error
	for _, raw := range redirects {
		u, err := redirect(raw)
		if err != nil {
			return nil, nil, err
		}
		listeners, err := bind(u)
		if err == nil {
			return listeners, u, nil
		}
		errs = append(errs, err)
	}
	return nil, nil, fmt.Errorf("no redirect URL is free: %w", errors.Join(errs...))
}

// bind listens on a redirect URL's loopback address. A browser may resolve
// localhost to either family, so localhost is 127.0.0.1 and, if the host
// has IPv6 loopback, ::1.
func bind(u *url.URL) ([]net.Listener, error) {
	hosts := []string{u.Hostname()}
	if u.Hostname() == "localhost" {
		hosts = []string{"127.0.0.1", "::1"}
	}
	var listeners []net.Listener
	for i, host := range hosts {
		l, err := net.Listen("tcp", net.JoinHostPort(host, u.Port()))
		if err != nil {
			if i > 0 && !ipv6Loopback() {
				continue
			}
			for _, l := range listeners {
				_ = l.Close()
			}
			return nil, err
		}
		listeners = append(listeners, l)
	}
	return listeners, nil
}

func ipv6Loopback() bool {
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

type callback struct {
	code string
	err  error
}

// callbackHandler takes the issuer's redirect back to the runner. Only the
// redirect that carries this login's state counts, and only the first.
func callbackHandler(path, state string, callbacks chan<- callback) http.Handler {
	if path == "" {
		path = "/"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("state") != state {
			page(w, http.StatusBadRequest, "This is not the login the terminal waits for.")
			return
		}
		cb := callback{code: q.Get("code")}
		switch {
		case q.Get("error") != "":
			cb.err = fmt.Errorf("the issuer refused the login: %s %q", q.Get("error"), q.Get("error_description"))
		case cb.code == "":
			cb.err = errors.New("the issuer's redirect has no code")
		}
		select {
		case callbacks <- cb:
		default:
		}
		if cb.err != nil {
			page(w, http.StatusBadRequest, "The login failed. The terminal says why.")
			return
		}
		page(w, http.StatusOK, "The runner has the login. You can close this tab.")
	})
}

func page(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!doctype html>\n<title>Beekeeper runner login</title>\n<p>%s</p>\n", text)
}
