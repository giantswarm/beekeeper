package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const metaKey = "giantswarm.io/idempotency-key"

// fieldValues accepts both a single field value and a list of values.
type fieldValues map[string][]string

func (f *fieldValues) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	values := make(fieldValues, len(raw))
	for name, value := range raw {
		var list []string
		if len(value) > 0 && value[0] == '"' {
			var single string
			if err := json.Unmarshal(value, &single); err != nil {
				return err
			}
			list = []string{single}
		} else if err := json.Unmarshal(value, &list); err != nil || list == nil {
			return fmt.Errorf("field %q requires a string or list of strings", name)
		}
		values[name] = list
	}
	*f = values
	return nil
}

func idempotencyKey(req mcp.CallToolRequest) (string, error) {
	key, hasKey := req.GetArguments()["key"]
	var meta any
	var hasMeta bool
	if req.Params.Meta != nil {
		meta, hasMeta = req.Params.Meta.AdditionalFields[metaKey]
	}
	argKey, _ := key.(string)
	metadataKey, _ := meta.(string)
	switch {
	case hasKey && argKey == "", hasMeta && metadataKey == "":
		return "", fmt.Errorf("%w: the idempotency key must be a non-empty string", coordinator.ErrInvalid)
	case hasKey && hasMeta && argKey != metadataKey:
		return "", fmt.Errorf("%w: key and _meta[%q] must agree", coordinator.ErrInvalid, metaKey)
	case hasKey:
		return argKey, nil
	case hasMeta:
		return metadataKey, nil
	default:
		return "", fmt.Errorf("%w: supply key or _meta[%q]", coordinator.ErrInvalid, metaKey)
	}
}

func (a call) offer(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	key, err := idempotencyKey(req)
	if err != nil {
		return nil, err
	}
	// Keep extra inputs as raw JSON, including integers beyond float64 precision.
	var args map[string]json.RawMessage
	if err := bind(req, &args); err != nil {
		return nil, err
	}
	inputs := map[string]json.RawMessage{}
	for name, value := range args {
		if _, known := offerTool.InputSchema.Properties[name]; !known {
			inputs[name] = value
			delete(args, name)
		}
	}
	var spec struct {
		v1alpha1.AgentTaskSpec
		Fields       fieldValues `json:"fields"`
		Capabilities []string    `json:"capabilities"`
	}
	data, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("%w: arguments: %w", coordinator.ErrInvalid, err)
	}
	task := spec.AgentTaskSpec
	task.Key, task.Fields = key, spec.Fields
	task.Requires.Capabilities = append(task.Requires.Capabilities, spec.Capabilities...)
	if len(inputs) > 0 {
		raw, err := json.Marshal(inputs)
		if err != nil {
			return nil, err
		}
		task.Inputs = &runtime.RawExtension{Raw: raw}
	}
	return a.c.Offer(ctx, a.caller, task)
}

func (a call) contextBundle(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	var args map[string]json.RawMessage
	if err := bind(req, &args); err != nil {
		return nil, err
	}
	return a.c.ContextBundle(ctx, a.caller, args)
}

func (a call) cancel(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	var args struct {
		Handle string `json:"handle"`
		Reason string `json:"reason,omitempty"`
	}
	if err := bind(req, &args); err != nil {
		return nil, err
	}
	if args.Handle == "" {
		return nil, fmt.Errorf("%w: handle is required", coordinator.ErrInvalid)
	}
	ref, err := a.c.Cancel(ctx, a.caller, args.Handle, args.Reason)
	return map[string]any{"handle": ref.Handle, "state": ref.State}, err
}

func (a call) task(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	handle, err := req.RequireString("handle")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", coordinator.ErrInvalid, err)
	}
	if handle == "" {
		return nil, fmt.Errorf("%w: handle is required", coordinator.ErrInvalid)
	}
	return a.c.Task(ctx, a.caller, handle)
}

func (a call) sessions(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	var args coordinator.SessionFilter
	if err := bind(req, &args); err != nil {
		return nil, err
	}
	return a.c.ListSessions(ctx, a.caller, args)
}

func (a call) capacity(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	var args struct {
		Kind   string             `json:"kind"`
		Class  v1alpha1.TaskClass `json:"class"`
		Fields fieldValues        `json:"fields"`
		v1alpha1.TaskRequirements
	}
	if err := bind(req, &args); err != nil {
		return nil, err
	}
	if args.Kind == "" || (args.Class != "" && !args.Class.Valid()) {
		return nil, fmt.Errorf("%w: capacity needs a kind and a valid task class", coordinator.ErrInvalid)
	}
	return a.c.Capacity(ctx, a.caller, v1alpha1.AgentTaskSpec{Kind: args.Kind, Class: args.Class, Fields: args.Fields, Requires: args.TaskRequirements})
}

func (a call) register(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	var args runnerapi.RegisterRequest
	if err := bind(req, &args); err != nil {
		return nil, err
	}
	if req.GetArguments()["slots"] == nil {
		return nil, fmt.Errorf("%w: slots is required", coordinator.ErrInvalid)
	}
	return a.c.Register(ctx, a.caller, args)
}

func (a call) deregister(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	var args runnerapi.DeregisterRequest
	if err := bind(req, &args); err != nil {
		return nil, err
	}
	return struct{}{}, a.c.Deregister(ctx, a.caller, args.Organization, args.Runner)
}

func (a call) list(ctx context.Context, req mcp.CallToolRequest) (any, error) {
	var args struct {
		Organization string `json:"organization"`
	}
	if err := bind(req, &args); err != nil {
		return nil, err
	}
	if args.Organization == "" {
		args.Organization = a.caller.Organization
	}
	if args.Organization == "" {
		return nil, fmt.Errorf("%w: organization is required for a person", coordinator.ErrInvalid)
	}
	return a.c.ListRunners(ctx, a.caller, args.Organization)
}
