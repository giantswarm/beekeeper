package runnerapi_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor/fake"
	process "github.com/giantswarm/beekeeper/internal/runner"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// Run the same runner used by the command against the real handler and
// coordinator. Only the Kubernetes store, identity provider and clock are
// fixtures. The process itself sends every answer, reading and heartbeat.
func (r *runner) startProcess(duration time.Duration) func() {
	t := r.e.t
	t.Helper()
	dir := t.TempDir()
	cfg := process.Config{
		ServerURL: r.e.srv.URL, KeyFile: filepath.Join(dir, "key"),
		HostTokenFile: filepath.Join(dir, "host"), ReadingsFile: filepath.Join(dir, "readings"),
	}
	input, err := json.Marshal(process.Readings{
		Pressure: &v1alpha1.Pressure{Load: 0.2},
		Usage: []api.UsageReport{{Subscription: "claude-" + bumblebee, Weekly: 10, ShortWindow: 5,
			WeeklyResetsAt: start.Add(84 * time.Hour), ObservedAt: r.e.clk.Now()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string][]byte{cfg.KeyFile: []byte(r.key), cfg.HostTokenFile: []byte(r.e.person(r.host)), cfg.ReadingsFile: input} {
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- process.Run(ctx, cfg, fake.New(duration), slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	shutdown := sync.OnceFunc(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("runner stopped: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("runner did not exit")
		}
	})
	t.Cleanup(shutdown)
	return shutdown
}

func await(t *testing.T, desc string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRunnerProcessPlacesWaitingDockerTask(t *testing.T) {
	e := newEnv(t)
	e.register(alice, bumblebee, "busy", 1, docker).startProcess(time.Hour)
	first := e.offer(bumblebee, "first", docker)
	await(t, "first slot in use", func() bool { return e.task(bumblebee, first).State == v1alpha1.TaskRunning })
	task := e.offer(bumblebee, "second", docker)
	if v := e.task(bumblebee, task); v.State != v1alpha1.TaskQueued || v.Reason != "no free slot with docker: busy 1/1" {
		t.Fatalf("waiting task = %+v", v)
	}
	e.register(bob, bumblebee, "roomy", 1, docker).startProcess(10 * time.Millisecond)
	await(t, "successful fake session", func() bool { return e.task(bumblebee, task).State == v1alpha1.TaskSucceeded })
	v := e.task(bumblebee, task)
	if v.Runner != "roomy" || v.Host != bob || v.Result == nil || v.Result.Summary == "" {
		t.Fatalf("finished task = %+v", v)
	}
	if _, err := e.c.Cancel(e.ctx, principal(bumblebee), first, "release the slot"); err != nil {
		t.Fatal(err)
	}
	await(t, "executor to confirm cancellation", func() bool { return e.task(bumblebee, first).State == v1alpha1.TaskCanceled })
}

func TestKilledRunnerProcessLosesTaskAtLease(t *testing.T) {
	const lease = 3 * time.Second
	e := newEnvConfig(t, testConfig+"\nleases: {heartbeat: 3s}\n")
	kill := e.register(alice, bumblebee, "laptop", 1, docker).startProcess(time.Hour)
	task := e.offer(bumblebee, "long", docker)
	await(t, "running session", func() bool { return e.task(bumblebee, task).State == v1alpha1.TaskRunning })

	// Advance the coordinator clock between actual runner heartbeats. The
	// fake executor reports no progress after its initial Running report.
	for range 2 {
		e.clk.Step(2 * time.Second)
		e.c.Settle()
		await(t, "runner heartbeat", func() bool {
			v := e.task(bumblebee, task)
			return v.State == v1alpha1.TaskRunning && v.HeartbeatAge != nil && *v.HeartbeatAge == 0
		})
	}
	kill() // closes the stream and all workers without a terminal report
	e.clk.Step(lease - time.Nanosecond)
	e.c.Settle()
	if v := e.task(bumblebee, task); v.State != v1alpha1.TaskRunning {
		t.Fatalf("before expiry = %+v", v)
	}
	e.clk.Step(time.Nanosecond)
	e.c.Settle()
	if v := e.task(bumblebee, task); v.State != v1alpha1.TaskLost || v.Reason != "no heartbeat for 3s" {
		t.Fatalf("at expiry = %+v", v)
	}
}
