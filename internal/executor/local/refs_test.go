package local

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giantswarm/beekeeper/internal/executor"
)

const (
	zeroID     = "0000000000000000000000000000000000000000"
	oneID      = "1111111111111111111111111111111111111111"
	twoID      = "2222222222222222222222222222222222222222"
	workRef    = "refs/heads/" + testBranch
	mainRef    = "refs/heads/main"
	reportCaps = "report-status side-band-64k agent=git/2.50.0"
	packData   = "PACK\x00\x00\x00\x02pack data"
	onlyWork   = "this session may push only refs/heads/" + testBranch
)

func update(old, new, ref string) string { return old + " " + new + " " + ref }

// pushBody is a receive-pack request: its commands, the first with the
// capabilities, a flush, and pack data.
func pushBody(commands ...string) string { return pushBodyCaps(reportCaps, commands...) }

func pushBodyCaps(caps string, commands ...string) string {
	var b strings.Builder
	for i, c := range commands {
		if i == 0 && caps != "" {
			c += "\x00" + caps
		}
		b.WriteString(pktLine(c + "\n"))
	}
	return b.String() + "0000" + packData
}

// A push reaches GitHub only if its every command updates the offered
// branch. A refused push gets each ref's reason in the report the client
// asked for, and the host's login is never read for it.
func TestPushRefs(t *testing.T) {
	refused := func(reasons ...string) string {
		var lines []string
		for _, r := range reasons {
			lines = append(lines, "beekeeper: "+r)
		}
		return strings.Join(lines, "|")
	}
	for _, tc := range []struct {
		name, branch, body string
		status             int
		// refusals are the ng reasons in order; empty: forwarded.
		refusals string
	}{
		{"create the branch", testBranch, pushBody(update(zeroID, oneID, workRef)), 200, ""},
		{"update the branch", testBranch, pushBody(update(oneID, twoID, workRef)), 200, ""},
		{"force the branch", testBranch, pushBody(update(twoID, oneID, workRef)), 200, ""},
		{"shallow client", testBranch, pktLine("shallow "+oneID+"\n") + pushBody(update(oneID, twoID, workRef)), 200, ""},
		{"SHA-256", testBranch, pushBody(update(strings.Repeat("0", 64), strings.Repeat("a", 64), workRef)), 200, ""},
		{"a probe without commands", testBranch, "0000", 200, ""},
		{"main", testBranch, pushBody(update(oneID, twoID, mainRef)), 200, refused(onlyWork)},
		{"a tag", testBranch, pushBody(update(zeroID, oneID, "refs/tags/v1.0.0")), 200, refused(onlyWork)},
		{"another branch", testBranch, pushBody(update(zeroID, oneID, "refs/heads/work-2")), 200, refused(onlyWork)},
		{"a branch named like it", testBranch, pushBody(update(zeroID, oneID, "refs/heads/"+testBranch+"/x")), 200, refused(onlyWork)},
		{"delete the branch", testBranch, pushBody(update(oneID, zeroID, workRef)), 200, refused("this session may not delete its branch")},
		{"no offered branch", "", pushBody(update(zeroID, oneID, workRef)), 200, refused("this session was offered no branch to push to")},
		{"the branch with main", testBranch, pushBody(update(oneID, twoID, workRef), update(oneID, twoID, mainRef)), 200,
			refused("not pushed: another ref of this push was refused", onlyWork)},
		{"without a report", testBranch, pushBodyCaps("", update(oneID, twoID, mainRef)), 403, ""},
		{"signed", testBranch, pktLine("push-cert\x00"+reportCaps+"\n") + "0000", 400, ""},
		{"malformed length", testBranch, "00zz", 400, ""},
		{"truncated", testBranch, pktLine(update(oneID, twoID, workRef))[:20], 400, ""},
		{"not an object ID", testBranch, pushBody(update("main", twoID, workRef)), 400, ""},
		{"not a ref", testBranch, pushBody(update(oneID, twoID, "HEAD")), 400, ""},
		{"over 1 MiB of commands", testBranch, strings.Repeat(pktLine(update(oneID, twoID, workRef)+"\n"), 12000) + "0000", 400, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var forwarded string
			calls, logins := 0, 0
			upstream := roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				b, err := io.ReadAll(r.Body)
				forwarded = string(b)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, err
			})
			h := sessionProxy{profile: profile("https://model.example.org"), repo: testRepo, branch: tc.branch, access: executor.GitWrite,
				gitTransport: upstream, pushed: func() {}, login: func(context.Context, string) (string, string, error) {
					logins++
					return fixtureUser, fixtureLogin, nil
				}}
			request := httptest.NewRequest(http.MethodPost, "/git/"+testRepo+".git/"+receivePack, strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/x-"+receivePack+"-request")
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			if response.Code != tc.status {
				t.Fatalf("code %d, body %q", response.Code, response.Body)
			}
			forward := tc.status == 200 && tc.refusals == ""
			if forward != (calls == 1) || forward != (logins == 1) || forward && forwarded != tc.body {
				t.Fatalf("upstream calls %d, logins %d, forwarded %q", calls, logins, forwarded)
			}
			if tc.refusals != "" {
				if got := reportReasons(t, response.Body.String()); got != tc.refusals {
					t.Fatalf("reasons %q, want %q", got, tc.refusals)
				}
			}
		})
	}
}

// A client that negotiated no side-band gets the report as bare pkt-lines.
func TestPushReportWithoutSideBand(t *testing.T) {
	h := sessionProxy{profile: profile("https://model.example.org"), repo: testRepo, branch: testBranch, access: executor.GitWrite,
		gitTransport: roundTrip(func(*http.Request) (*http.Response, error) {
			t.Fatal("a refused push reached GitHub")
			return nil, nil
		}),
		login: func(context.Context, string) (string, string, error) {
			t.Fatal("a refused push read the host's login")
			return "", "", nil
		}}
	body := pushBodyCaps("report-status", update(oneID, twoID, workRef), update(oneID, twoID, mainRef))
	request := httptest.NewRequest(http.MethodPost, "/git/"+testRepo+".git/"+receivePack, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/x-"+receivePack+"-request")
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	want := pktLine("unpack ok\n") +
		pktLine("ng "+workRef+" beekeeper: not pushed: another ref of this push was refused\n") +
		pktLine("ng "+mainRef+" beekeeper: "+onlyWork+"\n") + "0000"
	if response.Code != http.StatusOK || response.Body.String() != want ||
		response.Header().Get("Content-Type") != "application/x-git-receive-pack-result" {
		t.Fatalf("code %d, type %q, body %q, want %q", response.Code, response.Header().Get("Content-Type"), response.Body, want)
	}
}

// reportReasons reads a side-band-64k report-status: "unpack ok", then one
// "ng <ref> <reason>" per command, joined with |.
func reportReasons(t *testing.T, body string) string {
	t.Helper()
	var inner []byte
	rest := packets([]byte(body), func(p []byte) {
		if len(p) == 0 || p[0] != 1 {
			t.Fatalf("packet outside band 1: %q", p)
		}
		inner = append(inner, p[1:]...)
	})
	if len(rest) != 0 || !strings.HasSuffix(body, "0000") {
		t.Fatalf("unframed report %q", body)
	}
	var lines []string
	if rest := packets(inner, func(p []byte) { lines = append(lines, strings.TrimSuffix(string(p), "\n")) }); len(rest) != 0 {
		t.Fatalf("incomplete report %q", inner)
	}
	if len(lines) == 0 || lines[0] != "unpack ok" {
		t.Fatalf("report %q", lines)
	}
	var reasons []string
	for _, l := range lines[1:] {
		f := strings.SplitN(l, " ", 3)
		if len(f) != 3 || f[0] != "ng" {
			t.Fatalf("status line %q", l)
		}
		reasons = append(reasons, f[2])
	}
	return strings.Join(reasons, "|")
}

// A real git client pushes through the proxy to a fixture of GitHub: the
// offered branch goes through, main, a tag, another branch and a delete are
// refused with their reason in git's own output, and nothing else changes on
// the remote.
func TestGitPushThroughTheProxy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	transport, bare := fixtureGitHub(t)
	pushes := 0
	proxy := httptest.NewServer(sessionProxy{profile: profile("https://model.example.org"), repo: testRepo, branch: testBranch,
		access: executor.GitWrite, gitTransport: transport, pushed: func() { pushes++ },
		login: func(context.Context, string) (string, string, error) { return fixtureLogin, "fixture-password", nil }})
	defer proxy.Close()

	work := filepath.Join(t.TempDir(), "work")
	gitFixture(t, "clone", proxy.URL+"/git/"+testRepo+".git", work)
	commit := func(name string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, "-C", work, "add", name)
		gitFixture(t, "-C", work, "-c", "user.name=Test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-m", name)
		return gitFixture(t, "-C", work, "rev-parse", "HEAD")
	}
	remote := func(ref string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", "--git-dir", bare, "rev-parse", "--verify", "--quiet", ref).Output() // #nosec G204 -- fixture command.
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	push := func(refspecs ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", work, "push", "--porcelain", "origin"}, refspecs...)...) // #nosec G204 -- fixture command.
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	main := remote(mainRef)
	first := commit("one")
	if out, err := push("HEAD:" + workRef); err != nil || remote(workRef) != first || pushes != 1 {
		t.Fatalf("push of the offered branch: %v\n%s", err, out)
	}
	second := commit("two")
	gitFixture(t, "-C", work, "-c", "tag.gpgsign=false", "tag", "v1.0.0")
	for _, tc := range []struct{ name, refspec, reason string }{
		{"main", "HEAD:" + mainRef, onlyWork},
		{"a tag", "refs/tags/v1.0.0", onlyWork},
		{"another branch", "HEAD:refs/heads/other", onlyWork},
		{"delete the branch", ":" + workRef, "this session may not delete its branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := push(tc.refspec)
			if err == nil || !strings.Contains(out, "[remote rejected]") || !strings.Contains(out, "beekeeper: "+tc.reason) {
				t.Fatalf("push %s: %v\n%s", tc.refspec, err, out)
			}
		})
	}
	t.Run("the branch with main", func(t *testing.T) {
		out, err := push("HEAD:"+workRef, "HEAD:"+mainRef)
		if err == nil || strings.Count(out, "[remote rejected]") != 2 {
			t.Fatalf("push: %v\n%s", err, out)
		}
	})
	if remote(mainRef) != main || remote(workRef) != first || remote("refs/tags/v1.0.0") != "" || remote("refs/heads/other") != "" || pushes != 1 {
		t.Fatalf("the remote changed: main %s, %s %s, pushes %d", remote(mainRef), workRef, remote(workRef), pushes)
	}
	if out, err := push("HEAD:" + workRef); err != nil || remote(workRef) != second || pushes != 2 {
		t.Fatalf("second push of the offered branch: %v\n%s", err, out)
	}
}
