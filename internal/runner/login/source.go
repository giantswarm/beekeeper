package login

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// refreshBefore is how long before its expiry an ID token is refreshed.
const refreshBefore = 5 * time.Minute

// state is a login, as its file keeps it: Beekeeper's ID token, and those
// of the configured audiences by name.
type state struct {
	Issuer       string           `json:"issuer"`
	ClientID     string           `json:"clientID"`
	IDToken      string           `json:"idToken"`
	RefreshToken string           `json:"refreshToken"`
	Expiry       time.Time        `json:"expiry"`
	Audiences    map[string]token `json:"audiences,omitempty"`
}

// token is an audience's ID token.
type token struct {
	IDToken string    `json:"idToken"`
	Expiry  time.Time `json:"expiry"`
}

// token is the ID token of name, "" for Beekeeper's.
func (s state) token(name string) token {
	if name == "" {
		return token{IDToken: s.IDToken, Expiry: s.Expiry}
	}
	return s.Audiences[name]
}

// state adds a token response to the login s as name's token. An issuer
// that doesn't rotate refresh tokens leaves the previous one in force.
func (c Config) state(s state, t *oauth2.Token, name string) (state, error) {
	id, _ := t.Extra("id_token").(string)
	if id == "" {
		return state{}, errors.New("the issuer returned no ID token: request the openid scope")
	}
	exp, err := expiry(id)
	if err != nil {
		return state{}, err
	}
	s.Issuer, s.ClientID, s.RefreshToken = c.IssuerURL, c.ClientID, cmp.Or(t.RefreshToken, s.RefreshToken)
	if s.RefreshToken == "" {
		return state{}, errors.New("the issuer returned no refresh token: request the offline_access scope")
	}
	if name == "" {
		s.IDToken, s.Expiry = id, exp
		return s, nil
	}
	s.Audiences = maps.Clone(s.Audiences)
	if s.Audiences == nil {
		s.Audiences = map[string]token{}
	}
	s.Audiences[name] = token{IDToken: id, Expiry: exp}
	return s, nil
}

// refresh refreshes a login for name's scopes alone, "" for Beekeeper's.
// x/oauth2 sends no scope with a refresh, so the issuer would issue the
// login's scopes, every audience's.
func (c Config) refresh(ctx context.Context, client *http.Client, endpoint oauth2.Endpoint, refreshToken, name string) (*oauth2.Token, error) {
	scopes, err := c.scopes(name)
	if err != nil {
		return nil, err
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {c.ClientID},
		"scope":         {strings.Join(scopes, " ")},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req) // #nosec G704 -- the issuer's discovered token endpoint.
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var answer struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        string `json:"error"`
	}
	_ = json.Unmarshal(body, &answer)
	if resp.StatusCode/100 != 2 {
		return nil, &oauth2.RetrieveError{Response: resp, Body: body, ErrorCode: answer.Error}
	}
	if answer.AccessToken == "" {
		return nil, errors.New("the issuer's refresh returned no access token")
	}
	t := &oauth2.Token{AccessToken: answer.AccessToken, TokenType: answer.TokenType, RefreshToken: answer.RefreshToken}
	if answer.ExpiresIn > 0 {
		t.Expiry = time.Now().Add(time.Duration(answer.ExpiresIn) * time.Second)
	}
	return t.WithExtra(map[string]any{"id_token": answer.IDToken}), nil
}

// expiry reads an ID token's exp. Beekeeper verifies the token; the runner
// only needs to know when to refresh it.
func expiry(idToken string) (time.Time, error) {
	if parts := strings.Split(idToken, "."); len(parts) == 3 {
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims struct {
				Exp float64 `json:"exp"`
			}
			if json.Unmarshal(b, &claims) == nil && claims.Exp > 0 {
				return time.Unix(int64(claims.Exp), 0), nil
			}
		}
	}
	return time.Time{}, errors.New("the issuer's ID token has no expiry")
}

func (t token) fresh() bool { return t.IDToken != "" && time.Until(t.Expiry) > refreshBefore }

// read reads the login of the configured issuer and client.
func (c Config) read() (state, error) {
	b, err := os.ReadFile(c.File)
	if err != nil {
		return state{}, fmt.Errorf("%w: %w", ErrLoginRequired, err)
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return state{}, fmt.Errorf("%w: %s: %w", ErrLoginRequired, c.File, err)
	}
	if s.Issuer != c.IssuerURL || s.ClientID != c.ClientID || s.IDToken == "" {
		return state{}, fmt.Errorf("%w: %s holds no login of %s for client %s", ErrLoginRequired, c.File, c.IssuerURL, c.ClientID)
	}
	return s, nil
}

// write replaces the login file atomically. Only the host may read it.
func (s state) write(file string) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(s) // #nosec G117 -- the login file keeps the tokens, for the host alone.
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(file)+".*") // 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), file)
}

// Source is the runner's bearer for Beekeeper: the ID token of the host's
// login, refreshed when it expires within five minutes. Audience gives the
// login's token for one of the configured audiences in the same way.
type Source struct {
	cfg    Config
	client *http.Client

	mu       sync.Mutex
	endpoint *oauth2.Endpoint
}

// NewSource returns the bearer of the configured login.
func NewSource(cfg Config) (*Source, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	client, err := cfg.httpClient()
	if err != nil {
		return nil, err
	}
	return &Source{cfg: cfg, client: client}, nil
}

// Token returns the host's ID token for Beekeeper. It reads the login file
// on every call, so a new login takes effect at once. Processes that share
// the file refresh it in turn under a lock: an issuer that rotates refresh
// tokens refuses one that was spent.
func (s *Source) Token(ctx context.Context) (string, error) { return s.token(ctx, "") }

// Audience returns the host's ID token for the configured audience name,
// as Token does Beekeeper's. A login from before the audience was
// configured is ErrLoginRequired: the issuer refuses the new scopes.
func (s *Source) Audience(ctx context.Context, name string) (string, error) {
	if name == "" {
		return "", errors.New("an audience needs a name")
	}
	if _, err := s.cfg.scopes(name); err != nil {
		return "", err
	}
	return s.token(ctx, name)
}

func (s *Source) token(ctx context.Context, name string) (string, error) {
	st, err := s.cfg.read()
	if err != nil {
		return "", err
	}
	if t := st.token(name); t.fresh() {
		return t.IDToken, nil
	}
	unlock, err := lock(s.cfg.File + ".lock")
	if err != nil {
		return "", err
	}
	defer unlock()
	// Another process may have refreshed the login while this one waited.
	if st, err = s.cfg.read(); err != nil {
		return "", err
	}
	if t := st.token(name); t.fresh() {
		return t.IDToken, nil
	}
	if st, err = s.refresh(ctx, st, name); err != nil {
		return "", err
	}
	return st.token(name).IDToken, st.write(s.cfg.File)
}

// refresh refreshes name's token of a login. An issuer that refuses is
// ErrLoginRequired; one that doesn't answer, or fails on its side, is
// ErrRefreshFailed and worth another try.
func (s *Source) refresh(ctx context.Context, st state, name string) (state, error) {
	endpoint, err := s.discover(oidc.ClientContext(ctx, s.client))
	if err != nil {
		return state{}, fmt.Errorf("%w: %w", ErrRefreshFailed, err)
	}
	t, err := s.cfg.refresh(ctx, s.client, endpoint, st.RefreshToken, name)
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) && refused.Response != nil && refused.Response.StatusCode/100 == 4 && refused.Response.StatusCode != http.StatusTooManyRequests {
		return state{}, fmt.Errorf("%w: the issuer refused to refresh the login: %w", ErrLoginRequired, err)
	}
	if err != nil {
		return state{}, fmt.Errorf("%w: %w", ErrRefreshFailed, err)
	}
	return s.cfg.state(st, t, name)
}

// discover finds the issuer's token endpoint, once.
func (s *Source) discover(ctx context.Context) (oauth2.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endpoint == nil {
		p, err := oidc.NewProvider(ctx, s.cfg.IssuerURL)
		if err != nil {
			return oauth2.Endpoint{}, fmt.Errorf("discover %s: %w", s.cfg.IssuerURL, err)
		}
		e := p.Endpoint()
		s.endpoint = &e
	}
	return *s.endpoint, nil
}

// lock takes an exclusive lock on path, waiting for it.
func lock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- beside the host's login file.
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	// Closing the file releases the lock.
	return func() { _ = f.Close() }, nil
}
