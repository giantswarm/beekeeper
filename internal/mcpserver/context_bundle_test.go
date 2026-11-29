package mcpserver_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/coordinator"
)

const (
	repoArg        = "repo"
	branchArg      = "branch"
	bundleIssue    = "https://github.com/example/app/issues/7"
	bundleRepoArgs = `{"repo":"example/app"}`
)

func TestContextBundleSchema(t *testing.T) {
	f := newFixture(t)
	var list mcp.ListToolsResult
	f.result(t, f.examplePrincipal, "tools/list", "{}", &list)
	for _, tool := range list.Tools {
		if tool.Name != coordinator.OpContextBundle {
			continue
		}
		s := tool.InputSchema
		if diff := cmp.Diff([]string{repoArg}, s.Required); diff != "" || s.AdditionalProperties != false || len(s.Properties) != 6 {
			t.Fatalf("schema = %+v", s)
		}
		const text, nullType = "string", "null"
		nullableText := []any{text, nullType}
		for _, tc := range []struct {
			name  string
			types any
		}{
			{repoArg, text}, {"issue", nullableText}, {branchArg, nullableText},
			{"culprit", nullableText}, {"pr", []any{"integer", text, nullType}}, {"verdict", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prop, ok := s.Properties[tc.name].(map[string]any)
				if !ok || !cmp.Equal(tc.types, prop["type"]) {
					t.Fatalf("property = %+v", prop)
				}
				if tc.name == "pr" && (prop["minimum"] != float64(1) || prop["pattern"] == nil) {
					t.Fatalf("pr constraints = %+v", prop)
				}
			})
		}
		return
	}
	t.Fatal("context_bundle missing")
}

func TestContextBundleArguments(t *testing.T) {
	f := newFixture(t)
	const canonical = `{"branch":"work/topic","culprit":"a12bc34","issue":"https://github.com/example/app/issues/7","pr":12,"repo":"example/app","verdict":{"a":[9007199254740993],"z":true}}`
	for _, tc := range []struct{ name, args, normalized string }{
		{"omitted", bundleRepoArgs, bundleRepoArgs},
		{"empty", `{"repo":"example/app","issue":"","branch":"","culprit":"","pr":"","verdict":""}`, bundleRepoArgs},
		{"null optionals", `{"repo":"example/app","issue":null,"branch":null,"culprit":null,"pr":null,"verdict":null}`, bundleRepoArgs},
		{"all", canonical, canonical},
		{"reordered", fmt.Sprintf(`{ "verdict": { "z": true, "a": [9007199254740993] }, "pr":"0012", "repo":"example/app", "issue":%q, "culprit":"a12bc34","branch":"work/topic" }`, bundleIssue), canonical},
		{"false verdict", `{"verdict":false,"repo":"example/app"}`, `{"repo":"example/app","verdict":false}`},
		{"commit URL", `{"repo":"example/app","culprit":"https://github.com/example/app/commit/123abcd"}`, `{"culprit":"https://github.com/example/app/commit/123abcd","repo":"example/app"}`},
		{"pull URL", `{"repo":"example/app","culprit":"https://github.com/example/app/pull/12"}`, `{"culprit":"https://github.com/example/app/pull/12","repo":"example/app"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := f.success(t, f.examplePrincipal, coordinator.OpContextBundle, tc.args)
			want := "bk1." + base64.RawURLEncoding.EncodeToString([]byte(tc.normalized))
			if got["bundle"] != want || len(got) != 2 {
				t.Fatalf("result = %+v, want reference %q", got, want)
			}
			var contents map[string]any
			if err := json.Unmarshal([]byte(tc.normalized), &contents); err != nil {
				t.Fatal(err)
			}
			contents["version"], contents["organization"], contents["earlierSessions"] = float64(1), "example", []any{}
			if diff := cmp.Diff(contents, got["contents"]); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

func TestContextBundleInvalidArguments(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ name, args, detail string }{
		{"missing repo", "{}", repoArg},
		{"bad repo", `{"repo":"example/.."}`, repoArg},
		{"wrong repo type", `{"repo":12}`, repoArg},
		{"other host", `{"repo":"example/app","issue":"https://example.org/example/app/issues/7"}`, "issue"},
		{"unknown", `{"repo":"example/app","organization":null}`, "organization"},
		{"negative pr", `{"repo":"example/app","pr":-1}`, "pr"},
		{"zero pr", `{"repo":"example/app","pr":"00"}`, "pr"},
		{"fraction", `{"repo":"example/app","pr":1.5}`, "pr"},
		{"pr type", `{"repo":"example/app","pr":true}`, "pr"},
		{"bad ref", `{"repo":"example/app","branch":"work..topic"}`, branchArg},
		{"hidden ref component", `{"repo":"example/app","branch":"work/.topic"}`, branchArg},
		{"bad culprit", `{"repo":"example/app","culprit":"main"}`, "culprit"},
		{"large inputs", fmt.Sprintf(`{"repo":"example/app","verdict":%q}`, strings.Repeat("x", 3072)), "context inputs too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.tool(t, f.examplePrincipal, coordinator.OpContextBundle, tc.args, "")
			if !r.IsError || !strings.Contains(r.Content[0].Text, coordinator.ErrInvalid.Error()) || !strings.Contains(r.Content[0].Text, tc.detail) {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}

func TestContextBundleReferenceLimit(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		size  int
		valid bool
	}{{3069, true}, {3070, false}} {
		t.Run(fmt.Sprintf("%d payload bytes", tc.size), func(t *testing.T) {
			const args = `{"repo":"example/app","verdict":""}`
			input := strings.Replace(args, `""`, `"`+strings.Repeat("x", tc.size-len(args))+`"`, 1)
			r := f.tool(t, f.examplePrincipal, coordinator.OpContextBundle, input, "")
			if !tc.valid {
				if !r.IsError || !strings.Contains(r.Content[0].Text, "context inputs too large") {
					t.Fatal("reference above 4096 bytes should be refused")
				}
				return
			}
			ref, ok := r.StructuredContent["bundle"].(string)
			if !ok || r.IsError || len(ref) != 4096 {
				t.Fatalf("reference length = %d, isError = %t", len(ref), r.IsError)
			}
		})
	}
}

func TestContextBundleToOfferTask(t *testing.T) {
	f := newFixture(t)
	preview := f.success(t, f.examplePrincipal, coordinator.OpContextBundle, bundleRepoArgs)
	args := fmt.Sprintf(`{"key":"with-context","kind":"implement","class":"starting","subject":%q,"repo":"example/app","context":%q}`, bundleIssue, preview["bundle"])
	offered := f.success(t, f.examplePrincipal, coordinator.OpOfferTask, args)
	if offered["state"] != "Queued" {
		t.Fatalf("offer = %+v", offered)
	}
	var tasks v1alpha1.AgentTaskList
	if err := f.k8s.List(t.Context(), &tasks); err != nil {
		t.Fatal(err)
	}
	if len(tasks.Items) != 1 || tasks.Items[0].Namespace != "agents-example" || tasks.Items[0].Spec.Context != preview["bundle"] {
		t.Fatal("expected the offer to persist only the preview's reference in the principal's namespace")
	}
}
