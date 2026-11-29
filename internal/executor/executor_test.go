package executor_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

func TestTaskPayload(t *testing.T) {
	const hostRef = "host-ref"
	const attached = `{"source":"offer"}`
	const resolved = `{"source":"host"}`
	for _, tc := range []struct {
		name, ref, bundle, want, wantErr string
		resolver, called                 bool
	}{
		{"attached takes precedence", hostRef, attached, attached, "", true, false},
		{"attached without reference", "", attached, attached, "", false, false},
		{"host reference", hostRef, "", resolved, "", true, true},
		{"no context", "", "", "", "", true, false},
		{"missing resolver", hostRef, "", "", "context bundle resolver required", false, false},
		{"missing host reference", "unknown", "", "", "resolve context bundle: unknown reference", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resolve func(context.Context, string) (json.RawMessage, error)
			called := false
			if tc.resolver {
				resolve = func(_ context.Context, ref string) (json.RawMessage, error) {
					called = true
					if ref != hostRef {
						return nil, errors.New("unknown reference")
					}
					return json.RawMessage(resolved), nil
				}
			}
			payload, err := executor.TaskPayload(t.Context(), runnerapi.Offer{Context: tc.ref, Bundle: json.RawMessage(tc.bundle)}, resolve)
			if called != tc.called {
				t.Fatalf("called = %t", called)
			}
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Offer  runnerapi.Offer
				Bundle json.RawMessage
			}
			if err := json.Unmarshal(payload, &got); err != nil || string(got.Bundle) != tc.want || got.Offer.Bundle != nil || got.Offer.Context != tc.ref {
				t.Fatalf("payload = %s, want bundle %s", payload, tc.want)
			}
		})
	}
}
