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
