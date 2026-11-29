package main

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"google.golang.org/grpc"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/runner"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

type completingEdge struct {
	pb.UnimplementedA2AServiceServer
}

func (completingEdge) SubscribeToTask(req *pb.SubscribeToTaskRequest, stream grpc.ServerStreamingServer[pb.StreamResponse]) error {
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
		runPlatformOffer(t, path)
		return
	}
	dir := t.TempDir()
	write := func(name string, contents []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, contents, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	mux := http.NewServeMux()
	for tool, result := range map[string]string{
		"authorize_workspace": `{"outcome":"granted","workspace":"source","grant":"test"}`,
		"start_session":       `{"organization":"example","workspace":"org-example/source","session":{"id":"session","agent":{"namespace":"org-example","name":"builder"}},"turn":{"task":{"id":"turn","contextId":"session","status":{"state":"TASK_STATE_WORKING"}}}}`,
	} {
		manager := server.NewMCPServer(tool, "1")
		manager.AddTool(mcp.NewTool(tool), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(result), nil
		})
		mux.Handle("/"+tool, server.NewStreamableHTTPServer(manager))
	}
	edge := grpc.NewServer()
	pb.RegisterA2AServiceServer(edge, completingEdge{})
	defer edge.Stop()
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
	defer srv.Close()
	write("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	path := write("runner.yaml", fmt.Appendf(nil, `serverURL: %q
keyFile: unused
hostTokenFile: unused
readingsFile: unused
executorConfig:
  organization: example
  stateDir: %q
  profiles:
    - {harness: codex, subscription: work, provider: openai, agent: builder, workspace: source}
  agentManager: {url: %q, tokenFile: %q}
  workspaceManager: {url: %q, tokenFile: %q}
  a2a: {url: %q, tokenFile: %q}
`,
		srv.URL, filepath.Join(dir, "state"), srv.URL+"/start_session", write("agent.token", []byte("fixture-start_session")),
		srv.URL+"/authorize_workspace", write("workspace.token", []byte("fixture-authorize_workspace")),
		srv.URL, write("a2a.token", []byte("fixture-a2a"))))
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestPlatformExecutorFactory$", "-test.timeout=30s") // #nosec G204 -- this test binary.
	cmd.Env = append(os.Environ(), configEnv+"="+path, "GODEBUG="+os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("platform factory: %v\n%s", err, output)
	}
}

func runPlatformOffer(t *testing.T, path string) {
	t.Helper()
	cfg, err := runner.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	e, err := executorFactories["platform"](cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.(*platformHost).Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reports := make(chan runnerapi.SessionReport, 2)
	offer := runnerapi.Offer{Task: "task", Harness: "codex", Subscription: "work", Provider: "openai"}
	if err := e.Start(ctx, offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case r := <-reports:
			if r.Phase.Ended() {
				if r.Task != offer.Task || r.Phase != api.SessionSucceeded || r.Result == nil || r.Result.Summary != "finished" {
					t.Fatalf("terminal report = %+v", r)
				}
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
