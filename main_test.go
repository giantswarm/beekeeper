package main

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/giantswarm/beekeeper/internal/runner"
	"github.com/giantswarm/beekeeper/internal/runner/login/logintest"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	runnerCmd   = "runner"
	serveCmd    = "serve"
	loginCmd    = "login"
	registerCmd = "register"
	configFlag  = "--config"
	helpFlag    = "--help"
)

func TestRun(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(bad, []byte("installation: example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokenConfig := filepath.Join(t.TempDir(), "runner.yaml")
	const runnerConfig = "serverURL: https://beekeeper.example.org\norganization: example\nname: laptop\ntokenFile: token\nreadingsFile: readings.yaml\n"
	if err := os.WriteFile(tokenConfig, []byte(runnerConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		args   []string
		code   int
		output string
	}{
		{"no command", nil, 2, "Usage:"},
		{"help", []string{"help"}, 0, "beekeeper serve --config"},
		{"an unknown command", []string{"brew"}, 2, `unknown command "brew"`},
		{"runner help", []string{runnerCmd, helpFlag}, 0, "-executor"},
		{"runner without configuration", []string{runnerCmd}, 2, "runner takes --config"},
		{"runner help names its commands", []string{runnerCmd, helpFlag}, 0, "beekeeper runner register --config"},
		{"login help", []string{runnerCmd, loginCmd, helpFlag}, 0, "-no-browser"},
		{"register without configuration", []string{runnerCmd, registerCmd}, 2, "runner register takes --config"},
		{"login without a login", []string{runnerCmd, loginCmd, configFlag, tokenConfig}, 1, "has no login"},
		{"register without an offer", []string{runnerCmd, registerCmd, configFlag, tokenConfig}, 1, "has no offer"},
		{"unknown executor", []string{runnerCmd, configFlag, bad, "--executor", "missing"}, 2, "unknown executor"},
		{"serve without a configuration", []string{serveCmd}, 2, "serve takes --config <file>"},
		{"serve with a missing configuration", []string{serveCmd, configFlag, filepath.Join(t.TempDir(), "none.yaml")}, 1, "no such file"},
		{"serve with an invalid configuration", []string{serveCmd, configFlag, bad}, 1, "oidc.issuerURL must be an https URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := run(tt.args, &out, &out); code != tt.code || !strings.Contains(out.String(), tt.output) {
				t.Errorf("run(%v) = %d, %q; want %d and %q", tt.args, code, out.String(), tt.code, tt.output)
			}
		})
	}
}

func TestRunnerCommands(t *testing.T) {
	issuer := logintest.NewIssuer(t)
	type request struct{ path, bearer, body string }
	requests := make(chan request, 1)
	replies := make(chan func(http.ResponseWriter), 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		requests <- request{r.URL.Path, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), string(body)}
		(<-replies)(w)
	}))
	t.Cleanup(srv.Close)
	reply := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}

	dir := t.TempDir()
	l := issuer.Config(filepath.Join(dir, "login.json"))
	cfg := runner.Config{
		ServerURL: srv.URL, Organization: "example", Name: "laptop", Login: &l, ReadingsFile: "readings.yaml",
		Offer: &runner.Offer{Slots: 2, Harnesses: []runnerapi.Harness{{Name: "claude", Subscription: "claude-work", Provider: "anthropic"}}},
	}
	b, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "runner.yaml")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}

	// The host logs in at the URL the command prints.
	stderr, printed := io.Pipe()
	var stdout bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run([]string{runnerCmd, loginCmd, configFlag, path, "--no-browser"}, &stdout, printed)
		_ = printed.Close()
	}()
	lines := bufio.NewScanner(stderr)
	if !lines.Scan() {
		t.Fatal("login printed no URL")
	}
	authURL, ok := strings.CutPrefix(lines.Text(), "Log in at ")
	if !ok {
		t.Fatalf("login printed %q", lines.Text())
	}
	go func() { _, _ = io.Copy(io.Discard, stderr) }()
	if err := issuer.Browser(authURL); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 || !strings.Contains(stdout.String(), "logged in") {
		t.Fatalf("login = %d, %q", code, stdout.String())
	}

	for _, tt := range []struct {
		name   string
		args   []string
		reply  func(http.ResponseWriter)
		path   string
		body   string
		code   int
		output string
	}{
		{
			"register the configuration's runner", []string{registerCmd},
			reply(http.StatusCreated, `{"runner":"laptop","created":true}`), runnerapi.PathRegister,
			`{"organization":"example","name":"laptop","slots":2,"harnesses":[{"name":"claude","subscription":"claude-work","provider":"anthropic"}],"limits":{}}`,
			0, "registered example/laptop",
		},
		{
			"bind a cluster runner", []string{registerCmd, "--name", "builder", "--service-account", "beekeeper-runner"},
			reply(http.StatusOK, `{"runner":"builder","created":false}`), runnerapi.PathRegister,
			`{"organization":"example","name":"builder","kind":"cluster","slots":0,"limits":{},"serviceAccount":"beekeeper-runner"}`,
			0, "updated example/builder",
		},
		{
			"deregister a runner", []string{"deregister", "--name", "builder"},
			reply(http.StatusOK, `{}`), runnerapi.PathDeregister,
			`{"organization":"example","runner":"builder"}`,
			0, "deregistered example/builder",
		},
		{
			"a refused registration", []string{registerCmd},
			reply(http.StatusConflict, `{"status":409,"detail":"conflict: runner laptop is another host's"}`), runnerapi.PathRegister,
			"", 1, "runner laptop is another host's",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			replies <- tt.reply
			var out bytes.Buffer
			code := run(append(append([]string{runnerCmd}, tt.args...), configFlag, path), &out, &out)
			req := <-requests
			if req.path != runnerapi.PathPrefix+tt.path || req.bearer != issuer.IDToken() {
				t.Errorf("request to %s with bearer %q", req.path, req.bearer)
			}
			if tt.body != "" && req.body != tt.body {
				t.Errorf("body = %s, want %s", req.body, tt.body)
			}
			if code != tt.code || !strings.Contains(out.String(), tt.output) {
				t.Errorf("run = %d, %q; want %d and %q", code, out.String(), tt.code, tt.output)
			}
		})
	}
}
