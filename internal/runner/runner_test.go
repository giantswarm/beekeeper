package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor/fake"
	"github.com/giantswarm/beekeeper/internal/runner"
	"github.com/giantswarm/beekeeper/internal/runner/login/logintest"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	token        = "synthetic-token"
	task         = "test-task"
	organization = "example"
	runnerName   = "test"
	named        = organization + "/" + runnerName
)

func replace(t *testing.T, path string, data string) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func testConfig(t *testing.T, h http.HandlerFunc) runner.Config {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	cfg := runner.Config{
		ServerURL: srv.URL, Organization: organization, Name: runnerName,
		TokenFile: filepath.Join(dir, "token"), ReadingsFile: filepath.Join(dir, "readings"),
	}
	replace(t, cfg.TokenFile, token)
	replace(t, cfg.ReadingsFile, "pressure: {}")
	return cfg
}

func run(t *testing.T, h http.HandlerFunc) runner.Config {
	t.Helper()
	cfg := testConfig(t, h)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runner.Run(ctx, cfg, fake.New(time.Hour), slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return cfg
}

func next[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runner")
		var zero T
		return zero
	}
}

func hello(w http.ResponseWriter) {
	w.Header().Set("Content-Type", api.StreamContentType)
	_, _ = io.WriteString(w, "{\"type\":\"hello\",\"runner\":\"test\",\"heartbeatInterval\":\"200ms\",\"lease\":\"600ms\"}\n")
	w.(http.Flusher).Flush()
}

func TestObservationAndTokenReplacement(t *testing.T) {
	type status struct {
		token    string
		pressure v1alpha1.Pressure
	}
	statuses := make(chan status, 8)
	usage := make(chan api.UsageReport, 8)
	connected := make(chan struct{}, 1)
	cfg := run(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(api.RunnerHeader) != named {
			t.Errorf("%s = %q", api.RunnerHeader, r.Header.Get(api.RunnerHeader))
		}
		switch r.URL.Path {
		case api.PathPrefix + api.PathStream:
			hello(w)
			connected <- struct{}{}
			<-r.Context().Done()
		case api.PathPrefix + api.PathStatus:
			var v api.StatusReport
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
				t.Error(err)
			}
			statuses <- status{strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), v.Pressure}
		case api.PathPrefix + api.PathUsage:
			var v api.UsageReport
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
				t.Error(err)
			}
			usage <- v
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
	})
	_ = next(t, connected)
	if s := next(t, statuses); s.token != token || s.pressure.Busy {
		t.Fatal("initial pressure or token is wrong")
	}
	const sample = `usage:
- subscription: example
  weekly: 20
  weeklyResetsAt: "2026-12-03T10:00:00Z"
  observedAt: "2026-11-29T10:00:00Z"
`
	replace(t, cfg.ReadingsFile, "pressure: {busy: true}\n"+sample)
	if !next(t, statuses).pressure.Busy || next(t, usage).Weekly != 20 {
		t.Fatal("changed readings missing")
	}
	// The usage timestamp is unchanged. A change only to the pressure
	// timestamp must not cause another status report either.
	replace(t, cfg.ReadingsFile, "pressure: {busy: true, observedAt: '2026-11-29T10:01:00Z'}\n"+sample)
	const rotated = "rotated-token"
	replace(t, cfg.TokenFile, rotated)
	if s := next(t, statuses); s.token != rotated || !s.pressure.Busy {
		t.Fatal("token refresh lost pressure or used the old token")
	}
	select {
	case <-usage:
		t.Fatal("resent an unchanged provider reading")
	default:
	}
}

func TestReconnectPreservesSessionAndRetriesItsOutcome(t *testing.T) {
	var streams, accepts, terminal atomic.Int32
	running := make(chan struct{})
	finished := make(chan struct{})
	run(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case api.PathPrefix + api.PathStream:
			if streams.Add(1) == 1 {
				w.Header().Set("Content-Type", api.StreamContentType)
				_, _ = io.WriteString(w, "{\"type\":\"hello\",\"heartbeatInterval\":\"10s\",\"lease\":\"30s\"}\n")
				_ = json.NewEncoder(w).Encode(api.Message{Type: api.MessageOffer, Offer: &api.Offer{Task: task}})
				w.(http.Flusher).Flush()
				select {
				case <-running:
				case <-r.Context().Done():
				}
				return // one dropped stream, while the session keeps running
			}
			hello(w) // new leader advertises a shorter heartbeat interval
			_ = json.NewEncoder(w).Encode(api.Message{Type: api.MessageCancel, Task: task})
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case api.PathPrefix + api.PathAnswer:
			accepts.Add(1)
			_ = json.NewEncoder(w).Encode(api.AnswerResponse{Session: task + "-1"})
		case api.PathPrefix + api.PathSession:
			var v api.SessionReport
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
				t.Error(err)
				return
			}
			switch v.Phase {
			case v1alpha1.SessionRunning:
				select {
				case <-running:
				default:
					close(running)
				}
			case v1alpha1.SessionCanceled:
				switch terminal.Add(1) {
				case 1:
					w.WriteHeader(http.StatusServiceUnavailable)
				case 2:
					close(finished)
				}
			}
		}
	})
	_ = next(t, finished)
	if streams.Load() != 2 || accepts.Load() != 1 || terminal.Load() != 2 {
		t.Fatalf("streams %d, accepts %d, terminal attempts %d", streams.Load(), accepts.Load(), terminal.Load())
	}
}

func TestOnlyALostStreamWarns(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(http.ResponseWriter)
		want string
	}{
		// Beekeeper ends a stream within half an hour.
		"ended": {func(http.ResponseWriter) {}, `level=INFO msg="runner reconnecting" error="the server ended the stream"`},
		// A proxy's reset or a dropped connection cuts it short.
		"cut": {func(w http.ResponseWriter) {
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
		}, `level=WARN msg="runner reconnecting" error="unexpected EOF"`},
	} {
		t.Run(name, func(t *testing.T) {
			var streams atomic.Int32
			reconnected := make(chan struct{})
			cfg := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != api.PathPrefix+api.PathStream {
					return
				}
				hello(w)
				if streams.Add(1) == 1 {
					tc.end(w)
					return
				}
				close(reconnected)
				<-r.Context().Done()
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var logs bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- runner.Run(ctx, cfg, fake.New(time.Hour), slog.New(slog.NewTextHandler(&logs, nil)))
			}()
			next(t, reconnected)
			cancel()
			if err := next(t, done); err != nil {
				t.Fatal(err)
			}
			if s := logs.String(); !strings.Contains(s, tc.want) || strings.Count(s, "level=WARN") != strings.Count(tc.want, "level=WARN") {
				t.Fatalf("want one %s, got %s", tc.want, s)
			}
		})
	}
}

func TestTokenRefusalWaitsForRenewal(t *testing.T) {
	for _, reason := range []string{api.ReasonTokenInvalid, api.ReasonTokenExpired, api.ReasonNotRegistered} {
		t.Run(reason, func(t *testing.T) {
			var refusals atomic.Int32
			thirdRefusal := make(chan struct{})
			connected := make(chan struct{}, 1)
			const renewed = "renewed-token"
			cfg := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Header.Get("Authorization") {
				case "Bearer " + token:
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `{"reason":"`+reason+`"}`)
					if refusals.Add(1) == 3 {
						close(thirdRefusal)
					}
				case "Bearer " + renewed:
					if r.URL.Path == api.PathPrefix+api.PathStream {
						hello(w)
						connected <- struct{}{}
						<-r.Context().Done()
					}
				default:
					t.Error("unexpected token")
				}
			})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var logs bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- runner.Run(ctx, cfg, fake.New(time.Hour), slog.New(slog.NewTextHandler(&logs, nil)))
			}()

			next(t, thirdRefusal)
			// The third refusal would wait one second without the file notification.
			replace(t, cfg.TokenFile, renewed)
			select {
			case <-connected:
			case err := <-done:
				t.Fatalf("runner exited before reconnecting: %v", err)
			case <-time.After(750 * time.Millisecond):
				t.Fatal("renewing the token did not wake the runner")
			}
			cancel()
			if err := next(t, done); err != nil {
				t.Fatal(err)
			}
			if got := refusals.Load(); got != 3 {
				t.Fatalf("got %d refusals, want 3", got)
			}
			if s := logs.String(); strings.Count(s, "level=WARN") != 1 || !strings.Contains(s, reason) || !strings.Contains(s, cfg.TokenFile) {
				t.Fatalf("expected one warning naming the reason and token file, got %s", s)
			}
		})
	}
}

func TestTokenRefusalKeepsSessionWithinLease(t *testing.T) {
	var reports atomic.Int32
	accepted := make(chan struct{})
	run(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case api.PathPrefix + api.PathStream:
			w.Header().Set("Content-Type", api.StreamContentType)
			_, _ = io.WriteString(w, "{\"type\":\"hello\",\"heartbeatInterval\":\"100ms\",\"lease\":\"5s\"}\n")
			_ = json.NewEncoder(w).Encode(api.Message{Type: api.MessageOffer, Offer: &api.Offer{Task: task}})
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case api.PathPrefix + api.PathAnswer:
			_ = json.NewEncoder(w).Encode(api.AnswerResponse{Session: task + "-1"})
		case api.PathPrefix + api.PathSession:
			var v api.SessionReport
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil || v.Phase.Ended() {
				t.Errorf("session report %+v, %v", v, err)
				return
			}
			// The token expires for two reports, then is renewed.
			if reports.Add(1) <= 2 {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"reason":"token_expired"}`)
				return
			}
			select {
			case <-accepted:
			default:
				close(accepted)
			}
		}
	})
	_ = next(t, accepted)
}

func TestOtherForbiddenResponsesStopRunner(t *testing.T) {
	for _, body := range []string{`{"reason":"runner_mismatch"}`, `{"reason":"not_member"}`, `{"detail":"token_invalid"}`, "Forbidden"} {
		t.Run(body, func(t *testing.T) {
			cfg := testConfig(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, body)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := runner.Run(ctx, cfg, fake.New(time.Hour), slog.New(slog.DiscardHandler))
			if err == nil || !strings.Contains(err.Error(), "403 Forbidden") {
				t.Fatalf("Run returned %v, want the 403 error", err)
			}
		})
	}
}

func problem(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"detail":"refused","reason":"`+reason+`"}`)
}

func TestRegistersItsOfferAtStart(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var streams atomic.Int32
	registrations := make(chan api.RegisterRequest, 4)
	connected := make(chan struct{}, 1)
	cfg := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, strings.TrimPrefix(r.URL.Path, api.PathPrefix))
		mu.Unlock()
		switch r.URL.Path {
		case api.PathPrefix + api.PathRegister:
			var req api.RegisterRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			registrations <- req
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(api.RegisterResponse{Runner: req.Name, Created: true})
		case api.PathPrefix + api.PathStream:
			// The runner was deregistered since it registered.
			if streams.Add(1) == 1 {
				problem(w, http.StatusForbidden, api.ReasonNotRegistered)
				return
			}
			hello(w)
			connected <- struct{}{}
			<-r.Context().Done()
		}
	})
	cfg.Offer = &runner.Offer{Slots: 2, Capabilities: []string{"docker"}, Harnesses: []api.Harness{{Name: "claude", Subscription: "claude-work"}}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx, cfg, fake.New(time.Hour), slog.New(slog.DiscardHandler)) }()
	_ = next(t, connected)
	cancel()
	if err := next(t, done); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if req := next(t, registrations); req.Organization != organization || req.Name != runnerName || req.Slots != 2 ||
			len(req.Capabilities) != 1 || len(req.Harnesses) != 1 || req.ServiceAccount != "" {
			t.Fatalf("registration = %+v", req)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{api.PathRegister, api.PathStatus, api.PathStream, api.PathRegister, api.PathStatus, api.PathStream}
	if !slices.Equal(paths, want) {
		t.Fatalf("requests %v, want %v", paths, want)
	}
}

func TestWaitsForItsHostToBindIt(t *testing.T) {
	var registrations atomic.Int32
	connected := make(chan struct{}, 1)
	cfg := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case api.PathPrefix + api.PathRegister:
			// A cluster runner's ServiceAccount isn't bound to the runner yet.
			if registrations.Add(1) <= 2 {
				problem(w, http.StatusForbidden, api.ReasonNotRegistered)
				return
			}
			_ = json.NewEncoder(w).Encode(api.RegisterResponse{Runner: runnerName})
		case api.PathPrefix + api.PathStream:
			hello(w)
			connected <- struct{}{}
			<-r.Context().Done()
		}
	})
	cfg.Offer = &runner.Offer{Kind: v1alpha1.RunnerCluster, Slots: 1}
	ctx, cancel := context.WithCancel(t.Context())
	var logs bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx, cfg, fake.New(time.Hour), slog.New(slog.NewTextHandler(&logs, nil))) }()
	_ = next(t, connected)
	cancel()
	if err := next(t, done); err != nil {
		t.Fatal(err)
	}
	if n := registrations.Load(); n != 3 {
		t.Errorf("%d registrations, want 3", n)
	}
	if s := logs.String(); strings.Count(s, "level=WARN") != 1 || !strings.Contains(s, api.ReasonNotRegistered) {
		t.Errorf("expected one warning about the registration, got %s", s)
	}
}

func TestAFailedRefreshIsRetriedAndSaysHowToEndIt(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	connected := make(chan string, 1)
	cfg := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == api.PathPrefix+api.PathStream {
			hello(w)
			connected <- strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			<-r.Context().Done()
		}
	})
	l := issuer.Config(filepath.Join(filepath.Dir(cfg.ReadingsFile), "login.json"))
	cfg.TokenFile, cfg.Login = "", &l
	issuer.SetLifetime(time.Minute)
	issuer.Login(l)
	issuer.Fail(true)

	ctx, cancel := context.WithCancel(t.Context())
	var logs bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx, cfg, fake.New(time.Hour), slog.New(slog.NewTextHandler(&logs, nil))) }()
	for deadline := time.Now().Add(5 * time.Second); issuer.Failed() < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the runner did not try to refresh the login")
		}
	}
	// The runner backs off, and retries without a new login.
	issuer.Fail(false)
	select {
	case bearer := <-connected:
		if bearer != issuer.IDToken() {
			t.Error("the runner did not present the refreshed ID token")
		}
	case err := <-done:
		t.Fatalf("runner exited before reconnecting: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("the runner did not retry the refresh")
	}
	cancel()
	if err := next(t, done); err != nil {
		t.Fatal(err)
	}
	if n := issuer.Failed(); n > 3 {
		t.Errorf("%d failed refreshes in about a second: the runner didn't back off", n)
	}
	if s := logs.String(); strings.Count(s, "level=WARN") != 1 || !strings.Contains(s, "refreshing the host's login failed") || !strings.Contains(s, "beekeeper runner login --config") {
		t.Fatalf("expected one warning that says how to end it, got %s", s)
	}
}

func TestALapsedLoginWaitsForANewLogin(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	connected := make(chan string, 1)
	cfg := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == api.PathPrefix+api.PathStream {
			hello(w)
			connected <- strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			<-r.Context().Done()
		}
	})
	l := issuer.Config(filepath.Join(filepath.Dir(cfg.ReadingsFile), "login.json"))
	cfg.TokenFile, cfg.Login = "", &l
	issuer.SetLifetime(time.Minute)
	issuer.Login(l)
	issuer.Refuse(true)

	ctx, cancel := context.WithCancel(t.Context())
	var logs bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx, cfg, fake.New(time.Hour), slog.New(slog.NewTextHandler(&logs, nil))) }()
	for deadline := time.Now().Add(5 * time.Second); issuer.Refused() < 3; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the runner did not try to refresh the login")
		}
	}
	// The third refusal would wait one second without the new login.
	issuer.Refuse(false)
	issuer.SetLifetime(time.Hour)
	issuer.Login(l)
	select {
	case bearer := <-connected:
		if bearer != issuer.IDToken() {
			t.Error("the runner did not present the new login's ID token")
		}
	case err := <-done:
		t.Fatalf("runner exited before reconnecting: %v", err)
	case <-time.After(750 * time.Millisecond):
		t.Fatal("the new login did not wake the runner")
	}
	cancel()
	if err := next(t, done); err != nil {
		t.Fatal(err)
	}
	if s := logs.String(); strings.Count(s, "level=WARN") != 1 || !strings.Contains(s, "beekeeper runner login --config") {
		t.Fatalf("expected one warning to log in, got %s", s)
	}
}
