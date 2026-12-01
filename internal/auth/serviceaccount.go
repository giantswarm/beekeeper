package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reviewTTL is how long a successful TokenReview is kept at most: a deleted
// ServiceAccount or Pod is refused within it.
const reviewTTL = time.Minute

// serviceAccountPrefix starts a ServiceAccount's username.
const serviceAccountPrefix = "system:serviceaccount:"

// TokenReviewer says which ServiceAccount a token is, with a TokenReview
// for Beekeeper's audience. A cluster runner presents its projected
// ServiceAccount token. A review that succeeds is kept by the token's
// SHA-256 for at most a minute, and never past the token's exp.
type TokenReviewer struct {
	client   client.Client
	audience string
	clock    clock.PassiveClock

	mu      sync.Mutex
	reviews map[[sha256.Size]byte]review
}

type review struct {
	caller Caller
	until  time.Time
}

// NewTokenReviewer reviews tokens for audience through c.
func NewTokenReviewer(c client.Client, audience string, clk clock.PassiveClock) *TokenReviewer {
	return &TokenReviewer{client: c, audience: audience, clock: clk, reviews: map[[sha256.Size]byte]review{}}
}

// Review returns the ServiceAccount a token is. A token the API doesn't
// authenticate, not for the audience, or of anyone but a ServiceAccount
// fails with ErrInvalidToken; an API that didn't answer with
// ErrIssuerUnavailable.
func (r *TokenReviewer) Review(ctx context.Context, raw string) (Caller, error) {
	claims, err := peek(raw)
	if err != nil {
		return Caller{}, err
	}
	sum := sha256.Sum256([]byte(raw))
	now := r.clock.Now()
	r.mu.Lock()
	kept, ok := r.reviews[sum]
	r.mu.Unlock()
	if ok && now.Before(kept.until) {
		return kept.caller, nil
	}

	tr := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: raw, Audiences: []string{r.audience}}}
	if err := r.client.Create(ctx, tr); err != nil {
		if apiOutage(err) {
			return Caller{}, fmt.Errorf("%w: review a ServiceAccount token: %w", ErrIssuerUnavailable, err)
		}
		return Caller{}, fmt.Errorf("review a ServiceAccount token: %w", err)
	}
	st := tr.Status
	switch {
	case !st.Authenticated:
		return Caller{}, fmt.Errorf("%w: the Kubernetes API did not authenticate the token: %s", ErrInvalidToken, st.Error)
	case !slices.Contains(st.Audiences, r.audience):
		return Caller{}, fmt.Errorf("%w: the token is not for audience %s", ErrInvalidToken, r.audience)
	}
	namespace, name, ok := splitServiceAccount(st.User.Username)
	if !ok {
		return Caller{}, fmt.Errorf("%w: %s is not a ServiceAccount", ErrInvalidToken, st.User.Username)
	}
	c := Caller{Kind: KindServiceAccount, Namespace: namespace, ServiceAccount: name, Subject: st.User.Username}

	until := now.Add(reviewTTL)
	if exp, ok := claims.expiry(); ok && exp.Before(until) {
		until = exp
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range r.reviews {
		if !now.Before(v.until) {
			delete(r.reviews, k)
		}
	}
	if now.Before(until) {
		r.reviews[sum] = review{caller: c, until: until}
	}
	return c, nil
}

// splitServiceAccount splits system:serviceaccount:<namespace>:<name>.
func splitServiceAccount(username string) (namespace, name string, ok bool) {
	rest, ok := strings.CutPrefix(username, serviceAccountPrefix)
	if !ok {
		return "", "", false
	}
	namespace, name, ok = strings.Cut(rest, ":")
	if !ok || namespace == "" || name == "" || strings.Contains(name, ":") {
		return "", "", false
	}
	return namespace, name, true
}

// apiOutage reports whether the Kubernetes API didn't answer: it timed out,
// failed with a 5xx or 429, or couldn't be reached.
func apiOutage(err error) bool {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		code := status.Status().Code
		return code >= http.StatusInternalServerError || code == http.StatusTooManyRequests
	}
	return isOutage(err)
}

// unverified are the claims Beekeeper reads before it verifies a token: its
// issuer, to route it, and its expiry, to bound a kept review.
type unverified struct {
	Issuer string  `json:"iss"`
	Expiry float64 `json:"exp"`
}

func (u unverified) expiry() (time.Time, bool) {
	if u.Expiry <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(u.Expiry), 0), true
}

// peek reads a JWT's claims without verifying them.
func peek(raw string) (unverified, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return unverified{}, fmt.Errorf("%w: not a JWT", ErrInvalidToken)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return unverified{}, fmt.Errorf("%w: payload: %w", ErrInvalidToken, err)
	}
	var u unverified
	if err := json.Unmarshal(payload, &u); err != nil {
		return unverified{}, fmt.Errorf("%w: claims: %w", ErrInvalidToken, err)
	}
	return u, nil
}
