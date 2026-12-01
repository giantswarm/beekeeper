// beekeeper keeps an organization's agents working: muster Workflows offer
// it agent tasks, and it places each on a runner that may and can run it.
//
//	beekeeper serve --config <file>              the coordinator and the runner API
//	beekeeper runner --config <file>             run sessions on this host
//	beekeeper runner login --config <file>       log the runner's host in
//	beekeeper runner register --config <file>    register a runner
//	beekeeper runner deregister --config <file>  deregister a runner
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/giantswarm/mcp-toolkit/telemetry/logging"

	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/server"
)

const usage = `Usage:
  beekeeper serve --config <file>              run the coordinator and the runner API
  beekeeper runner --config <file>             run sessions on this host
  beekeeper runner login --config <file>       log the runner's host in
  beekeeper runner register --config <file>    register a runner
  beekeeper runner deregister --config <file>  deregister a runner

Run "beekeeper runner --help" for the runner commands' flags.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stderr)
	case "runner":
		return runRunner(args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		_, _ = fmt.Fprint(stderr, usage)
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "unknown command %q\n%s", args[0], usage)
	return 2
}

func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "the configuration file (YAML)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *path == "" || fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "serve takes --config <file> and nothing else\n%s", usage)
		return 2
	}
	cfg, err := config.Load(*path)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "configuration %s: %v\n", *path, err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log, shutdown, err := logging.Init(ctx, logging.WithServiceName("beekeeper"), logging.WithOutput(stderr))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "logging: %v\n", err)
		return 1
	}
	defer func() { _ = shutdown(context.WithoutCancel(ctx)) }()

	if err := server.Run(ctx, cfg, log); err != nil {
		log.Error("beekeeper serve stopped", "error", err)
		return 1
	}
	return 0
}
