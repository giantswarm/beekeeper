package coordinator_test

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/resource"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/internal/store"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	bumblebee   = "bumblebee"
	atlas       = "atlas"
	bumblebeeNS = "org-bumblebee"
	alice       = "alice@example.com"
	bob         = "bob@example.com"
	claude1     = "claude-1"
	docker      = "docker"
	lease       = 30 * time.Second
	implement   = "implement"
	noRunner    = "no runner is registered"
	superseded  = "superseded"
	laptopA     = "laptop-a"
)

// start is halfway through the subscriptions' week: even pace is 50%.
var start = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

const testConfig = `
installation: example
oidc: {issuerURL: https://dex.example.io, audience: beekeeper}
organizations:
  - {name: bumblebee, namespace: org-bumblebee, principal: {clientID: bumblebee-principal}}
  - {name: atlas, namespace: org-atlas, principal: {clientID: atlas-principal}}
`

// fakeAccess allows every person but those it denies.
type fakeAccess struct {
	mu       sync.Mutex
	denied   map[string]string
	err      error
	reviewed auth.Caller
}

func (f *fakeAccess) Review(_ context.Context, person auth.Caller, namespace string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reviewed = person
	if f.err != nil {
		return false, "", f.err
	}
	if reason, ok := f.denied[person.Username]; ok {
		return false, reason, nil
	}
	return true, "", nil
}

// last is the person the latest review was of.
func (f *fakeAccess) last() auth.Caller {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reviewed
}

func (f *fakeAccess) deny(user, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.denied[user] = reason
}

func (f *fakeAccess) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeAccess) allow(user string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.denied, user)
}

type env struct {
	t      *testing.T
	ctx    context.Context
	clk    *clocktesting.FakeClock
	client client.Client
	// subs is the watch of Subscriptions: tests report through it what
	// people change through the API.
	subs   *controllertest.FakeInformer
	cfg    *config.Config
	access *fakeAccess
	reg    *prometheus.Registry
	m      *metrics.Metrics
	c      *coordinator.Coordinator
	// informers is the cache the store watches with.
	informers *informertest.FakeInformers
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWithConfig(t, testConfig)
}

func newEnvWithConfig(t *testing.T, raw string) *env {
	t.Helper()
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := store.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	e := &env{
		t:   t,
		ctx: context.Background(),
		clk: clocktesting.NewFakeClock(start),
		client: fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&v1alpha1.Runner{}, &v1alpha1.AgentTask{}, &v1alpha1.AgentSession{}, &v1alpha1.Subscription{}).
			Build(),
		cfg:       cfg,
		access:    &fakeAccess{denied: map[string]string{}},
		reg:       prometheus.NewRegistry(),
		informers: &informertest.FakeInformers{Scheme: scheme},
	}
	e.subs, err = e.informers.FakeInformerFor(e.ctx, &v1alpha1.Subscription{})
	if err != nil {
		t.Fatal(err)
	}
	e.m = metrics.New(e.reg)
	e.start()
	return e
}

// start starts a coordinator on the store, as a newly elected leader does.
func (e *env) start() {
	e.t.Helper()
	c, err := coordinator.Start(e.ctx, coordinator.Options{
		Config:  e.cfg,
		Store:   store.New(e.client, e.client, e.informers, e.cfg.Namespaces()),
		Access:  e.access,
		Clock:   e.clk,
		Metrics: e.m,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.c = c
	e.t.Cleanup(c.Stop)
}

// restart stops the leader and starts a new one on the same store.
func (e *env) restart() {
	e.c.Stop()
	e.start()
}

// step moves the clock and waits for the timer's work.
func (e *env) step(d time.Duration) {
	e.clk.Step(d)
	e.c.Settle()
}

func principal(org string) auth.Caller {
	return auth.Caller{Kind: auth.KindPrincipal, Organization: org, Namespace: "org-" + org, Subject: "client:" + org + "-principal"}
}

func person(name string) auth.Caller {
	return auth.Caller{Kind: auth.KindPerson, Username: name, Subject: name}
}

func serviceAccount(namespace, name string) auth.Caller {
	return auth.Caller{Kind: auth.KindServiceAccount, Namespace: namespace, ServiceAccount: name,
		Subject: "system:serviceaccount:" + namespace + ":" + name}
}

func (e *env) hostToken(name string, valid time.Duration) auth.Credential {
	return auth.Credential{Caller: person(name), Expiry: e.clk.Now().Add(valid)}
}

// runner is a registered runner and its stream.
type runner struct {
	ref  coordinator.RunnerRef
	conn *coordinator.Conn
}

func registration(org, name string, mods ...func(*runnerapi.RegisterRequest)) runnerapi.RegisterRequest {
	req := runnerapi.RegisterRequest{
		Organization: org, Name: name, Slots: 1,
		Harnesses: []runnerapi.Harness{{Name: claudeHarness, Subscription: claude1, Provider: anthropic}},
	}
	for _, m := range mods {
		m(&req)
	}
	return req
}

func slots(n int32) func(*runnerapi.RegisterRequest) {
	return func(r *runnerapi.RegisterRequest) { r.Slots = n }
}

func withCapabilities(c ...string) func(*runnerapi.RegisterRequest) {
	return func(r *runnerapi.RegisterRequest) { r.Capabilities = c }
}

// register registers a runner for host and authenticates it with a host
// token valid for an hour.
func (e *env) register(host string, req runnerapi.RegisterRequest) *runner {
	e.t.Helper()
	if _, err := e.c.Register(e.ctx, person(host), req); err != nil {
		e.t.Fatalf("register %s: %v", req.Name, err)
	}
	ref, err := e.c.AuthenticateRunner(e.ctx, e.hostToken(host, time.Hour), req.Organization, req.Name)
	if err != nil {
		e.t.Fatalf("authenticate %s: %v", req.Name, err)
	}
	return &runner{ref: ref}
}

// authenticate authenticates a runner again with a host token valid for
// valid.
func (e *env) authenticate(r *runner, host string, valid time.Duration) error {
	_, err := e.c.AuthenticateRunner(e.ctx, e.hostToken(host, valid), r.ref.Organization, r.ref.Name)
	return err
}

// ready reports good pressure and a reading on pace, and connects.
func (e *env) ready(r *runner) *runner {
	e.t.Helper()
	e.pressure(r)
	e.usage(r, claude1, 10)
	e.connect(r)
	return r
}

func (e *env) pressure(r *runner) {
	e.t.Helper()
	free := resource.MustParse("100Gi")
	gh := int32(5000)
	if err := e.c.ReportStatus(e.ctx, r.ref, runnerapi.StatusReport{Pressure: v1alpha1.Pressure{
		Load: 0.1, FreeMemory: &free, FreeDisk: &free, GitHubRemaining: &gh,
	}}); err != nil {
		e.t.Fatal(err)
	}
}

// usage reports a reading taken a minute ago, in a week that resets in
// 84 hours.
func (e *env) usage(r *runner, sub string, weekly float64) runnerapi.UsageResponse {
	e.t.Helper()
	now := e.clk.Now()
	res, err := e.c.ReportUsage(e.ctx, r.ref, runnerapi.UsageReport{
		Subscription: sub, Weekly: weekly, ShortWindow: 5,
		WeeklyResetsAt: start.Add(84 * time.Hour), ObservedAt: now.Add(-time.Minute),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *env) connect(r *runner) {
	e.t.Helper()
	conn, err := e.c.Connect(e.ctx, r.ref)
	if err != nil {
		e.t.Fatal(err)
	}
	r.conn = conn
}

func (e *env) disconnect(r *runner) {
	e.c.Disconnect(r.ref, r.conn)
}

type taskOpt func(*v1alpha1.AgentTaskSpec)

func requires(c ...string) taskOpt {
	return func(s *v1alpha1.AgentTaskSpec) { s.Requires.Capabilities = c }
}

func (e *env) offer(org, key string, opts ...taskOpt) coordinator.TaskRef {
	e.t.Helper()
	spec := v1alpha1.AgentTaskSpec{Key: key, Kind: implement, Class: v1alpha1.ClassStarting, Subject: "giantswarm/beekeeper#1"}
	for _, o := range opts {
		o(&spec)
	}
	ref, err := e.c.Offer(e.ctx, principal(org), spec)
	if err != nil {
		e.t.Fatalf("offer %s: %v", key, err)
	}
	return ref
}

func (e *env) task(org, handle string) coordinator.TaskView {
	e.t.Helper()
	v, err := e.c.Task(e.ctx, principal(org), handle)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

func (e *env) stored(namespace, name string, obj client.Object) {
	e.t.Helper()
	if err := e.client.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) accept(r *runner, handle string) string {
	e.t.Helper()
	res, err := e.c.Answer(e.ctx, r.ref, runnerapi.Answer{Task: handle, Accept: true, Model: "opus"})
	if err != nil {
		e.t.Fatalf("accept %s: %v", handle, err)
	}
	return res.Session
}

func (e *env) report(r *runner, handle string, phase v1alpha1.SessionPhase, mods ...func(*runnerapi.SessionReport)) {
	e.t.Helper()
	rep := runnerapi.SessionReport{Task: handle, Phase: phase, Progress: v1alpha1.Progress{Turns: 1}}
	for _, m := range mods {
		m(&rep)
	}
	if err := e.c.ReportSession(e.ctx, r.ref, rep); err != nil {
		e.t.Fatalf("report %s %s: %v", handle, phase, err)
	}
}

// run offers a task to r, which accepts it and reports it Running.
func (e *env) run(r *runner, org, key string, opts ...taskOpt) string {
	e.t.Helper()
	h := e.offer(org, key, opts...).Handle
	if m := offers(drain(r.conn)); len(m) != 1 || m[0] != h {
		e.t.Fatalf("offers to %s = %v, want [%s]", r.ref.Name, m, h)
	}
	e.accept(r, h)
	e.report(r, h, v1alpha1.SessionRunning)
	return h
}

// drain returns the messages queued on a stream.
func drain(conn *coordinator.Conn) []runnerapi.Message {
	var ms []runnerapi.Message
	for {
		select {
		case m := <-conn.Messages():
			ms = append(ms, m)
		default:
			return ms
		}
	}
}

// offers are the tasks of a stream's offer messages.
func offers(ms []runnerapi.Message) []string {
	var tasks []string
	for _, m := range ms {
		if m.Type == runnerapi.MessageOffer {
			tasks = append(tasks, m.Offer.Task)
		}
	}
	return tasks
}
