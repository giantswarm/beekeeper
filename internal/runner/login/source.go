package login

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

// state is a login, as its file keeps it.
type state struct {
	Issuer       string    `json:"issuer"`
	ClientID     string    `json:"clientID"`
	IDToken      string    `json:"idToken"`
	RefreshToken string    `json:"refreshToken"`
	Expiry       time.Time `json:"expiry"`
}

// state makes a login of a token response. An issuer that doesn't rotate
// refresh tokens leaves the previous one in force.
func (c Config) state(t *oauth2.Token, previous string) (state, error) {
	id, _ := t.Extra("id_token").(string)
	if id == "" {
		return state{}, errors.New("the issuer returned no ID token: request the openid scope")
	}
	exp, err := expiry(id)
	if err != nil {
		return state{}, err
	}
	s := state{Issuer: c.IssuerURL, ClientID: c.ClientID, IDToken: id, RefreshToken: cmp.Or(t.RefreshToken, previous), Expiry: exp}
	if s.RefreshToken == "" {
		return state{}, errors.New("the issuer returned no refresh token: request the offline_access scope")
	}
	return s, nil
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

func (s state) fresh() bool { return time.Until(s.Expiry) > refreshBefore }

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
// login, refreshed when it expires within five minutes.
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

// Token returns the host's ID token. It reads the login file on every call,
// so a new login takes effect at once. Processes that share the file
// refresh it in turn under a lock: an issuer that rotates refresh tokens
// refuses one that was spent.
func (s *Source) Token(ctx context.Context) (string, error) {
	st, err := s.cfg.read()
	if err != nil || st.fresh() {
		return st.IDToken, err
	}
	unlock, err := lock(s.cfg.File + ".lock")
	if err != nil {
		return "", err
	}
	defer unlock()
	// Another process may have refreshed the login while this one waited.
	if st, err = s.cfg.read(); err != nil || st.fresh() {
		return st.IDToken, err
	}
	if st, err = s.refresh(ctx, st); err != nil {
		return "", err
	}
	return st.IDToken, st.write(s.cfg.File)
}

// refresh refreshes a login. An issuer that refuses is ErrLoginRequired;
// one that doesn't answer, or fails on its side, is ErrRefreshFailed and
// worth another try.
func (s *Source) refresh(ctx context.Context, st state) (state, error) {
	ctx = oidc.ClientContext(ctx, s.client)
	endpoint, err := s.discover(ctx)
	if err != nil {
		return state{}, fmt.Errorf("%w: %w", ErrRefreshFailed, err)
	}
	t, err := s.cfg.oauth2(endpoint).TokenSource(ctx, &oauth2.Token{RefreshToken: st.RefreshToken}).Token()
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) && refused.Response != nil && refused.Response.StatusCode/100 == 4 && refused.Response.StatusCode != http.StatusTooManyRequests {
		return state{}, fmt.Errorf("%w: the issuer refused to refresh the login: %w", ErrLoginRequired, err)
	}
	if err != nil {
		return state{}, fmt.Errorf("%w: %w", ErrRefreshFailed, err)
	}
	return s.cfg.state(t, st.RefreshToken)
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
