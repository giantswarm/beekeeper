// Package server runs `beekeeper serve`: the runner API and the health
// probes on one listener, Prometheus metrics on another, and the
// coordinator on whichever replica a Lease elects. Only the leader is
// ready, so the Service routes there.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/giantswarm/mcp-toolkit/health"
	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/coordinator"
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
	opts, err := managerOptions(cfg)
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(restConfig, opts)
	if err != nil {
		return fmt.Errorf("manager: %w", err)
	}
	if err := addServices(ctx, mgr, cfg, log, ctrlmetrics.Registry); err != nil {
		return err
	}
	log.Info("serving", "api", cfg.Listen.API, "metrics", cfg.Listen.Metrics, "installation", cfg.Installation)
	return mgr.Start(ctx)
}

func managerOptions(cfg *config.Config) (ctrl.Options, error) {
	scheme, err := store.NewScheme()
	if err != nil {
		return ctrl.Options{}, err
	}
	return ctrl.Options{
		Scheme:                        scheme,
		Cache:                         store.CacheOptions(cfg.Namespaces()),
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        "0",
		LeaderElection:                true,
		LeaderElectionID:              cfg.LeaderElection.Name,
		LeaderElectionNamespace:       cfg.LeaderElection.Namespace,
		LeaderElectionReleaseOnCancel: true,
	}, nil
}

func addServices(ctx context.Context, mgr manager.Manager, cfg *config.Config, log *slog.Logger, reg ctrlmetrics.RegistererGatherer) error {
	clk := clock.RealClock{}
	issuerClient, err := auth.HTTPClient(cfg.OIDC.CAFile)
	if err != nil {
		return err
	}
	verifier := auth.NewIssuerVerifier(ctx, cfg.OIDC.IssuerURL, cfg.OIDC.Audience, issuerClient, clk.Now)
	if _, err := verifier.Discover(); err != nil {
		log.Warn("OIDC discovery failed", "issuer", cfg.OIDC.IssuerURL, "error", err)
	}

	for _, c := range []prometheus.Collector{collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{})} {
		if err := reg.Register(c); err != nil && !errors.As(err, &prometheus.AlreadyRegisteredError{}) {
			return err
		}
	}
	m := metrics.New(reg)
	var current atomic.Pointer[coordinator.Coordinator]
	reg.MustRegister(coordinator.NewCollector(current.Load))

	probes := health.New()
	coordinate := func(ctx context.Context) error {
		c, err := coordinator.Start(ctx, coordinator.Options{
			Config:  cfg,
			Store:   store.New(mgr.GetClient(), mgr.GetAPIReader(), cfg.Namespaces()),
			Access:  auth.NewSubjectAccessReviewer(mgr.GetClient(), cfg.HostAccess),
			Clock:   clk,
			Metrics: m,
			Log:     log,
		})
		if err != nil {
			return fmt.Errorf("start the coordinator: %w", err)
		}
		current.Store(c)
		probes.SetReady(true)
		log.Info("elected: coordinating")
		<-ctx.Done()
		probes.SetReady(false)
		current.Store(nil)
		c.Stop()
		return nil
	}
	if err := mgr.Add(manager.RunnableFunc(coordinate)); err != nil {
		return err
	}

	mux := http.NewServeMux()
	probes.Mount(mux)
	runnerapi.New(runnerapi.Options{
		Coordinator: current.Load,
		Auth:        auth.NewAuthenticator(verifier, cfg, clk),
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
