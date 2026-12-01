// Package config reads the configuration of `beekeeper serve`: a YAML file
// with the installation, the listeners, the OIDC issuer, the organizations
// and their principals, the host-access check, the leases, placement's
// policy and retention. Unset values take their defaults, and Load refuses
// a file that is invalid or has unknown fields.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/placement"
)

// Config is the configuration of `beekeeper serve`.
type Config struct {
	// Installation is the installation runners register on.
	Installation string `json:"installation"`
	// Listen are the addresses Beekeeper serves on.
	Listen Listen `json:"listen"`
	// OIDC is the issuer every caller's token comes from.
	OIDC OIDC `json:"oidc"`
	// Organizations are the only source of the namespace, organization and
	// principal map.
	Organizations []Organization `json:"organizations"`
	// HostAccess is the SubjectAccessReview that says a person may use an
	// organization's namespace.
	HostAccess HostAccess `json:"hostAccess"`
	// Leases are the heartbeat, offer-answer and placement-failure windows.
	Leases Leases `json:"leases"`
	// Placement is placement's policy.
	Placement Placement `json:"placement"`
	// Retention is how long ended tasks and sessions are kept.
	Retention Retention `json:"retention"`
	// LeaderElection is the Lease that elects the coordinator.
	LeaderElection LeaderElection `json:"leaderElection"`
}

// Listen are the addresses Beekeeper serves on.
type Listen struct {
	// API serves the runner API, the MCP endpoint and the health probes.
	API string `json:"api"`
	// Metrics serves Prometheus metrics.
	Metrics string `json:"metrics"`
}

// OIDC is the issuer of every caller's token and how a person's token maps
// to a Kubernetes username and groups, the way the kube-apiserver maps it.
type OIDC struct {
	// IssuerURL is the issuer, such as Dex. Its keys come from discovery.
	IssuerURL string `json:"issuerURL"`
	// CAFile is a PEM bundle trusted for the issuer besides the system's
	// roots, such as a lab issuer's own CA.
	CAFile string `json:"caFile,omitempty"`
	// Audience is Beekeeper's client ID: every token's aud must contain it.
	Audience string `json:"audience"`
	// UsernameClaim is the claim that holds a person's username.
	UsernameClaim string `json:"usernameClaim"`
	// UsernamePrefix is prepended to the username.
	UsernamePrefix string `json:"usernamePrefix"`
	// GroupsClaim is the claim that holds a person's groups.
	GroupsClaim string `json:"groupsClaim"`
	// GroupsPrefix is prepended to every group.
	GroupsPrefix string `json:"groupsPrefix"`
}

// Organization is an organization, its namespace and its principal.
type Organization struct {
	// Name is the organization's name, a DNS label.
	Name string `json:"name"`
	// Namespace holds the organization's runners, tasks, sessions and
	// subscriptions.
	Namespace string `json:"namespace"`
	// Principal is the organization's own identity, as which its workflows
	// offer and cancel tasks.
	Principal Principal `json:"principal"`
}

// Principal is an organization's own identity.
type Principal struct {
	// ClientID is the principal's client at the issuer.
	ClientID string `json:"clientID"`
}

// HostAccess is the resource attributes of the SubjectAccessReview that says
// a person may use an organization's namespace.
type HostAccess struct {
	Group    string `json:"group"`
	Resource string `json:"resource"`
	Verb     string `json:"verb"`
}

// Leases are the coordinator's windows.
type Leases struct {
	// Heartbeat is how long a started session may go without a heartbeat
	// before its task is lost. Runners send one every third of it.
	Heartbeat metav1.Duration `json:"heartbeat"`
	// OfferAnswer is how long a runner has to answer an offer. No answer
	// counts as a decline.
	OfferAnswer metav1.Duration `json:"offerAnswer"`
	// PlacementFailure is how soon after its start a failed session counts
	// as a placement failure, which places the task again.
	PlacementFailure metav1.Duration `json:"placementFailure"`
}

// Placement is placement's policy. Unset values take
// placement.DefaultPolicy's.
type Placement struct {
	// AffinityWait is how long a task waits for its preferred runner.
	AffinityWait metav1.Duration `json:"affinityWait"`
	// DeclineBackoff is how long a runner that declined a task isn't
	// offered it again.
	DeclineBackoff metav1.Duration `json:"declineBackoff"`
	// Limits are the default pressure bounds for runners that set none.
	Limits v1alpha1.PressureLimits `json:"limits"`
	// Pace are the default pace rules for subscriptions that set none.
	Pace Pace `json:"pace"`
}

// Pace are the default pace rules.
type Pace struct {
	WeekLength        *metav1.Duration `json:"weekLength,omitempty"`
	ShortWindowStop   *float64         `json:"shortWindowStop,omitempty"`
	Headroom          *float64         `json:"headroom,omitempty"`
	StaleAfter        *metav1.Duration `json:"staleAfter,omitempty"`
	ReservePerSession *v1alpha1.Usage  `json:"reservePerSession,omitempty"`
}

// Retention is how long ended tasks and sessions are kept.
type Retention struct {
	Tasks    metav1.Duration `json:"tasks"`
	Sessions metav1.Duration `json:"sessions"`
}

// LeaderElection is the Lease that elects the coordinator.
type LeaderElection struct {
	// Namespace holds the Lease. Empty is the namespace Beekeeper runs in.
	Namespace string `json:"namespace"`
	// Name is the Lease's name.
	Name string `json:"name"`
}

// The defaults.
const (
	DefaultAPIAddress       = ":8080"
	DefaultMetricsAddress   = ":9090"
	DefaultUsernameClaim    = "email"
	DefaultGroupsClaim      = "groups"
	DefaultLease            = 30 * time.Second
	DefaultTaskRetention    = 7 * 24 * time.Hour
	DefaultSessionRetention = 30 * 24 * time.Hour
	DefaultLeaderElection   = "beekeeper"
	// MinHeartbeat is the shortest heartbeat lease: runners send a heartbeat
	// every third of it.
	MinHeartbeat = 3 * time.Second
)

// DefaultHostAccess asks whether a person may get runners in the
// organization's namespace.
var DefaultHostAccess = HostAccess{Group: v1alpha1.GroupVersion.Group, Resource: "runners", Verb: "get"}

// Load reads, defaults and validates the configuration file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the operator names the file.
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse defaults and validates a configuration.
func Parse(data []byte) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(data, &c); err != nil {
		return nil, fmt.Errorf("parse configuration: %w", err)
	}
	c.Default()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Default sets every unset value to its default.
func (c *Config) Default() {
	setString(&c.Listen.API, DefaultAPIAddress)
	setString(&c.Listen.Metrics, DefaultMetricsAddress)
	setString(&c.OIDC.UsernameClaim, DefaultUsernameClaim)
	setString(&c.OIDC.GroupsClaim, DefaultGroupsClaim)
	setString(&c.HostAccess.Group, DefaultHostAccess.Group)
	setString(&c.HostAccess.Resource, DefaultHostAccess.Resource)
	setString(&c.HostAccess.Verb, DefaultHostAccess.Verb)
	setDuration(&c.Leases.Heartbeat, DefaultLease)
	setDuration(&c.Leases.OfferAnswer, DefaultLease)
	setDuration(&c.Leases.PlacementFailure, DefaultLease)
	setDuration(&c.Placement.AffinityWait, placement.DefaultPolicy.AffinityWait)
	setDuration(&c.Placement.DeclineBackoff, placement.DefaultPolicy.DeclineBackoff)
	setDuration(&c.Retention.Tasks, DefaultTaskRetention)
	setDuration(&c.Retention.Sessions, DefaultSessionRetention)
	setString(&c.LeaderElection.Name, DefaultLeaderElection)
}

func setString(s *string, def string) {
	if *s == "" {
		*s = def
	}
}

func setDuration(d *metav1.Duration, def time.Duration) {
	if d.Duration == 0 {
		d.Duration = def
	}
}

// Validate reports every invalid value.
func (c *Config) Validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.Installation == "" {
		fail("installation is required")
	}
	if c.Listen.API == c.Listen.Metrics {
		fail("listen.api and listen.metrics must differ, both are %q", c.Listen.API)
	}
	if u, err := url.Parse(c.OIDC.IssuerURL); c.OIDC.IssuerURL == "" || err != nil || u.Scheme != "https" || u.Host == "" {
		fail("oidc.issuerURL must be an https URL, not %q", c.OIDC.IssuerURL)
	}
	if c.OIDC.Audience == "" {
		fail("oidc.audience is required")
	}
	if len(c.Organizations) == 0 {
		fail("organizations: at least one is required")
	}
	names, namespaces, clients := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, o := range c.Organizations {
		at := fmt.Sprintf("organizations[%d]", i)
		for _, msg := range validation.IsDNS1123Label(o.Name) {
			fail("%s.name %q: %s", at, o.Name, msg)
		}
		for _, msg := range validation.IsDNS1123Label(o.Namespace) {
			fail("%s.namespace %q: %s", at, o.Namespace, msg)
		}
		switch id := o.Principal.ClientID; {
		case id == "":
			fail("%s.principal.clientID is required", at)
		case id == c.OIDC.Audience:
			fail("%s.principal.clientID must not be Beekeeper's own client %q", at, id)
		case clients[id]:
			fail("%s.principal.clientID %q is another organization's", at, id)
		}
		if names[o.Name] {
			fail("%s.name %q is used twice", at, o.Name)
		}
		if namespaces[o.Namespace] {
			fail("%s.namespace %q is used twice", at, o.Namespace)
		}
		names[o.Name], namespaces[o.Namespace], clients[o.Principal.ClientID] = true, true, true
	}
	if c.Leases.Heartbeat.Duration < MinHeartbeat {
		fail("leases.heartbeat must be at least %s", MinHeartbeat)
	}
	for name, d := range map[string]time.Duration{
		"leases.offerAnswer":       c.Leases.OfferAnswer.Duration,
		"leases.placementFailure":  c.Leases.PlacementFailure.Duration,
		"placement.affinityWait":   c.Placement.AffinityWait.Duration,
		"placement.declineBackoff": c.Placement.DeclineBackoff.Duration,
		"retention.tasks":          c.Retention.Tasks.Duration,
		"retention.sessions":       c.Retention.Sessions.Duration,
	} {
		if d <= 0 {
			fail("%s must be positive", name)
		}
	}
	if l := c.Placement.Limits; l.MaxLoad != nil && *l.MaxLoad <= 0 {
		fail("placement.limits.maxLoad must be positive")
	}
	if p := c.Placement.Pace; p.WeekLength != nil && p.WeekLength.Duration <= 0 {
		fail("placement.pace.weekLength must be positive")
	}
	return errors.Join(errs...)
}

// Organization returns the organization of a namespace.
func (c *Config) Organization(namespace string) (Organization, bool) {
	for _, o := range c.Organizations {
		if o.Namespace == namespace {
			return o, true
		}
	}
	return Organization{}, false
}

// OrganizationNamed returns the organization of a name.
func (c *Config) OrganizationNamed(name string) (Organization, bool) {
	for _, o := range c.Organizations {
		if o.Name == name {
			return o, true
		}
	}
	return Organization{}, false
}

// Namespaces are the organizations' namespaces.
func (c *Config) Namespaces() []string {
	ns := make([]string, 0, len(c.Organizations))
	for _, o := range c.Organizations {
		ns = append(ns, o.Namespace)
	}
	return ns
}

// Policy is placement's policy: the configured values over
// placement.DefaultPolicy.
func (c *Config) Policy() placement.Policy {
	p := placement.DefaultPolicy
	p.AffinityWait = c.Placement.AffinityWait.Duration
	p.DeclineBackoff = c.Placement.DeclineBackoff.Duration
	l := c.Placement.Limits
	if l.MaxLoad != nil {
		p.Limits.MaxLoad = *l.MaxLoad
	}
	setQuantity(&p.Limits.MinFreeMemory, l.MinFreeMemory)
	setQuantity(&p.Limits.MinFreeDisk, l.MinFreeDisk)
	if l.MinGitHubRemaining != nil {
		p.Limits.MinGitHubRemaining = *l.MinGitHubRemaining
	}
	r := c.Placement.Pace
	if r.WeekLength != nil {
		p.Pace.WeekLength = r.WeekLength.Duration
	}
	if r.ShortWindowStop != nil {
		p.Pace.ShortWindowStop = *r.ShortWindowStop
	}
	if r.Headroom != nil {
		p.Pace.Headroom = *r.Headroom
	}
	if r.StaleAfter != nil {
		p.Pace.StaleAfter = r.StaleAfter.Duration
	}
	if r.ReservePerSession != nil {
		p.Pace.ReservePerSession = *r.ReservePerSession
	}
	return p
}

func setQuantity(q *resource.Quantity, v *resource.Quantity) {
	if v != nil {
		*q = v.DeepCopy()
	}
}
