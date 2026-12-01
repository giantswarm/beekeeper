package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/internal/executor/fake"
	"github.com/giantswarm/beekeeper/internal/executor/local"
	"github.com/giantswarm/beekeeper/internal/runner"
)

// Factories are wired by the runner host. A local or platform factory can
// close over its host-authenticated clients (including per-service
// audiences). The runner's Beekeeper token and the organization's principal
// are never executor credentials.
var executorFactories = map[string]func(runner.Config) (executor.Executor, error){
	"fake":     func(runner.Config) (executor.Executor, error) { return fake.New(time.Second), nil },
	"local":    newLocalExecutor,
	"platform": newPlatformExecutor,
}

func decodeExecutorConfig(cfg runner.Config, out any) error {
	if len(cfg.ExecutorConfig) == 0 {
		return errors.New("executorConfig is required")
	}
	return decodeStrict(cfg.ExecutorConfig, out)
}

func decodeStrict(data json.RawMessage, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out)
}

func newLocalExecutor(cfg runner.Config) (executor.Executor, error) {
	var settings local.Config
	if err := decodeExecutorConfig(cfg, &settings); err != nil {
		return nil, err
	}
	if len(settings.Profiles) == 0 {
		return nil, errors.New("at least one local profile is required")
	}
	settings.ResolveContext = cfg.ResolveContext
	settings.GitAccess = cfg.Git.Access
	return local.New(settings)
}

func runRunner(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("runner", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "the runner configuration file (YAML)")
	name := fs.String("executor", "fake", "session executor (fake, local, platform)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *path == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "runner takes --config <file> and an optional --executor <name>")
		return 2
	}
	newExecutor := executorFactories[*name]
	if newExecutor == nil {
		_, _ = fmt.Fprintf(stderr, "unknown executor %q\n", *name)
		return 2
	}
	cfg, err := runner.Load(*path)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "configuration %s: %v\n", *path, err)
		return 1
	}
	exec, err := newExecutor(cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "executor %s: %v\n", *name, err)
		return 1
	}
	if closer, ok := exec.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(stderr, nil))
	if err := runner.Run(ctx, cfg, exec, log); err != nil {
		log.Error("beekeeper runner stopped", "error", err)
		return 1
	}
	return 0
}
