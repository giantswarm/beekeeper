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

// muster takes the runner login's token for one of its audiences, never the
// token the runner sends Beekeeper.
func TestLocalExecutorMusterNeedsALoginAudience(t *testing.T) {
	dir := t.TempDir()
	const executorConfig = `executorConfig:
  directory: %q
  profiles:
    - {harness: codex, subscription: work, provider: openai, model: example, origin: "http://127.0.0.1:8080", workspace: project}
  muster: {url: "https://muster.example.org/mcp", audience: muster}
`
	for name, tc := range map[string]struct {
		credential string
		ok         bool
	}{
		"a token file": {credential: "tokenFile: beekeeper.token\n"}, // #nosec G101 -- a fixture path.
		// #nosec G101 -- fixture configurations without a secret.
		"a login without the audience": {credential: `login:
  issuerURL: https://dex.example.org
  clientID: beekeeper-runner
  redirectURLs: ["http://localhost:8000/callback"]
`},
		// #nosec G101 -- fixture configurations without a secret.
		"a login with the audience": {ok: true, credential: `login:
  issuerURL: https://dex.example.org
  clientID: beekeeper-runner
  redirectURLs: ["http://localhost:8000/callback"]
  audiences: {muster: [openid, offline_access, "audience:server:client_id:agent-platform"]}
`},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name+".yaml")
			config := "serverURL: https://beekeeper.example.org\norganization: example\nname: laptop\nreadingsFile: readings.yaml\n" +
				tc.credential + fmt.Sprintf(executorConfig, filepath.Join(dir, "sessions"))
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := runner.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = executorFactories["local"](cfg)
			if tc.ok != (err == nil) {
				t.Errorf("local executor: %v", err)
			}
		})
	}
}
