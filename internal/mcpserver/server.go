// Package mcpserver serves Beekeeper's tools over streamable HTTP.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"

	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/internal/metrics"
)

type call struct {
	c      *coordinator.Coordinator
	caller auth.Caller
}

type contextKey struct{}

// New authenticates every request with the same verifier used by the runner API.
func New(current func() *coordinator.Coordinator, authenticate *auth.Authenticator, m *metrics.Metrics, log *slog.Logger) http.Handler {
	version := "devel"
	if build, ok := debug.ReadBuildInfo(); ok && build.Main.Version != "" {
		version = build.Main.Version
	}
	s := server.NewMCPServer("beekeeper", version, server.WithToolCapabilities(false))
	addTools(s, log)
	transport := server.NewStreamableHTTPServer(s, server.WithStateLess(true), server.WithDisableStreaming(true), server.WithStreamableHTTPLogger(log))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
			unauthorized(w, m, log, "anonymous", "a bearer token is required")
			return
		}
		caller, err := authenticate.Caller(r.Context(), strings.TrimSpace(token))
		switch {
		case errors.Is(err, auth.ErrIssuerUnavailable):
			log.Error("MCP token issuer unavailable", "error", err)
			unavailable(w, "the token issuer is unavailable")
			return
		case errors.Is(err, auth.ErrExpiredToken):
			unauthorized(w, m, log, "token_expired", "the bearer token has expired")
			return
		case err != nil:
			unauthorized(w, m, log, "token_invalid", "invalid bearer token for Beekeeper's issuer and audience")
			return
		}
		c := current()
		if c == nil {
			unavailable(w, "this Beekeeper is not the leader")
			return
		}
		ctx := context.WithValue(r.Context(), contextKey{}, call{c, caller})
		transport.ServeHTTP(w, r.WithContext(ctx))
	})
}

func unauthorized(w http.ResponseWriter, m *metrics.Metrics, log *slog.Logger, reason, detail string) {
	m.Refusals.WithLabelValues("/mcp", reason).Inc()
	log.Warn("[AUDIT] refused", "action", "/mcp", "outcome", "failure", "reason", reason)
	w.Header().Set("WWW-Authenticate", `Bearer realm="beekeeper"`)
	httpx.WriteProblem(w, httpx.Problem{Status: http.StatusUnauthorized, Detail: detail})
}

func unavailable(w http.ResponseWriter, detail string) {
	w.Header().Set("Retry-After", "5")
	httpx.WriteProblem(w, httpx.Problem{Status: http.StatusServiceUnavailable, Detail: detail})
}

type operation func(call, context.Context, mcp.CallToolRequest) (any, error)

func addTools(s *server.MCPServer, log *slog.Logger) {
	add := func(tool mcp.Tool, principalOnly bool, run operation) {
		s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			call := ctx.Value(contextKey{}).(call)
			if principalOnly {
				// Authorize before decoding arguments so even malformed member calls are audited.
				if _, err := call.c.PrincipalNamespace(tool.Name, call.caller); err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
			}
			v, err := run(call, ctx, req)
			switch {
			case err == nil:
				return mcp.NewToolResultJSON(v)
			case errors.Is(err, coordinator.ErrForbidden), errors.Is(err, coordinator.ErrNotFound),
				errors.Is(err, coordinator.ErrInvalid), errors.Is(err, coordinator.ErrConflict),
				errors.Is(err, coordinator.ErrUnavailable):
				return mcp.NewToolResultError(err.Error()), nil
			default:
				log.Error("MCP tool failed", "tool", tool.Name, "error", err)
				return nil, errors.New("internal error")
			}
		})
	}
	add(contextBundleTool, true, call.contextBundle)
	add(offerTool, true, call.offer)
	add(cancelTool, true, call.cancel)
	add(capacityTool, true, call.capacity)
	add(taskTool, true, call.task)
	add(sessionsTool, true, call.sessions)
	add(registerTool, false, call.register)
	add(deregisterTool, false, call.deregister)
	add(listTool, false, call.list)
}

func bind(req mcp.CallToolRequest, dst any) error {
	if err := req.BindArguments(dst); err != nil {
		return fmt.Errorf("%w: arguments: %w", coordinator.ErrInvalid, err)
	}
	return nil
}
