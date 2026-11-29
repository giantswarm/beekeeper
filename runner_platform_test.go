package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	pb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"google.golang.org/grpc"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/internal/runner"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

type completingEdge struct {
	pb.UnimplementedA2AServiceServer
	subscribed chan struct{}
	finish     chan struct{}
}

func (e *completingEdge) SubscribeToTask(req *pb.SubscribeToTaskRequest, stream grpc.ServerStreamingServer[pb.StreamResponse]) error {
	if req.GetId() != "turn" || req.GetTenant() != "org-example/builder" {
		return fmt.Errorf("unexpected subscription to %s/%s", req.GetTenant(), req.GetId())
	}
	select {
	case e.subscribed <- struct{}{}:
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
	select {
	case <-e.finish:
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
	return stream.Send(&pb.StreamResponse{Payload: &pb.StreamResponse_StatusUpdate{StatusUpdate: &pb.TaskStatusUpdateEvent{
		TaskId: req.Id, ContextId: "session", Status: &pb.TaskStatus{State: pb.TaskState_TASK_STATE_COMPLETED,
			Message: &pb.Message{Parts: []*pb.Part{{Content: &pb.Part_Text{Text: "finished"}}}}},
	}}})
}

func TestPlatformExecutorFactory(t *testing.T) {
	// SetFallbackRoots is process-global. A child lets both production
	// transports verify the fixture CA without affecting other tests.
	const configEnv = "BEEKEEPER_TEST_PLATFORM_CONFIG"
	if path := os.Getenv(configEnv); path != "" {
		ca, err := os.ReadFile(filepath.Join(filepath.Dir(path), "ca.pem")) // #nosec G304 -- fixture generated below.
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(ca) {
			t.Fatal("invalid fixture CA")
		}
		x509.SetFallbackRoots(roots)
		if code := runRunner([]string{"--executor", "platform", "--config", path}, os.Stderr); code != 0 {
			t.Fatalf("platform runner exited with code %d", code)
		}
		return
	}
	for _, access := range []executor.GitAccess{executor.GitNone, executor.GitWrite} {
		t.Run(string(access), func(t *testing.T) {
			platformFactoryOffer(t, configEnv, access)
		})
	}
}

// read is refused before the factory dials any service: the services below do
// not resolve.
func TestPlatformExecutorFactoryRefusesGitRead(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "service.token")
	path := filepath.Join(dir, "runner.yaml")
	config := fmt.Sprintf(`serverURL: https://beekeeper.example.org
keyFile: key
hostTokenFile: host.token
readingsFile: readings.yaml
git: {access: read}
executorConfig:
  organization: example
  stateDir: %q
  profiles:
    - {harness: codex, subscription: work, provider: openai, agent: builder, workspace: source}
  agentManager: {url: "https://agent-manager.invalid", tokenFile: %q}
  workspaceManager: {url: "https://workspace-manager.invalid", tokenFile: %q}
  a2a: {url: "https://a2a.invalid", tokenFile: %q}
`, filepath.Join(dir, "state"), token, token, token)
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := runner.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	e, err := executorFactories["platform"](cfg)
	if err == nil || !strings.Contains(err.Error(), "git access read is not supported by the platform executor") {
		t.Fatalf("platform factory under read: %T, %v", e, err)
	}
}

// The first runner receives the only offer. After SIGTERM a fresh runner
// reads the same state directory and reports the original turn's outcome.
func platformFactoryOffer(t *testing.T, configEnv string, access executor.GitAccess) {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, contents []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, contents, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	granted := access == executor.GitWrite
	var answered string
	if granted {
		answered = `"workspace":"org-example/source",`
	}
	var authorizations atomic.Int32
	starts := make(chan map[string]any, 4)
	mux := http.NewServeMux()
	for tool, handler := range map[string]server.ToolHandlerFunc{
		"authorize_workspace": func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			authorizations.Add(1)
			return mcp.NewToolResultText(`{"outcome":"granted","workspace":"source","grant":"test"}`), nil
		},
		"start_session": func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			starts <- req.GetArguments()
			return mcp.NewToolResultText(`{"organization":"example",` + answered + `"session":{"id":"session","agent":{"namespace":"org-example","name":"builder"}},"turn":{"task":{"id":"turn","contextId":"session","status":{"state":"TASK_STATE_WORKING"}}}}`), nil
		},
	} {
		manager := server.NewMCPServer(tool, "1")
		manager.AddTool(mcp.NewTool(tool), handler)
		mux.Handle("/"+tool, server.NewStreamableHTTPServer(manager))
	}
	edge := grpc.NewServer()
	turn := &completingEdge{subscribed: make(chan struct{}), finish: make(chan struct{})}
	pb.RegisterA2AServiceServer(edge, turn)
	t.Cleanup(edge.Stop)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service := r.URL.Path[1:]
		var handler http.Handler = mux
		if r.ProtoMajor == 2 && r.Header.Get("Content-Type") == "application/grpc" {
			service, handler = "a2a", edge
		}
		if r.Header.Get("Authorization") != "Bearer fixture-"+service {
			http.Error(w, "wrong service credential", http.StatusForbidden)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	write("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	var streams, answers atomic.Int32
	outcomes := make(chan runnerapi.SessionReport, 1)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case runnerapi.PathPrefix + runnerapi.PathStream:
			w.Header().Set("Content-Type", runnerapi.StreamContentType)
			_, _ = fmt.Fprintln(w, `{"type":"hello","runner":"test","heartbeatInterval":"1s","lease":"3s"}`)
			if streams.Add(1) == 1 {
				offer := runnerapi.Offer{Task: "task", Harness: "codex", Subscription: "work", Provider: "openai"}
				_ = json.NewEncoder(w).Encode(runnerapi.Message{Type: runnerapi.MessageOffer, Offer: &offer})
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case runnerapi.PathPrefix + runnerapi.PathAnswer:
			answers.Add(1)
			_ = json.NewEncoder(w).Encode(runnerapi.AnswerResponse{Session: "task-1"})
		case runnerapi.PathPrefix + runnerapi.PathSession:
			var report runnerapi.SessionReport
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				t.Error(err)
			} else if report.Phase.Ended() {
				outcomes <- report
			}
		case runnerapi.PathPrefix + runnerapi.PathStatus:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(coord.Close)
	write("runner.key", []byte("fixture-runner"))
	write("host.token", []byte("fixture-host"))
	write("readings.yaml", []byte("pressure: {}"))
	path := write("runner.yaml", fmt.Appendf(nil, `serverURL: %q
keyFile: runner.key
hostTokenFile: host.token
readingsFile: readings.yaml
git: {access: %s}
executorConfig:
  organization: example
  stateDir: %q
  profiles:
    - {harness: codex, subscription: work, provider: openai, agent: builder, workspace: source}
  agentManager: {url: %q, tokenFile: %q}
  workspaceManager: {url: %q, tokenFile: %q}
  a2a: {url: %q, tokenFile: %q}
`,
		coord.URL, access, filepath.Join(dir, "state"), srv.URL+"/start_session", write("agent.token", []byte("fixture-start_session")),
		srv.URL+"/authorize_workspace", write("workspace.token", []byte("fixture-authorize_workspace")),
		srv.URL, write("a2a.token", []byte("fixture-a2a"))))
	for attempt := range 2 {
		stop := startPlatformRunner(t, configEnv, path)
		select {
		case <-turn.subscribed:
		case <-time.After(10 * time.Second):
			t.Fatal("runner did not subscribe to the turn")
		}
		if attempt == 1 {
			close(turn.finish)
			select {
			case r := <-outcomes:
				if r.Task != "task" || r.Phase != api.SessionSucceeded || r.Result == nil || r.Result.Summary != "finished" {
					t.Fatalf("terminal report = %+v", r)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("restarted runner did not deliver the outcome")
			}
		}
		stop()
	}
	if streams.Load() != 2 || answers.Load() != 1 || len(starts) != 1 {
		t.Fatalf("streams %d, answers %d, starts %d", streams.Load(), answers.Load(), len(starts))
	}
	args := <-starts
	grant, hasGrant := args["workspaceGrant"]
	if granted && (grant != "test" || args["noWorkspace"] != nil || authorizations.Load() != 1) ||
		!granted && (hasGrant || args["noWorkspace"] != true || authorizations.Load() != 0) {
		t.Fatalf("start_session: grant %v, noWorkspace %v, authorizations %d", hasGrant, args["noWorkspace"], authorizations.Load())
	}
}

func startPlatformRunner(t *testing.T, configEnv, path string) func() {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestPlatformExecutorFactory$", "-test.timeout=30s") // #nosec G204 -- this test binary.
	cmd.Env = append(os.Environ(), configEnv+"="+path, "GODEBUG="+os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		defer cancel()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if err := cmd.Wait(); err != nil {
			t.Errorf("platform runner: %v\n%s", err, &output)
		}
	})
	t.Cleanup(stop)
	return stop
}
