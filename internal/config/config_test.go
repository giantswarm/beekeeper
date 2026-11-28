package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/beekeeper/internal/placement"
)

const minimal = `
installation: gazelle
oidc:
  issuerURL: https://dex.example.io
  audience: beekeeper
organizations:
  - name: bumblebee
    namespace: org-bumblebee
    principal: {clientID: bumblebee-principal}
`

func TestParseDefaults(t *testing.T) {
	c, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"listen.api", c.Listen.API, DefaultAPIAddress},
		{"listen.metrics", c.Listen.Metrics, DefaultMetricsAddress},
		{"oidc.usernameClaim", c.OIDC.UsernameClaim, "email"},
		{"oidc.groupsClaim", c.OIDC.GroupsClaim, "groups"},
		{"hostAccess", c.HostAccess, HostAccess{Group: "beekeeper.giantswarm.io", Resource: "runners", Verb: "get"}},
		{"leases.heartbeat", c.Leases.Heartbeat.Duration, 30 * time.Second},
		{"leases.offerAnswer", c.Leases.OfferAnswer.Duration, 30 * time.Second},
		{"leases.placementFailure", c.Leases.PlacementFailure.Duration, 30 * time.Second},
		{"placement.affinityWait", c.Placement.AffinityWait.Duration, 5 * time.Minute},
		{"placement.declineBackoff", c.Placement.DeclineBackoff.Duration, 10 * time.Minute},
		{"retention.tasks", c.Retention.Tasks.Duration, 168 * time.Hour},
		{"retention.sessions", c.Retention.Sessions.Duration, 720 * time.Hour},
		{"leaderElection.name", c.LeaderElection.Name, "beekeeper"},
		{"namespaces", strings.Join(c.Namespaces(), ","), "org-bumblebee"},
	}
	for _, ch := range checks {
		if ch.got != ch.want {
			t.Errorf("%s = %v, want %v", ch.name, ch.got, ch.want)
		}
	}
	p := c.Policy()
	if p.Limits.MaxLoad != placement.DefaultPolicy.Limits.MaxLoad || p.Pace != placement.DefaultPolicy.Pace {
		t.Errorf("policy = %+v, want placement's defaults", p)
	}
}

func TestParseOverrides(t *testing.T) {
	c, err := Parse([]byte(minimal + `
listen: {api: ":8443", metrics: ":9443"}
leases: {heartbeat: 15s, offerAnswer: 20s, placementFailure: 1m}
placement:
  affinityWait: 1m
  declineBackoff: 2m
  limits: {maxLoad: 2.5, minFreeDisk: 1Gi, minGitHubRemaining: 0}
  pace: {headroom: 20, staleAfter: 10m, reservePerSession: {weekly: 2, shortWindow: 10}}
retention: {tasks: 24h, sessions: 48h}
`))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Policy()
	if p.AffinityWait != time.Minute || p.DeclineBackoff != 2*time.Minute {
		t.Errorf("waits = %s, %s", p.AffinityWait, p.DeclineBackoff)
	}
	if p.Limits.MaxLoad != 2.5 || p.Limits.MinFreeDisk.String() != "1Gi" || p.Limits.MinGitHubRemaining != 0 {
		t.Errorf("limits = %+v", p.Limits)
	}
	if p.Limits.MinFreeMemory.Cmp(placement.DefaultPolicy.Limits.MinFreeMemory) != 0 {
		t.Errorf("unset minFreeMemory = %s, want the default", p.Limits.MinFreeMemory.String())
	}
	if p.Pace.Headroom != 20 || p.Pace.StaleAfter != 10*time.Minute || p.Pace.ReservePerSession.Weekly != 2 {
		t.Errorf("pace = %+v", p.Pace)
	}
	if p.Pace.ShortWindowStop != placement.DefaultPolicy.Pace.ShortWindowStop {
		t.Errorf("unset shortWindowStop = %v, want the default", p.Pace.ShortWindowStop)
	}
	if c.Leases.PlacementFailure.Duration != time.Minute || c.Retention.Sessions.Duration != 48*time.Hour {
		t.Errorf("leases = %+v, retention = %+v", c.Leases, c.Retention)
	}
}

func TestParseInvalid(t *testing.T) {
	tests := []struct {
		name, yaml, want string
	}{
		{"unknown field", minimal + "colour: blue\n", `unknown field "colour"`},
		{"no installation", strings.Replace(minimal, "installation: gazelle", "", 1), "installation is required"},
		{"http issuer", strings.Replace(minimal, "https://", "http://", 1), "oidc.issuerURL must be an https URL"},
		{"no audience", strings.Replace(minimal, "audience: beekeeper", "", 1), "oidc.audience is required"},
		{"no organizations", "installation: gazelle\noidc: {issuerURL: https://dex.example.io, audience: beekeeper}\n", "at least one is required"},
		{"bad name", strings.Replace(minimal, "name: bumblebee", "name: Bumble_bee", 1), `organizations[0].name "Bumble_bee"`},
		{"no principal", strings.Replace(minimal, "principal: {clientID: bumblebee-principal}", "principal: {}", 1), "principal.clientID is required"},
		{"principal is beekeeper", strings.Replace(minimal, "clientID: bumblebee-principal", "clientID: beekeeper", 1), "must not be Beekeeper's own client"},
		{"duplicate organization", minimal + `  - name: bumblebee
    namespace: org-other
    principal: {clientID: other-principal}
`, `name "bumblebee" is used twice`},
		{"shared principal", minimal + `  - name: other
    namespace: org-other
    principal: {clientID: bumblebee-principal}
`, `"bumblebee-principal" is another organization's`},
		{"short heartbeat", minimal + "leases: {heartbeat: 1s}\n", "leases.heartbeat must be at least 3s"},
		{"negative retention", minimal + "retention: {tasks: -1h}\n", "retention.tasks must be positive"},
		{"same listeners", minimal + "listen: {api: ':80', metrics: ':80'}\n", "must differ"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(minimal), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := c.OrganizationNamed("bumblebee"); !ok || o.Namespace != "org-bumblebee" {
		t.Errorf("organization = %+v, %v", o, ok)
	}
	if _, ok := c.Organization("org-other"); ok {
		t.Error("an unknown namespace has an organization")
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("a missing file loads")
	}
}
