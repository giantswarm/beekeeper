package auth_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/auth/authtest"
)

// reviewAPI answers every TokenReview with status, or fails it with err,
// and records the reviews it was asked for.
type reviewAPI struct {
	status authenticationv1.TokenReviewStatus
	err    error
	specs  []authenticationv1.TokenReviewSpec
}

func (a *reviewAPI) client() client.Client {
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			tr := obj.(*authenticationv1.TokenReview)
			a.specs = append(a.specs, tr.Spec)
			if a.err != nil {
				return a.err
			}
			tr.Status = a.status
			return nil
		},
	}).Build()
}

func authenticated(username string, audiences ...string) authenticationv1.TokenReviewStatus {
	return authenticationv1.TokenReviewStatus{Authenticated: true, User: authenticationv1.UserInfo{Username: username}, Audiences: audiences}
}

const (
	saName   = "runner"
	runnerSA = "system:serviceaccount:org-bumblebee:" + saName
	// audienceText is in a refusal of a token for another audience.
	audienceText = "audience"
)

func TestTokenReviewer(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  authenticationv1.TokenReviewStatus
		err     error
		want    error
		errText string
	}{
		{name: "a ServiceAccount", status: authenticated(runnerSA, authtest.Audience)},
		{name: "a token the API doesn't authenticate", status: authenticationv1.TokenReviewStatus{Error: "token has expired"}, want: auth.ErrInvalidToken, errText: "token has expired"},
		{name: "a ServiceAccount without the audience", status: authenticated(runnerSA), want: auth.ErrInvalidToken, errText: audienceText},
		{name: "a ServiceAccount for another audience", status: authenticated(runnerSA, "kubernetes"), want: auth.ErrInvalidToken, errText: audienceText},
		{name: "a person", status: authenticated(alice, authtest.Audience), want: auth.ErrInvalidToken, errText: "not a ServiceAccount"},
		{name: "a ServiceAccount without a name", status: authenticated("system:serviceaccount:org-bumblebee", authtest.Audience), want: auth.ErrInvalidToken},
		{name: "a ServiceAccount with an extra part", status: authenticated(runnerSA+":x", authtest.Audience), want: auth.ErrInvalidToken},
		{name: "an API that is unavailable", err: apierrors.NewServiceUnavailable("down"), want: auth.ErrIssuerUnavailable},
		{name: "an API that fails", err: apierrors.NewInternalError(errors.New("etcd")), want: auth.ErrIssuerUnavailable},
		{name: "an API that times out", err: apierrors.NewTimeoutError("slow", 1), want: auth.ErrIssuerUnavailable},
		{name: "an API that throttles", err: apierrors.NewTooManyRequests("slow down", 1), want: auth.ErrIssuerUnavailable},
		{name: "an API that refuses the connection", err: fmt.Errorf("dial: %w", syscall.ECONNREFUSED), want: auth.ErrIssuerUnavailable},
		{name: "an API that doesn't answer in time", err: context.DeadlineExceeded, want: auth.ErrIssuerUnavailable},
		{name: "a reviewer the API forbids", err: apierrors.NewForbidden(schema.GroupResource{Group: "authentication.k8s.io", Resource: "tokenreviews"}, "", errors.New("RBAC")), errText: "forbidden"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := &reviewAPI{status: tt.status, err: tt.err}
			clk := clocktesting.NewFakePassiveClock(now)
			r := auth.NewTokenReviewer(api.client(), authtest.Audience, clk)
			raw := authtest.ServiceAccountToken(bumblebee, saName, now.Add(time.Hour))
			c, err := r.Review(t.Context(), raw)
			if want := []authenticationv1.TokenReviewSpec{{Token: raw, Audiences: []string{authtest.Audience}}}; !slices.EqualFunc(api.specs, want, func(a, b authenticationv1.TokenReviewSpec) bool {
				return a.Token == b.Token && slices.Equal(a.Audiences, b.Audiences)
			}) {
				t.Errorf("reviews = %+v", api.specs)
			}
			if tt.want == nil && tt.errText == "" {
				if err != nil || !c.IsServiceAccount() || c.Namespace != bumblebee || c.ServiceAccount != saName || c.Subject != runnerSA {
					t.Fatalf("caller = %+v, %v", c, err)
				}
				return
			}
			switch {
			case err == nil:
				t.Fatalf("caller = %+v, want an error", c)
			case tt.want != nil && !errors.Is(err, tt.want):
				t.Fatalf("error = %v, want %v", err, tt.want)
			case tt.want == nil && (errors.Is(err, auth.ErrInvalidToken) || errors.Is(err, auth.ErrIssuerUnavailable)):
				t.Fatalf("error = %v: neither a refusal of the token nor an outage", err)
			case !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tt.errText)):
				t.Fatalf("error = %v, want %q", err, tt.errText)
			}
			// A failed review is never kept.
			if _, err := r.Review(t.Context(), raw); err == nil || len(api.specs) != 2 {
				t.Errorf("a second review: %v after %d reviews", err, len(api.specs))
			}
		})
	}
}

func TestTokenReviewerKeepsAReview(t *testing.T) {
	api := &reviewAPI{status: authenticated(runnerSA, authtest.Audience)}
	clk := clocktesting.NewFakePassiveClock(now)
	r := auth.NewTokenReviewer(api.client(), authtest.Audience, clk)
	review := func(raw string, reviews int) {
		t.Helper()
		if c, err := r.Review(t.Context(), raw); err != nil || c.ServiceAccount != saName {
			t.Fatalf("review = %+v, %v", c, err)
		}
		if len(api.specs) != reviews {
			t.Fatalf("%d reviews, want %d", len(api.specs), reviews)
		}
	}

	long := authtest.ServiceAccountToken(bumblebee, saName, now.Add(time.Hour))
	review(long, 1)
	clk.SetTime(now.Add(time.Minute - time.Nanosecond))
	review(long, 1)
	clk.SetTime(now.Add(time.Minute))
	review(long, 2)

	// A token that expires sooner than a minute is kept only until then.
	clk.SetTime(now)
	short := authtest.ServiceAccountToken(bumblebee, saName, now.Add(10*time.Second))
	review(short, 3)
	clk.SetTime(now.Add(10*time.Second - time.Nanosecond))
	review(short, 3)
	clk.SetTime(now.Add(10 * time.Second))
	review(short, 4)

	// Another token is reviewed on its own, even of the same ServiceAccount.
	review(authtest.ServiceAccountToken(bumblebee, saName, now.Add(2*time.Hour)), 5)
}
