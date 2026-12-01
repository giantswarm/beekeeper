package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTokenReviewerForgetsLapsedReviews(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	api := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			tr := obj.(*authenticationv1.TokenReview)
			tr.Status = authenticationv1.TokenReviewStatus{
				Authenticated: true, Audiences: tr.Spec.Audiences,
				User: authenticationv1.UserInfo{Username: "system:serviceaccount:org-example:runner"},
			}
			return nil
		},
	}).Build()
	clk := clocktesting.NewFakePassiveClock(now)
	r := NewTokenReviewer(api, "beekeeper", clk)
	token := func(n int, exp time.Time) string {
		b, _ := json.Marshal(map[string]any{"iss": "https://kubernetes.example.org", "exp": exp.Unix(), "jti": n})
		return "e30." + base64.RawURLEncoding.EncodeToString(b) + ".c2ln"
	}
	for i := range 3 {
		if _, err := r.Review(t.Context(), token(i, now.Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Review(t.Context(), token(9, now.Add(-time.Second))); err != nil {
		t.Fatal(err)
	}
	if n := len(r.reviews); n != 3 {
		t.Fatalf("%d reviews kept, want 3: an expired token's review is not kept", n)
	}
	clk.SetTime(now.Add(time.Minute))
	if _, err := r.Review(t.Context(), token(3, now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if n := len(r.reviews); n != 1 {
		t.Fatalf("%d reviews kept, want 1: lapsed reviews go when another is kept", n)
	}
}
