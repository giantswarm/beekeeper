package runnerapi_test

import (
	"encoding/json"
	"testing"

	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

func TestOfferBundleRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bundle json.RawMessage
	}{
		{"attached", json.RawMessage(`{"version":1,"organization":"example","verdict":false}`)}, {"absent", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(runnerapi.Offer{Task: "task", Bundle: tc.bundle})
			if err != nil {
				t.Fatal(err)
			}
			var got runnerapi.Offer
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Task != "task" || string(got.Bundle) != string(tc.bundle) {
				t.Fatalf("offer = %+v", got)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil || string(fields["bundle"]) != string(tc.bundle) {
				t.Fatalf("encoded offer = %s", data)
			}
		})
	}
}
