package mcpserver

import (
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

func newTool(name, description string, options ...mcp.ToolOption) mcp.Tool {
	opts := []mcp.ToolOption{mcp.WithoutDefaultAnnotations(), mcp.WithDescription(description)}
	return mcp.NewTool(name, append(opts, options...)...)
}

const (
	schemaType   = "type"
	schemaString = "string"
)

var (
	readOnly    = mcp.WithReadOnlyHintAnnotation(true)
	idempotent  = mcp.WithIdempotentHintAnnotation(true)
	kindArg     = mcp.WithString("kind", mcp.Required(), mcp.MinLength(1))
	classes     = mcp.Enum("incident", "repair", "continuing", "starting")
	handleArg   = mcp.WithString("handle", mcp.Required(), mcp.MinLength(1))
	stringType  = map[string]any{schemaType: schemaString}
	stringArray = map[string]any{schemaType: "array", "items": stringType}
	fieldsArg   = mcp.WithObject("fields", mcp.Description("Subject fields matched against runner focus."),
		mcp.AdditionalProperties(map[string]any{"oneOf": []any{stringType, stringArray}}))
	capabilitiesArg   = mcp.WithArray("capabilities", mcp.WithStringItems())
	contextBundleTool = newTool(coordinator.OpContextBundle, "Preview organization task context and return its stateless reference.",
		readOnly, idempotent, mcp.WithSchemaAdditionalProperties(false),
		mcp.WithString("repo", mcp.Required(), mcp.Pattern(coordinator.ContextRepoPattern), mcp.Description("Repository in owner/name form.")),
		mcp.WithAny("issue", nullableString, mcp.Pattern(coordinator.ContextIssuePattern), mcp.Description("Issue URL in https://github.com/owner/name/issues/number form.")),
		mcp.WithAny("branch", nullableString, mcp.Description("Git branch name.")),
		mcp.WithAny("culprit", nullableString, mcp.Pattern(coordinator.ContextCulpritPattern), mcp.Description("7–40 hex commit SHA or a GitHub commit or pull request URL.")),
		mcp.WithAny("pr", func(s map[string]any) {
			s[schemaType] = []string{"integer", schemaString, "null"}
			s["minimum"] = 1
			s["pattern"] = `^(0*[1-9][0-9]*|)$`
		}, mcp.Description("Positive pull request number or decimal string.")),
		mcp.WithAny("verdict", mcp.Description("Any JSON value. Empty strings and null omit optional arguments.")))
	offerTool = newTool(coordinator.OpOfferTask,
		"Offer an agent task. Supply its idempotency key in key or request metadata. Extra arguments are passed to the session.",
		idempotent, mcp.WithString("key", mcp.MinLength(1)), kindArg, mcp.WithString("class", mcp.Required(), classes),
		mcp.WithString("subject", mcp.Required(), mcp.MinLength(1)), mcp.WithString("repo"), mcp.WithString("branch"),
		mcp.WithInteger("priority"), fieldsArg, capabilitiesArg,
		mcp.WithObject("requires", mcp.Properties(map[string]any{"capabilities": stringArray, "harness": stringType})),
		mcp.WithObject("prefer", mcp.Properties(map[string]any{
			"runner": stringType, "provider": stringType, "providerOtherThan": stringType, "capabilities": stringArray,
		})),
		mcp.WithString("context"), mcp.WithString("deadline", mcp.Description("Latest start time in RFC 3339 format.")),
		mcp.WithSchemaAdditionalProperties(true))
	cancelTool = newTool(coordinator.OpCancelTask, "Cancel a task by handle.",
		idempotent, handleArg, mcp.WithString("reason"))
	capacityTool = newTool(coordinator.OpCapacity, "Check placement for a proposed task and see which gate holds it.",
		readOnly, kindArg, fieldsArg, mcp.WithString("class", classes, mcp.DefaultString("starting")), capabilitiesArg, mcp.WithString("harness"))
	taskTool     = newTool(coordinator.OpTask, "Read a task's placement, progress and outcome.", readOnly, handleArg)
	sessionsTool = newTool(coordinator.OpListSessions, "List a subject's agent sessions, oldest first, with whether each is verified.",
		readOnly, mcp.WithSchemaAdditionalProperties(false),
		mcp.WithString("subject", mcp.Required(), mcp.MinLength(1), mcp.Description("The subject the sessions' tasks were offered for.")),
		mcp.WithString("repo", mcp.Description("Only sessions in this repository, as owner/name.")),
		mcp.WithString("branch", mcp.Description("Only sessions on this branch.")))
	registerTool = newTool(coordinator.OpRegisterRunner, "Register your runner as its host, or update it.",
		mcp.WithString("organization", mcp.Required()), mcp.WithString("name", mcp.Required()),
		mcp.WithString("kind", mcp.Enum("local", "cluster", "responder")), mcp.WithInteger("slots", mcp.Required(), mcp.Min(0)),
		mcp.WithString("focus"), mcp.WithArray("purposes", mcp.WithStringItems()), capabilitiesArg,
		mcp.WithArray("harnesses", mcp.Items(map[string]any{schemaType: "object",
			"properties": map[string]any{"name": stringType, "subscription": stringType, "provider": stringType},
			"required":   []string{"name", "subscription"}})),
		mcp.WithObject("limits", mcp.Properties(map[string]any{
			"maxLoad": map[string]any{schemaType: "number"}, "minFreeMemory": stringType, "minFreeDisk": stringType,
			"minGitHubRemaining": map[string]any{schemaType: "integer"},
		})), mcp.WithString("serviceAccount", mcp.Description("The ServiceAccount, in the organization's namespace, a cluster runner authenticates as.")))
	deregisterTool = newTool(coordinator.OpDeregisterRunner, "Deregister your runner.",
		mcp.WithInputSchema[runnerapi.DeregisterRequest]())
	listTool = newTool(coordinator.OpListRunners, "List runners in your organization.",
		readOnly, mcp.WithString("organization", mcp.Description("Required for people. Defaults to the principal's organization.")))
)

func nullableString(s map[string]any) {
	s[schemaType] = []string{schemaString, "null"}
}
