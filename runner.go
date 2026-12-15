package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/internal/executor/fake"
	"github.com/giantswarm/beekeeper/internal/executor/local"
	"github.com/giantswarm/beekeeper/internal/runner"
	"github.com/giantswarm/beekeeper/internal/runner/login"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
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
	if settings.Muster != nil {
		token, err := musterToken(cfg, settings.Muster.Audience)
		if err != nil {
			return nil, err
		}
		settings.MusterToken = token
	}
	return local.New(settings)
}

// musterToken is the runner login's token for muster: the host's own login,
// for muster's audience alone, never the token the runner sends Beekeeper.
func musterToken(cfg runner.Config, audience string) (func(context.Context) (string, error), error) {
	if cfg.Login == nil || audience == "" || len(cfg.Login.Audiences[audience]) == 0 {
		return nil, errors.New("muster.audience must name one of login.audiences")
	}
	source, err := login.NewSource(*cfg.Login)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (string, error) { return source.Audience(ctx, audience) }, nil
}

const runnerUsage = `Usage:
  beekeeper runner --config <file> [--executor <name>]
      run sessions on this host
  beekeeper runner login --config <file> [--no-browser]
      log the host in at the configuration's issuer
  beekeeper runner register --config <file> [--name <name>] [--kind <kind>] [--service-account <name>]
      register the configuration's runner, or bind a cluster runner to its ServiceAccount
  beekeeper runner deregister --config <file> [--name <name>]
      deregister a runner
`

func runRunner(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "login":
			return runnerLogin(args[1:], stdout, stderr)
		case "register":
			return runnerRegister(args[1:], stdout, stderr)
		case "deregister":
			return runnerDeregister(args[1:], stdout, stderr)
		}
	}
	fs, path := runnerFlags("runner", stderr)
	name := fs.String("executor", "fake", "session executor (fake, local, platform)")
	if code, ok := parseRunner(fs, path, args); !ok {
		return code
	}
	newExecutor := executorFactories[*name]
	if newExecutor == nil {
		_, _ = fmt.Fprintf(stderr, "unknown executor %q\n", *name)
		return 2
	}
	cfg, ok := loadRunner(*path, stderr)
	if !ok {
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

// runnerLogin logs the host in and keeps the login in the configured file.
func runnerLogin(args []string, stdout, stderr io.Writer) int {
	fs, path := runnerFlags("runner login", stderr)
	noBrowser := fs.Bool("no-browser", false, "print the login URL without opening a browser")
	if code, ok := parseRunner(fs, path, args); !ok {
		return code
	}
	cfg, ok := loadRunner(*path, stderr)
	if !ok {
		return 1
	}
	if cfg.Login == nil {
		_, _ = fmt.Fprintf(stderr, "configuration %s has no login\n", *path)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o := login.Options{Out: stderr}
	if !*noBrowser {
		o.Open = openBrowser
	}
	if err := login.Login(ctx, *cfg.Login, o); err != nil {
		_, _ = fmt.Fprintf(stderr, "login: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "logged in, kept in %s\n", cfg.Login.File)
	return 0
}

// runnerRegister registers the configuration's runner and offer, or binds
// a cluster runner to its ServiceAccount, with the configuration's
// credential.
func runnerRegister(args []string, stdout, stderr io.Writer) int {
	fs, path := runnerFlags("runner register", stderr)
	name := fs.String("name", "", "the runner (default: the configuration's name)")
	kind := fs.String("kind", "", "the runner's kind: local, cluster or responder (default: the offer's, or cluster with --service-account)")
	serviceAccount := fs.String("service-account", "", "bind a cluster runner to this ServiceAccount of the organization's namespace")
	if code, ok := parseRunner(fs, path, args); !ok {
		return code
	}
	cfg, ok := loadRunner(*path, stderr)
	if !ok {
		return 1
	}
	req := cfg.Registration()
	switch {
	case *serviceAccount != "":
		// A cluster runner sends its own offer when it starts.
		req = runnerapi.RegisterRequest{Organization: cfg.Organization, Kind: v1alpha1.RunnerCluster, ServiceAccount: *serviceAccount}
	case cfg.Offer == nil:
		_, _ = fmt.Fprintf(stderr, "configuration %s has no offer to register; bind a cluster runner with --service-account\n", *path)
		return 1
	}
	req.Name = cmp.Or(*name, cfg.Name)
	if *kind != "" {
		req.Kind = v1alpha1.RunnerKind(*kind)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := runner.Register(ctx, cfg, req)
	if err != nil {
		return failed(stderr, "register", *path, err)
	}
	result := "updated"
	if res.Created {
		result = "registered"
	}
	_, _ = fmt.Fprintf(stdout, "%s %s/%s\n", result, req.Organization, res.Runner)
	return 0
}

// runnerDeregister deregisters a runner with the configuration's
// credential.
func runnerDeregister(args []string, stdout, stderr io.Writer) int {
	fs, path := runnerFlags("runner deregister", stderr)
	name := fs.String("name", "", "the runner (default: the configuration's name)")
	if code, ok := parseRunner(fs, path, args); !ok {
		return code
	}
	cfg, ok := loadRunner(*path, stderr)
	if !ok {
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runnerName := cmp.Or(*name, cfg.Name)
	if err := runner.Deregister(ctx, cfg, runnerName); err != nil {
		return failed(stderr, "deregister", *path, err)
	}
	_, _ = fmt.Fprintf(stdout, "deregistered %s/%s\n", cfg.Organization, runnerName)
	return 0
}

// runnerFlags is a runner command's flag set, with its --config.
func runnerFlags(name string, stderr io.Writer) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "%s\nFlags of beekeeper %s:\n", runnerUsage, name)
		fs.PrintDefaults()
	}
	return fs, fs.String("config", "", "the runner configuration file (YAML)")
}

// parseRunner parses a runner command's flags. Not ok ends the command with
// the code.
func parseRunner(fs *flag.FlagSet, path *string, args []string) (code int, ok bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 2, false
	}
	if *path == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintf(fs.Output(), "%s takes --config <file>\n%s", fs.Name(), runnerUsage)
		return 2, false
	}
	return 0, true
}

func loadRunner(path string, stderr io.Writer) (runner.Config, bool) {
	cfg, err := runner.Load(path)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "configuration %s: %v\n", path, err)
		return cfg, false
	}
	return cfg, true
}

// failed reports a refused command, and what a lapsed login needs.
func failed(stderr io.Writer, command, path string, err error) int {
	_, _ = fmt.Fprintf(stderr, "%s: %v\n", command, err)
	if errors.Is(err, login.ErrLoginRequired) {
		_, _ = fmt.Fprintf(stderr, "run `beekeeper runner login --config %s`\n", path)
	}
	return 1
}

// openBrowser opens a URL in the desktop's browser, if it has one.
func openBrowser(url string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	cmd := exec.Command(name, url) // #nosec G204 -- the issuer's login URL, as one argument.
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
