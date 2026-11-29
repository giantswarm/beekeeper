// beekeeper keeps an organization's agents working: runs offer it agent
// tasks, and it places each on a runner that may and can run it.
//
//	beekeeper serve --config <file>    the coordinator and the runner API
//	beekeeper runner --config <file>   a runner (not yet)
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

	"github.com/giantswarm/mcp-toolkit/logging"

	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/server"
)

const usage = `Usage:
  beekeeper serve --config <file>    run the coordinator and the runner API
  beekeeper runner --config <file>   run a runner (not built yet)
`

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stderr)
	case "runner":
		_, _ = fmt.Fprintln(stderr, "beekeeper runner is not built yet: it comes with the runner process.")
		return 2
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
