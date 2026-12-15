package platform

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	org           = "example"
	agent         = "builder"
	workspace     = "source"
	tenant        = "org-example/builder"
	sessionID     = "session-1"
	turnID        = "turn-1"
	taskName      = "t-offered"
	grantValue    = "fixture-workspace-grant"
	workspaceArg  = "workspace"
	subscribeStep = "subscribe"
	working       = pb.TaskState_TASK_STATE_WORKING
	complete      = pb.TaskState_TASK_STATE_COMPLETED
	cancelled     = pb.TaskState_TASK_STATE_CANCELED
	failed        = pb.TaskState_TASK_STATE_FAILED
)

var offer = runnerapi.Offer{Task: taskName, Kind: "build", Harness: "h", Subscription: "s", Provider: "p", Context: "context-ref"}

// Each MCP fixture has its own TLS client and audience-specific credential.
func manager(t *testing.T, tool string, handler server.ToolHandlerFunc) ToolCaller {
	t.Helper()
	srv := server.NewMCPServer(tool, "1")
	srv.AddTool(mcp.NewTool(tool), handler)
	handlerHTTP := server.NewStreamableHTTPServer(srv)
	bearer := "Bearer fixture-" + tool
	httpServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != bearer {
			http.Error(w, "wrong fixture credential", http.StatusForbidden)
			return
		}
		handlerHTTP.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	c, err := client.NewStreamableHttpClient(httpServer.URL, transport.WithHTTPBasicClient(httpServer.Client()),
		transport.WithHTTPHeaders(map[string]string{"Authorization": bearer}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	var init mcp.InitializeRequest
	init.Params.ProtocolVersion = "2025-11-25"
	init.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
	if _, err := c.Initialize(t.Context(), init); err != nil {
		t.Fatal(err)
	}
	return c
}

type edge struct {
	pb.UnimplementedA2AServiceServer
	firstMessage  string
	mu            sync.Mutex
	state         pb.TaskState
	reply         []string
	changed       chan struct{}
	subscribed    chan struct{}
	disconnected  chan struct{}
	ackOnly, gone atomic.Bool
	dropOnce      atomic.Bool
	deny          bool
	gets, cancels atomic.Int32
	// failCancels fails that many CancelTask calls as unavailable.
	failCancels atomic.Int32
	// cancelSeen receives a value on each CancelTask call.
	cancelSeen chan struct{}
}

func (f *edge) snapshot() *pb.Task {
	f.mu.Lock()
	defer f.mu.Unlock()
	var parts []*pb.Part
	for _, fragment := range f.reply {
		parts = append(parts, &pb.Part{Content: &pb.Part_Text{Text: fragment}})
	}
	return &pb.Task{Id: turnID, ContextId: sessionID, Status: &pb.TaskStatus{State: f.state, Message: &pb.Message{Parts: parts}}}
}

func (f *edge) finish(state pb.TaskState, reply ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state, f.reply = state, reply
	close(f.changed)
}

func checkCall(ctx context.Context, route, id string) error {
	md, _ := metadata.FromIncomingContext(ctx)
	if !slices.Equal(md.Get("authorization"), []string{"Bearer fixture-a2a"}) || !slices.Equal(md.Get("a2a-version"), []string{"1.0"}) || route != tenant || id != turnID {
		return status.Error(codes.PermissionDenied, "wrong identity, version or turn")
	}
	return nil
}

func (f *edge) SubscribeToTask(req *pb.SubscribeToTaskRequest, stream grpc.ServerStreamingServer[pb.StreamResponse]) error {
	ctx := stream.Context()
	if err := checkCall(ctx, req.GetTenant(), req.GetId()); err != nil {
		return err
	}
	if f.dropOnce.Swap(false) {
		return nil
	} // Clean EOF before a terminal event.
	if f.deny {
		return status.Error(codes.PermissionDenied, "policy refusal")
	}
	if f.snapshot().GetStatus().GetState() != working {
		return status.Error(codes.FailedPrecondition, "already settled")
	}
	f.subscribed <- struct{}{}
	defer func() { f.disconnected <- struct{}{} }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.changed:
		task := f.snapshot()
		return stream.Send(&pb.StreamResponse{Payload: &pb.StreamResponse_StatusUpdate{StatusUpdate: &pb.TaskStatusUpdateEvent{
			TaskId: task.Id, ContextId: task.ContextId, Status: task.Status}}})
	}
}

func (f *edge) GetTask(ctx context.Context, req *pb.GetTaskRequest) (*pb.Task, error) {
	f.gets.Add(1)
	if err := checkCall(ctx, req.GetTenant(), req.GetId()); err != nil {
		return nil, err
	}
	task := f.snapshot()
	if req.HistoryLength == nil || *req.HistoryLength != 0 {
		f.mu.Lock()
		task.History = []*pb.Message{{Role: pb.Role_ROLE_USER, Parts: []*pb.Part{{Content: &pb.Part_Text{Text: f.firstMessage}}}}}
		f.mu.Unlock()
	}
	return task, nil
}

func (f *edge) CancelTask(ctx context.Context, req *pb.CancelTaskRequest) (*pb.Task, error) {
	if err := checkCall(ctx, req.GetTenant(), req.GetId()); err != nil {
		return nil, err
	}
	f.cancels.Add(1)
	select {
	case f.cancelSeen <- struct{}{}:
	default:
	}
	if f.failCancels.Load() > 0 {
		f.failCancels.Add(-1)
		return nil, status.Error(codes.Unavailable, "edge unavailable")
	}
	if f.gone.Load() {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	if f.snapshot().GetStatus().GetState() != working {
		return nil, status.Error(codes.FailedPrecondition, "already settled")
	}
	if f.ackOnly.Load() {
		return f.snapshot(), nil
	}
	f.finish(cancelled, "operator requested cancellation")
	return f.snapshot(), nil
}

type lab struct {
	cfg      Config
	edge     *edge
	mu       sync.Mutex
	requests []string
	// starts holds each start_session call's arguments.
	starts         []map[string]any
	authorizations atomic.Int32
}

func newLab(t *testing.T) *lab {
	t.Helper()
	f := &edge{state: working, changed: make(chan struct{}), subscribed: make(chan struct{}, 4), disconnected: make(chan struct{}, 4),
		cancelSeen: make(chan struct{}, 8)}
	ln := bufconn.Listen(1024 * 1024)
	srv := grpc.NewServer()
	pb.RegisterA2AServiceServer(srv, f)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///edge", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	l := &lab{edge: f}
	l.cfg = Config{Organization: org, StateDir: filepath.Join(t.TempDir(), "state"), Profiles: []Profile{{offer.Harness, offer.Subscription, offer.Provider, agent, workspace}},
		GitAccess: executor.GitWrite, A2A: pb.NewA2AServiceClient(conn), ResolveContext: func(_ context.Context, ref string) (json.RawMessage, error) {
			if ref != offer.Context {
				return nil, errors.New("unexpected bundle")
			}
			return json.RawMessage(`{"description":"fixture bundle"}`), nil
		}}
	l.cfg.WorkspaceManager = manager(t, "authorize_workspace", func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		l.authorizations.Add(1)
		if req.GetString(workspaceArg, "") != workspace {
			return mcp.NewToolResultError("forbidden: wrong workspace"), nil
		}
		return mcp.NewToolResultStructured(map[string]string{"outcome": "granted", workspaceArg: workspace, "grant": grantValue}, "granted"), nil
	})
	l.cfg.AgentManager = manager(t, "start_session", func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// agent-manager answers the granted workspace, or none under noWorkspace.
		var answered string
		switch grant, none := req.GetString("workspaceGrant", ""), req.GetBool("noWorkspace", false); {
		case grant == grantValue && !none:
			answered = `"workspace":"org-example/source",`
		case grant != "" || !none:
			return mcp.NewToolResultError("invalid workspace"), nil
		}
		if req.GetString("organization", "") != org || req.GetString("name", "") != agent ||
			req.GetString("sessionName", "") != taskName || !strings.Contains(req.GetString("message", ""), "fixture bundle") || req.GetString("requestId", "") == "" {
			return mcp.NewToolResultError("invalid start"), nil
		}
		f.mu.Lock()
		f.firstMessage = req.GetString("message", "")
		f.mu.Unlock()
		l.mu.Lock()
		l.requests = append(l.requests, req.GetString("requestId", ""))
		l.starts = append(l.starts, req.GetArguments())
		l.mu.Unlock()
		// agent-manager's success is JSON in the first text content block.
		return mcp.NewToolResultText(`{"organization":"example",` + answered + `"session":{"id":"session-1","agent":{"namespace":"org-example","name":"builder"},"state":"RUNTIME_STATE_READY"},"turn":{"task":{"id":"turn-1","contextId":"session-1","status":{"state":"TASK_STATE_WORKING"}}}}`), nil
	})
	return l
}

func makeExecutor(t *testing.T, cfg Config) *Executor {
	t.Helper()
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func caller(ctx context.Context) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer fixture-a2a"))
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for executor")
	}
	var zero T
	return zero
}

func TestTurnLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state pb.TaskState
		phase api.SessionPhase
		reply []string
	}{
		{"completed", complete, api.SessionSucceeded, []string{`{"sum`, `mary":"do`, `ne","commits":["a`, `bc"]}`}},
		{"failed", failed, api.SessionFailed, []string{"model un", "available"}},
		{"rejected", pb.TaskState_TASK_STATE_REJECTED, api.SessionFailed, []string{"declined"}},
		{"input", pb.TaskState_TASK_STATE_INPUT_REQUIRED, api.SessionFailed, []string{"need input"}},
		{"auth", pb.TaskState_TASK_STATE_AUTH_REQUIRED, api.SessionFailed, []string{"need authorization"}},
		{"cancel", cancelled, api.SessionCanceled, []string{"operator requested cancellation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			e := makeExecutor(t, l.cfg)
			ctx := caller(t.Context())
			reports := make(chan runnerapi.SessionReport, 4)
			if err := e.Start(ctx, offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
				t.Fatal(err)
			}
			start := receive(t, reports)
			if start.Task != taskName || start.Phase != api.SessionRunning || start.Progress.Turns != 1 || start.Transcript.Location != "kagent://org-example/builder/sessions/session-1" {
				t.Fatalf("running report: %+v", start)
			}
			receive(t, l.edge.subscribed)
			if tc.state == cancelled {
				if err := e.Cancel(ctx, taskName); err != nil {
					t.Fatal(err)
				}
				if l.edge.cancels.Load() != 1 {
					t.Fatal("missing CancelTask")
				}
			} else {
				l.edge.finish(tc.state, tc.reply...)
			}
			end := receive(t, reports)
			if end.Phase != tc.phase || end.Transcript != start.Transcript {
				t.Fatalf("terminal report: %+v", end)
			}
			if tc.state == complete {
				if end.Result == nil || end.Result.Summary != "done" || !slices.Equal(end.Result.Commits, []string{"abc"}) {
					t.Fatalf("result: %+v", end.Result)
				}
			} else if !strings.Contains(end.Reason, strings.Join(tc.reply, "")) {
				t.Errorf("reason: %s", end.Reason)
			}
			// Read the exact retained turn after cancellation.
			stored, err := l.cfg.A2A.GetTask(versioned(ctx), &pb.GetTaskRequest{Tenant: tenant, Id: turnID})
			if err != nil || stored.GetStatus().GetState() != tc.state || len(stored.GetHistory()) != 1 || !strings.Contains(partsText(stored.History[0].GetParts()), "fixture bundle") {
				t.Fatalf("transcript unavailable after %s: %v", tc.name, err)
			}
		})
	}
}

func TestReplyResult(t *testing.T) {
	const object = `{"summary":"done","commits":["abc"],"findings":["check \"}\""],"questions":["why {?"],"extra":{"summary":"nested"}}`
	want := api.Result{Summary: "done", Commits: []string{"abc"}, Findings: []string{`check "}"`}, Questions: []string{"why {?"}}
	for _, tc := range []struct {
		name, reply string
		want        api.Result
	}{
		{"whole object", object, want},
		{"json fence", "Finished.\n```json\n" + object + "\n```\n", want},
		{"plain fence", "Finished.\n```\n" + object + "\n```", want},
		{"last bare object", "First {\"summary\":\"old\"}. Final result " + object, want},
		{"no JSON", "  Changes are ready.\n", api.Result{Summary: "  Changes are ready.\n"}},
		{"malformed JSON", "Result: {\"summary\":}", api.Result{Summary: "Result: {\"summary\":}"}},
		{"nested object", `{"extra":{"summary":"nested"}}`, api.Result{Summary: `{"extra":{"summary":"nested"}}`}},
		{"gate fields", `Reviewed. {"summary":"reviewed","head":"c1","verdict":"approved","record":"## Review","culprit":"b0",` +
			`"proofs":[{"item":{"text":"quiet alerts","proof":"alert-window"},"answer":"agent"}]}`,
			api.Result{Summary: "reviewed", Head: "c1", Verdict: "approved", Record: "## Review", Culprit: "b0",
				Proofs: []api.Proof{{Item: api.Criterion{Text: "quiet alerts", Proof: "alert-window"}, Answer: "agent"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (observation{state: complete, text: tc.reply}).outcome(runnerapi.SessionReport{})
			if !reflect.DeepEqual(got.Result, &tc.want) {
				t.Errorf("result = %#v, want %#v", got.Result, tc.want)
			}
		})
	}
}

func TestRecordedArtifactText(t *testing.T) {
	task := &pb.Task{Artifacts: []*pb.Artifact{
		{Parts: []*pb.Part{{Content: &pb.Part_Text{Text: "fir"}}, {Content: &pb.Part_Text{Text: "st"}}}},
		{},
		{Parts: []*pb.Part{{Content: &pb.Part_Text{Text: "second"}}}},
	}}
	if got := fromTask(task).text; got != "first\nsecond" {
		t.Errorf("artifact text = %q", got)
	}
}

// Under none the session starts without a workspace: no authorization, no
// grant, and noWorkspace so that agent-manager does not fall back to the
// agent's default workspace. write passes the workspace grant.
func TestGitAccessWorkspaceGrant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		access  executor.GitAccess
		granted bool
	}{
		{"default", "", false},
		{"none", executor.GitNone, false},
		{"write", executor.GitWrite, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			l.cfg.GitAccess = tc.access
			e := makeExecutor(t, l.cfg)
			reports := make(chan runnerapi.SessionReport, 2)
			if err := e.Start(caller(t.Context()), offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
				t.Fatal(err)
			}
			receive(t, reports)
			receive(t, l.edge.subscribed)
			l.mu.Lock()
			args := l.starts[0]
			l.mu.Unlock()
			grant, hasGrant := args["workspaceGrant"]
			_, hasNoWorkspace := args["noWorkspace"]
			authorizations := l.authorizations.Load()
			if tc.granted {
				if grant != grantValue || hasNoWorkspace || authorizations != 1 {
					t.Fatalf("granted start: grant %v, noWorkspace %v, authorizations %d", hasGrant, args["noWorkspace"], authorizations)
				}
			} else if hasGrant || args["noWorkspace"] != true || authorizations != 0 {
				t.Fatalf("start without workspace: grant %v, noWorkspace %v, authorizations %d", hasGrant, args["noWorkspace"], authorizations)
			}
			l.edge.finish(complete, `{"summary":"done"}`)
			if end := receive(t, reports); end.Phase != api.SessionSucceeded {
				t.Fatalf("terminal report: %+v", end)
			}
		})
	}
}

// read is refused at construction: the workspace grant cannot be narrowed to
// read-only.
func TestNewRejectsGitAccess(t *testing.T) {
	for access, want := range map[executor.GitAccess]string{
		"admin":          "none, read, write",
		executor.GitRead: "git access read is not supported by the platform executor",
	} {
		t.Run(string(access), func(t *testing.T) {
			l := newLab(t)
			l.cfg.GitAccess = access
			if _, err := New(l.cfg); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("git access %q: %v", access, err)
			}
		})
	}
}

// Leave a durable record for the next executor while the remote turn keeps running.
func detachFromTurn(t *testing.T, l *lab) {
	t.Helper()
	e := makeExecutor(t, l.cfg)
	ctx, detach := context.WithCancel(caller(t.Context()))
	defer detach()
	reports := make(chan runnerapi.SessionReport, 4)
	if err := e.Start(ctx, offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	receive(t, reports)
	receive(t, l.edge.subscribed)
	detach()
	receive(t, l.edge.disconnected)
	if l.edge.cancels.Load() != 0 {
		t.Fatal("shutdown canceled the remote turn")
	}
}

func TestResumeWorkingTurn(t *testing.T) {
	l := newLab(t)
	detachFromTurn(t, l)
	var restarted executor.Resumer = makeExecutor(t, l.cfg)
	tasks, err := restarted.Pending()
	if err != nil || !slices.Equal(tasks, []string{taskName}) {
		t.Fatalf("pending %v, %v", tasks, err)
	}
	reports := make(chan runnerapi.SessionReport, 2)
	if err := restarted.Resume(caller(t.Context()), tasks[0], func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	if r := receive(t, reports); r.Phase != api.SessionRunning || r.Task != taskName {
		t.Fatalf("resumed report: %+v", r)
	}
	receive(t, l.edge.subscribed)
	l.edge.finish(complete, "finished after restart")
	r := receive(t, reports)
	if r.Phase != api.SessionSucceeded || r.Result == nil || r.Result.Summary != "finished after restart" ||
		len(l.requests) != 1 || l.authorizations.Load() != 1 {
		t.Fatalf("resumed outcome: %+v, starts %d, authorizations %d", r, len(l.requests), l.authorizations.Load())
	}
}

func TestResumeSettledTurn(t *testing.T) {
	l := newLab(t)
	// Under none a turn has no workspace and its record names none.
	l.cfg.GitAccess = executor.GitNone
	l.cfg.WorkspaceManager = nil
	l.cfg.Profiles[0].Workspace = ""
	detachFromTurn(t, l)
	l.edge.finish(failed, "failed while disconnected")
	restarted := makeExecutor(t, l.cfg)
	pending, err := restarted.Pending()
	if err != nil || !slices.Equal(pending, []string{taskName}) {
		t.Fatalf("pending %v, %v", pending, err)
	}
	data, err := os.ReadFile(restarted.path(taskName)) // #nosec G304 -- fixture file.
	if err != nil || strings.Contains(string(data), grantValue) || strings.Contains(string(data), "fixture bundle") {
		t.Fatal("unexpected durable record")
	}
	reports := make(chan runnerapi.SessionReport, 2)
	if err := restarted.Resume(caller(t.Context()), taskName, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	receive(t, reports)
	end := receive(t, reports)
	if end.Phase != api.SessionFailed || !strings.Contains(end.Reason, "failed while disconnected") || l.edge.gets.Load() != 1 || len(l.requests) != 1 {
		t.Fatalf("recovered report: %+v", end)
	}
}

type toolFunc func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)

func (f toolFunc) CallTool(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return f(ctx, r)
}

func TestRecoverLostStartReply(t *testing.T) {
	l := newLab(t)
	cfg := l.cfg
	cfg.AgentManager = toolFunc(func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_, err := l.cfg.AgentManager.CallTool(ctx, r)
		if err != nil {
			return nil, err
		}
		return nil, io.ErrUnexpectedEOF
	})
	e := makeExecutor(t, cfg)
	ctx := caller(t.Context())
	if err := e.Start(ctx, offer, func(runnerapi.SessionReport) {}); err == nil {
		t.Fatal("lost reply accepted")
	}
	e = makeExecutor(t, l.cfg)
	reports := make(chan runnerapi.SessionReport, 3)
	if err := e.Resume(ctx, taskName, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	receive(t, reports)
	receive(t, l.edge.subscribed)
	if len(l.requests) != 2 || l.requests[0] != l.requests[1] {
		t.Fatal("start replay changed request ID")
	}
	l.edge.finish(complete, "recovered")
	if end := receive(t, reports); end.Phase != api.SessionSucceeded {
		t.Fatal(end)
	}
}

func TestPolicyRefusal(t *testing.T) {
	for _, where := range []string{workspaceArg, "manager", subscribeStep} {
		t.Run(where, func(t *testing.T) {
			l := newLab(t)
			var calls atomic.Int32
			refuse := toolFunc(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				calls.Add(1)
				return mcp.NewToolResultError("forbidden: caller cannot start sessions"), nil
			})
			switch where {
			case workspaceArg:
				l.cfg.WorkspaceManager = refuse
			case "manager":
				l.cfg.AgentManager = refuse
			case subscribeStep:
				l.edge.deny = true
			}
			e := makeExecutor(t, l.cfg)
			reports := make(chan runnerapi.SessionReport, 3)
			err := e.Start(caller(t.Context()), offer, func(r runnerapi.SessionReport) { reports <- r })
			if where == subscribeStep {
				if err != nil {
					t.Fatal(err)
				}
				receive(t, reports)
				if end := receive(t, reports); end.Phase != api.SessionFailed || !strings.Contains(end.Reason, "policy refusal") || l.edge.gets.Load() != 0 {
					t.Fatal(end)
				}
			} else {
				if !errors.Is(err, ErrRefused) || calls.Load() != 1 || len(l.requests) != 0 {
					t.Fatalf("refusal: %v", err)
				}
				if pending, err := e.Pending(); err != nil || len(pending) != 0 {
					t.Fatalf("refusal pending: %v %v", pending, err)
				}
			}
		})
	}
}

// A session that can no longer follow its turn stops the turn before it
// reports its end, so the coordinator never ends, or places again, a task
// whose turn still runs.
func TestLostTurnStopsBeforeTheSessionEnds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*edge)
		phase   api.SessionPhase
		reason  string
		cancels int32
	}{
		{"canceled", func(*edge) {}, api.SessionFailed, "the turn was canceled", 1},
		{"gone", func(f *edge) { f.gone.Store(true) }, api.SessionFailed, "kagent no longer knows the turn", 1},
		{"finished meanwhile", func(f *edge) { f.finish(complete, `{"summary":"finished before the cancel"}`) }, api.SessionSucceeded, "", 1},
		{"cancel retried", func(f *edge) { f.failCancels.Store(1) }, api.SessionFailed, "the turn was canceled", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			l.edge.deny = true
			tc.prepare(l.edge)
			e := makeExecutor(t, l.cfg)
			reports := make(chan runnerapi.SessionReport, 3)
			if err := e.Start(caller(t.Context()), offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
				t.Fatal(err)
			}
			receive(t, reports)
			end := receive(t, reports)
			if end.Phase != tc.phase || !strings.Contains(end.Reason, tc.reason) || l.edge.cancels.Load() != tc.cancels {
				t.Fatalf("end: %+v, CancelTask calls %d, want %d", end, l.edge.cancels.Load(), tc.cancels)
			}
			if tc.phase == api.SessionSucceeded {
				if end.Result == nil || end.Result.Summary != "finished before the cancel" {
					t.Fatalf("result: %+v", end.Result)
				}
			} else if !strings.Contains(end.Reason, "follow A2A turn: ") || !strings.Contains(end.Reason, "policy refusal") {
				t.Fatalf("reason: %s", end.Reason)
			}
			// The record says the turn settled before the report; it is
			// retired right after.
			if r, err := e.load(taskName); !errors.Is(err, os.ErrNotExist) && (err != nil || !r.Ended) {
				t.Fatalf("record after the stopped turn: %+v, %v", r, err)
			}
		})
	}
}

// A runner that shuts down while it stops a lost turn reports nothing and
// keeps the turn's record, so the restarted runner stops it and reports.
func TestLostTurnResumesAfterRestart(t *testing.T) {
	l := newLab(t)
	l.edge.deny = true
	l.edge.ackOnly.Store(true)
	ctx, detach := context.WithCancel(caller(t.Context()))
	defer detach()
	reports := make(chan runnerapi.SessionReport, 3)
	if err := makeExecutor(t, l.cfg).Start(ctx, offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	receive(t, reports)
	receive(t, l.edge.cancelSeen) // Acknowledged, not settled.
	detach()
	restarted := makeExecutor(t, l.cfg)
	tasks, err := restarted.Pending()
	if err != nil || !slices.Equal(tasks, []string{taskName}) {
		t.Fatalf("pending after shutdown: %v, %v", tasks, err)
	}
	l.edge.ackOnly.Store(false)
	resumed := make(chan runnerapi.SessionReport, 3)
	if err := restarted.Resume(caller(t.Context()), taskName, func(r runnerapi.SessionReport) { resumed <- r }); err != nil {
		t.Fatal(err)
	}
	receive(t, resumed)
	if end := receive(t, resumed); end.Phase != api.SessionFailed || !strings.Contains(end.Reason, "the turn was canceled") {
		t.Fatalf("resumed end: %+v", end)
	}
	select {
	case r := <-reports:
		t.Fatalf("the detached session reported: %+v", r)
	default:
	}
}

func TestCancelWaitsForRemoteOutcome(t *testing.T) {
	l := newLab(t)
	l.edge.ackOnly.Store(true)
	e := makeExecutor(t, l.cfg)
	ctx := caller(t.Context())
	reports := make(chan runnerapi.SessionReport, 3)
	report := func(r runnerapi.SessionReport) { reports <- r }
	if err := e.Start(ctx, offer, report); err != nil {
		t.Fatal(err)
	}
	receive(t, reports)
	receive(t, l.edge.subscribed)
	if err := e.Start(ctx, offer, report); err == nil {
		t.Fatal("duplicate live start")
	}
	if err := e.Cancel(ctx, taskName); err != nil {
		t.Fatal(err)
	}
	l.edge.finish(complete, "finished before cancellation")
	if end := receive(t, reports); end.Phase != api.SessionSucceeded {
		t.Fatalf("reported cancellation without observing it: %+v", end)
	}
}

// A placement lost while no runner followed its turn leaves a record that no
// session retires. Cancel retires it once the turn is settled or gone, so a
// later start no longer lists the task and cancels it again.
func TestCancelRetiresLostTurn(t *testing.T) {
	for _, tc := range []struct {
		name          string
		prepare       func(*testing.T, *lab)
		cancels, gets int32
	}{
		{"canceled", func(*testing.T, *lab) {}, 1, 0},
		{"gone", func(_ *testing.T, l *lab) { l.edge.gone.Store(true) }, 1, 0},
		{"finished meanwhile", func(_ *testing.T, l *lab) { l.edge.finish(complete, "finished while lost") }, 1, 1},
		{"settled before a crash", func(t *testing.T, l *lab) {
			e := makeExecutor(t, l.cfg)
			r, err := e.load(taskName)
			if err != nil {
				t.Fatal(err)
			}
			r.Ended = true
			if err := e.save(r); err != nil {
				t.Fatal(err)
			}
		}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			detachFromTurn(t, l)
			tc.prepare(t, l)
			ctx := caller(t.Context())
			if err := makeExecutor(t, l.cfg).Cancel(ctx, taskName); err != nil {
				t.Fatal(err)
			}
			restarted := makeExecutor(t, l.cfg)
			if pending, err := restarted.Pending(); err != nil || len(pending) != 0 {
				t.Fatalf("pending after cancel: %v, %v", pending, err)
			}
			if err := restarted.Cancel(ctx, taskName); err != nil || l.edge.cancels.Load() != tc.cancels || l.edge.gets.Load() != tc.gets {
				t.Fatalf("second cancel: %v, CancelTask calls %d, want %d, GetTask calls %d, want %d",
					err, l.edge.cancels.Load(), tc.cancels, l.edge.gets.Load(), tc.gets)
			}
		})
	}
}

// An acknowledged cancellation that has not settled keeps the record, so a
// later start tries again.
func TestCancelKeepsUnsettledLostTurn(t *testing.T) {
	l := newLab(t)
	detachFromTurn(t, l)
	l.edge.ackOnly.Store(true)
	ctx := caller(t.Context())
	if err := makeExecutor(t, l.cfg).Cancel(ctx, taskName); err != nil {
		t.Fatal(err)
	}
	restarted := makeExecutor(t, l.cfg)
	if pending, err := restarted.Pending(); err != nil || !slices.Equal(pending, []string{taskName}) {
		t.Fatalf("unsettled cancellation retired the record: %v, %v", pending, err)
	}
	l.edge.ackOnly.Store(false)
	if err := restarted.Cancel(ctx, taskName); err != nil {
		t.Fatal(err)
	}
	if pending, err := makeExecutor(t, l.cfg).Pending(); err != nil || len(pending) != 0 || l.edge.cancels.Load() != 2 {
		t.Fatalf("settled retry: pending %v, %v, CancelTask calls %d", pending, err, l.edge.cancels.Load())
	}
}

// A lost placement whose start reply was lost has no turn to cancel. Later
// starts skip its record; a newly accepted offer still replays the start
// with the same request ID.
func TestCancelBlocksLostStart(t *testing.T) {
	l := newLab(t)
	cfg := l.cfg
	cfg.AgentManager = toolFunc(func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if _, err := l.cfg.AgentManager.CallTool(ctx, r); err != nil {
			return nil, err
		}
		return nil, io.ErrUnexpectedEOF
	})
	ctx := caller(t.Context())
	discard := func(runnerapi.SessionReport) {}
	if err := makeExecutor(t, cfg).Start(ctx, offer, discard); err == nil {
		t.Fatal("lost reply accepted")
	}
	e := makeExecutor(t, l.cfg)
	if err := e.Cancel(ctx, taskName); err == nil {
		t.Fatal("canceled a start without a turn")
	}
	if pending, err := e.Pending(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after a lost start's cancel: %v, %v", pending, err)
	}
	if err := e.Resume(ctx, taskName, discard); err == nil {
		t.Fatal("resumed a blocked start")
	}
	reports := make(chan runnerapi.SessionReport, 3)
	if err := e.Start(ctx, offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	receive(t, reports)
	receive(t, l.edge.subscribed)
	if len(l.requests) != 2 || l.requests[0] != l.requests[1] || l.edge.cancels.Load() != 0 {
		t.Fatalf("replayed start: requests %v, CancelTask calls %d", l.requests, l.edge.cancels.Load())
	}
	l.edge.finish(complete, "recovered")
	if end := receive(t, reports); end.Phase != api.SessionSucceeded {
		t.Fatal(end)
	}
}

func TestReconnectActiveTurn(t *testing.T) {
	l := newLab(t)
	l.edge.dropOnce.Store(true)
	e := makeExecutor(t, l.cfg)
	reports := make(chan runnerapi.SessionReport, 3)
	if err := e.Start(caller(t.Context()), offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	receive(t, reports)
	receive(t, l.edge.subscribed)
	l.edge.finish(complete, "after reconnect")
	if end := receive(t, reports); end.Phase != api.SessionSucceeded || l.edge.gets.Load() != 1 || len(l.requests) != 1 {
		t.Fatal(end)
	}
}

func TestRefusedReplayPreservesRequestID(t *testing.T) {
	l := newLab(t)
	cfg := l.cfg
	var id string
	cfg.AgentManager = toolFunc(func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id = req.GetString("requestId", "")
		return nil, io.ErrUnexpectedEOF
	})
	ctx := caller(t.Context())
	discard := func(runnerapi.SessionReport) {}
	if err := makeExecutor(t, cfg).Start(ctx, offer, discard); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	cfg.AgentManager = toolFunc(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("forbidden: access revoked"), nil
	})
	e := makeExecutor(t, cfg)
	if err := e.Resume(ctx, taskName, discard); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	if pending, err := e.Pending(); err != nil || len(pending) != 0 {
		t.Fatalf("refused replay pending: %v, %v", pending, err)
	}
	e = makeExecutor(t, l.cfg)
	if err := e.Resume(ctx, taskName, discard); err == nil {
		t.Fatal(err)
	}
	reports := make(chan runnerapi.SessionReport, 3)
	if err := e.Start(ctx, offer, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
		t.Fatal(err)
	}
	receive(t, reports)
	receive(t, l.edge.subscribed)
	if !slices.Equal(l.requests, []string{id}) {
		t.Fatal("replayed an uncertain start with a different key")
	}
	l.edge.finish(complete, "recovered")
	receive(t, reports)
}

func TestOpaqueAddressPolicyErrorIsNotReplayed(t *testing.T) {
	l := newLab(t)
	refusal := errors.New("destination refused by HTTP transport")
	var calls atomic.Int32
	l.cfg.AgentManager = toolFunc(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls.Add(1)
		return nil, refusal
	})
	e := makeExecutor(t, l.cfg)
	discard := func(runnerapi.SessionReport) {}
	if err := e.Start(t.Context(), offer, discard); !errors.Is(err, refusal) {
		t.Fatal(err)
	}
	restarted := makeExecutor(t, l.cfg)
	if tasks, err := restarted.Pending(); err != nil || len(tasks) != 0 {
		t.Fatalf("pending: %v, %v", tasks, err)
	}
	if err := restarted.Resume(t.Context(), taskName, discard); err == nil || calls.Load() != 1 {
		t.Fatalf("policy refusal retried: %v", err)
	}
}

func TestStartSessionContextBundle(t *testing.T) {
	for _, tc := range []struct{ name, attached, want string }{
		{"attached", `{"source":"attached fixture bundle"}`, `{"source":"attached fixture bundle"}`},
		{"host", "", `{"description":"fixture bundle"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			o := offer
			if tc.attached != "" {
				o.Context = "reference unavailable on this host"
				o.Bundle = json.RawMessage(tc.attached)
			}
			e := makeExecutor(t, l.cfg)
			reports := make(chan runnerapi.SessionReport, 2)
			if err := e.Start(caller(t.Context()), o, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
				t.Fatal(err)
			}
			receive(t, reports)
			receive(t, l.edge.subscribed)
			l.mu.Lock()
			message := l.starts[0]["message"].(string)
			l.mu.Unlock()
			_, payload, _ := strings.Cut(message, "\n")
			var got struct {
				Offer  runnerapi.Offer
				Bundle json.RawMessage
			}
			if err := json.Unmarshal([]byte(payload), &got); err != nil || string(got.Bundle) != tc.want || got.Offer.Bundle != nil {
				t.Errorf("start_session message = %s", message)
			}
			l.edge.finish(complete, `{"summary":"done"}`)
			if end := receive(t, reports); end.Phase != api.SessionSucceeded {
				t.Fatalf("terminal report = %+v", end)
			}
		})
	}
}
