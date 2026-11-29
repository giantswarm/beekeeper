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
	const base = "serverURL: https://beekeeper.example.org\nkeyFile: key\nhostTokenFile: host.token\nreadingsFile: readings.yaml\n"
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
