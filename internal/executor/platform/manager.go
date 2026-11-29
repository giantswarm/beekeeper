package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	pb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/mark3labs/mcp-go/mcp"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// ToolCaller calls tools on one configured MCP manager.
// Its transport supplies the caller's credentials for that manager's audience.
type ToolCaller interface {
	CallTool(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
}

func call(ctx context.Context, client ToolCaller, name string, args map[string]any, out any) error {
	result, err := client.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name, Arguments: args}})
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if result == nil {
		return fmt.Errorf("%s: missing result", name)
	}
	var content string
	if len(result.Content) > 0 {
		content = mcp.GetTextFromContent(result.Content[0])
	}
	if result.IsError {
		code, _, _ := strings.Cut(content, ":")
		switch code {
		case "forbidden", "unauthorized", "auth_required", "grant_required":
			return fmt.Errorf("%w: %s: %s", ErrRefused, name, content)
		}
		return fmt.Errorf("%s: %s", name, content)
	}
	data := result.RawStructuredContent
	if len(data) == 0 {
		if result.StructuredContent != nil {
			data, err = json.Marshal(result.StructuredContent)
			if err != nil {
				return err
			}
		} else {
			data = []byte(content)
		}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	return nil
}

func (e *Executor) message(ctx context.Context, offer runnerapi.Offer) (string, error) {
	var bundle json.RawMessage
	if offer.Context != "" {
		if e.config.ResolveContext == nil {
			return "", errors.New("context bundle resolver required")
		}
		var err error
		bundle, err = e.config.ResolveContext(ctx, offer.Context)
		if err != nil {
			return "", fmt.Errorf("resolve context bundle: %w", err)
		}
	}
	data, err := json.Marshal(struct {
		Offer  runnerapi.Offer `json:"offer"`
		Bundle json.RawMessage `json:"bundle,omitempty"`
	}{offer, bundle})
	if err != nil {
		return "", err
	}
	message := "Perform the offered task. End your reply with one JSON object, bare or in a code fence, containing summary (a nonempty string), commits, findings and questions (arrays of strings).\n" + string(data)
	if utf8.RuneCountInString(message) > 32000 {
		return "", errors.New("offered task exceeds the start_session message limit")
	}
	return message, nil
}

func (e *Executor) startTurn(ctx context.Context, r record) (*turnRef, observation, error) {
	args := map[string]any{"organization": r.Organization, "name": r.Agent,
		"requestId": r.RequestID, "sessionName": r.Task, "message": r.Message}
	granted := e.config.GitAccess.Authenticated()
	if granted {
		var grant struct {
			Outcome, Workspace, Grant, Reason string
		}
		err := call(ctx, e.config.WorkspaceManager, "authorize_workspace", map[string]any{"workspace": r.Workspace}, &grant)
		if err != nil {
			return nil, observation{}, err
		}
		if grant.Outcome != "granted" || grant.Grant == "" || grant.Workspace != r.Workspace {
			return nil, observation{}, fmt.Errorf("%w: workspace authorization %q: %s", ErrRefused, grant.Outcome, grant.Reason)
		}
		args["workspaceGrant"] = grant.Grant
	} else {
		// Without a grant, start_session would start the agent's default
		// workspace as the caller.
		args["noWorkspace"] = true
	}
	var answer struct {
		Organization, Workspace string
		Session                 struct {
			ID, ContextID string
			Agent         struct{ Name, Namespace string }
		}
		Turn json.RawMessage
	}
	if err := call(ctx, e.config.AgentManager, "start_session", args, &answer); err != nil {
		return nil, observation{}, err
	}
	session := answer.Session
	var workspace string
	if granted {
		workspace = session.Agent.Namespace + "/" + r.Workspace
	}
	if answer.Organization != r.Organization || session.Agent.Name != r.Agent || session.Agent.Namespace == "" || session.ID == "" || answer.Workspace != workspace {
		return nil, observation{}, errors.New("start_session returned an incomplete or mismatched session")
	}
	var event pb.StreamResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(answer.Turn, &event); err != nil {
		return nil, observation{}, fmt.Errorf("read first A2A turn: %w", err)
	}
	id, contextID, status := eventStatus(&event)
	if session.ContextID == "" {
		session.ContextID = session.ID
	}
	if id == "" || contextID != session.ContextID {
		return nil, observation{}, errors.New("start_session returned no matching first turn")
	}
	return &turnRef{Tenant: session.Agent.Namespace + "/" + r.Agent, Session: session.ID, Context: contextID, ID: id}, status, nil
}
