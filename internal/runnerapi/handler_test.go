package runnerapi_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/auth/authtest"
	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/internal/runnerapi"
	"github.com/giantswarm/beekeeper/internal/store"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	alice     = "alice@example.com"
	bob       = "bob@example.com"
	bumblebee = "bumblebee"
	atlas     = "atlas"
	docker    = "docker"
	laptop    = "laptop"
	builder   = "builder"
	// bumblebeeNS is bumblebee's namespace.
	bumblebeeNS = "org-bumblebee"
)

var start = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

const testConfig = `
installation: example
oidc: {issuerURL: https://dex.example.io, audience: beekeeper}
organizations:
  - {name: bumblebee, namespace: org-bumblebee, principal: {clientID: bumblebee-principal}}
  - {name: atlas, namespace: org-atlas, principal: {clientID: atlas-principal}}
`

type allowAll struct{}

func (allowAll) Review(context.Context, auth.Caller, string) (bool, string, error) {
	return true, "", nil
}

type env struct {
	t       *testing.T
	ctx     context.Context
	clk     *clocktesting.FakeClock
	iss     *authtest.Issuer
	reviews *authtest.TokenReviews
	m       *metrics.Metrics
	c       *coordinator.Coordinator
	srv     *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvConfig(t, testConfig)
}

func newEnvConfig(t *testing.T, raw string) *env {
	t.Helper()
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := store.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.Runner{}, &v1alpha1.AgentTask{}, &v1alpha1.AgentSession{}, &v1alpha1.Subscription{}).
		Build()
	e := &env{t: t, ctx: context.Background(), clk: clocktesting.NewFakeClock(start), iss: authtest.NewIssuer(), reviews: authtest.NewTokenReviews()}
	e.m = metrics.New(prometheus.NewRegistry())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e.c, err = coordinator.Start(e.ctx, coordinator.Options{
		Config: cfg, Store: store.New(k8s, k8s, &informertest.FakeInformers{Scheme: scheme}, cfg.Namespaces()), Access: allowAll{}, Clock: e.clk, Metrics: e.m, Log: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	runnerapi.New(runnerapi.Options{
		Coordinator: func() *coordinator.Coordinator { return e.c },
		Auth: auth.NewAuthenticator(e.iss.Verifier(authtest.Audience, e.clk.Now),
			auth.NewTokenReviewer(e.reviews.Client(), authtest.Audience, e.clk), cfg, e.clk),
		Clock:   e.clk,
		Metrics: e.m,
		Log:     log,
	}).Mount(mux)
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	t.Cleanup(e.c.Stop)
	return e
}

func (e *env) person(name string) string { return e.iss.Person(name, nil, e.clk.Now().Add(time.Hour)) }

func principal(org string) auth.Caller {
	return auth.Caller{Kind: auth.KindPrincipal, Organization: org, Namespace: "org-" + org, Subject: "client:" + org + "-principal"}
}

// serviceAccount returns a ServiceAccount's token the API authenticates.
func (e *env) serviceAccount(namespace, name string) string {
	token := authtest.ServiceAccountToken(namespace, name, e.clk.Now().Add(time.Hour))
	e.reviews.Accept(token, "system:serviceaccount:"+namespace+":"+name)
	return token
}

// call sends a request as the runner named org/name, if any, and returns
// its status and body.
func (e *env) call(method, path, bearer, runner string, body any) (int, []byte) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(e.ctx, method, e.srv.URL+api.PathPrefix+path, r)
	if err != nil {
		e.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if runner != "" {
		req.Header.Set(api.RunnerHeader, runner)
	}
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// runner is a runner registered over the API, and how it authenticates.
type runner struct {
	e         *env
	org, name string
	host      string
	// token is the runner's bearer: its host's, or its ServiceAccount's.
	token func() string
}

func (r *runner) header() string { return r.org + "/" + r.name }

func offerOf(org, name string, slots int32, caps ...string) api.RegisterRequest {
	return api.RegisterRequest{
		Organization: org, Name: name, Slots: slots, Capabilities: caps,
		Harnesses: []api.Harness{{Name: "claude", Subscription: "claude-" + org, Provider: "anthropic"}},
	}
}

// register registers a local runner, which authenticates as its host.
func (e *env) register(host, org, name string, slots int32, caps ...string) *runner {
	e.t.Helper()
	e.mustRegister(e.person(host), offerOf(org, name, slots, caps...), http.StatusCreated)
	return &runner{e: e, org: org, name: name, host: host, token: func() string { return e.person(host) }}
}

func (e *env) mustRegister(bearer string, req api.RegisterRequest, want int) {
	e.t.Helper()
	status, body := e.call(http.MethodPost, api.PathRegister, bearer, "", req)
	var res api.RegisterResponse
	if status != want || json.Unmarshal(body, &res) != nil || res.Runner != req.Name || res.Created != (want == http.StatusCreated) {
		e.t.Fatalf("register %s: %d %s", req.Name, status, body)
	}
}

func (r *runner) post(path string, body any) (int, []byte) {
	r.e.t.Helper()
	return r.e.call(http.MethodPost, path, r.token(), r.header(), body)
}

func (r *runner) mustPost(path string, body any) []byte {
	r.e.t.Helper()
	status, b := r.post(path, body)
	if status/100 != 2 {
		r.e.t.Fatalf("%s %s: %d %s", r.name, path, status, b)
	}
	return b
}

// ready reports the runner's pressure and a reading on pace.
func (r *runner) ready(org string) {
	free := resource.MustParse("100Gi")
	gh := int32(5000)
	r.mustPost(api.PathStatus, api.StatusReport{Pressure: v1alpha1.Pressure{Load: 0.2, FreeMemory: &free, FreeDisk: &free, GitHubRemaining: &gh}})
	r.mustPost(api.PathUsage, api.UsageReport{
		Subscription: "claude-" + org, Weekly: 10, ShortWindow: 5,
		WeeklyResetsAt: start.Add(84 * time.Hour), ObservedAt: r.e.clk.Now().Add(-time.Minute),
	})
}

// stream is an open stream's messages.
type stream struct {
	t    *testing.T
	msgs chan api.Message
	// err is why the stream ended, nil if it ended cleanly. Set before
	// msgs closes.
	err error
}

func (r *runner) stream() *stream {
	r.e.t.Helper()
	ctx, cancel := context.WithCancel(r.e.ctx)
	r.e.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.e.srv.URL+api.PathPrefix+api.PathStream, nil)
	if err != nil {
		r.e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.token())
	req.Header.Set(api.RunnerHeader, r.header())
	resp, err := r.e.srv.Client().Do(req)
	if err != nil {
		r.e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != api.StreamContentType {
		r.e.t.Fatalf("stream: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	s := &stream{t: r.e.t, msgs: make(chan api.Message, 16)}
	go func() {
		defer close(s.msgs)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			var m api.Message
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				s.err = err
				return
			}
			s.msgs <- m
		}
		s.err = sc.Err()
	}()
	if m := s.next(); m.Type != api.MessageHello || m.Runner != r.name ||
		m.HeartbeatInterval.Duration != 10*time.Second || m.Lease.Duration != 30*time.Second {
		r.e.t.Fatalf("first message = %+v", m)
	}
	return s
}

// next waits for the stream's next message. The timeout only guards a test
// that would otherwise hang; nothing in the test waits on time.
func (s *stream) next() api.Message {
	s.t.Helper()
	select {
	case m, ok := <-s.msgs:
		if !ok {
			s.t.Fatal("the stream ended")
		}
		return m
	case <-time.After(5 * time.Second):
		s.t.Fatal("no message on the stream")
	}
	return api.Message{}
}

// end waits for the stream to end, past any pings, and returns why: nil if
// Beekeeper ended it cleanly.
func (s *stream) end() error {
	s.t.Helper()
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				return s.err
			}
			if m.Type != api.MessagePing {
				s.t.Fatalf("message before the end = %+v", m)
			}
		case <-time.After(5 * time.Second):
			s.t.Fatal("the stream did not end")
		}
	}
}

func (e *env) task(org, handle string) coordinator.TaskView {
	e.t.Helper()
	v, err := e.c.Task(e.ctx, principal(org), handle)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

func (e *env) offer(org, key string, caps ...string) string {
	e.t.Helper()
	ref, err := e.c.Offer(e.ctx, principal(org), v1alpha1.AgentTaskSpec{
		Key: key, Kind: "implement", Class: v1alpha1.ClassStarting, Subject: "giantswarm/beekeeper#1",
		Requires: v1alpha1.TaskRequirements{Capabilities: caps},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return ref.Handle
}

// TestADockerTaskWaitsForARunnerWithRoom is the scenario: a task requiring
// docker waits while the only docker runner is full, and runs once a runner
// with docker and room registers and connects.
func TestADockerTaskWaitsForARunnerWithRoom(t *testing.T) {
	e := newEnv(t)
	busy := e.register(alice, bumblebee, "busy", 1, docker)
	busy.ready(bumblebee)
	busyStream := busy.stream()
	first := e.offer(bumblebee, "first", docker)
	if m := busyStream.next(); m.Type != api.MessageOffer || m.Offer.Task != first || m.Offer.Harness != "claude" || m.Offer.Provider != "anthropic" {
		t.Fatalf("busy's message = %+v", m)
	}
	busy.mustPost(api.PathAnswer, api.Answer{Task: first, Accept: true})
	busy.mustPost(api.PathSession, api.SessionReport{Task: first, Phase: v1alpha1.SessionRunning})

	h := e.offer(bumblebee, "needs-docker", docker)
	const waiting = "no free slot with docker"
	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskQueued || v.Reason != waiting+": busy 1/1" {
		t.Fatalf("task = %+v", v)
	}

	roomy := e.register(bob, bumblebee, "roomy", 2, docker)
	roomy.ready(bumblebee)
	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskQueued || !strings.Contains(v.Reason, waiting) {
		t.Fatalf("registered but not connected: %+v", v)
	}

	roomyStream := roomy.stream()
	m := roomyStream.next()
	if m.Type != api.MessageOffer || m.Offer.Task != h || m.Offer.Kind != "implement" || m.Offer.Class != v1alpha1.ClassStarting {
		t.Fatalf("roomy's message = %+v", m)
	}
	var answer api.AnswerResponse
	if err := json.Unmarshal(roomy.mustPost(api.PathAnswer, api.Answer{Task: h, Accept: true, Model: "opus"}), &answer); err != nil || answer.Session != h+"-1" {
		t.Fatalf("answer = %+v, %v", answer, err)
	}
	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskStarted || v.Runner != "roomy" || v.Host != bob {
		t.Fatalf("accepted: %+v", v)
	}
	roomy.mustPost(api.PathSession, api.SessionReport{Task: h, Phase: v1alpha1.SessionRunning, Progress: v1alpha1.Progress{Turns: 3}})
	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskRunning || v.HeartbeatAge == nil || *v.HeartbeatAge != 0 {
		t.Fatalf("running: %+v", v)
	}
	roomy.mustPost(api.PathSession, api.SessionReport{
		Task: h, Phase: v1alpha1.SessionSucceeded, Progress: v1alpha1.Progress{Turns: 7, Pushes: 1},
		Result: &v1alpha1.Result{Summary: "added the docker test", Commits: []string{"0123abc"}},
	})
	v := e.task(bumblebee, h)
	if v.State != v1alpha1.TaskSucceeded || !v.Ended || v.Outcome != "succeeded" || v.Result == nil || v.Result.Summary != "added the docker test" {
		t.Fatalf("succeeded: %+v", v)
	}
}

func TestRefusals(t *testing.T) {
	e := newEnv(t)
	e.register(alice, bumblebee, laptop, 1)
	e.register(alice, bumblebee, "gone", 1)
	if status, body := e.call(http.MethodPost, api.PathDeregister, e.person(alice), "", api.DeregisterRequest{Organization: bumblebee, Runner: "gone"}); status != http.StatusOK {
		t.Fatalf("deregister: %d %s", status, body)
	}
	e.mustRegister(e.person(alice), cluster(bumblebee, builder, builder), http.StatusCreated)
	builderToken := e.serviceAccount(bumblebeeNS, builder)
	stranger := e.serviceAccount(bumblebeeNS, "stranger")
	status := api.StatusReport{}
	const laptopRunner = bumblebee + "/" + laptop
	tests := []struct {
		name, path, bearer, runner string
		body                       any
		reason                     string
	}{
		{"an anonymous call", api.PathStatus, "", laptopRunner, status, "anonymous"},
		{"not a token", api.PathStatus, "d3Jvbmc", laptopRunner, status, api.ReasonTokenInvalid},
		{"an expired host token", api.PathStatus, e.iss.Person(alice, nil, start), laptopRunner, status, api.ReasonTokenExpired},
		{"a host token of another key", api.PathStatus, authtest.NewIssuer().Person(alice, nil, start.Add(time.Hour)), laptopRunner, status, api.ReasonTokenInvalid},
		{"a principal's token", api.PathStatus, e.iss.Principal("bumblebee-principal", start.Add(time.Hour)), laptopRunner, status, api.ReasonTokenInvalid},
		{"a ServiceAccount token the API doesn't know", api.PathStatus, authtest.ServiceAccountToken(bumblebeeNS, builder, start.Add(2*time.Hour)), bumblebee + "/" + builder, status, api.ReasonTokenInvalid},
		{"a deregistered runner", api.PathStatus, e.person(alice), bumblebee + "/gone", status, api.ReasonNotRegistered},
		{"an unknown organization", api.PathStream, e.person(alice), "nobody/laptop", nil, api.ReasonNotRegistered},
		{"another person's token", api.PathStatus, e.person(bob), laptopRunner, status, api.ReasonRunnerMismatch},
		{"the host's token for a runner bound to a ServiceAccount", api.PathStream, e.person(alice), bumblebee + "/" + builder, nil, api.ReasonRunnerMismatch},
		{"a ServiceAccount for a runner bound to another", api.PathStream, stranger, bumblebee + "/" + builder, nil, api.ReasonRunnerMismatch},
		{"a ServiceAccount for a local runner", api.PathStream, builderToken, laptopRunner, nil, api.ReasonRunnerMismatch},
		{"an anonymous registration", api.PathRegister, "", "", registration(bumblebee, "x"), "anonymous"},
		{"an expired person's registration", api.PathRegister, e.iss.Person(alice, nil, start.Add(-time.Second)), "", registration(bumblebee, "x"), api.ReasonTokenExpired},
		{"the principal registering", api.PathRegister, e.iss.Principal("bumblebee-principal", start.Add(time.Hour)), "", registration(bumblebee, "x"), api.ReasonTokenInvalid},
		{"a ServiceAccount registering a runner", api.PathRegister, stranger, "", registration(bumblebee, "x"), api.ReasonNotRegistered},
		{"a ServiceAccount binding itself", api.PathRegister, stranger, "", cluster(bumblebee, builder, "stranger"), api.ReasonNotRegistered},
		{"a ServiceAccount deregistering another runner", api.PathDeregister, builderToken, "", api.DeregisterRequest{Organization: bumblebee, Runner: laptop}, "not_its_runner"},
		{"another person deregistering", api.PathDeregister, e.person(bob), "", api.DeregisterRequest{Organization: bumblebee, Runner: laptop}, "not_host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := http.MethodPost
			if tt.path == api.PathStream {
				method = http.MethodGet
			}
			code, body := e.call(method, tt.path, tt.bearer, tt.runner, tt.body)
			var problem struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(body, &problem); err != nil || code != http.StatusForbidden || problem.Reason != tt.reason {
				t.Errorf("answer = %d %s, want 403 %s", code, body, tt.reason)
			}
		})
	}
	// The runner API counts the refusals of a credential, and the
	// coordinator those of a call it refused.
	if n := testutil.ToFloat64(e.m.Refusals.WithLabelValues(api.PathPrefix+api.PathStatus, api.ReasonRunnerMismatch)); n != 1 {
		t.Errorf("refusals{%s} = %v, want 1", api.ReasonRunnerMismatch, n)
	}
	if n := testutil.ToFloat64(e.m.Refusals.WithLabelValues(coordinator.OpRegisterRunner, api.ReasonNotRegistered)); n != 2 {
		t.Errorf("refusals{%s} = %v, want 2", api.ReasonNotRegistered, n)
	}
	if code, body := e.call(http.MethodPost, api.PathStatus, e.person(alice), laptop, status); code != http.StatusBadRequest {
		t.Errorf("a runner header without the organization: %d %s", code, body)
	}
}

func TestUnverifiableHostTokenGetsNoOffer(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, atlas, "worker", 1)
	r.ready(atlas)
	task := e.offer(atlas, "queued-task")

	// The claims name the registered host, but the signing key is unknown.
	unverifiable := authtest.NewIssuer().Person(alice, nil, start.Add(time.Hour))
	e.srv.Client().Timeout = 5 * time.Second // Bound the read if the refused stream opens.
	status, body := e.call(http.MethodGet, api.PathStream, unverifiable, r.header(), nil)
	var problem struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(body, &problem); err != nil || status != http.StatusForbidden || problem.Reason != api.ReasonTokenInvalid {
		t.Fatalf("refused stream = %d %s", status, body)
	}
	if v := e.task(atlas, task); v.State != v1alpha1.TaskQueued || v.Runner != "" {
		t.Fatalf("task placed with an unverifiable host token: %+v", v)
	}
	if m := r.stream().next(); m.Type != api.MessageOffer || m.Offer.Task != task {
		t.Fatalf("offer after host token renewal = %+v", m)
	}
}

// cluster is a person's registration of a cluster runner bound to a
// ServiceAccount.
func cluster(org, name, sa string) api.RegisterRequest {
	req := offerOf(org, name, 1)
	req.Kind, req.ServiceAccount = v1alpha1.RunnerCluster, sa
	return req
}

// TestAClusterRunnerRunsAsItsServiceAccount is the scenario: a member
// registers a cluster runner bound to a ServiceAccount, and the runner, as
// that ServiceAccount, sends its offer, takes a task and deregisters.
func TestAClusterRunnerRunsAsItsServiceAccount(t *testing.T) {
	e := newEnv(t)
	e.mustRegister(e.person(alice), cluster(bumblebee, builder, builder), http.StatusCreated)
	token := e.serviceAccount(bumblebeeNS, builder)
	r := &runner{e: e, org: bumblebee, name: builder, host: alice, token: func() string { return token }}

	e.mustRegister(token, offerOf(bumblebee, builder, 2, docker), http.StatusOK)
	r.ready(bumblebee)
	s := r.stream()
	h := e.offer(bumblebee, "k", docker)
	if m := s.next(); m.Type != api.MessageOffer || m.Offer.Task != h {
		t.Fatalf("message = %+v", m)
	}
	r.mustPost(api.PathAnswer, api.Answer{Task: h, Accept: true})
	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskStarted || v.Runner != builder || v.Host != alice {
		t.Fatalf("accepted: %+v", v)
	}
	// A TokenReview is kept for a minute.
	before := e.reviews.Calls()
	r.mustPost(api.PathSession, api.SessionReport{Task: h, Phase: v1alpha1.SessionRunning})
	if after := e.reviews.Calls(); after != before {
		t.Errorf("%d more TokenReviews within a minute", after-before)
	}
	r.mustPost(api.PathDeregister, api.DeregisterRequest{Organization: bumblebee, Runner: builder})
	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskLost || v.Reason != "runner deregistered" {
		t.Errorf("task = %+v", v)
	}
}

func TestTheReviewAPIDoesNotAnswer(t *testing.T) {
	e := newEnv(t)
	e.mustRegister(e.person(alice), cluster(bumblebee, builder, builder), http.StatusCreated)
	token := e.serviceAccount(bumblebeeNS, builder)
	e.reviews.Fail(apierrors.NewServiceUnavailable("the API is down"))
	req, err := http.NewRequestWithContext(e.ctx, http.MethodGet, e.srv.URL+api.PathPrefix+api.PathStream, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(api.RunnerHeader, bumblebee+"/builder")
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Errorf("stream: %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func registration(org, name string) api.RegisterRequest {
	return api.RegisterRequest{Organization: org, Name: name, Slots: 1}
}

func TestAnotherOrganizationsTaskIsOutOfReach(t *testing.T) {
	e := newEnv(t)
	mine := e.register(alice, bumblebee, laptop, 1)
	mine.ready(bumblebee)
	mineStream := mine.stream()
	theirs := e.register(bob, atlas, "atlas-laptop", 4)
	theirs.ready(atlas)
	theirStream := theirs.stream()

	h := e.offer(bumblebee, "k")
	if m := mineStream.next(); m.Type != api.MessageOffer || m.Offer.Task != h {
		t.Fatalf("message = %+v", m)
	}
	for path, body := range map[string]any{
		api.PathAnswer:  api.Answer{Task: h, Accept: true},
		api.PathSession: api.SessionReport{Task: h, Phase: v1alpha1.SessionRunning},
	} {
		if status, b := theirs.post(path, body); status != http.StatusConflict {
			t.Errorf("atlas's runner %s bumblebee's task: %d %s", path, status, b)
		}
	}
	if status, _ := theirs.post(api.PathDeregister, api.DeregisterRequest{Organization: bumblebee, Runner: laptop}); status != http.StatusForbidden {
		t.Errorf("atlas's runner deregistering bumblebee's: %d", status)
	}
	if status, _ := theirs.post(api.PathUsage, api.UsageReport{Subscription: "claude-bumblebee", ObservedAt: start, WeeklyResetsAt: start}); status != http.StatusForbidden {
		t.Errorf("atlas's runner reporting bumblebee's subscription: %d", status)
	}
	// The ping is the first and only thing atlas's runner sees.
	e.clk.Step(api.PingInterval)
	if m := theirStream.next(); m.Type != api.MessagePing {
		t.Errorf("atlas's runner got %+v", m)
	}
}

func TestAnIdleStreamOnlyPings(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, bumblebee, laptop, 1)
	s := r.stream()
	// The stream's ping ticker and its end, and the coordinator's one timer,
	// at the host token's expiry.
	if n := e.clk.Waiters(); n != 3 {
		t.Errorf("an idle stream and coordinator wait on %d timers, want 3", n)
	}
	for range 3 {
		e.clk.Step(api.PingInterval)
		e.c.Settle()
		if m := s.next(); m.Type != api.MessagePing {
			t.Fatalf("message = %+v", m)
		}
	}
	if n := e.clk.Waiters(); n != 3 {
		t.Errorf("after pings: %d timers", n)
	}
}

func TestAStreamEndsCleanlyWithinHalfAnHour(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, bumblebee, laptop, 1)
	s := r.stream()
	connected := func() bool {
		t.Helper()
		list, err := e.c.ListRunners(e.ctx, principal(bumblebee), "")
		if err != nil || list.Count != 1 {
			t.Fatalf("list_runners = %+v, %v", list, err)
		}
		return list.Runners[0].Connected
	}
	// A stream lasts more than 27 minutes: up to a tenth less than 30.
	e.clk.Step(27 * time.Minute)
	if m := s.next(); m.Type != api.MessagePing || !connected() {
		t.Fatalf("after 27 minutes: %+v, connected %t", m, connected())
	}
	e.clk.Step(3 * time.Minute)
	if err := s.end(); err != nil {
		t.Fatalf("the stream ended with %v, want a clean end", err)
	}
	if connected() {
		t.Error("a runner whose stream ended is still connected")
	}
	r.stream()
	if !connected() {
		t.Error("a runner that opened a new stream is not connected")
	}
}

func TestUnavailable(t *testing.T) {
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	clk := clocktesting.NewFakeClock(start)
	mux := http.NewServeMux()
	var current atomic.Pointer[coordinator.Coordinator]
	runnerapi.New(runnerapi.Options{
		Coordinator: current.Load,
		Auth:        auth.NewAuthenticator(downVerifier{}, nil, cfg, clk),
		Clock:       clk,
		Metrics:     metrics.New(prometheus.NewRegistry()),
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}).Mount(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	token := authtest.NewIssuer().Person(alice, nil, start.Add(time.Hour))
	check := func(what string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+api.PathPrefix+api.PathRegister, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
			t.Errorf("%s: %d, Retry-After %q", what, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	check("not the leader")

	e := newEnv(t)
	current.Store(e.c)
	check("the issuer doesn't answer")
}

type downVerifier struct{}

func (downVerifier) Verify(context.Context, string) (*auth.Token, error) {
	return nil, errors.Join(auth.ErrIssuerUnavailable, errors.New("connection refused"))
}

func TestReportUsageOverHTTP(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, bumblebee, laptop, 1, docker)
	r.ready(bumblebee)
	r.stream()
	e.clk.Step(10 * time.Second)
	report := api.UsageReport{Subscription: "claude-" + bumblebee, Weekly: 12, ShortWindow: 6, WeeklyResetsAt: start.Add(84 * time.Hour), ObservedAt: e.clk.Now()}
	for _, kept := range []bool{true, false} {
		body := r.mustPost("/usage", report)
		var got api.UsageResponse
		if err := json.Unmarshal(body, &got); err != nil || got.Kept != kept {
			t.Fatalf("usage = %s, want kept=%t", body, kept)
		}
		report.ObservedAt = start
	}
	list, err := e.c.ListRunners(e.ctx, principal(bumblebee), "")
	if err != nil || list.Count != 1 {
		t.Fatalf("list_runners = %+v, %v", list, err)
	}
	got := list.Runners[0]
	if got.Name != r.name || got.Host != alice || got.Slots != 1 || !got.Connected || got.LastSeen == nil || !got.LastSeen.Equal(e.clk.Now()) ||
		len(got.Harnesses) != 1 || got.Harnesses[0].Subscription != report.Subscription || !slices.Equal(got.Capabilities, []string{docker}) {
		t.Errorf("list_runners after usage report = %+v", got)
	}
}
