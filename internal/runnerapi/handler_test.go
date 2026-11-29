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
	"k8s.io/apimachinery/pkg/api/resource"
	clocktesting "k8s.io/utils/clock/testing"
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
	t   *testing.T
	ctx context.Context
	clk *clocktesting.FakeClock
	iss *authtest.Issuer
	m   *metrics.Metrics
	c   *coordinator.Coordinator
	srv *httptest.Server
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
	e := &env{t: t, ctx: context.Background(), clk: clocktesting.NewFakeClock(start), iss: authtest.NewIssuer()}
	e.m = metrics.New(prometheus.NewRegistry())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e.c, err = coordinator.Start(e.ctx, coordinator.Options{
		Config: cfg, Store: store.New(k8s, k8s, cfg.Namespaces()), Access: allowAll{}, Clock: e.clk, Metrics: e.m, Log: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	runnerapi.New(runnerapi.Options{
		Coordinator: func() *coordinator.Coordinator { return e.c },
		Auth:        auth.NewAuthenticator(e.iss.Verifier(authtest.Audience, e.clk.Now), cfg, e.clk),
		Clock:       e.clk,
		Metrics:     e.m,
		Log:         log,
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

// call sends a request and returns its status and body.
func (e *env) call(method, path, bearer, hostToken string, body any) (int, []byte) {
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
	if hostToken != "" {
		req.Header.Set(api.HostTokenHeader, hostToken)
	}
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// runner is a runner registered over the API.
type runner struct {
	e    *env
	name string
	key  string
	host string
}

func (e *env) register(host, org, name string, slots int32, caps ...string) *runner {
	e.t.Helper()
	status, body := e.call(http.MethodPost, api.PathRegister, e.person(host), "", api.RegisterRequest{
		Organization: org, Name: name, Slots: slots, Capabilities: caps,
		Harnesses: []api.Harness{{Name: "claude", Subscription: "claude-" + org, Provider: "anthropic"}},
	})
	if status != http.StatusCreated {
		e.t.Fatalf("register %s: %d %s", name, status, body)
	}
	var res api.RegisterResponse
	if err := json.Unmarshal(body, &res); err != nil || res.Runner != name || res.Key == "" {
		e.t.Fatalf("register %s: %s", name, body)
	}
	return &runner{e: e, name: name, key: res.Key, host: host}
}

func (r *runner) post(path string, body any) (int, []byte) {
	r.e.t.Helper()
	return r.e.call(http.MethodPost, path, r.key, r.e.person(r.host), body)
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
}

func (r *runner) stream() *stream {
	r.e.t.Helper()
	ctx, cancel := context.WithCancel(r.e.ctx)
	r.e.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.e.srv.URL+api.PathPrefix+api.PathStream, nil)
	if err != nil {
		r.e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.key)
	req.Header.Set(api.HostTokenHeader, r.e.person(r.host))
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
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				return
			}
			s.msgs <- m
		}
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
	r := e.register(alice, bumblebee, "laptop", 1)
	gone := e.register(alice, bumblebee, "gone", 1)
	if status, body := e.call(http.MethodPost, api.PathDeregister, e.person(alice), "", api.DeregisterRequest{Organization: bumblebee, Runner: "gone"}); status != http.StatusOK {
		t.Fatalf("deregister: %d %s", status, body)
	}
	status := api.StatusReport{}
	tests := []struct {
		name, path, bearer, host string
		body                     any
		reason                   string
	}{
		{"an anonymous call", api.PathStatus, "", e.person(alice), status, "anonymous"},
		{"a wrong key", api.PathStatus, "d3Jvbmc", e.person(alice), status, "unknown_key"},
		{"a deregistered runner's key", api.PathStatus, gone.key, e.person(alice), status, "unknown_key"},
		{"another person's host token", api.PathStatus, r.key, e.person(bob), status, "host_mismatch"},
		{"no host token", api.PathStatus, r.key, "", status, "host_token_missing"},
		{"a host token of another issuer", api.PathStatus, r.key, authtest.NewIssuer().Person(alice, nil, start.Add(time.Hour)), status, "host_token_invalid"},
		{"a principal's token as host token", api.PathStatus, r.key, e.iss.Principal("bumblebee-principal", start.Add(time.Hour)), status, "host_token_invalid"},
		{"a person's token as runner key", api.PathStream, e.person(alice), e.person(alice), nil, "not_a_runner_key"},
		{"an anonymous registration", api.PathRegister, "", "", api.RegisterRequest{Organization: bumblebee, Name: "x"}, "anonymous"},
		{"an expired person's token", api.PathRegister, e.iss.Person(alice, nil, start.Add(-time.Second)), "", api.RegisterRequest{Organization: bumblebee, Name: "x"}, "token_expired"},
		{"the principal registering", api.PathRegister, e.iss.Principal("bumblebee-principal", start.Add(time.Hour)), "", registration(bumblebee, "x"), ""},
		{"a runner deregistering another", api.PathDeregister, r.key, e.person(alice), api.DeregisterRequest{Organization: bumblebee, Runner: "other"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := http.MethodPost
			if tt.path == api.PathStream {
				method = http.MethodGet
			}
			before := testutil.ToFloat64(e.m.Refusals.WithLabelValues(api.PathPrefix+tt.path, tt.reason))
			code, body := e.call(method, tt.path, tt.bearer, tt.host, tt.body)
			if code != http.StatusForbidden {
				t.Errorf("status = %d %s, want 403", code, body)
			}
			if tt.reason == "" {
				return
			}
			if after := testutil.ToFloat64(e.m.Refusals.WithLabelValues(api.PathPrefix+tt.path, tt.reason)); after != before+1 {
				t.Errorf("refusals{%s} = %v, want %v", tt.reason, after, before+1)
			}
		})
	}
}

func TestUnverifiableHostTokenGetsNoOffer(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, atlas, "worker", 1)
	r.ready(atlas)
	task := e.offer(atlas, "queued-task")

	// The claims name the registered host, but the signing key is unknown.
	unverifiable := authtest.NewIssuer().Person(alice, nil, start.Add(-time.Hour))
	e.srv.Client().Timeout = 5 * time.Second // Bound the read if the refused stream opens.
	status, body := e.call(http.MethodGet, api.PathStream, r.key, unverifiable, nil)
	var problem struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(body, &problem); err != nil || status != http.StatusForbidden || problem.Reason != api.ReasonHostTokenInvalid {
		t.Fatalf("refused stream = %d %s", status, body)
	}
	if v := e.task(atlas, task); v.State != v1alpha1.TaskQueued || v.Runner != "" {
		t.Fatalf("task placed with an unverifiable host token: %+v", v)
	}
	if m := r.stream().next(); m.Type != api.MessageOffer || m.Offer.Task != task {
		t.Fatalf("offer after host token renewal = %+v", m)
	}
}

func registration(org, name string) api.RegisterRequest {
	return api.RegisterRequest{Organization: org, Name: name, Slots: 1}
}

func TestAnotherOrganizationsTaskIsOutOfReach(t *testing.T) {
	e := newEnv(t)
	mine := e.register(alice, bumblebee, "laptop", 1)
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
	if status, _ := theirs.post(api.PathDeregister, api.DeregisterRequest{Organization: bumblebee, Runner: "laptop"}); status != http.StatusForbidden {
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
	r := e.register(alice, bumblebee, "laptop", 1)
	s := r.stream()
	// The stream's ping ticker and the coordinator's one timer, at the host
	// token's expiry.
	if n := e.clk.Waiters(); n != 2 {
		t.Errorf("an idle stream and coordinator wait on %d timers, want 2", n)
	}
	for range 3 {
		e.clk.Step(api.PingInterval)
		e.c.Settle()
		if m := s.next(); m.Type != api.MessagePing {
			t.Fatalf("message = %+v", m)
		}
	}
	if n := e.clk.Waiters(); n != 2 {
		t.Errorf("after pings: %d timers", n)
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
		Auth:        auth.NewAuthenticator(downVerifier{}, cfg, clk),
		Clock:       clk,
		Metrics:     metrics.New(prometheus.NewRegistry()),
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}).Mount(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	check := func(what string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+api.PathPrefix+api.PathRegister, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer a.b.c")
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
	r := e.register(alice, bumblebee, "laptop", 1, docker)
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
