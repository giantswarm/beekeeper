package runner_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/internal/runner"
)

func TestLoadGitAccess(t *testing.T) {
	const base = "serverURL: https://beekeeper.example.org\norganization: example\nname: laptop\ntokenFile: token\nreadingsFile: readings.yaml\n"
	for _, tc := range []struct {
		name, git string
		want      executor.GitAccess
	}{
		{"default", "", executor.GitNone},
		{"none", "git: {access: none}\n", executor.GitNone},
		{"read", "git: {access: read}\n", executor.GitRead},
		{"write", "git: {access: write}\n", executor.GitWrite},
		{"unknown", "git: {access: admin}\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runner.yaml")
			if err := os.WriteFile(path, []byte(base+tc.git), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := runner.Load(path)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "git.access") || !strings.Contains(err.Error(), "none, read, write") {
					t.Fatalf("unknown git access: %v", err)
				}
				return
			}
			if err != nil || cfg.Git.Access != tc.want {
				t.Fatalf("git access %q, %v", cfg.Git.Access, err)
			}
		})
	}
}

func TestLoadNamesTheRunnerAndItsToken(t *testing.T) {
	dir := t.TempDir()
	load := func(config string) (runner.Config, error) {
		path := filepath.Join(dir, "runner.yaml")
		if err := os.WriteFile(path, []byte("serverURL: https://beekeeper.example.org\nreadingsFile: readings.yaml\n"+config), 0600); err != nil {
			t.Fatal(err)
		}
		return runner.Load(path)
	}
	cfg, err := load("organization: example\nname: laptop\ntokenFile: token\n")
	if err != nil || cfg.Organization != "example" || cfg.Name != "laptop" || cfg.TokenFile != filepath.Join(dir, "token") {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
	if cfg, err := load("organization: example\nname: laptop\ntokenFile: /var/run/secrets/beekeeper/token\n"); err != nil || cfg.TokenFile != "/var/run/secrets/beekeeper/token" {
		t.Fatalf("an absolute token file: %+v, %v", cfg, err)
	}
	for name, config := range map[string]string{
		"no organization":       "name: laptop\ntokenFile: token\n",
		"no name":               "organization: example\ntokenFile: token\n",
		"a name with a slash":   "organization: example\nname: a/b\ntokenFile: token\n",
		"no token file":         "organization: example\nname: laptop\n",
		"the former runner key": "organization: example\nname: laptop\ntokenFile: token\nkeyFile: key\n",
		"the former host token": "organization: example\nname: laptop\ntokenFile: token\nhostTokenFile: host.token\n",
	} {
		if _, err := load(config); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func TestLoadALoginAndAnOffer(t *testing.T) {
	dir := t.TempDir()
	load := func(config string) (runner.Config, error) {
		path := filepath.Join(dir, "runner.yaml")
		if err := os.WriteFile(path, []byte("serverURL: https://beekeeper.example.org\norganization: example\nname: laptop\nreadingsFile: readings.yaml\n"+config), 0600); err != nil {
			t.Fatal(err)
		}
		return runner.Load(path)
	}
	const logIn = `login:
  issuerURL: https://dex.example.org
  clientID: beekeeper-runner
  redirectURLs: [http://localhost:8000, http://localhost:18000]
`
	cfg, err := load(logIn + `offer:
  slots: 2
  focus: team:Example
  harnesses: [{name: claude, subscription: claude-work, provider: anthropic}]
  capabilities: [docker]
  limits: {maxLoad: 0.8}
`)
	if err != nil {
		t.Fatal(err)
	}
	if l := cfg.Login; l == nil || l.File != filepath.Join(dir, "login.json") || l.CAFile != "" || cfg.TokenFile != "" {
		t.Fatalf("login = %+v, tokenFile %q", l, cfg.TokenFile)
	}
	req := cfg.Registration()
	if req.Organization != organization || req.Name != "laptop" || req.Slots != 2 || req.Focus != "team:Example" ||
		len(req.Harnesses) != 1 || req.Harnesses[0].Subscription != "claude-work" || req.Limits.MaxLoad == nil || req.ServiceAccount != "" {
		t.Fatalf("registration = %+v", req)
	}
	cfg, err = load(logIn + "  file: state/login.json\n  caFile: /etc/ssl/dex.pem\n")
	if err != nil || cfg.Login.File != filepath.Join(dir, "state", "login.json") || cfg.Login.CAFile != "/etc/ssl/dex.pem" || cfg.Offer != nil {
		t.Fatalf("login files = %+v, %v", cfg.Login, err)
	}
	for name, config := range map[string]string{
		"a token file and a login": "tokenFile: token\n" + logIn,
		"a login without a client": "login: {issuerURL: https://dex.example.org, redirectURLs: [http://localhost:8000]}\n",
		"a remote redirect URL":    "login: {issuerURL: https://dex.example.org, clientID: c, redirectURLs: [http://example.org:8000]}\n",
		"an unknown login field":   logIn + "  clientSecret: s\n",
		"an offer's organization":  "tokenFile: token\noffer: {organization: example, slots: 1}\n",
		"an offer's account":       "tokenFile: token\noffer: {serviceAccount: builder, slots: 1}\n",
	} {
		if _, err := load(config); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}
