package runner_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor/fake"
	"github.com/giantswarm/beekeeper/internal/runner"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	token = "synthetic-host-token"
	key   = "synthetic-runner-key"
	task  = "test-task"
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

func run(t *testing.T, h http.HandlerFunc) runner.Config {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	cfg := runner.Config{ServerURL: srv.URL, KeyFile: filepath.Join(dir, "key"), HostTokenFile: filepath.Join(dir, "token"), ReadingsFile: filepath.Join(dir, "readings")}
	replace(t, cfg.KeyFile, key)
	replace(t, cfg.HostTokenFile, token)
	replace(t, cfg.ReadingsFile, "pressure: {}")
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
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("missing runner key")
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
			statuses <- status{r.Header.Get(api.HostTokenHeader), v.Pressure}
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
		t.Fatal("initial pressure or host token is wrong")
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
	const rotated = "rotated-host-token"
	replace(t, cfg.HostTokenFile, rotated)
	if s := next(t, statuses); s.token != rotated || !s.pressure.Busy {
		t.Fatal("host refresh lost pressure or used the old token")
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
