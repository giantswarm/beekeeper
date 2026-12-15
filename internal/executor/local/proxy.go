package local

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/giantswarm/beekeeper/internal/executor"
)

const (
	uploadPack  = "git-upload-pack"
	receivePack = "git-receive-pack"
)

// gitLogin reads the host's git login only after the request matched the
// offered repository, a smart HTTP route and the runner's git access.
// Helpers execute outside the workspace.
func gitLogin(ctx context.Context, repo string) (string, string, error) {
	cmd := exec.CommandContext(ctx, "git", "-c", "credential.useHttpPath=true", "credential", "fill") // #nosec G702 -- fixed command and flags, validated repo is data on stdin.
	cmd.Dir = "/"                                                                                     // Never discover a checkout's repository-local helper.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=Never")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\npath=" + repo + ".git\n\n")
	out, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("host git login unavailable")
	}
	var user, password string
	for line := range strings.SplitSeq(string(out), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "username":
			user = v
		case "password":
			password = v
		}
	}
	if user == "" || password == "" {
		return "", "", fmt.Errorf("host git login incomplete")
	}
	return user, password, nil
}

type sessionProxy struct {
	profile Profile
	repo    string
	// branch is the offered branch, the only ref a push may update. Without
	// one, every push is refused.
	branch string
	// access refuses every git request under none and receive-pack under read.
	access executor.GitAccess
	// Production uses the host's git credential helper and GitHub's HTTPS endpoint.
	gitTransport http.RoundTripper
	// login is the host's git login, or the person's through a workspace.
	login  func(context.Context, string) (string, string, error)
	pushed func()
}

func (p sessionProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.URL.IsAbs() || r.URL.RawPath != "" || path == "" {
		http.NotFound(w, r)
		return
	}
	if path == "/ready" && r.Method == http.MethodGet {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if strings.HasPrefix(path, "/git/") && !p.access.Authenticated() {
		http.Error(w, "git refused: this runner's git access is "+string(p.access), http.StatusForbidden)
		return
	}
	gitPath := "/git/" + p.repo + ".git"
	git := p.repo != "" && strings.HasPrefix(path, gitPath+"/")
	var target string
	transport := p.profile.Transport
	if git {
		service, ok := gitRoute(r, strings.TrimPrefix(path, gitPath))
		if !ok {
			http.NotFound(w, r)
			return
		}
		if service == receivePack && !p.access.CanPush() {
			http.Error(w, "push refused: this runner's git access is "+string(p.access), http.StatusForbidden)
			return
		}
		if path == gitPath+"/"+receivePack {
			// Only the offered branch may change: the host's login could
			// push to any ref, delete branches and create tags.
			read, updates, err := readUpdates(r.Body)
			if err != nil {
				http.Error(w, "push refused: "+err.Error(), http.StatusBadRequest)
				return
			}
			if p.refuseUpdates(w, r, updates) {
				return
			}
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(read), r.Body), r.Body}
		}
		target = "https://github.com" + strings.TrimPrefix(path, "/git")
		transport = p.gitTransport
	} else {
		if r.Method != http.MethodPost || !p.modelRoute(path) ||
			(r.URL.RawQuery != "" && r.URL.RawQuery != "beta=true") {
			http.NotFound(w, r)
			return
		}
		target = strings.TrimSuffix(p.profile.Origin, "/") + path
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body) // #nosec G704 -- fixed GitHub host or host-configured model origin, allowlisted paths.
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	req.ContentLength = r.ContentLength
	for _, header := range []string{"Content-Type", "Accept", "Git-Protocol", "Anthropic-Version", "Anthropic-Beta"} {
		if v := r.Header.Get(header); v != "" {
			req.Header.Set(header, v)
		}
	}
	if git {
		user, password, err := p.login(r.Context(), p.repo)
		if err != nil {
			// The host's login says only that it failed; muster says why,
			// such as the grant to connect, and never with a token.
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		req.SetBasicAuth(user, password)
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	// RoundTrip performs one hop. A redirect cannot carry credentials elsewhere.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		http.Error(w, "upstream redirect refused", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	var body io.Reader = resp.Body
	// The receive-pack status is short pkt-lines. Inspect them in flight,
	// including reports framed inside sideband 1, without retaining pack data.
	if git && path == gitPath+"/"+receivePack && resp.StatusCode == http.StatusOK {
		status := &pushStatus{}
		body = io.TeeReader(resp.Body, status)
		defer func() {
			if status.ok {
				p.pushed()
			}
		}()
	}
	_, _ = io.Copy(flushingWriter{w}, body)
}

func (p sessionProxy) modelRoute(path string) bool {
	switch path {
	case "/v1/responses":
		return p.profile.Harness == codex
	case "/v1/messages", "/v1/messages/count_tokens":
		return p.profile.Harness != codex
	}
	return false
}

// gitRoute returns the smart HTTP service of an allowed git request.
func gitRoute(r *http.Request, suffix string) (string, bool) {
	var service string
	switch suffix {
	case "/info/refs":
		var query bool
		service, query = strings.CutPrefix(r.URL.RawQuery, "service=")
		if r.Method != http.MethodGet || !query {
			return "", false
		}
	case "/" + uploadPack, "/" + receivePack:
		service = suffix[1:]
		if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/x-"+service+"-request" {
			return "", false
		}
	default:
		return "", false
	}
	return service, service == uploadPack || service == receivePack
}

type flushingWriter struct{ http.ResponseWriter }

func (w flushingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}

// receive-pack can return plain status packets or multiplex them inside
// sideband channel 1. Hook output (channel 2) and rejected refs do not count.
type pushStatus struct {
	outer, inner []byte
	ok           bool
}

func (s *pushStatus) Write(b []byte) (int, error) {
	accepted := func(line []byte) {
		if bytes.HasPrefix(line, []byte("ok refs/")) {
			s.ok = true
		}
	}
	s.outer = packets(append(s.outer, b...), func(payload []byte) {
		if len(payload) > 0 && payload[0] == 1 {
			s.inner = packets(append(s.inner, payload[1:]...), accepted)
		} else {
			accepted(payload)
		}
	})
	return len(b), nil
}

func packets(data []byte, visit func([]byte)) []byte {
	for len(data) >= 4 {
		n, err := strconv.ParseUint(string(data[:4]), 16, 16)
		if err != nil {
			return nil
		}
		if n < 4 {
			data = data[4:]
			continue
		}
		if uint64(len(data)) < n {
			break
		}
		visit(data[4:n])
		data = data[n:]
	}
	return data
}
