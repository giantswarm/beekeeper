package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	runnerCmd  = "runner"
	serveCmd   = "serve"
	configFlag = "--config"
)

func TestRun(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(bad, []byte("installation: example\n"), 0o600); err != nil {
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
		{"runner help", []string{runnerCmd, "--help"}, 0, "-executor"},
		{"runner without configuration", []string{runnerCmd}, 2, "runner takes --config"},
		{"unknown executor", []string{runnerCmd, configFlag, bad, "--executor", "missing"}, 2, "unknown executor"},
		{"serve without a configuration", []string{serveCmd}, 2, "serve takes --config <file>"},
		{"serve with a missing configuration", []string{serveCmd, configFlag, filepath.Join(t.TempDir(), "none.yaml")}, 1, "no such file"},
		{"serve with an invalid configuration", []string{serveCmd, configFlag, bad}, 1, "oidc.issuerURL must be an https URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := run(tt.args, &out); code != tt.code || !strings.Contains(out.String(), tt.output) {
				t.Errorf("run(%v) = %d, %q; want %d and %q", tt.args, code, out.String(), tt.code, tt.output)
			}
		})
	}
}
