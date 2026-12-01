package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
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
	cancels    atomic.Int32
}

func (e *completingEdge) CancelTask(_ context.Context, req *pb.CancelTaskRequest) (*pb.Task, error) {
	if req.GetId() != "turn" || req.GetTenant() != "org-example/builder" {
		return nil, fmt.Errorf("unexpected cancellation of %s/%s", req.GetTenant(), req.GetId())
	}
	e.cancels.Add(1)
	return &pb.Task{Id: req.Id, ContextId: "session", Status: &pb.TaskStatus{State: pb.TaskState_TASK_STATE_CANCELED}}, nil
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

// platformConfigEnv names the configuration of the runner that
// startPlatformRunner starts in a child of this test binary.
const platformConfigEnv = "BEEKEEPER_TEST_PLATFORM_CONFIG"

// platformOffer matches the profile writePlatformConfig configures.
var platformOffer = runnerapi.Offer{Task: "task", Harness: "codex", Subscription: "work", Provider: "openai"}

func TestPlatformExecutorFactory(t *testing.T) {
	// SetFallbackRoots is process-global. A child lets both production
	// transports verify the fixture CA without affecting other tests.
	if path := os.Getenv(platformConfigEnv); path != "" {
		ca, err := os.ReadFile(filepath.Join(filepath.Dir(path), "ca.pem")) // #nosec G304 -- fixture generated below.
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(ca) {
			t.Fatal("invalid fixture CA")
		}
		x509.SetFallbackRoots(roots)
		if code := runRunner([]string{"--executor", "platform", "--config", path}, os.Stdout, os.Stderr); code != 0 {
			t.Fatalf("platform runner exited with code %d", code)
		}
		return
	}
	// Under none, workspace is the workspaceManager setting: omitted, an
	// endpoint that refuses every connection, or a literal YAML value. Under
	// write the fixture configures its own workspace-manager.
	for _, tc := range []struct {
		name      string
		access    executor.GitAccess
		workspace string
	}{
		{"none-omitted", executor.GitNone, ""},
		{"none-unavailable", executor.GitNone, "unavailable"},
		{"none-invalid", executor.GitNone, "{unknownSetting: true}"},
		{"write", executor.GitWrite, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platformFactoryOffer(t, tc.access, tc.workspace)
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
organization: example
name: laptop
tokenFile: beekeeper.token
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

func TestPlatformExecutorFactoryRequiresWorkspaceManagerForWrite(t *testing.T) {
	for _, tc := range []struct{ name, settings, want string }{
		{"omitted", "", "workspace-manager settings are required"},
		{"unknown field", `, "workspaceManager": {"typo": true}`, "unknown field"},
		{"invalid URL", `, "workspaceManager": {"url": "http://workspace-manager.invalid"}`, "HTTPS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := runner.Config{
				Git:            runner.Git{Access: executor.GitWrite},
				ExecutorConfig: json.RawMessage(fmt.Sprintf(`{"stateDir": %q%s}`, t.TempDir(), tc.settings)),
			}
			if _, err := executorFactories["platform"](cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("factory error = %v, want %q", err, tc.want)
			}
		})
	}
}

// The first runner receives the only offer. After SIGTERM a fresh runner
// reads the same state directory and reports the original turn's outcome.
// No runner contacts workspace-manager at startup or on recovery. Under none
// nothing ever does; under write the first turn requests the only grant.
func platformFactoryOffer(t *testing.T, access executor.GitAccess, workspace string) {
	t.Helper()
	dir := t.TempDir()
	write := fixtureWriter(t, dir)
	granted := access == executor.GitWrite
	var answered string
	if granted {
		answered = `"workspace":"org-example/source",`
	}
	var authorizations, workspaceRequests atomic.Int32
	starts := make(chan map[string]any, 4)
	turn := &completingEdge{subscribed: make(chan struct{}), finish: make(chan struct{})}
	srv := platformServices(t, write, map[string]server.ToolHandlerFunc{
		"authorize_workspace": func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			authorizations.Add(1)
			return mcp.NewToolResultText(`{"outcome":"granted","workspace":"source","grant":"test"}`), nil
		},
		"start_session": startSessionTool(starts, answered),
	}, turn, func(service string) {
		if service == "authorize_workspace" {
			workspaceRequests.Add(1)
		}
	})
	wantLogs := 0
	if !granted && workspace != "" {
		wantLogs = 1
	}
	profileWorkspace := ""
	if granted {
		workspace = fmt.Sprintf("{url: %q, tokenFile: %q}", srv.URL+"/authorize_workspace", write("workspace.token", []byte("fixture-authorize_workspace")))
		profileWorkspace = ", workspace: source"
	} else if workspace == "unavailable" {
		// Refuse every connection and count dial attempts, including ones
		// that a client might ignore before issuing a tool call.
		unavailable := httptest.NewUnstartedServer(nil)
		unavailable.Config.ConnState = func(c net.Conn, state http.ConnState) {
			if state == http.StateNew {
				workspaceRequests.Add(1)
				_ = c.Close()
			}
		}
		unavailable.StartTLS()
		t.Cleanup(unavailable.Close)
		workspace = fmt.Sprintf("{url: %q, tokenFile: %q}", unavailable.URL, write("workspace.token", []byte("fixture-unavailable")))
	}
	if workspace != "" {
		workspace = "  workspaceManager: " + workspace + "\n"
	}
	var streams, answers atomic.Int32
	outcomes := make(chan runnerapi.SessionReport, 1)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case runnerapi.PathPrefix + runnerapi.PathStream:
			w.Header().Set("Content-Type", runnerapi.StreamContentType)
			_, _ = fmt.Fprintln(w, `{"type":"hello","runner":"test","heartbeatInterval":"1s","lease":"3s"}`)
			if streams.Add(1) == 1 {
				// The runner connects once its executor factory returned.
				if got := workspaceRequests.Load(); got != 0 {
					t.Errorf("factory sent %d requests to workspace-manager before the first offer", got)
				}
				_ = json.NewEncoder(w).Encode(runnerapi.Message{Type: runnerapi.MessageOffer, Offer: &platformOffer})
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
	path := writePlatformConfig(write, dir, coord.URL, srv.URL, access, profileWorkspace, workspace)
	for attempt := range 2 {
		requests := workspaceRequests.Load()
		stop := startPlatformRunner(t, path)
		select {
		case <-turn.subscribed:
		case <-time.After(10 * time.Second):
			t.Fatal("runner did not subscribe to the turn")
		}
		if attempt == 1 {
			close(turn.finish)
			select {
			case r := <-outcomes:
				if r.Task != platformOffer.Task || r.Phase != api.SessionSucceeded || r.Result == nil || r.Result.Summary != "finished" {
					t.Fatalf("terminal report = %+v", r)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("restarted runner did not deliver the outcome")
			}
		}
		if got := strings.Count(stop(), "ignoring workspaceManager"); got != wantLogs {
			t.Errorf("runner %d logged ignored settings %d times, want %d", attempt, got, wantLogs)
		}
		if got := workspaceRequests.Load() - requests; attempt == 1 && got != 0 {
			t.Errorf("restarted runner sent %d requests to workspace-manager", got)
		}
	}
	if !granted && workspaceRequests.Load() != 0 {
		t.Fatal("runner contacted workspace-manager under git access none")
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

// A task lost while its runner was down keeps the executor's record. The next
// runner is refused the placement, cancels the orphan turn and retires the
// record, so a second restart neither reports the task nor cancels it again.
func TestPlatformRunnerRetiresLostTask(t *testing.T) {
	dir := t.TempDir()
	write := fixtureWriter(t, dir)
	starts := make(chan map[string]any, 4)
	turn := &completingEdge{subscribed: make(chan struct{}), finish: make(chan struct{})}
	srv := platformServices(t, write, map[string]server.ToolHandlerFunc{"start_session": startSessionTool(starts, "")}, turn, nil)
	// The first runner gets the task. The third gets a probe it answers only
	// after it has resumed its recorded tasks.
	offers := map[int32]runnerapi.Offer{1: platformOffer, 3: {Task: "probe"}}
	var streams, conflicts, probes atomic.Int32
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case runnerapi.PathPrefix + runnerapi.PathStream:
			w.Header().Set("Content-Type", runnerapi.StreamContentType)
			_, _ = fmt.Fprintln(w, `{"type":"hello","runner":"test","heartbeatInterval":"1s","lease":"3s"}`)
			if offer, ok := offers[streams.Add(1)]; ok {
				_ = json.NewEncoder(w).Encode(runnerapi.Message{Type: runnerapi.MessageOffer, Offer: &offer})
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case runnerapi.PathPrefix + runnerapi.PathAnswer:
			var answer runnerapi.Answer
			if err := json.NewDecoder(r.Body).Decode(&answer); err != nil {
				t.Error(err)
			}
			if answer.Task == "probe" {
				probes.Add(1)
				w.WriteHeader(http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(runnerapi.AnswerResponse{Session: "task-1"})
		case runnerapi.PathPrefix + runnerapi.PathSession:
			if streams.Load() > 1 {
				// The placement's lease expired while no runner was connected.
				conflicts.Add(1)
				w.WriteHeader(http.StatusConflict)
			}
		case runnerapi.PathPrefix + runnerapi.PathStatus:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(coord.Close)
	path := writePlatformConfig(write, dir, coord.URL, srv.URL, executor.GitNone, "", "")

	stop := startPlatformRunner(t, path)
	select {
	case <-turn.subscribed:
	case <-time.After(10 * time.Second):
		t.Fatal("runner did not subscribe to the turn")
	}
	stop()
	for _, restart := range []struct {
		name string
		done func() bool
	}{
		{"orphan record retired", func() bool {
			// SIGTERM during the cancellation would keep the record.
			records, err := filepath.Glob(filepath.Join(dir, "state", "*.json"))
			return err == nil && len(records) == 0 && turn.cancels.Load() > 0
		}},
		{"probe answered", func() bool { return probes.Load() > 0 }},
	} {
		stop := startPlatformRunner(t, path)
		for deadline := time.Now().Add(10 * time.Second); !restart.done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("restarted runner: timed out waiting for %s", restart.name)
			}
		}
		stop()
	}
	records, err := filepath.Glob(filepath.Join(dir, "state", "*.json"))
	if err != nil || len(records) != 0 {
		t.Fatalf("records left: %v, %v", records, err)
	}
	if turn.cancels.Load() != 1 || conflicts.Load() != 1 || len(starts) != 1 {
		t.Fatalf("cancels %d, refused reports %d, starts %d", turn.cancels.Load(), conflicts.Load(), len(starts))
	}
}

// fixtureWriter writes files into dir and returns their paths.
func fixtureWriter(t *testing.T, dir string) func(name string, contents []byte) string {
	return func(name string, contents []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, contents, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
}

// startSessionTool answers start_session with a working turn and records each
// call's arguments. answered is the reply's workspace field, if any.
func startSessionTool(starts chan<- map[string]any, answered string) server.ToolHandlerFunc {
	return func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		starts <- req.GetArguments()
		return mcp.NewToolResultText(`{"organization":"example",` + answered + `"session":{"id":"session","agent":{"namespace":"org-example","name":"builder"}},"turn":{"task":{"id":"turn","contextId":"session","status":{"state":"TASK_STATE_WORKING"}}}}`), nil
	}
}

// platformServices serves the MCP tools and the A2A edge on one TLS server,
// each behind its fixture credential, and writes the server's CA. seen, if
// set, observes each request's path.
func platformServices(t *testing.T, write func(string, []byte) string, tools map[string]server.ToolHandlerFunc, a2a pb.A2AServiceServer, seen func(path string)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for tool, handler := range tools {
		manager := server.NewMCPServer(tool, "1")
		manager.AddTool(mcp.NewTool(tool), handler)
		mux.Handle("/"+tool, server.NewStreamableHTTPServer(manager))
	}
	edge := grpc.NewServer()
	pb.RegisterA2AServiceServer(edge, a2a)
	t.Cleanup(edge.Stop)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service := r.URL.Path[1:]
		if seen != nil {
			seen(service)
		}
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
	return srv
}

// writePlatformConfig writes the platform runner's configuration and the
// files it names. workspace is the executor's workspaceManager line, if any.
func writePlatformConfig(write func(string, []byte) string, dir, coordURL, servicesURL string, access executor.GitAccess, profileWorkspace, workspace string) string {
	write("beekeeper.token", []byte("fixture-host"))
	write("readings.yaml", []byte("pressure: {}"))
	return write("runner.yaml", fmt.Appendf(nil, `serverURL: %q
organization: example
name: laptop
tokenFile: beekeeper.token
readingsFile: readings.yaml
git: {access: %s}
executorConfig:
  organization: example
  stateDir: %q
  profiles:
    - {harness: codex, subscription: work, provider: openai, agent: builder%s}
  agentManager: {url: %q, tokenFile: %q}
%s  a2a: {url: %q, tokenFile: %q}
`,
		coordURL, access, filepath.Join(dir, "state"), profileWorkspace, servicesURL+"/start_session", write("agent.token", []byte("fixture-start_session")),
		workspace, servicesURL, write("a2a.token", []byte("fixture-a2a"))))
}

// startPlatformRunner runs the runner command in a child process. Its stop
// function sends SIGTERM, expects a clean exit and returns the output.
func startPlatformRunner(t *testing.T, path string) func() string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestPlatformExecutorFactory$", "-test.timeout=30s") // #nosec G204 -- this test binary.
	cmd.Env = append(os.Environ(), platformConfigEnv+"="+path, "GODEBUG="+os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	stop := sync.OnceValue(func() string {
		defer cancel()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if err := cmd.Wait(); err != nil {
			t.Errorf("platform runner: %v\n%s", err, &output)
		}
		return output.String()
	})
	t.Cleanup(func() { stop() })
	return stop
}
