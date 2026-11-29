package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi" // #nosec G504 -- local fixture on Go 1.27, exercises the installed git-http-backend.
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	usageField   = "usage"
	jsonMedia    = "application/json"
	fixtureLogin = "fixture"
	eventType    = "type"
	outputTokens = "output_tokens"
	messageField = "message"
	textField    = "text"
	indexField   = "index"
	testSub      = "personal"
	testProvider = "openai"
	testRepo     = "example/project"
	testResult   = `{"summary":"Finished","commits":["abc"],"findings":["one"],"questions":["two"]}`
)

func profile(origin string) Profile {
	return Profile{Harness: codex, Model: "gpt-5.2", Subscription: testSub, Provider: testProvider, Origin: origin}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProxyRoutes(t *testing.T) {
	for _, tc := range []struct {
		path, method, ctype string
		allow, git          bool
	}{
		{"/git/example/project.git/info/refs?service=git-upload-pack", http.MethodGet, "", true, true},
		{"/git/example/project.git/git-receive-pack", http.MethodPost, "application/x-git-receive-pack-request", true, true},
		{"/git/example/other.git/info/refs?service=git-upload-pack", http.MethodGet, "", false, false},
		{"/git/example/project.git/info/refs?service=git-upload-pack&path=/other", http.MethodGet, "", false, false},
		{"/git/example/project.git/%2e%2e/git-receive-pack", http.MethodPost, "", false, false},
		{"/git/example/project.git/git-receive-pack", http.MethodPost, jsonMedia, false, false},
		{"/git/example/project.git/hooks/post-update", http.MethodGet, "", false, false},
		{"/v1/responses", http.MethodPost, jsonMedia, true, false},
		{"/v1/messages", http.MethodPost, jsonMedia, false, false},
		{"/v1/repos", http.MethodGet, "", false, false},
		{"https://example.org/v1/responses", http.MethodPost, "", false, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			calls, logins := 0, 0
			f := roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if tc.git {
					u, p, ok := r.BasicAuth()
					if !ok || u != "host" || p != fixtureLogin || r.URL.Host != "github.com" || !strings.HasPrefix(r.URL.Path, "/"+testRepo+".git/") {
						t.Error("unexpected git request")
					}
				} else if r.Header.Get("Authorization") != "" || r.URL.Host != "model.example.org" {
					t.Error("unexpected provider credentials or host")
				}
				if r.Header.Get("Cookie") != "" || r.Header.Get("X-Api-Key") != "" {
					t.Error("forwarded untrusted credentials")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			})
			p := profile("https://model.example.org")
			p.Transport = f
			h := sessionProxy{profile: p, repo: testRepo, gitTransport: f, login: func(_ context.Context, repo string) (string, string, error) {
				logins++
				if repo != testRepo {
					t.Error(repo)
				}
				return "host", fixtureLogin, nil
			}, pushed: func() {}}
			request := httptest.NewRequest(tc.method, tc.path, nil)
			request.Header.Set("Authorization", "Bearer untrusted")
			request.Header.Set("X-Api-Key", "untrusted")
			request.Header.Set("Cookie", "untrusted")
			request.Header.Set("Content-Type", tc.ctype)
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			if (response.Code == 200) != tc.allow || (calls == 1) != tc.allow || (logins == 1) != tc.git {
				t.Fatalf("code %d, upstream calls %d, credential requests %d", response.Code, calls, logins)
			}
		})
	}
}

func TestHarnessEvents(t *testing.T) {
	for _, tc := range []struct {
		h      string
		events []string
	}{
		{codex, []string{`{"type":"item.completed","item":{"type":"command_execution"}}`, fmt.Sprintf(`{"type":"item.completed","item":{"type":"agent_message","text":%q}}`, testResult), `{"type":"turn.completed","usage":{"input_tokens":11,"output_tokens":4}}`}},
		{claude, []string{`{"type":"assistant","message":{"content":[{"type":"tool_use","input":"hidden-command"}]}}`, fmt.Sprintf(`{"type":"result","subtype":"success","num_turns":1,"result":%q,"usage":{"input_tokens":11,"output_tokens":4}}`, testResult)}},
		{omp, []string{`{"type":"tool_execution_start","args":"hidden-command"}`, fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":%q}],"usage":{"totalTokens":15}}}`, testResult)}},
	} {
		t.Run(tc.h, func(t *testing.T) {
			var b bytes.Buffer
			j := &journal{file: &b, report: func(runnerapi.SessionReport) {}}
			for _, s := range tc.events {
				if err := j.consume(tc.h, []byte(s)); err != nil {
					t.Fatal(err)
				}
			}
			j.push()
			if j.result == nil || len(j.result.Questions) != 1 || !j.completed || j.progress.Turns != 1 || j.progress.Tokens != 15 || j.progress.ToolCalls != 1 || j.progress.Pushes != 1 || strings.Contains(b.String(), "hidden-command") {
				t.Fatal(b.String())
			}
		})
	}
}

func TestRequirePlatformPins(t *testing.T) {
	p := profile("https://model.example.org")
	p.Image = platformImages[codex]
	for _, tc := range []struct {
		image string
		valid bool
	}{{"example.org/image:latest", false}, {"sha256:bad", false}, {netImage, true}} {
		p.Toolchains = map[string]string{"net": tc.image}
		if (p.validate() == nil) != tc.valid {
			t.Error(tc.image)
		}
	}
}

// Run with BEEKEEPER_LOCAL_DOCKER_TEST=1 after pulling the platform images.
// The native Codex CLI calls a deterministic Responses endpoint. A real shell
// tool call must demonstrate the mounts and isolation before the model finishes.
func TestDockerSession(t *testing.T) {
	if os.Getenv("BEEKEEPER_LOCAL_DOCKER_TEST") != "1" {
		t.Skip("requires Docker and pinned platform images")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	hostHome := t.TempDir()
	hostFile := filepath.Join(hostHome, "other-login")
	if err := os.WriteFile(hostFile, []byte("outside workspace"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", hostHome)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(hostHome, ".gitconfig"))
	t.Setenv("BEEKEEPER_TEST_HOST_SECRET", "host-only")
	// A synthetic per-user helper is the only login available during this test.
	gitFixture(t, "config", "--global", "credential.helper", `!f() { echo username=fixture; echo password=fixture-password; }; f`)
	gitTransport, bare := fixtureGitHub(t)
	for _, tc := range []struct {
		name string
		stop bool
	}{{"success", false}, {"cancel", true}} {
		t.Run(tc.name, func(t *testing.T) {
			called := make(chan struct{}, 1)
			isolated := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/responses" {
					http.NotFound(w, r)
					return
				}
				var request struct {
					Input []struct {
						Type   string
						Output json.RawMessage
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				done := false
				for _, input := range request.Input {
					if input.Type == "function_call_output" {
						if !bytes.Contains(input.Output, []byte("ISOLATION_PASSED")) {
							t.Errorf("isolation probe: %.400s", input.Output)
						}
						select {
						case isolated <- struct{}{}:
						default:
						}
						done = true
					}
				}
				if done && tc.stop {
					select {
					case called <- struct{}{}:
					default:
					}
					select {
					case <-r.Context().Done():
					case <-ctx.Done():
					}
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				emit := func(typ string, fields map[string]any) {
					fields[eventType] = typ
					data, _ := json.Marshal(fields)
					_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, data)
				}
				emit("response.created", map[string]any{"response": map[string]any{"id": "resp_1", "status": "in_progress"}})
				var item map[string]any
				if !done {
					// hostFile is a generated temp path. All checks run inside the real CLI's tool process.
					probe := fmt.Sprintf("test ! -e %q && test -z \"$BEEKEEPER_TEST_HOST_SECRET\" && test \"$HOME\" = /home/agent && test ! -S /var/run/docker.sock && test ! -w /opt/kagent/tools/net/bin/curl && touch /workspace/ok && /opt/kagent/tools/net/bin/curl --version >/dev/null && test -f seed && git add ok && git commit -m fixture && git push origin HEAD && echo ISOLATION_PASSED", hostFile)
					if tc.stop {
						probe = "echo ISOLATION_PASSED"
					}
					args, _ := json.Marshal(map[string]string{"cmd": probe})
					item = map[string]any{eventType: "function_call", "id": "fc_1", "call_id": "call_1", "name": "exec_command", "arguments": string(args)}
				} else {
					item = map[string]any{eventType: messageField, "id": "msg_2", "role": "assistant", "content": []any{map[string]string{eventType: "output_text", textField: testResult}}}
				}
				emit("response.output_item.added", map[string]any{"output_index": 0, "item": item})
				emit("response.output_item.done", map[string]any{"output_index": 0, "item": item})
				emit("response.completed", map[string]any{"response": map[string]any{"id": "resp_1", "status": "completed", "output": []any{item}, usageField: map[string]any{"input_tokens": 11, outputTokens: 4, "total_tokens": 15}}})
			}))
			defer server.Close()
			e, err := New(Config{Directory: filepath.Join(t.TempDir(), "sessions"), Profiles: []Profile{profile(server.URL)}, GitName: "Test", GitEmail: "tester@example.org", GitTransport: gitTransport})
			if err != nil {
				t.Fatal(err)
			}
			o := runnerapi.Offer{Task: "task", Harness: codex, Kind: "test", Subscription: testSub, Provider: testProvider, Subject: "Check workspace isolation"}
			if !tc.stop {
				o.Repo = testRepo
				o.Branch = "work"
			}
			reports := make(chan runnerapi.SessionReport, 32)
			if err = e.Start(ctx, o, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = e.Cancel(ctx, o.Task) }()
			if tc.stop {
				select {
				case <-called:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if err = e.Cancel(ctx, o.Task); err != nil {
					t.Fatal(err)
				}
			}
			for {
				select {
				case r := <-reports:
					if !r.Phase.Ended() {
						continue
					}
					data, err := os.ReadFile(r.Transcript.Location) // #nosec G304 -- session produced by this test.
					if err != nil {
						t.Fatal(err)
					}
					if tc.stop {
						if r.Phase != api.SessionCanceled || r.Progress.ToolCalls != 1 || !bytes.Contains(data, []byte("progress")) {
							t.Fatalf("%+v, transcript %s", r, data)
						}
					} else {
						if r.Phase != api.SessionSucceeded || r.Result == nil || r.Result.Summary != "Finished" || r.Progress.ToolCalls < 1 || r.Progress.Tokens < 15 || r.Progress.Pushes != 1 || r.Progress.FirstPushAt == nil {
							t.Fatalf("%+v, transcript %s", r, data)
						}
						select {
						case <-isolated:
							gitFixture(t, "--git-dir", bare, "cat-file", "-e", "refs/heads/work:ok")
						default:
							t.Fatal("no observed shell tool output")
						}
					}
					return
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		})
	}
}

func gitFixture(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput() // #nosec G204 -- fixture commands.
	if err != nil {
		t.Fatalf("fixture git: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func fixtureGitHub(t *testing.T) (http.RoundTripper, string) {
	t.Helper()
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	gitFixture(t, "init", "--initial-branch=main", seed)
	if err := os.WriteFile(filepath.Join(seed, "seed"), []byte("from GitHub"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, "-C", seed, "add", "seed")
	gitFixture(t, "-C", seed, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-m", "seed")
	bare := filepath.Join(root, "project.git")
	gitFixture(t, "clone", "--bare", seed, bare)
	gitFixture(t, "--git-dir", bare, "config", "http.receivepack", "true")
	backend := &cgi.Handler{Path: filepath.Join(gitFixture(t, "--exec-path"), "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewServer(backend)
	t.Cleanup(server.Close)
	return roundTrip(func(r *http.Request) (*http.Response, error) {
		u, p, ok := r.BasicAuth()
		if !ok || u != fixtureLogin || p != "fixture-password" || r.URL.Host != "github.com" || !strings.HasPrefix(r.URL.Path, "/example/project.git/") {
			return nil, fmt.Errorf("unexpected GitHub request")
		}
		r2 := r.Clone(r.Context())
		r2.URL.Host = strings.TrimPrefix(server.URL, "http://")
		r2.URL.Scheme = "http"
		r2.URL.Path = strings.TrimPrefix(r.URL.Path, "/example")
		return http.DefaultTransport.RoundTrip(r2)
	}), bare
}

func TestPushStatus(t *testing.T) {
	packet := func(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
	ok := packet("ok refs/heads/work\n")
	for _, tc := range []struct {
		wire     string
		accepted bool
	}{
		{ok, true}, {packet("\x01"+ok[:5]) + packet("\x01"+ok[5:]), true},
		{packet("ng refs/heads/work rejected\n"), false}, {packet("\x02" + ok), false},
		{packet("unpack ok\n") + "0000", false},
	} {
		var status pushStatus
		for _, b := range []byte(tc.wire) {
			_, _ = status.Write([]byte{b})
		}
		if status.ok != tc.accepted {
			t.Errorf("unexpected push status for %q", tc.wire)
		}
	}
}

func TestTranscriptRedaction(t *testing.T) {
	var transcript bytes.Buffer
	j := &journal{file: &transcript}
	j.assistant(`{"summary":"token=private-value","questions":["Authorization: Bearer hidden-value"]}`)
	for _, secret := range []string{"private-value", "hidden-value"} {
		if strings.Contains(transcript.String(), secret) || strings.Contains(j.result.Summary+j.result.Questions[0], secret) {
			t.Error("secret present in report or transcript")
		}
	}
}
