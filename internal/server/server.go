// Package server runs `beekeeper serve`: the runner API, MCP tools and health
// probes on one listener, Prometheus metrics on another, and the
// coordinator on whichever replica a Lease elects. Only the leader is
// ready, so the Service routes there.
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/giantswarm/mcp-toolkit/health"
	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/leaderelection"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/internal/mcpserver"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/internal/runnerapi"
	"github.com/giantswarm/beekeeper/internal/store"
)

// Run serves until ctx ends or the process loses its leadership, which
// ends it: a replica that lost the Lease exits and starts again as a
// candidate.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	ctrl.SetLogger(logr.FromSlogHandler(log.Handler()))
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("kubernetes client configuration: %w", err)
	}
	clk := clock.RealClock{}
	lease := &fencedLease{clock: clk, renewDeadline: 10 * time.Second}
	opts, err := managerOptions(cfg, lease)
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(restConfig, opts)
	if err != nil {
		return fmt.Errorf("manager: %w", err)
	}
	// The manager provides the event recorder for its default Lease lock.
	// It starts using the wrapper only in Start, after the lock is installed.
	lease.Interface, err = leaderelection.NewResourceLock(rest.CopyConfig(restConfig), mgr, leaderelection.Options{
		LeaderElection:          true,
		LeaderElectionNamespace: opts.LeaderElectionNamespace,
		LeaderElectionID:        opts.LeaderElectionID,
		RenewDeadline:           lease.renewDeadline,
	})
	if err != nil {
		return fmt.Errorf("coordinator Lease: %w", err)
	}
	if err := addServices(ctx, mgr, cfg, lease, clk, log, ctrlmetrics.Registry); err != nil {
		return err
	}
	log.Info("serving", "api", cfg.Listen.API, "metrics", cfg.Listen.Metrics, "installation", cfg.Installation)
	return mgr.Start(ctx)
}

func managerOptions(cfg *config.Config, lease *fencedLease) (ctrl.Options, error) {
	scheme, err := store.NewScheme()
	if err != nil {
		return ctrl.Options{}, err
	}
	return ctrl.Options{
		Scheme:                              scheme,
		Cache:                               store.CacheOptions(cfg.Namespaces()),
		Metrics:                             metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:              "0",
		LeaderElection:                      true,
		LeaderElectionID:                    cfg.LeaderElection.Name,
		LeaderElectionNamespace:             cfg.LeaderElection.Namespace,
		LeaderElectionReleaseOnCancel:       true,
		LeaderElectionResourceLockInterface: lease,
		RenewDeadline:                       &lease.renewDeadline,
	}, nil
}

// currentCoordinator publishes the elected coordinator only while its Lease is fresh.
type currentCoordinator struct {
	ptr   atomic.Pointer[coordinator.Coordinator]
	lease *fencedLease
}

func (c *currentCoordinator) Load() *coordinator.Coordinator {
	if c.lease.check() != nil {
		return nil
	}
	return c.ptr.Load()
}

func addServices(ctx context.Context, mgr manager.Manager, cfg *config.Config, lease *fencedLease, clk clock.WithTickerAndDelayedExecution, log *slog.Logger, reg ctrlmetrics.RegistererGatherer) error {
	issuerClient, err := auth.HTTPClient(cfg.OIDC.CAFile)
	if err != nil {
		return err
	}
	verifier := auth.NewIssuerVerifier(ctx, cfg.OIDC.IssuerURL, cfg.OIDC.Audience, issuerClient, clk.Now)
	if _, err := verifier.Discover(); err != nil {
		log.Warn("OIDC discovery failed", "issuer", cfg.OIDC.IssuerURL, "error", err)
	}

	// controller-runtime's registry already serves the Go and process metrics.
	m := metrics.New(reg)
	current := currentCoordinator{lease: lease}
	reg.MustRegister(coordinator.NewCollector(current.Load))

	coordinate := func(ctx context.Context) error {
		c, err := coordinator.Start(ctx, coordinator.Options{
			Config:  cfg,
			Store:   store.New(mgr.GetClient(), mgr.GetAPIReader(), mgr.GetCache(), cfg.Namespaces()).WithWriteCheck(lease.check),
			Access:  auth.NewSubjectAccessReviewer(mgr.GetClient(), cfg.HostAccess),
			Clock:   clk,
			Metrics: m,
			Log:     log,
		})
		if err != nil {
			return fmt.Errorf("start the coordinator: %w", err)
		}
		current.ptr.Store(c)
		log.Info("elected: coordinating")
		<-ctx.Done()
		current.ptr.Store(nil)
		c.Stop()
		return nil
	}
	if err := mgr.Add(manager.RunnableFunc(coordinate)); err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", health.New().Liveness)
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		probe := health.New()
		probe.SetReady(current.Load() != nil)
		probe.Readiness(w, r)
	})
	authenticate := auth.NewAuthenticator(verifier, auth.NewTokenReviewer(mgr.GetClient(), cfg.OIDC.Audience, clk), cfg, clk)
	mux.Handle("/mcp", mcpserver.New(current.Load, authenticate, m, log))
	runnerapi.New(runnerapi.Options{
		Coordinator: current.Load,
		Auth:        authenticate,
		Clock:       clk,
		Metrics:     m,
		Log:         log,
	}).Mount(mux)
	// No write timeout: a runner's stream stays open; each write has its own
	// deadline.
	api := &http.Server{Addr: cfg.Listen.API, Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	metricsSrv := &http.Server{Addr: cfg.Listen.Metrics, Handler: metricsMux, ReadHeaderTimeout: 10 * time.Second}
	// The manager stops the coordinator (including open runner streams) before
	// draining its HTTP servers and releasing the Lease.
	for _, srv := range []*http.Server{api, metricsSrv} {
		if err := mgr.Add(&manager.Server{Server: srv, ShutdownTimeout: ptr.To(httpx.DefaultShutdownTimeout)}); err != nil {
			return err
		}
	}
	return nil
}
