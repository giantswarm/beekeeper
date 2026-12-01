// Package auth says who calls Beekeeper.
//
// Every caller presents a bearer JWT from the configured OIDC issuer whose
// aud contains Beekeeper's client ID. A Verifier checks its signature,
// issuer and audience; Classify says whether it is an organization's
// principal or a person. A runner presents its host's token, or its
// projected ServiceAccount token for Beekeeper's audience, which a
// TokenReview checks. A SubjectAccessReview says whether a person may use an
// organization's namespace.
package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// ErrInvalidToken is a token that doesn't verify or names no one Beekeeper
// knows. It is permanent: the same token never verifies.
var ErrInvalidToken = errors.New("invalid token")

// ErrExpiredToken is a token past its expiry.
var ErrExpiredToken = errors.New("expired token")

// ErrIssuerUnavailable is an issuer that didn't answer: its discovery or keys
// timed out, refused the connection or failed with a 5xx. The caller may try
// again.
var ErrIssuerUnavailable = errors.New("token issuer unavailable")

// Token is a token whose signature, issuer and audience verified.
type Token struct {
	Issuer   string
	Subject  string
	Audience []string
	Expiry   time.Time
	// Claims are all of the token's claims.
	Claims map[string]json.RawMessage
}

// Verifier verifies a token's signature, issuer and audience. It does not
// check expiry: the caller does, against its own clock, because a runner's
// host token is kept past its expiry to say why the runner gets no offer.
type Verifier interface {
	Verify(ctx context.Context, raw string) (*Token, error)
}

// VerifierConfig is go-oidc's configuration for Beekeeper's audience. Expiry
// is checked by the caller.
func VerifierConfig(audience string, now func() time.Time) *oidc.Config {
	return &oidc.Config{ClientID: audience, SkipExpiryCheck: true, Now: now}
}

// OIDCVerifier verifies tokens with a go-oidc verifier, such as one made by
// oidc.NewVerifier with a static key set.
type OIDCVerifier struct {
	verifier *oidc.IDTokenVerifier
}

// NewOIDCVerifier wraps a go-oidc verifier.
func NewOIDCVerifier(v *oidc.IDTokenVerifier) *OIDCVerifier {
	return &OIDCVerifier{verifier: v}
}

// Verify implements Verifier.
func (v *OIDCVerifier) Verify(ctx context.Context, raw string) (*Token, error) {
	return verify(ctx, v.verifier, raw)
}

func verify(ctx context.Context, v *oidc.IDTokenVerifier, raw string) (*Token, error) {
	outage := &outageHolder{}
	id, err := v.Verify(context.WithValue(ctx, outageKey{}, outage), raw)
	if err != nil {
		if outage.err != nil {
			return nil, fmt.Errorf("%w: %w", ErrIssuerUnavailable, outage.err)
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	var claims map[string]json.RawMessage
	if err := id.Claims(&claims); err != nil {
		return nil, fmt.Errorf("%w: claims: %w", ErrInvalidToken, err)
	}
	return &Token{Issuer: id.Issuer, Subject: id.Subject, Audience: id.Audience, Expiry: id.Expiry, Claims: claims}, nil
}

// IssuerVerifier verifies the tokens of an issuer it discovers on first use.
// Discovery and the JWKS share one HTTP client. Discovery is retried only
// after an outage: an issuer that doesn't answer fails with
// ErrIssuerUnavailable, one that answers wrongly (a certificate it doesn't
// trust, a 4xx, a different issuer) with ErrInvalidToken.
type IssuerVerifier struct {
	ctx      context.Context
	issuer   string
	audience string
	now      func() time.Time

	mu           sync.Mutex
	verifier     *oidc.IDTokenVerifier
	discoveryErr error
}

// NewIssuerVerifier verifies tokens of issuerURL for audience. ctx bounds
// discovery and every key fetch, which use client.
func NewIssuerVerifier(ctx context.Context, issuerURL, audience string, client *http.Client, now func() time.Time) *IssuerVerifier {
	return &IssuerVerifier{ctx: oidc.ClientContext(ctx, client), issuer: issuerURL, audience: audience, now: now}
}

// Discover reads the issuer's discovery document, unless it already did.
func (v *IssuerVerifier) Discover() (*oidc.IDTokenVerifier, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.verifier != nil || v.discoveryErr != nil {
		return v.verifier, v.discoveryErr
	}
	p, err := oidc.NewProvider(v.ctx, v.issuer)
	if err != nil {
		if isOutage(err) {
			return nil, fmt.Errorf("%w: discover %s: %w", ErrIssuerUnavailable, v.issuer, err)
		}
		v.discoveryErr = fmt.Errorf("%w: discover %s: %w", ErrInvalidToken, v.issuer, err)
		return nil, v.discoveryErr
	}
	var meta struct {
		JWKSURL string   `json:"jwks_uri"`
		Algs    []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := p.Claims(&meta); err != nil || meta.JWKSURL == "" {
		v.discoveryErr = fmt.Errorf("%w: discover %s: no jwks_uri", ErrInvalidToken, v.issuer)
		return nil, v.discoveryErr
	}
	cfg := VerifierConfig(v.audience, v.now)
	cfg.SupportedSigningAlgs = meta.Algs
	keys := &keySet{inner: oidc.NewRemoteKeySet(v.ctx, meta.JWKSURL)}
	v.verifier = oidc.NewVerifier(v.issuer, keys, cfg)
	return v.verifier, nil
}

// Verify implements Verifier.
func (v *IssuerVerifier) Verify(ctx context.Context, raw string) (*Token, error) {
	verifier, err := v.Discover()
	if err != nil {
		return nil, err
	}
	return verify(ctx, verifier, raw)
}

// keySet notes, for the Verify that asked, when fetching keys failed because
// the issuer didn't answer: go-oidc's own error doesn't say.
type keySet struct{ inner oidc.KeySet }

type outageKey struct{}

type outageHolder struct{ err error }

func (k *keySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	payload, err := k.inner.VerifySignature(ctx, jwt)
	if err != nil && isOutage(err) {
		if h, ok := ctx.Value(outageKey{}).(*outageHolder); ok {
			h.err = err
		}
	}
	return payload, err
}

// statusError is an issuer's 5xx, made an error by the transport so it
// stays in the error chain.
type statusError struct{ status string }

func (e *statusError) Error() string { return "issuer answered " + e.status }

// outageTransport turns an issuer's 5xx into an error.
type outageTransport struct{ base http.RoundTripper }

func (t outageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 500 {
		_ = resp.Body.Close()
		return nil, &statusError{status: resp.Status}
	}
	if resp.StatusCode == http.StatusOK {
		// go-oidc drops the underlying error if an issuer disconnects while
		// it reads discovery or keys. Finish that read in the transport so
		// a truncated transfer remains distinguishable from malformed JSON.
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
	}
	return resp, nil
}

// isOutage reports whether an error says the issuer didn't answer, as
// opposed to answering wrongly.
func isOutage(err error) bool {
	var se *statusError
	var dns *net.DNSError
	var ne net.Error
	switch {
	case errors.As(err, &se),
		errors.Is(err, syscall.ECONNREFUSED),
		errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.EHOSTUNREACH),
		errors.Is(err, syscall.ENETUNREACH),
		errors.Is(err, io.EOF),
		errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.As(err, &dns):
		return dns.IsTimeout || dns.IsTemporary
	case errors.As(err, &ne):
		return ne.Timeout()
	}
	return false
}

// HTTPClient is the client for an issuer's discovery and keys. caFile, when
// set, is a PEM bundle trusted besides the system's roots, such as a lab
// issuer's own CA. No address is filtered: a private or loopback issuer is
// as good as any.
func HTTPClient(caFile string) (*http.Client, error) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		pem, err := os.ReadFile(caFile) // #nosec G304 -- the operator names the file.
		if err != nil {
			return nil, fmt.Errorf("read the issuer's CA bundle: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("the issuer's CA bundle %s has no certificate", caFile)
		}
		base.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: outageTransport{base: base}, Timeout: 10 * time.Second}, nil
}

// stringClaim returns a claim that must be a string, or "" when absent.
func (t *Token) stringClaim(name string) (string, error) {
	raw, ok := t.Claims[name]
	if !ok {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%w: claim %s is not a string", ErrInvalidToken, name)
	}
	return s, nil
}

// stringsClaim returns a claim that is a string or a list of strings.
func (t *Token) stringsClaim(name string) ([]string, error) {
	raw, ok := t.Claims[name]
	if !ok {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("%w: claim %s is neither a string nor a list of strings", ErrInvalidToken, name)
	}
	return []string{s}, nil
}
