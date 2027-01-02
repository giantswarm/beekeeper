package login_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/giantswarm/beekeeper/internal/runner/login"
	"github.com/giantswarm/beekeeper/internal/runner/login/logintest"
)

const (
	offline      = "offline_access"
	musterScope  = "audience:server:client_id:agent-platform"
	musterTokens = "muster"
)

var (
	beekeeperScopes = []string{oidc.ScopeOpenID, offline, "audience:server:client_id:beekeeper"}
	musterScopes    = []string{oidc.ScopeOpenID, offline, musterScope}
)

// audienceConfig is a login for Beekeeper and for muster as the audience
// musterTokens.
func audienceConfig(issuer *logintest.Issuer, t *testing.T) login.Config {
	cfg := issuer.Config(filepath.Join(t.TempDir(), "login.json"))
	cfg.Scopes = beekeeperScopes
	cfg.Audiences = map[string][]string{musterTokens: musterScopes}
	return cfg
}

func TestAudienceTokensStayApart(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := audienceConfig(issuer, t)
	issuer.Login(cfg)
	source, err := login.NewSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	bearer, err := source.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if aud := logintest.Audiences(bearer); !slices.Equal(aud, []string{"beekeeper", logintest.ClientID}) {
		t.Errorf("Beekeeper's token is for %v", aud)
	}
	muster, err := source.Audience(t.Context(), musterTokens)
	if err != nil {
		t.Fatal(err)
	}
	if aud := logintest.Audiences(muster); !slices.Equal(aud, []string{"agent-platform", logintest.ClientID}) {
		t.Errorf("muster's token is for %v", aud)
	}
	// The login asked for every scope; each refresh asked for one set.
	want := [][]string{
		{oidc.ScopeOpenID, offline, "audience:server:client_id:beekeeper", musterScope},
		beekeeperScopes, musterScopes,
	}
	if got := issuer.Scopes(); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("scopes = %v, want %v", got, want)
	}
	// Both are kept: neither asks the issuer again while fresh.
	if again, err := source.Audience(t.Context(), musterTokens); err != nil || again != muster {
		t.Errorf("muster's token again = %v", err)
	}
	if again, err := source.Token(t.Context()); err != nil || again != bearer {
		t.Errorf("Beekeeper's token again = %v", err)
	}
	if n := issuer.Refreshes(); n != 2 {
		t.Errorf("%d refreshes, want 2", n)
	}
}

func TestAnExpiredAudienceTokenIsRefreshedAlone(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := audienceConfig(issuer, t)
	issuer.SetLifetime(time.Minute)
	issuer.Login(cfg)
	source, err := login.NewSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	first, err := source.Audience(t.Context(), musterTokens)
	if err != nil {
		t.Fatal(err)
	}
	// A minute is within the five minutes before expiry: each call refreshes.
	second, err := source.Audience(t.Context(), musterTokens)
	if err != nil || second == first {
		t.Fatalf("muster's token after it expired: %v", err)
	}
	if aud := logintest.Audiences(second); !slices.Equal(aud, []string{"agent-platform", logintest.ClientID}) {
		t.Errorf("muster's refreshed token is for %v", aud)
	}
}

func TestAnAudienceTheLoginLacksNeedsALogin(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := issuer.Config(filepath.Join(t.TempDir(), "login.json"))
	issuer.Login(cfg)
	cfg.Audiences = map[string][]string{musterTokens: musterScopes}
	source, err := login.NewSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Audience(t.Context(), musterTokens); !errors.Is(err, login.ErrLoginRequired) {
		t.Errorf("an audience the login lacks: %v", err)
	}
	// The issuer refused before spending the refresh token.
	if _, err := source.Token(t.Context()); err != nil {
		t.Errorf("Beekeeper's token after the refusal: %v", err)
	}
	for _, name := range []string{"", "other"} {
		if _, err := source.Audience(t.Context(), name); err == nil || errors.Is(err, login.ErrLoginRequired) {
			t.Errorf("audience %q: %v", name, err)
		}
	}
}

func TestALoginWithAudiencesKeepsNoUnnarrowedToken(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	cfg := audienceConfig(issuer, t)
	issuer.Fail(true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := login.Login(ctx, cfg, login.Options{Out: io.Discard, Open: issuer.Browser}); !errors.Is(err, login.ErrRefreshFailed) {
		t.Fatalf("login whose refresh fails: %v", err)
	}
	issuer.Fail(false)
	source, err := login.NewSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The login's token names every audience: Beekeeper gets a narrowed one.
	bearer, err := source.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if aud := logintest.Audiences(bearer); !slices.Equal(aud, []string{"beekeeper", logintest.ClientID}) {
		t.Errorf("Beekeeper's token is for %v", aud)
	}
}

func TestValidateAudiences(t *testing.T) {
	valid := login.Config{
		IssuerURL: "https://dex.example.org", ClientID: "beekeeper-runner",
		RedirectURLs: []string{"http://localhost:8000"}, File: "login.json",
		Audiences: map[string][]string{musterTokens: musterScopes},
	}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, audiences := range map[string]map[string][]string{
		"no name":     {"": musterScopes},
		"no ID token": {musterTokens: {offline, musterScope}},
		"no scopes":   {musterTokens: nil},
	} {
		cfg := valid
		cfg.Audiences = audiences
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: valid", name)
		}
	}
}
