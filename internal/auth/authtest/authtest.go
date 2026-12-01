// Package authtest signs tokens the way Dex does, and reviews ServiceAccount
// tokens the way the Kubernetes API does, for tests.
package authtest

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/beekeeper/internal/auth"
)

// The issuer and audience tests use.
const (
	IssuerURL = "https://dex.example.io"
	Audience  = "beekeeper"
)

// Issuer signs tokens with its own key.
type Issuer struct {
	URL    string
	key    *ecdsa.PrivateKey
	signer jose.Signer
}

// NewIssuer returns an issuer at IssuerURL with a new key.
func NewIssuer() *Issuer {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test"))
	if err != nil {
		panic(err)
	}
	return &Issuer{URL: IssuerURL, key: key, signer: signer}
}

// Verifier verifies the issuer's tokens for an audience with a static key
// set, against the clock now.
func (i *Issuer) Verifier(audience string, now func() time.Time) *auth.OIDCVerifier {
	keys := &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&i.key.PublicKey}}
	cfg := auth.VerifierConfig(audience, now)
	cfg.SupportedSigningAlgs = []string{oidc.ES256}
	return auth.NewOIDCVerifier(oidc.NewVerifier(i.URL, keys, cfg))
}

// JWKS is the issuer's key set, as its jwks_uri serves it.
func (i *Issuer) JWKS() []byte {
	b, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{Key: &i.key.PublicKey, KeyID: "test", Algorithm: string(jose.ES256), Use: "sig"},
	}})
	if err != nil {
		panic(err)
	}
	return b
}

// Discovery is the issuer's discovery document, with its keys at jwksURL.
func (i *Issuer) Discovery(jwksURL string) []byte {
	b, err := json.Marshal(map[string]any{
		"issuer":                                i.URL,
		"jwks_uri":                              jwksURL,
		"authorization_endpoint":                i.URL + "/auth",
		"token_endpoint":                        i.URL + "/token",
		"id_token_signing_alg_values_supported": []string{string(jose.ES256)},
	})
	if err != nil {
		panic(err)
	}
	return b
}

// Sign signs claims, adding iss and iat when they are missing.
func (i *Issuer) Sign(claims map[string]any) string {
	if _, ok := claims["iss"]; !ok {
		claims["iss"] = i.URL
	}
	if _, ok := claims["iat"]; !ok {
		claims["iat"] = 0
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	sig, err := i.signer.Sign(payload)
	if err != nil {
		panic(err)
	}
	raw, err := sig.CompactSerialize()
	if err != nil {
		panic(err)
	}
	return raw
}

// PrincipalClaims are the claims of a principal client's own
// client_credentials token for Beekeeper, as Dex issues it.
func PrincipalClaims(clientID string, exp time.Time) map[string]any {
	return map[string]any{
		"aud": []string{Audience, clientID},
		"azp": clientID,
		"sub": auth.DexClientSubject(clientID),
		"exp": exp.Unix(),
	}
}

// PersonClaims are the claims of a person's token for Beekeeper.
func PersonClaims(email string, groups []string, exp time.Time) map[string]any {
	return map[string]any{
		"aud":            Audience,
		"sub":            PersonSubject(email),
		"email":          email,
		"email_verified": true,
		"groups":         groups,
		"exp":            exp.Unix(),
	}
}

// PersonSubject is a sub Dex could give a person signed in through a
// connector.
func PersonSubject(email string) string { return auth.DexSubject(email, "github") }

// Principal signs a principal's token.
func (i *Issuer) Principal(clientID string, exp time.Time) string {
	return i.Sign(PrincipalClaims(clientID, exp))
}

// Person signs a person's token.
func (i *Issuer) Person(email string, groups []string, exp time.Time) string {
	return i.Sign(PersonClaims(email, groups, exp))
}

// ClusterIssuer is the iss of ServiceAccountToken's tokens: a cluster's,
// not IssuerURL.
const ClusterIssuer = "https://kubernetes.default.svc.cluster.local"

// ServiceAccountToken returns an unsigned token shaped like a projected
// ServiceAccount token for Audience. Only a TokenReview says whose it is.
func ServiceAccountToken(namespace, name string, exp time.Time) string {
	payload, err := json.Marshal(struct {
		Issuer   string   `json:"iss"`
		Audience []string `json:"aud"`
		Subject  string   `json:"sub"`
		Expiry   int64    `json:"exp"`
	}{ClusterIssuer, []string{Audience}, "system:serviceaccount:" + namespace + ":" + name, exp.Unix()})
	if err != nil {
		panic(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(payload) + "." + enc([]byte("unsigned"))
}

// TokenReviews is a Kubernetes API that authenticates the tokens it
// accepted, for the audiences a review asks for, and no other token.
type TokenReviews struct {
	mu     sync.Mutex
	tokens map[string]string
	err    error
	calls  int
}

// NewTokenReviews returns an API that authenticates no token yet.
func NewTokenReviews() *TokenReviews { return &TokenReviews{tokens: map[string]string{}} }

// Accept makes the API authenticate token as username.
func (r *TokenReviews) Accept(token, username string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokens[token] = username
}

// Fail makes every review fail with err, or no review once err is nil.
func (r *TokenReviews) Fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// Calls is how many reviews the API answered or failed.
func (r *TokenReviews) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// Client is a client of the API.
func (r *TokenReviews) Client() client.Client {
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			tr, ok := obj.(*authenticationv1.TokenReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls++
			if r.err != nil {
				return r.err
			}
			user, ok := r.tokens[tr.Spec.Token]
			if !ok {
				tr.Status = authenticationv1.TokenReviewStatus{Error: "invalid bearer token"}
				return nil
			}
			tr.Status = authenticationv1.TokenReviewStatus{
				Authenticated: true,
				User:          authenticationv1.UserInfo{Username: user},
				Audiences:     tr.Spec.Audiences,
			}
			return nil
		},
	}).Build()
}
