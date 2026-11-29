package mcpserver_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/beekeeper/internal/coordinator"
)

// Exercise the same streamable HTTP negotiation and tool invocation a client uses.
func TestStreamableHTTP(t *testing.T) {
	f := newFixture(t)
	mux := http.NewServeMux()
	mux.Handle("/mcp", f.handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, revision := range []string{"2025-11-25", mcp.LATEST_PROTOCOL_VERSION} {
		t.Run(revision, func(t *testing.T) {
			c, err := client.NewStreamableHttpClient(srv.URL+"/mcp", transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + f.principal}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			ctx := t.Context()
			if err := c.Start(ctx); err != nil {
				t.Fatal(err)
			}
			init, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
				ProtocolVersion: revision, ClientInfo: mcp.Implementation{Name: "client", Version: "test"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if init.ProtocolVersion != revision || init.ServerInfo.Name != "beekeeper" {
				t.Fatalf("initialize = %+v", init)
			}
			list, err := c.ListTools(ctx, mcp.ListToolsRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Tools) != 8 {
				t.Fatalf("got %d tools", len(list.Tools))
			}
			r, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: coordinator.OpListRunners}})
			if err != nil {
				t.Fatal(err)
			}
			if r.IsError || r.StructuredContent == nil {
				t.Fatalf("list_runners = %+v", r)
			}
		})
	}
}
