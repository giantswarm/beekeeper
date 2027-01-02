package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	usageField    = "usage"
	jsonMedia     = "application/json"
	fixtureUser   = "host"
	fixtureLogin  = "fixture"
	eventType     = "type"
	outputTokens  = "output_tokens"
	messageField  = "message"
	textField     = "text"
	indexField    = "index"
	testSub       = "personal"
	testProvider  = "openai"
	testRepo      = "example/project"
	testBranch    = "work"
	responsesPath = "/v1/responses"
	testResult    = `{"summary":"Finished","commits":["abc"],"findings":["one"],"questions":["two"]}`
)

func profile(origin string) Profile {
	return Profile{Harness: codex, Model: "gpt-5.2", Subscription: testSub, Provider: testProvider, Origin: origin}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Under write access every allowed git route carries the host's login.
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
		{responsesPath, http.MethodPost, jsonMedia, true, false},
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
					if !ok || u != fixtureUser || p != fixtureLogin || r.URL.Host != "github.com" || !strings.HasPrefix(r.URL.Path, "/"+testRepo+".git/") {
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
			h := sessionProxy{profile: p, repo: testRepo, branch: testBranch, access: executor.GitWrite, gitTransport: f, login: func(_ context.Context, repo string) (string, string, error) {
				logins++
				if repo != testRepo {
					t.Error(repo)
				}
				return fixtureUser, fixtureLogin, nil
			}, pushed: func() {}}
			var body io.Reader
			if strings.HasSuffix(tc.path, receivePack) {
				body = strings.NewReader(pushBody(update(zeroID, oneID, "refs/heads/"+testBranch)))
			}
			request := httptest.NewRequest(tc.method, tc.path, body)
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

// Under none the proxy refuses every git request with 403, whatever the
// repository or service, and model routes keep working. Under read it forwards
// git-upload-pack with the host's login and refuses receive-pack with 403;
// under write it forwards both with the login. A refusal never reads the login.
func TestProxyGitAccess(t *testing.T) {
	type request struct{ method, path, ctype string }
	project := "/git/" + testRepo + ".git"
	var (
		uploadRefs  = request{http.MethodGet, project + "/info/refs?service=" + uploadPack, ""}
		fetch       = request{http.MethodPost, project + "/" + uploadPack, "application/x-" + uploadPack + "-request"}
		receiveRefs = request{http.MethodGet, project + "/info/refs?service=" + receivePack, ""}
		push        = request{http.MethodPost, project + "/" + receivePack, "application/x-" + receivePack + "-request"}
		otherRepo   = request{http.MethodGet, "/git/example/other.git/info/refs?service=" + uploadPack, ""}
		model       = request{http.MethodPost, responsesPath, jsonMedia}
	)
	const (
		noGit    = "git refused: this runner's git access is none"
		readOnly = "push refused: this runner's git access is read"
		accepted = "ok refs/heads/work\n"
	)
	for _, tc := range []struct {
		access  executor.GitAccess
		req     request
		refusal string // empty: forwarded
		login   bool
	}{
		{executor.GitNone, uploadRefs, noGit, false},
		{executor.GitNone, fetch, noGit, false},
		{executor.GitNone, receiveRefs, noGit, false},
		{executor.GitNone, push, noGit, false},
		{executor.GitNone, otherRepo, noGit, false},
		{executor.GitNone, model, "", false},
		{executor.GitRead, uploadRefs, "", true},
		{executor.GitRead, fetch, "", true},
		{executor.GitRead, receiveRefs, readOnly, false},
		{executor.GitRead, push, readOnly, false},
		{executor.GitWrite, uploadRefs, "", true},
		{executor.GitWrite, fetch, "", true},
		{executor.GitWrite, receiveRefs, "", true},
		{executor.GitWrite, push, "", true},
	} {
		t.Run(string(tc.access)+" "+tc.req.method+" "+tc.req.path, func(t *testing.T) {
			calls, logins, pushes := 0, 0, 0
			upstream := roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				user, password, basic := r.BasicAuth()
				if tc.login && (!basic || user != fixtureUser || password != fixtureLogin) || !tc.login && r.Header.Get("Authorization") != "" {
					t.Error("unexpected authorization")
				}
				var status string
				if tc.req == push {
					status = fmt.Sprintf("%04x%s", len(accepted)+4, accepted)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(status))}, nil
			})
			p := profile("https://model.example.org")
			p.Transport = upstream
			h := sessionProxy{profile: p, repo: testRepo, branch: testBranch, access: tc.access, gitTransport: upstream,
				login: func(context.Context, string) (string, string, error) {
					logins++
					return fixtureUser, fixtureLogin, nil
				}, pushed: func() { pushes++ }}
			var body io.Reader
			if tc.req == push {
				body = strings.NewReader(pushBody(update(zeroID, oneID, "refs/heads/"+testBranch)))
			}
			request := httptest.NewRequest(tc.req.method, tc.req.path, body)
			request.Header.Set("Authorization", "Bearer untrusted")
			request.Header.Set("Content-Type", tc.req.ctype)
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			if tc.refusal == "" {
				if response.Code != http.StatusOK || calls != 1 {
					t.Fatalf("code %d, upstream calls %d", response.Code, calls)
				}
			} else if response.Code != http.StatusForbidden || calls != 0 || !strings.Contains(response.Body.String(), tc.refusal) {
				t.Fatalf("code %d, upstream calls %d, body %q", response.Code, calls, response.Body)
			}
			wantLogins := 0
			if tc.login {
				wantLogins = 1
			}
			if logins != wantLogins {
				t.Fatalf("credential requests %d", logins)
			}
			if (pushes == 1) != (tc.access == executor.GitWrite && tc.req == push) {
				t.Fatalf("recorded pushes %d", pushes)
			}
		})
	}
}

// Without git access the launch script receives no repository or branch, so
// the container gets no checkout and no git remote pointing at the host.
func TestContainerArgsGitAccess(t *testing.T) {
	o := runnerapi.Offer{Task: "task", Repo: testRepo, Branch: testBranch}
	for _, tc := range []struct {
		access       executor.GitAccess
		repo, branch string
	}{
		{"", "", ""},
		{executor.GitNone, "", ""},
		{executor.GitRead, testRepo, testBranch},
		{executor.GitWrite, testRepo, testBranch},
	} {
		args := containerArgs(profile("https://model.example.org"), o, tc.access, "/run/prompt", "/run/session.sock", "Test", "tester@example.org")
		i := slices.Index(args, launch)
		if i < 0 || len(args) < i+4 || args[i+2] != tc.repo || args[i+3] != tc.branch {
			t.Fatalf("access %q: launch arguments %q", tc.access, args[i+1:])
		}
		if tc.repo == "" && slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, testRepo) }) {
			t.Fatalf("access %q: repository in container arguments", tc.access)
		}
	}
}

// A profile's limits reach Docker as --cpus, --memory and an equal
// --memory-swap; a profile without them leaves the container uncapped.
func TestContainerArgsLimits(t *testing.T) {
	o := runnerapi.Offer{Task: "limits"}
	p := profile("https://model.example.org")
	p.Image = platformImages[codex]
	limited := func(args []string) bool {
		return slices.ContainsFunc(args, func(a string) bool {
			return strings.HasPrefix(a, "--cpus") || strings.HasPrefix(a, "--memory")
		})
	}
	if args := containerArgs(p, o, executor.GitNone, "/run/prompt", "/run/session.sock", "", ""); limited(args) {
		t.Fatalf("unlimited profile: %q", args)
	}
	p.CPUs, p.Memory = 1.5, "4g"
	args := containerArgs(p, o, executor.GitNone, "/run/prompt", "/run/session.sock", "", "")
	image := slices.Index(args, p.Image)
	for _, want := range []string{"--cpus=1.5", "--memory=4g", "--memory-swap=4g"} {
		if i := slices.Index(args, want); i < 0 || i > image {
			t.Fatalf("%s not a Docker option before the image: %q", want, args)
		}
	}
}

func TestProfileLimitsValidate(t *testing.T) {
	for _, tc := range []struct {
		cpus   float64
		memory string
		valid  bool
	}{
		{0, "", true},
		{2, "4g", true},
		{0.5, "512m", true},
		{-1, "", false},
		{math.Inf(1), "", false},
		{0, "0", false},
		{0, "4G", true},
		{0, "4gb", false},
		{0, "--privileged", false},
	} {
		p := profile("https://model.example.org")
		p.Image = platformImages[codex]
		p.CPUs, p.Memory = tc.cpus, tc.memory
		if (p.validate() == nil) != tc.valid {
			t.Errorf("cpus %v memory %q: valid %v", tc.cpus, tc.memory, !tc.valid)
		}
	}
}

func TestNewRejectsUnknownGitAccess(t *testing.T) {
	if _, err := New(Config{Directory: filepath.Join(t.TempDir(), "sessions"), GitAccess: "admin"}); err == nil || !strings.Contains(err.Error(), "none, read, write") {
		t.Fatalf("unknown git access: %v", err)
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
				if r.URL.Path != responsesPath {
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
			e, err := New(Config{Directory: filepath.Join(t.TempDir(), "sessions"), Profiles: []Profile{profile(server.URL)}, GitName: "Test", GitEmail: "tester@example.org", GitAccess: executor.GitWrite, GitTransport: gitTransport})
			if err != nil {
				t.Fatal(err)
			}
			o := runnerapi.Offer{Task: "task", Harness: codex, Kind: "test", Subscription: testSub, Provider: testProvider, Subject: "Check workspace isolation"}
			if !tc.stop {
				o.Repo = testRepo
				o.Branch = testBranch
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
	server := httptest.NewServer(gitBackend(t, bare))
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

// gitBackend serves git's smart HTTP protocol for the bare repository with
// git's own upload-pack and receive-pack. Every git install has them;
// git-http-backend is packaged separately on some systems.
func gitBackend(t *testing.T, bare string) http.Handler {
	t.Helper()
	prefix := "/" + filepath.Base(bare) + "/"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var service string
		advertise := r.Method == http.MethodGet
		switch rest := strings.TrimPrefix(r.URL.Path, prefix); {
		case !strings.HasPrefix(r.URL.Path, prefix):
		case advertise && rest == "info/refs" && r.URL.RawQuery == "service="+uploadPack:
			service = uploadPack
		case advertise && rest == "info/refs" && r.URL.RawQuery == "service="+receivePack:
			service = receivePack
		case r.Method == http.MethodPost && (rest == uploadPack || rest == receivePack):
			service = rest
		}
		if service == "" {
			http.NotFound(w, r)
			return
		}
		args := []string{"upload-pack", "--stateless-rpc"}
		if service == receivePack {
			args[0] = "receive-pack"
		}
		if advertise {
			args = append(args, "--advertise-refs")
		}
		v2 := strings.Contains(r.Header.Get("Git-Protocol"), "version=2")
		cmd := exec.CommandContext(t.Context(), "git", append(args, bare)...) // #nosec G204 G702 -- fixed fixture commands on the fixture repository.
		cmd.Env = os.Environ()
		if v2 {
			cmd.Env = append(cmd.Env, "GIT_PROTOCOL=version=2")
		}
		cmd.Stdin = r.Body
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		if err := cmd.Run(); err != nil {
			t.Logf("fixture %s: %v: %s", service, err, stderr.String())
			http.Error(w, "fixture git failed", http.StatusInternalServerError)
			return
		}
		if advertise {
			w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
			if !v2 {
				_, _ = io.WriteString(w, pktLine("# service="+service+"\n")+"0000")
			}
		} else {
			w.Header().Set("Content-Type", "application/x-"+service+"-result")
		}
		_, _ = w.Write(out.Bytes())
	})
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
	j.assistant(`{"summary":"token=private-value","questions":["Authorization: Bearer hidden-value"],"head":"c1","verdict":"approved",` +
		`"record":"password: record-value","proofs":[{"item":{"text":"secret=proof-value"},"answer":"agent"}]}`)
	r := j.result
	if r == nil || r.Head != "c1" || r.Verdict != "approved" || len(r.Proofs) != 1 || r.Proofs[0].Answer != "agent" {
		t.Fatalf("result = %+v", r)
	}
	for _, secret := range []string{"private-value", "hidden-value", "record-value", "proof-value"} {
		if strings.Contains(transcript.String(), secret) || strings.Contains(r.Summary+r.Questions[0]+r.Record+r.Proofs[0].Item.Text, secret) {
			t.Errorf("secret %q present in report or transcript", secret)
		}
	}
}

func TestPromptContextBundle(t *testing.T) {
	for _, tc := range []struct {
		name, attached, want string
		called               bool
	}{
		{"attached", `{"preview":true}`, `{"preview":true}`, false},
		{"host", "", `{"fromHost":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			e := &Executor{resolve: func(_ context.Context, ref string) (json.RawMessage, error) {
				called = true
				return json.RawMessage(`{"fromHost":true}`), nil
			}}
			prompt, err := e.prompt(t.Context(), runnerapi.Offer{Context: "context-ref", Bundle: json.RawMessage(tc.attached)})
			if err != nil {
				t.Fatal(err)
			}
			_, payload, _ := strings.Cut(string(prompt), "\n")
			var msg struct{ Bundle json.RawMessage }
			if err := json.Unmarshal([]byte(payload), &msg); err != nil || called != tc.called || string(msg.Bundle) != tc.want {
				t.Fatalf("prompt = %s, resolver called = %t", prompt, called)
			}
		})
	}
}
