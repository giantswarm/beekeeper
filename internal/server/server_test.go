package server

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth/authtest"
	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/internal/store"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// Each replica runs a real manager and HTTP listeners. The fake resource client
// and fake informers back the coordinator, and a shared client-go client backs
// both Lease locks.
type replica struct {
	manager.Manager
	resources client.Client
	informers cache.Cache
	urls      map[string]string
	stop      context.CancelFunc
	done      chan struct{}
	err       error // set before done closes
}

func (r *replica) GetClient() client.Client    { return r.resources }
func (r *replica) GetAPIReader() client.Reader { return r.resources }
func (r *replica) GetCache() cache.Cache       { return r.informers }
func (r *replica) Add(service manager.Runnable) error {
	if srv, ok := service.(*manager.Server); ok {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		srv.Listener = ln
		r.urls[srv.Server.Addr] = "http://" + ln.Addr().String()
	}
	return r.Manager.Add(service)
}

func replicaLock(id string, election config.LeaderElection, leases *kubefake.Clientset) *resourcelock.LeaseLock {
	return &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: election.Namespace, Name: election.Name},
		Client:     leases.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: id},
	}
}

func startReplica(t *testing.T, cfg *config.Config, lock *resourcelock.LeaseLock, resources client.Client, clk clock.WithTickerAndDelayedExecution, renewDeadline time.Duration) *replica {
	t.Helper()
	lease := &fencedLease{Interface: lock, clock: clk, renewDeadline: renewDeadline}
	opts, err := managerOptions(cfg, lease)
	if err != nil {
		t.Fatal(err)
	}
	opts.LeaseDuration = ptr.To(2 * renewDeadline)
	opts.RetryPeriod = ptr.To(100 * time.Millisecond)
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://unused.invalid"}, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	r := &replica{
		Manager: mgr, resources: resources, informers: &informertest.FakeInformers{Scheme: resources.Scheme()},
		urls: map[string]string{}, stop: cancel, done: make(chan struct{}),
	}
	if err := addServices(ctx, r, cfg, lease, clk, slog.New(slog.DiscardHandler), prometheus.NewRegistry()); err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		defer close(r.done)
		r.err = mgr.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		r.awaitExit(t)
	})
	return r
}

func (r *replica) awaitExit(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		t.Fatal("manager did not exit")
	}
}

// Keep speculative idle connections out of the handoff measurement. A TCP
// connection opened without a request can consume the full HTTP drain timeout.
var replicaHTTP = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

func expectStatus(t *testing.T, url string, status int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := wait.PollUntilContextCancel(ctx, 20*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false, err
		}
		resp, err := replicaHTTP.Do(req)
		if err != nil {
			return false, nil
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode == status, nil
	})
	if err != nil {
		t.Fatalf("waiting for %s to return %d: %v", url, status, err)
	}
}

func TestLeaseHandoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const (
		electionNS   = "election"
		electionName = "runner-coordinator"
		orgNS        = "org-example"
		alice        = "alice@example.org"
		members      = "runner-hosts"
		ready        = "/readyz"
	)
	var issuerReads atomic.Int32
	iss := authtest.NewIssuer()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		issuerReads.Add(1)
		_, _ = w.Write(iss.Discovery(iss.URL + "/keys"))
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		issuerReads.Add(1)
		_, _ = w.Write(iss.JWKS())
	})
	dex := httptest.NewTLSServer(mux)
	t.Cleanup(dex.Close)
	iss.URL = dex.URL
	ca := filepath.Join(t.TempDir(), "dex.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: dex.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
installation: test
oidc: {issuerURL: %q, audience: beekeeper, caFile: %q}
organizations:
  - {name: example, namespace: org-example, principal: {clientID: example-principal}}
leaderElection: {namespace: election, name: runner-coordinator}
`, dex.URL, ca)))
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := store.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	load := make(chan struct{})
	resources := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.Runner{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				select {
				case <-load:
				case <-ctx.Done():
					return ctx.Err()
				}
				return c.List(ctx, list, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if sar, ok := obj.(*authorizationv1.SubjectAccessReview); ok {
					attrs := authorizationv1.ResourceAttributes{Namespace: orgNS, Group: cfg.HostAccess.Group, Resource: cfg.HostAccess.Resource, Verb: cfg.HostAccess.Verb}
					sar.Status.Allowed = sar.Spec.User == alice && slices.Equal(sar.Spec.Groups, []string{members}) &&
						sar.Spec.ResourceAttributes != nil && *sar.Spec.ResourceAttributes == attrs
					return nil
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	leases := kubefake.NewSimpleClientset()
	var loseLease atomic.Bool
	leases.PrependReactor("update", "leases", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		if loseLease.Load() {
			return true, nil, errors.New("lease renewal unavailable")
		}
		return false, nil, nil
	})
	holder := func(want string) {
		t.Helper()
		l, err := leases.CoordinationV1().Leases(electionNS).Get(t.Context(), electionName, metav1.GetOptions{})
		if err != nil || ptr.Deref(l.Spec.HolderIdentity, "") != want {
			t.Fatalf("want Lease held by %s, got %v, %v", want, l, err)
		}
	}

	clk := clocktesting.NewFakeClock(time.Now())
	first := startReplica(t, cfg, replicaLock("first", cfg.LeaderElection, leases), resources, clk, 10*time.Second)
	api := first.urls[cfg.Listen.API]
	select {
	case <-first.Elected():
	case <-time.After(10 * time.Second):
		t.Fatal("first replica did not acquire the Lease")
	}
	holder("first")
	expectStatus(t, api+ready, http.StatusServiceUnavailable)
	close(load)
	expectStatus(t, api+ready, http.StatusOK)
	second := startReplica(t, cfg, replicaLock("second", cfg.LeaderElection, leases), resources, clock.RealClock{}, time.Second)
	standby := second.urls[cfg.Listen.API]
	expectStatus(t, standby+"/healthz", http.StatusOK)
	expectStatus(t, standby+ready, http.StatusServiceUnavailable)
	expectStatus(t, second.urls[cfg.Listen.Metrics]+"/metrics", http.StatusOK)
	expectStatus(t, standby+runnerapi.PathPrefix+runnerapi.PathStream, http.StatusServiceUnavailable)

	register := func(who string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+runnerapi.PathPrefix+runnerapi.PathRegister,
			strings.NewReader(`{"organization":"example","name":"laptop","slots":1}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+iss.Person(who, []string{members}, time.Now().Add(time.Hour)))
		resp, err := replicaHTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != want {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("register %s: %s: %s", who, resp.Status, body)
		}
		var registration runnerapi.RegisterResponse
		if want == http.StatusCreated {
			if err := json.NewDecoder(resp.Body).Decode(&registration); err != nil || !registration.Created {
				t.Fatalf("expected a new registration, decode error %v", err)
			}
		}
	}
	register("bob@example.org", http.StatusForbidden)
	register(alice, http.StatusCreated)
	t.Run("MCP lists the runner using the same issuer and keys", func(t *testing.T) {
		before := issuerReads.Load()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_runners","arguments":{}}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+iss.Principal("example-principal", time.Now().Add(time.Hour)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var wire struct {
			Result struct{ StructuredContent coordinator.RunnerList }
		}
		if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
			t.Fatal(err)
		}
		list := wire.Result.StructuredContent
		if resp.StatusCode != http.StatusOK || list.Count != 1 || len(list.Runners) != 1 || list.Runners[0].Host != alice {
			t.Fatalf("list_runners: HTTP %d, list %+v", resp.StatusCode, list)
		}
		if after := issuerReads.Load(); after != before {
			t.Errorf("MCP made %d additional discovery/key requests after registration", after-before)
		}
	})

	stream := func(t *testing.T, base string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+runnerapi.PathPrefix+runnerapi.PathStream, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+iss.Person(alice, []string{members}, time.Now().Add(time.Hour)))
		req.Header.Set(runnerapi.RunnerHeader, "example/laptop")
		resp, err := replicaHTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		var hello runnerapi.Message
		if err := json.NewDecoder(resp.Body).Decode(&hello); err != nil || resp.StatusCode != http.StatusOK || hello.Type != runnerapi.MessageHello {
			t.Fatalf("open stream: %s, hello %v, %v", resp.Status, hello.Type, err)
		}
		return resp
	}
	t.Run("stalled leader", func(t *testing.T) {
		old := stream(t, api)
		loseLease.Store(true)
		defer loseLease.Store(false)
		// Wake the stream's ping with the manager still elected and no
		// successful renewal since the pause.
		clk.Step(runnerapi.PingInterval)
		for _, path := range []string{ready, runnerapi.PathPrefix + runnerapi.PathStream} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := replicaHTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("stalled leader on %s: %s", path, resp.Status)
			}
			if path != ready && resp.Header.Get("Retry-After") == "" {
				t.Error("fenced runner API response missing Retry-After")
			}
		}
		if b, err := io.ReadAll(old.Body); err != nil || len(b) != 0 {
			t.Fatalf("stale stream after hello: %q, %v", b, err)
		}
		// The stream's deferred Disconnect attempted to patch Connected to
		// false before the handler returned. The store must refuse that write.
		var runner v1alpha1.Runner
		if err := resources.Get(t.Context(), client.ObjectKey{Namespace: orgNS, Name: "laptop"}, &runner); err != nil {
			t.Fatal(err)
		}
		if !runner.Status.Connected {
			t.Fatal("stale coordinator wrote the runner's disconnected status")
		}
	})
	expectStatus(t, api+ready, http.StatusOK)
	old := stream(t, api)
	stopping := time.Now()
	first.stop()
	first.awaitExit(t)
	if first.err != nil {
		t.Fatalf("leader shutdown: %v", first.err)
	}
	if b, err := io.ReadAll(old.Body); err != nil || len(b) != 0 {
		t.Fatalf("old stream didn't end at handoff: %q, %v", b, err)
	}
	expectStatus(t, standby+ready, http.StatusOK)
	elapsed := time.Since(stopping)
	t.Logf("successor ready %s after cancellation", elapsed)
	if elapsed >= time.Second {
		t.Errorf("graceful handoff took %s, want under 1s", elapsed)
	}
	holder("second")
	stream(t, standby)

	loseLease.Store(true)
	second.awaitExit(t)
	if second.err == nil || !strings.Contains(second.err.Error(), "leader election lost") {
		t.Fatalf("lost Lease: %v", second.err)
	}
}

// unregistering registers into a shared registry and removes each collector
// when the test ends, so the test can repeat in one process.
type unregistering struct {
	ctrlmetrics.RegistererGatherer
	t *testing.T
}

func (r unregistering) Register(c prometheus.Collector) error {
	if err := r.RegistererGatherer.Register(c); err != nil {
		return err
	}
	r.t.Cleanup(func() { r.Unregister(c) })
	return nil
}

func (r unregistering) MustRegister(cs ...prometheus.Collector) {
	for _, c := range cs {
		if err := r.Register(c); err != nil {
			panic(err)
		}
	}
}

// Run registers into controller-runtime's registry, which already holds its
// own Go and process collectors.
func TestAddServicesOnControllerRuntimeRegistry(t *testing.T) {
	cfg, err := config.Parse([]byte(`
installation: test
oidc: {issuerURL: "https://issuer.invalid", audience: beekeeper}
organizations:
  - {name: example, namespace: org-example, principal: {clientID: example-principal}}
leaderElection: {namespace: election, name: runner-coordinator}
`))
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.RealClock{}
	lease := &fencedLease{clock: clk, renewDeadline: 10 * time.Second}
	opts, err := managerOptions(cfg, lease)
	if err != nil {
		t.Fatal(err)
	}
	opts.LeaderElection = false
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://unused.invalid"}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := addServices(t.Context(), mgr, cfg, lease, clk, slog.New(slog.DiscardHandler), unregistering{ctrlmetrics.Registry, t}); err != nil {
		t.Fatalf("addServices on controller-runtime's registry: %v", err)
	}
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "go_goroutines" {
			return
		}
	}
	t.Fatal("controller-runtime's registry serves no Go metrics")
}
