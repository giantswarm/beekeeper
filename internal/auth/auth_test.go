package auth_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/auth/authtest"
	"github.com/giantswarm/beekeeper/internal/config"
)

const (
	bumblebee    = "org-bumblebee"
	atlas        = "org-atlas"
	bbPrincipal  = "bumblebee-principal"
	alice        = "alice@example.com"
	dexBumblebee = "dex:bumblebee"
)

var now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte(`
installation: example
oidc: {issuerURL: https://dex.example.io, audience: beekeeper, groupsPrefix: "dex:"}
organizations:
  - {name: bumblebee, namespace: org-bumblebee, principal: {clientID: bumblebee-principal}}
  - {name: atlas, namespace: org-atlas, principal: {clientID: atlas-principal}}
`))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDexClientSubject(t *testing.T) {
	// Dex's sub for bumblebee-principal's own client_credentials token.
	const want = "ChNidW1ibGViZWUtcHJpbmNpcGFs"
	if got := auth.DexClientSubject(bbPrincipal); got != want {
		t.Errorf("DexClientSubject = %s, want %s", got, want)
	}
	tests := []struct {
		name string
		sub  string
		want bool
	}{
		{"the client's own", want, true},
		{"another client's", auth.DexClientSubject("atlas-principal"), false},
		{"a person through a connector", authtest.PersonSubject(alice), false},
		{"the plain client ID", bbPrincipal, false},
		{"not base64", "not base64!", false},
		{"a truncated message", want[:10], false},
		{"a subject with an extra empty connector field", "ChNidW1ibGViZWUtcHJpbmNpcGFsEgA", false},
		{"an unknown field", "ChNidW1ibGViZWUtcHJpbmNpcGFsGgA", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := auth.IsClientSubject(tt.sub, bbPrincipal); got != tt.want {
				t.Errorf("IsClientSubject(%q) = %v, want %v", tt.sub, got, tt.want)
			}
		})
	}
}

func TestAuthenticatorCaller(t *testing.T) {
	iss := authtest.NewIssuer()
	other := authtest.NewIssuer()
	clk := clocktesting.NewFakePassiveClock(now)
	a := auth.NewAuthenticator(iss.Verifier(authtest.Audience, clk.Now), nil, testConfig(t), clk)
	exp := now.Add(time.Hour)

	with := func(c map[string]any, kv ...any) map[string]any {
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] == nil {
				delete(c, kv[i].(string))
			} else {
				c[kv[i].(string)] = kv[i+1]
			}
		}
		return c
	}

	tests := []struct {
		name string
		raw  string
		// principalOf is the namespace the caller is the principal of.
		principalOf string
		person      string
		groups      []string
		err         error
		errText     string
	}{
		{name: "the principal of its organization", raw: iss.Principal(bbPrincipal, exp), principalOf: bumblebee},
		{name: "another organization's principal", raw: iss.Principal("atlas-principal", exp), principalOf: atlas},
		{name: "a person", raw: iss.Person(alice, []string{"bumblebee"}, exp), person: alice, groups: []string{dexBumblebee}},
		{
			name: "a person signed in through the principal client",
			raw: iss.Sign(with(authtest.PersonClaims(alice, nil, exp),
				"aud", []string{authtest.Audience, bbPrincipal}, "azp", bbPrincipal)),
			person: alice,
		},
		{
			name:    "the principal client's token whose sub is not the client's own",
			raw:     iss.Sign(with(authtest.PrincipalClaims(bbPrincipal, exp), "sub", bbPrincipal)),
			err:     auth.ErrInvalidToken,
			errText: "no email claim",
		},
		{
			name:    "a principal token that acts for someone",
			raw:     iss.Sign(with(authtest.PrincipalClaims(bbPrincipal, exp), "act", map[string]any{"sub": "someone"})),
			err:     auth.ErrInvalidToken,
			errText: "act",
		},
		{
			name:    "a principal token without Beekeeper's audience",
			raw:     iss.Sign(with(authtest.PrincipalClaims(bbPrincipal, exp), "aud", []string{"pro", bbPrincipal})),
			err:     auth.ErrInvalidToken,
			errText: "audience",
		},
		{
			name:    "a person's token without Beekeeper's audience",
			raw:     iss.Sign(with(authtest.PersonClaims(alice, nil, exp), "aud", "muster")),
			err:     auth.ErrInvalidToken,
			errText: "audience",
		},
		{name: "an expired principal token", raw: iss.Principal(bbPrincipal, now.Add(-time.Second)), err: auth.ErrExpiredToken},
		{name: "a token expiring now", raw: iss.Person(alice, nil, now), err: auth.ErrExpiredToken},
		{name: "another issuer's key", raw: other.Principal(bbPrincipal, exp), err: auth.ErrInvalidToken},
		{
			name:    "another issuer",
			raw:     iss.Sign(with(authtest.PrincipalClaims(bbPrincipal, exp), "iss", "https://evil.example.io")),
			err:     auth.ErrInvalidToken,
			errText: "different provider",
		},
		{name: "an unknown client's own token", raw: iss.Principal("stranger", exp), err: auth.ErrInvalidToken, errText: "no email claim"},
		{
			name:    "an unverified email",
			raw:     iss.Sign(with(authtest.PersonClaims(alice, nil, exp), "email_verified", false)),
			err:     auth.ErrInvalidToken,
			errText: "not verified",
		},
		{name: "not a token", raw: "garbage", err: auth.ErrInvalidToken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := a.Caller(context.Background(), tt.raw)
			if tt.err != nil {
				if !errors.Is(err, tt.err) || !strings.Contains(err.Error(), tt.errText) {
					t.Fatalf("error = %v, want %v containing %q", err, tt.err, tt.errText)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.principalOf != "" {
				if !c.IsPrincipalOf(tt.principalOf) || c.IsPerson() {
					t.Errorf("caller = %+v, want the principal of %s", c, tt.principalOf)
				}
				for _, ns := range []string{bumblebee, atlas} {
					if ns != tt.principalOf && c.IsPrincipalOf(ns) {
						t.Errorf("caller %+v is also the principal of %s", c, ns)
					}
				}
				return
			}
			if !c.IsPerson() || c.Username != tt.person || c.IsPrincipalOf(bumblebee) {
				t.Errorf("caller = %+v, want the person %s", c, tt.person)
			}
			if tt.groups != nil && !slices.Equal(c.Groups, tt.groups) {
				t.Errorf("groups = %v, want %v", c.Groups, tt.groups)
			}
		})
	}
}

func TestAuthenticatorRunner(t *testing.T) {
	iss := authtest.NewIssuer()
	clk := clocktesting.NewFakePassiveClock(now)
	reviews := authtest.NewTokenReviews()
	cluster := authtest.ServiceAccountToken(bumblebee, "runner", now.Add(time.Hour))
	reviews.Accept(cluster, "system:serviceaccount:org-bumblebee:runner")
	cfg := testConfig(t)
	a := auth.NewAuthenticator(iss.Verifier(authtest.Audience, clk.Now), auth.NewTokenReviewer(reviews.Client(), authtest.Audience, clk), cfg, clk)
	exp := now.Add(time.Hour)

	c, err := a.Runner(t.Context(), iss.Person(alice, []string{"bumblebee"}, exp))
	if err != nil || !c.IsPerson() || c.Username != alice || !slices.Equal(c.Groups, []string{dexBumblebee}) || !c.Expiry.Equal(exp) {
		t.Errorf("a person's token: %+v, %v", c, err)
	}
	c, err = a.Runner(t.Context(), cluster)
	if err != nil || !c.IsServiceAccount() || c.Namespace != bumblebee || c.ServiceAccount != "runner" || c.IsPerson() || c.IsPrincipalOf(bumblebee) {
		t.Errorf("a ServiceAccount's token: %+v, %v", c, err)
	}

	for _, tt := range []struct {
		name, raw string
		err       error
	}{
		{"an expired person's token", iss.Person(alice, nil, now), auth.ErrExpiredToken},
		{"a principal's token", iss.Principal(bbPrincipal, exp), auth.ErrInvalidToken},
		{"the issuer's name on another key", authtest.NewIssuer().Person(alice, nil, exp), auth.ErrInvalidToken},
		{"another issuer's token the API doesn't know", authtest.ServiceAccountToken(bumblebee, "stranger", exp), auth.ErrInvalidToken},
		{"not a JWT", "garbage", auth.ErrInvalidToken},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := a.Runner(t.Context(), tt.raw); !errors.Is(err, tt.err) {
				t.Errorf("error = %v, want %v", err, tt.err)
			}
		})
	}
	if n := reviews.Calls(); n != 2 {
		t.Errorf("%d TokenReviews, want 2: the issuer's tokens and a non-JWT are never reviewed", n)
	}

	without := auth.NewAuthenticator(iss.Verifier(authtest.Audience, clk.Now), nil, cfg, clk)
	if _, err := without.Runner(t.Context(), cluster); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("a ServiceAccount without a reviewer: %v", err)
	}
	if _, err := a.Caller(t.Context(), cluster); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("a ServiceAccount's token as a caller of the tools: %v", err)
	}
}

func TestSubjectAccessReviewer(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := authorizationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var got authorizationv1.SubjectAccessReviewSpec
	allow := map[string]bool{alice: true}
	var evaluationError string
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			sar := obj.(*authorizationv1.SubjectAccessReview)
			got = sar.Spec
			sar.Status.Allowed = allow[sar.Spec.User]
			sar.Status.EvaluationError = evaluationError
			return nil
		},
	}).Build()
	r := auth.NewSubjectAccessReviewer(c, config.DefaultHostAccess)

	ok, _, err := r.Review(context.Background(), auth.Caller{Kind: auth.KindPerson, Username: alice, Groups: []string{dexBumblebee}}, bumblebee)
	if err != nil || !ok {
		t.Fatalf("alice: allowed = %v, err = %v", ok, err)
	}
	want := authorizationv1.ResourceAttributes{Namespace: bumblebee, Group: "beekeeper.giantswarm.io", Resource: "runners", Verb: "get"}
	if *got.ResourceAttributes != want || got.User != alice || !slices.Equal(got.Groups, []string{dexBumblebee}) {
		t.Errorf("review = %+v %+v", got, got.ResourceAttributes)
	}
	ok, reason, err := r.Review(context.Background(), auth.Caller{Kind: auth.KindPerson, Username: "mallory@example.com"}, bumblebee)
	if err != nil || ok || reason != "mallory@example.com may not get runners.beekeeper.giantswarm.io in org-bumblebee" {
		t.Errorf("mallory: allowed = %v, reason = %q, err = %v", ok, reason, err)
	}
	evaluationError = "authorizer unavailable"
	ok, _, err = r.Review(t.Context(), auth.Caller{Kind: auth.KindPerson, Username: "mallory@example.com"}, bumblebee)
	if err == nil || ok || !strings.Contains(err.Error(), evaluationError) {
		t.Errorf("inconclusive review: allowed = %v, err = %v", ok, err)
	}
}
