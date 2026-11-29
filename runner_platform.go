package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sync"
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
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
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

// Concurrent first grants share one session. A failed handshake leaves the
// next turn free to try again with the host's current credential.
type lazyWorkspaceManager struct {
	service hostService
	mu      sync.Mutex
	client  *client.Client
	closed  bool
}

func (m *lazyWorkspaceManager) connect(ctx context.Context) (*client.Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, net.ErrClosed
	}
	if m.client == nil {
		c, err := m.service.manager(ctx)
		if err != nil {
			return nil, fmt.Errorf("workspace-manager: %w", err)
		}
		m.client = c
	}
	return m.client, nil
}

func (m *lazyWorkspaceManager) CallTool(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c, err := m.connect(ctx)
	if err != nil {
		return nil, err
	}
	return c.CallTool(ctx, req)
}

func (m *lazyWorkspaceManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.client == nil {
		return nil
	}
	return m.client.Close()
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
		Organization, StateDir string
		Profiles               []platform.Profile
		AgentManager, A2A      hostService
		WorkspaceManager       json.RawMessage
	}
	if err := decodeExecutorConfig(cfg, &settings); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(settings.StateDir) {
		return nil, errors.New("platform stateDir must be an absolute path")
	}
	// Refuse an unsupported git access before dialing any service.
	access, err := platform.ParseGitAccess(string(cfg.Git.Access))
	if err != nil {
		return nil, err
	}
	pc := platform.Config{
		Organization: settings.Organization, StateDir: settings.StateDir, Profiles: settings.Profiles,
		ResolveContext: cfg.ResolveContext, GitAccess: access,
	}
	host := &platformHost{}
	if access == executor.GitWrite {
		if len(settings.WorkspaceManager) == 0 {
			return nil, errors.New("workspace-manager settings are required for git access write")
		}
		var service hostService
		if err := decodeStrict(settings.WorkspaceManager, &service); err != nil {
			return nil, fmt.Errorf("workspace-manager: %w", err)
		}
		if _, err := service.endpoint(); err != nil {
			return nil, fmt.Errorf("workspace-manager: %w", err)
		}
		workspace := &lazyWorkspaceManager{service: service}
		pc.WorkspaceManager = workspace
		host.clients = append(host.clients, workspace)
	} else if len(settings.WorkspaceManager) > 0 {
		slog.Info("ignoring workspaceManager settings under git access none")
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
	host.clients = append(host.clients, conn)
	defer func() {
		if err != nil {
			_ = host.Close()
		}
	}()
	agent, err := settings.AgentManager.manager(context.Background())
	if err != nil {
		return nil, fmt.Errorf("agent-manager: %w", err)
	}
	host.clients = append(host.clients, agent)
	pc.AgentManager = agent
	pc.A2A = pb.NewA2AServiceClient(conn)
	host.Executor, err = platform.New(pc)
	if err != nil {
		return nil, err
	}
	return host, nil
}
