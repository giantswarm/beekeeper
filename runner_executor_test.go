package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/giantswarm/beekeeper/internal/executor/local"
	"github.com/giantswarm/beekeeper/internal/runner"
)

func TestLocalExecutorFactory(t *testing.T) {
	dir := t.TempDir()
	const bundle = `{"subject":"example"}`
	if err := os.WriteFile(filepath.Join(dir, "brief.json"), []byte(bundle), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "runner.yaml")
	config := fmt.Sprintf(`serverURL: https://beekeeper.example.org
organization: example
name: laptop
tokenFile: beekeeper.token
readingsFile: readings.yaml
contextFiles: {example: brief.json}
executorConfig:
  directory: %q
  profiles:
    - {harness: codex, subscription: work, provider: openai, model: example, origin: "http://127.0.0.1:8080"}
    - {harness: claude, subscription: work, provider: anthropic, model: example, origin: "https://api.example.org", credential: [secret-tool, lookup, beekeeper, work]}
`, filepath.Join(dir, "sessions"))
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := runner.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	exec, err := executorFactories["local"](cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := exec.(*local.Executor); !ok {
		t.Fatalf("got %T from the local factory", exec)
	}
	got, err := cfg.ResolveContext(t.Context(), "example")
	if err != nil || string(got) != bundle {
		t.Fatalf("mapped context = %s, %v", got, err)
	}
	if _, err := cfg.ResolveContext(t.Context(), path); err == nil {
		t.Fatal("unmapped file path accepted as context")
	}
}
