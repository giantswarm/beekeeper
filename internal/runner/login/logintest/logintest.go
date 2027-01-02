// Package logintest is an OIDC issuer for tests of a runner host's login:
// discovery, the authorization endpoint with PKCE, and a token endpoint that
// rotates refresh tokens and refuses a spent one. As Dex does, a refresh may
// ask for some of the login's scopes and no other, and an ID token's
// audiences are its audience:server:client_id:<id> scopes and the client.
package logintest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/giantswarm/beekeeper/internal/runner/login"
)

// ClientID is the runner's public client at the issuer.
const ClientID = "beekeeper-runner"

const code = "code"

// Issuer is an OIDC issuer over TLS. Its ID tokens aren't signed: the
// runner only reads their expiry.
type Issuer struct {
	URL string
	// CAFile trusts the issuer's certificate.
	CAFile string

	t        testing.TB
	srv      *httptest.Server
	mu       sync.Mutex
	lifetime time.Duration
	delay    time.Duration
	refuse   bool
	fail     bool
	codes    map[string]authorization
	// live are the unspent refresh tokens and their login's scopes.
	live     map[string][]string
	scopes   [][]string
	issued   int
	idToken  string
	redirect string
	refresh  int
	refused  int
	failed   int
}

type authorization struct {
	challenge, redirect string
	scopes              []string
}

// audienceScope is Dex's scope for an ID token with another client's audience.
const audienceScope = "audience:server:client_id:"

// NewIssuer starts an issuer whose ID tokens last an hour.
func NewIssuer(t testing.TB) *Issuer {
	i := &Issuer{t: t, lifetime: time.Hour, codes: map[string]authorization{}, live: map[string][]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", i.discovery)
	mux.HandleFunc("GET /auth", i.authorize)
	mux.HandleFunc("POST /token", i.token)
	i.srv = httptest.NewTLSServer(mux)
	t.Cleanup(i.srv.Close)
	i.URL = i.srv.URL
	i.CAFile = filepath.Join(t.TempDir(), "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: i.srv.Certificate().Raw})
	if err := os.WriteFile(i.CAFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	return i
}

// Config is a login at the issuer, kept in file, with a free redirect URL.
func (i *Issuer) Config(file string) login.Config {
	return login.Config{
		IssuerURL: i.URL, ClientID: ClientID, RedirectURLs: []string{FreeRedirect(i.t)},
		File: file, CAFile: i.CAFile,
	}
}

// FreeRedirect is a loopback redirect URL on a port that was free.
func FreeRedirect(t testing.TB) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return "http://localhost:" + strconv.Itoa(l.Addr().(*net.TCPAddr).Port) + "/callback"
}

// Login logs the host in, the issuer's browser following its redirect.
func (i *Issuer) Login(cfg login.Config) {
	i.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := login.Login(ctx, cfg, login.Options{Out: io.Discard, Open: i.Browser}); err != nil {
		i.t.Fatalf("login: %v", err)
	}
}

// Browser opens a login URL as a browser of a host who is logged in at the
// issuer: it follows the issuer's redirect back to the runner.
func (i *Issuer) Browser(u string) error {
	resp, err := i.srv.Client().Get(u)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the login redirect returned %s", resp.Status)
	}
	return nil
}

// Close stops the issuer.
func (i *Issuer) Close() { i.srv.Close() }

// SetLifetime sets the lifetime of the ID tokens the issuer issues next.
func (i *Issuer) SetLifetime(d time.Duration) { i.with(func() { i.lifetime = d }) }

// SetDelay delays the token endpoint's answers.
func (i *Issuer) SetDelay(d time.Duration) { i.with(func() { i.delay = d }) }

// Refuse makes the issuer refuse refresh tokens, or accept them again.
func (i *Issuer) Refuse(refuse bool) { i.with(func() { i.refuse = refuse }) }

// Fail makes the issuer fail every refresh on its side, as Dex does when the
// upstream identity provider refuses to refresh the identity: a 500 with
// invalid_request. The refresh token stays live.
func (i *Issuer) Fail(fail bool) { i.with(func() { i.fail = fail }) }

// Failed is how many refreshes the issuer failed.
func (i *Issuer) Failed() (n int) { i.with(func() { n = i.failed }); return n }

// Refreshes counts the refreshes the issuer granted.
func (i *Issuer) Refreshes() (n int) { i.with(func() { n = i.refresh }); return n }

// Refused counts the refreshes the issuer refused.
func (i *Issuer) Refused() (n int) { i.with(func() { n = i.refused }); return n }

// IDToken is the last ID token the issuer issued.
func (i *Issuer) IDToken() (id string) { i.with(func() { id = i.idToken }); return id }

// Scopes are the scopes of every token the issuer issued, in order: the
// login's, then each refresh's.
func (i *Issuer) Scopes() (s [][]string) { i.with(func() { s = slices.Clone(i.scopes) }); return s }

// Audiences are an ID token's audiences.
func Audiences(idToken string) []string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims struct {
		Aud []string `json:"aud"`
	}
	_ = json.Unmarshal(b, &claims)
	return claims.Aud
}

// Redirect is the redirect URL of the last authorization.
func (i *Issuer) Redirect() (u string) { i.with(func() { u = i.redirect }); return u }

func (i *Issuer) with(f func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	f()
}

func (i *Issuer) discovery(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]any{
		"issuer":                                i.URL,
		"authorization_endpoint":                i.URL + "/auth",
		"token_endpoint":                        i.URL + "/token",
		"jwks_uri":                              i.URL + "/keys",
		"response_types_supported":              []string{code},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
}

func (i *Issuer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != code || q.Get("client_id") != ClientID || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" || q.Get("state") == "" || q.Get("redirect_uri") == "" ||
		!slices.Contains(strings.Fields(q.Get("scope")), "openid") {
		i.t.Errorf("bad authorization request: %s", r.URL.RawQuery)
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	i.mu.Lock()
	i.issued++
	c := "code-" + strconv.Itoa(i.issued)
	i.codes[c] = authorization{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), scopes: strings.Fields(q.Get("scope"))}
	i.redirect = q.Get("redirect_uri")
	i.mu.Unlock()
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	back.RawQuery = url.Values{code: {c}, "state": {q.Get("state")}}.Encode()
	// #nosec G710 -- an issuer sends the browser back to the client's redirect URL.
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (i *Issuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	status, body, delay := i.grant(r.PostForm, r.Header.Get("Authorization"))
	time.Sleep(delay)
	reply(w, status, body)
}

// grant answers a token request. A refresh token is spent once used.
func (i *Issuer) grant(form url.Values, authorization string) (int, map[string]any, time.Duration) {
	i.mu.Lock()
	defer i.mu.Unlock()
	refuse := func(code string) (int, map[string]any, time.Duration) {
		return http.StatusBadRequest, map[string]any{"error": code}, i.delay
	}
	if form.Get("client_id") != ClientID || form.Get("client_secret") != "" || authorization != "" {
		return refuse("invalid_client")
	}
	var granted, scopes []string
	switch form.Get("grant_type") {
	case "authorization_code":
		a, ok := i.codes[form.Get(code)]
		delete(i.codes, form.Get(code))
		if !ok || a.redirect != form.Get("redirect_uri") || oauth2.S256ChallengeFromVerifier(form.Get("code_verifier")) != a.challenge {
			return refuse("invalid_grant")
		}
		granted, scopes = a.scopes, a.scopes
	case "refresh_token":
		if i.fail {
			i.failed++
			return http.StatusInternalServerError, map[string]any{"error": "invalid_request"}, i.delay
		}
		var live bool
		granted, live = i.live[form.Get("refresh_token")]
		if i.refuse || !live {
			i.refused++
			return refuse("invalid_grant")
		}
		scopes = granted
		if form.Has("scope") {
			scopes = strings.Fields(form.Get("scope"))
		}
		for _, scope := range scopes {
			if !slices.Contains(granted, scope) {
				// Dex refuses before it spends the refresh token.
				i.refused++
				return refuse("invalid_request")
			}
		}
		delete(i.live, form.Get("refresh_token"))
		i.refresh++
	default:
		return refuse("unsupported_grant_type")
	}
	i.issued++
	n := strconv.Itoa(i.issued)
	refresh := "refresh-" + n
	i.live[refresh] = granted
	i.scopes = append(i.scopes, scopes)
	i.idToken = idToken(i.URL, "host-"+n, audiences(scopes), time.Now().Add(i.lifetime))
	return http.StatusOK, map[string]any{
		"access_token": "access-" + n, "token_type": "Bearer", "expires_in": int(i.lifetime.Seconds()),
		"id_token": i.idToken, "refresh_token": refresh,
	}, i.delay
}

// audiences are the audiences of a token with scopes: Beekeeper's when the
// scopes name none, and the client's.
func audiences(scopes []string) []string {
	var aud []string
	for _, scope := range scopes {
		if peer, ok := strings.CutPrefix(scope, audienceScope); ok {
			aud = append(aud, peer)
		}
	}
	if len(aud) == 0 {
		aud = []string{"beekeeper"}
	}
	return append(aud, ClientID)
}

// idToken is an unsigned ID token for aud that expires at exp.
func idToken(issuer, id string, aud []string, exp time.Time) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." +
		enc(map[string]any{"iss": issuer, "sub": "host", "aud": aud, "exp": exp.Unix(), "jti": id}) +
		".c2lnbmF0dXJl"
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
