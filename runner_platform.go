package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	pb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/oauth"

	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/internal/executor/platform"
	"github.com/giantswarm/beekeeper/internal/runner"
)

// Each service receives its own host credential, including after rotation.
type hostService struct {
	URL       string
	TokenFile hostTokenFile
}

type hostTokenFile string

func (f hostTokenFile) Token() (*oauth2.Token, error) {
	value, err := runner.ReadCredential(string(f))
	if err != nil {
		return nil, err
	}
	return &oauth2.Token{AccessToken: value}, nil
}

func (s hostService) endpoint() (*url.URL, error) {
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("service URL must be HTTPS without credentials, query or fragment")
	}
	if !filepath.IsAbs(string(s.TokenFile)) {
		return nil, errors.New("service tokenFile must be an absolute path")
	}
	return u, nil
}

func (s hostService) manager(ctx context.Context) (*client.Client, error) {
	u, err := s.endpoint()
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{
		Transport:     &oauth2.Transport{Source: s.TokenFile},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	c, err := client.NewStreamableHttpClient(u.String(), transport.WithHTTPBasicClient(httpClient))
	if err != nil {
		return nil, err
	}
	if err := c.Start(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	var init mcp.InitializeRequest
	init.Params.ClientInfo = mcp.Implementation{Name: "beekeeper", Version: "1"}
	if _, err := c.Initialize(ctx, init); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

type platformHost struct {
	*platform.Executor
	clients []io.Closer
}

func (h *platformHost) Close() error {
	var err error
	for _, c := range h.clients {
		err = errors.Join(err, c.Close())
	}
	return err
}

func newPlatformExecutor(cfg runner.Config) (_ executor.Executor, err error) {
	var settings struct {
		Organization, StateDir              string
		Profiles                            []platform.Profile
		AgentManager, WorkspaceManager, A2A hostService
	}
	if err := decodeExecutorConfig(cfg, &settings); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(settings.StateDir) {
		return nil, errors.New("platform stateDir must be an absolute path")
	}
	// Refuse an unsupported git access before dialing any service.
	if _, err := platform.ParseGitAccess(string(cfg.Git.Access)); err != nil {
		return nil, err
	}
	edge, err := settings.A2A.endpoint()
	if err != nil {
		return nil, fmt.Errorf("A2A: %w", err)
	}
	if edge.Path != "" && edge.Path != "/" {
		return nil, errors.New("A2A URL must identify a gRPC host without a path")
	}
	conn, err := grpc.NewClient("dns:///"+edge.Host,
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})),
		grpc.WithPerRPCCredentials(oauth.TokenSource{TokenSource: settings.A2A.TokenFile}))
	if err != nil {
		return nil, err
	}
	host := &platformHost{clients: []io.Closer{conn}}
	defer func() {
		if err != nil {
			_ = host.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	agent, err := settings.AgentManager.manager(ctx)
	if err != nil {
		return nil, fmt.Errorf("agent-manager: %w", err)
	}
	host.clients = append(host.clients, agent)
	workspace, err := settings.WorkspaceManager.manager(ctx)
	if err != nil {
		return nil, fmt.Errorf("workspace-manager: %w", err)
	}
	host.clients = append(host.clients, workspace)
	host.Executor, err = platform.New(platform.Config{
		Organization: settings.Organization, StateDir: settings.StateDir, Profiles: settings.Profiles,
		AgentManager: agent, WorkspaceManager: workspace, A2A: pb.NewA2AServiceClient(conn),
		ResolveContext: cfg.ResolveContext, GitAccess: cfg.Git.Access,
	})
	if err != nil {
		return nil, err
	}
	return host, nil
}
