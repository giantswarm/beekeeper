package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/auth/authtest"
	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/internal/mcpserver"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/internal/store"
)

const (
	notPrincipal   = "not_principal"
	notMember      = "not_member"
	nonEmptyString = "non-empty string"
	argumentError  = "arguments"
	invalidToken   = "token_invalid"

	ns       = "org-garden"
	clientID = "garden-principal"
	alice    = "alice@example.com"
	userBob  = "bob@example.com"

	offerArgs      = `{"kind":"implement","class":"starting","subject":"demo#1","key":"first"}`
	registerArgs   = `{"organization":"garden","name":"worker","slots":0,"focus":"team:Blue","capabilities":["docker"],"harnesses":[{"name":"cli","subscription":"sub","provider":"test"}]}`
	deregisterArgs = `{"organization":"garden","runner":"worker"}`
	listArgs       = `{"organization":"garden"}`
	probeArgs      = `{"kind":"implement","fields":{"team":"Blue"}}`
)

type membership struct{ revoked bool }

func (m *membership) Review(_ context.Context, p auth.Caller, namespace string) (bool, string, error) {
	if !m.revoked && p.Username == alice && namespace == ns {
		return true, "", nil
	}
	return false, "membership denied", nil
}

type fixture struct {
	cfg     *config.Config
	clk     *clocktesting.FakeClock
	issuer  *authtest.Issuer
	m       *metrics.Metrics
	log     bytes.Buffer
	c       *coordinator.Coordinator
	k8s     client.Client
	access  membership
	handler http.Handler

	member, principal, other, outsider string
	examplePrincipal                   string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	cfg, err := config.Parse([]byte(`
installation: test
oidc: {issuerURL: https://dex.example.io, audience: beekeeper}
organizations:
  - {name: example, namespace: agents-example, principal: {clientID: example-principal}}
  - {name: garden, namespace: org-garden, principal: {clientID: garden-principal}}
  - {name: other, namespace: org-other, principal: {clientID: other-principal}}
`))
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := store.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{cfg: cfg, issuer: authtest.NewIssuer(), clk: clocktesting.NewFakeClock(time.Now().UTC().Truncate(time.Second)), m: metrics.New(prometheus.NewRegistry())}
	f.k8s = fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.Runner{}, &v1alpha1.AgentTask{}, &v1alpha1.AgentSession{}, &v1alpha1.Subscription{}).Build()
	c, err := coordinator.Start(t.Context(), coordinator.Options{Config: cfg, Store: store.New(f.k8s, f.k8s, &informertest.FakeInformers{Scheme: scheme}, cfg.Namespaces()),
		Access: &f.access, Clock: f.clk, Metrics: f.m, Log: slog.New(slog.NewTextHandler(&f.log, nil))})
	if err != nil {
		t.Fatal(err)
	}
	f.c = c
	t.Cleanup(c.Stop)
	exp := f.clk.Now().Add(time.Hour)
	f.member, f.outsider = f.issuer.Person(alice, nil, exp), f.issuer.Person(userBob, nil, exp)
	f.principal, f.other = f.issuer.Principal(clientID, exp), f.issuer.Principal("other-principal", exp)
	f.examplePrincipal = f.issuer.Principal("example-principal", exp)
	f.serve(f.issuer.Verifier(authtest.Audience, f.clk.Now))
	return f
}

func (f *fixture) serve(v auth.Verifier) {
	f.handler = mcpserver.New(func() *coordinator.Coordinator { return f.c }, auth.NewAuthenticator(v, nil, f.cfg, f.clk),
		f.m, slog.New(slog.NewTextHandler(&f.log, nil)))
}

func (f *fixture) rpc(token, method, params string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w
}

func (f *fixture) result(t *testing.T, token, method, params string, dst any) {
	t.Helper()
	w := f.rpc(token, method, params)
	var response struct {
		Result json.RawMessage
		Error  json.RawMessage
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Error != nil {
		t.Fatalf("%s: HTTP %d, %s", method, w.Code, w.Body)
	}
	if err := json.Unmarshal(response.Result, dst); err != nil {
		t.Fatal(err)
	}
}

type result struct {
	IsError           bool
	StructuredContent map[string]any
	Content           []struct{ Type, Text string }
}

func (f *fixture) tool(t *testing.T, token, name, args, meta string) result {
	t.Helper()
	params := fmt.Sprintf(`{"name":%q,"arguments":%s`, name, args)
	if meta != "" {
		params += `,"_meta":` + meta
	}
	var r result
	f.result(t, token, "tools/call", params+"}", &r)
	if len(r.Content) != 1 || r.Content[0].Type != "text" {
		t.Fatalf("%s content = %+v", name, r.Content)
	}
	if !r.IsError {
		var fallback map[string]any
		if err := json.Unmarshal([]byte(r.Content[0].Text), &fallback); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(r.StructuredContent, fallback); diff != "" {
			t.Fatal(diff)
		}
	}
	return r
}

func (f *fixture) success(t *testing.T, token, tool, args string) map[string]any {
	t.Helper()
	r := f.tool(t, token, tool, args, "")
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	return r.StructuredContent
}

func TestCatalogue(t *testing.T) {
	f := newFixture(t)
	var list mcp.ListToolsResult
	f.result(t, f.principal, "tools/list", "{}", &list)
	if len(list.Tools) != 9 {
		t.Fatalf("catalogue has %d tools", len(list.Tools))
	}
	for _, tc := range []struct {
		name                 string
		readOnly, idempotent bool
	}{
		{coordinator.OpOfferTask, false, true}, {coordinator.OpCancelTask, false, true}, {coordinator.OpCapacity, true, false},
		{coordinator.OpTask, true, false}, {coordinator.OpRegisterRunner, false, false}, {coordinator.OpDeregisterRunner, false, false},
		{coordinator.OpListRunners, true, false}, {coordinator.OpContextBundle, true, true}, {coordinator.OpListSessions, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := slices.IndexFunc(list.Tools, func(tool mcp.Tool) bool { return tool.Name == tc.name })
			if i < 0 {
				t.Fatal("tool missing")
			}
			a := list.Tools[i].Annotations
			if (a.ReadOnlyHint != nil) != tc.readOnly || (a.ReadOnlyHint != nil && !*a.ReadOnlyHint) || (a.IdempotentHint != nil && *a.IdempotentHint) != tc.idempotent {
				t.Fatalf("annotations = %+v", a)
			}
		})
	}
}

func TestToolCalls(t *testing.T) {
	f := newFixture(t)
	handle := coordinator.Handle(ns, "first")
	handleArg := fmt.Sprintf(`{"handle":%q}`, handle)
	const runnerList = `{"count":1,"runners":[{
		"name":"worker","host":"alice@example.com","slots":0,"used":0,"focus":"team:Blue","purposes":[],
		"harnesses":[{"name":"cli","subscription":"sub"}],"capabilities":["docker"],"connected":false,"lastSeen":null
	}]}`
	for _, tc := range []struct{ name, token, tool, args, want string }{
		{"offer", f.principal, coordinator.OpOfferTask, offerArgs,
			fmt.Sprintf(`{"handle":%q,"state":"Queued","reason":"no runner is registered"}`, handle)},
		{"capacity", f.principal, coordinator.OpCapacity, probeArgs,
			`{"available":false,"gate":"no_runner","reason":"no runner is registered","runner":"","harness":"","subscription":"","provider":""}`},
		{"cancel", f.principal, coordinator.OpCancelTask, handleArg,
			fmt.Sprintf(`{"handle":%q,"state":"Canceled"}`, handle)},
		{"task source", f.principal, coordinator.OpTask, handleArg, fmt.Sprintf(`{
			"handle":%q,"state":"Canceled","outcome":"canceled","ended":true,"reason":"canceled by the workflow",
			"runner":"","host":"","harness":"","provider":"","subscription":"","heartbeatAge":null,
			"progress":{"turns":0,"toolCalls":0,"pushes":0,"tokens":0},"firstPush":null,"result":null,"placements":0,"verified":false
		}`, handle)},
		{"sessions", f.principal, coordinator.OpListSessions, `{"subject":"demo#1","repo":"demo/app","branch":"issue-1"}`, `{"count":0,"items":[]}`},
		{"register", f.member, coordinator.OpRegisterRunner, registerArgs, `{"runner":"worker","created":true}`},
		{"register again", f.member, coordinator.OpRegisterRunner, registerArgs, `{"runner":"worker","created":false}`},
		{"list as member", f.member, coordinator.OpListRunners, listArgs, runnerList},
		{"list as principal", f.principal, coordinator.OpListRunners, "{}", runnerList},
		{"deregister", f.member, coordinator.OpDeregisterRunner, deregisterArgs, "{}"},
		{"runner removed", f.member, coordinator.OpListRunners, listArgs, `{"count":0,"runners":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := f.success(t, tc.token, tc.tool, tc.args)
			var want map[string]any
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

func TestCapacityNamesGateAndSlotUse(t *testing.T) {
	f := newFixture(t)
	f.success(t, f.member, coordinator.OpRegisterRunner, registerArgs)
	ref, err := f.c.AuthenticateRunner(t.Context(), auth.Credential{
		Caller: auth.Caller{Username: alice, Kind: auth.KindPerson}, Expiry: f.clk.Now().Add(time.Hour)}, "garden", "worker")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Connect(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	got := f.success(t, f.principal, coordinator.OpCapacity, probeArgs)
	if got["gate"] != "slot" || got["reason"] != "no runner with focus team:Blue has a free slot: worker 0/0" || got["available"] != false {
		t.Fatalf("capacity = %v", got)
	}
}

func TestOfferArguments(t *testing.T) {
	f := newFixture(t)
	args := `{"kind":"implement","class":"starting","subject":"demo#3","repo":"demo/app","branch":"main","priority":0,
		"fields":{"team":"Blue","tags":["a","b"]},"requires":{"capabilities":["build"],"harness":"cli"},"capabilities":["docker"],
		"prefer":{"providerOtherThan":"test"},"context":"bundle","deadline":"2099-01-01T00:00:00Z",
		"revision":9007199254740993,"session":{"name":"new"},"organization":"garden"}`
	meta := `{"giantswarm.io/idempotency-key":"same"}`
	handle := coordinator.Handle("org-other", "same")
	for _, tc := range []struct{ name, args, meta string }{
		{"metadata", args, meta}, {"argument", `{"key":"same"}`, ""}, {"both agree", `{"key":"same"}`, meta},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.tool(t, f.other, coordinator.OpOfferTask, tc.args, tc.meta)
			if r.IsError || r.StructuredContent["handle"] != handle {
				t.Fatalf("offer = %+v", r)
			}
		})
	}
	var task v1alpha1.AgentTask
	if err := f.k8s.Get(t.Context(), client.ObjectKey{Namespace: "org-other", Name: handle}, &task); err != nil {
		t.Fatal(err)
	}
	s := task.Spec
	if s.Key != "same" || s.Repo != "demo/app" || s.Branch != "main" || s.Priority == nil || *s.Priority != 0 || s.Context != "bundle" || s.Deadline == nil || s.Deadline.Year() != 2099 ||
		s.Prefer.ProviderOtherThan != "test" || s.Requires.Harness != "cli" || !slices.Equal(s.Requires.Capabilities, []string{"build", "docker"}) {
		t.Fatalf("stored spec = %+v", s)
	}
	if diff := cmp.Diff(map[string][]string{"team": {"Blue"}, "tags": {"a", "b"}}, s.Fields); diff != "" {
		t.Fatal(diff)
	}
	if s.Inputs == nil || string(s.Inputs.Raw) != `{"organization":"garden","revision":9007199254740993,"session":{"name":"new"}}` {
		t.Fatalf("inputs = %v", s.Inputs)
	}
}

func TestAuthorizationRefusals(t *testing.T) {
	f := newFixture(t)
	handle := f.success(t, f.principal, coordinator.OpOfferTask, offerArgs)["handle"].(string)
	handleArg := fmt.Sprintf(`{"handle":%q}`, handle)
	f.success(t, f.member, coordinator.OpRegisterRunner, registerArgs)
	for _, tc := range []struct{ name, token, tool, args, reason, detail string }{
		{"member context bundle", f.member, coordinator.OpContextBundle, "{}", notPrincipal, string(auth.KindPrincipal)},
		{"member offer", f.member, coordinator.OpOfferTask, offerArgs, notPrincipal, string(auth.KindPrincipal)},
		{"member cancel", f.member, coordinator.OpCancelTask, handleArg, notPrincipal, string(auth.KindPrincipal)},
		{"member capacity", f.member, coordinator.OpCapacity, probeArgs, notPrincipal, string(auth.KindPrincipal)},
		{"member task", f.member, coordinator.OpTask, handleArg, notPrincipal, string(auth.KindPrincipal)},
		{"member sessions", f.member, coordinator.OpListSessions, `{"subject":"demo#1"}`, notPrincipal, string(auth.KindPrincipal)},
		{"malformed member offer", f.member, coordinator.OpOfferTask, "{}", notPrincipal, string(auth.KindPrincipal)},
		{"principal register", f.principal, coordinator.OpRegisterRunner, registerArgs, "not_person", "person"},
		{"outsider register", f.outsider, coordinator.OpRegisterRunner, registerArgs, notMember, "membership"},
		{"outsider list", f.outsider, coordinator.OpListRunners, listArgs, notMember, "membership"},
		{"other principal list", f.other, coordinator.OpListRunners, listArgs, notMember, string(auth.KindPrincipal)},
		{"principal deregister", f.principal, coordinator.OpDeregisterRunner, deregisterArgs, "not_host", "host"},
		{"another person deregister", f.outsider, coordinator.OpDeregisterRunner, deregisterArgs, "not_host", "host"},
		{"other principal task", f.other, coordinator.OpTask, handleArg, "", "no task"},
		{"other principal cancel", f.other, coordinator.OpCancelTask, handleArg, "", "no task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := f.m.Refusals.WithLabelValues(tc.tool, tc.reason)
			before := testutil.ToFloat64(counter)
			pos := f.log.Len()
			r := f.tool(t, tc.token, tc.tool, tc.args, "")
			if !r.IsError || !strings.Contains(r.Content[0].Text, tc.detail) {
				t.Fatalf("refusal = %+v", r)
			}
			if tc.reason == "" {
				return
			}
			if got := testutil.ToFloat64(counter); got != before+1 {
				t.Errorf("refusal count %v -> %v", before, got)
			}
			audit := f.log.String()[pos:]
			for _, part := range []string{"[AUDIT]", "outcome=failure", "action=" + tc.tool, "reason=" + tc.reason} {
				if !strings.Contains(audit, part) {
					t.Errorf("audit = %q, want %q", audit, part)
				}
			}
		})
	}
	t.Run("host who lost membership", func(t *testing.T) {
		f.access.revoked = true
		r := f.tool(t, f.member, coordinator.OpDeregisterRunner, deregisterArgs, "")
		if !r.IsError || !strings.Contains(r.Content[0].Text, "membership") {
			t.Fatalf("refusal = %+v", r)
		}
		if n := testutil.ToFloat64(f.m.Refusals.WithLabelValues(coordinator.OpDeregisterRunner, notMember)); n != 1 {
			t.Errorf("refusal count = %v", n)
		}
	})

	if got := f.success(t, f.principal, coordinator.OpTask, handleArg)["state"]; got != "Queued" {
		t.Errorf("state = %v", got)
	}
}

func TestInvalidArguments(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ name, token, tool, args, meta, want string }{
		{"missing key", f.principal, coordinator.OpOfferTask, `{}`, "", "supply key"},
		{"different keys", f.principal, coordinator.OpOfferTask, offerArgs, `{"giantswarm.io/idempotency-key":"another"}`, "must agree"},
		{"nonstring key", f.principal, coordinator.OpOfferTask, `{"key":7}`, "", nonEmptyString},
		{"empty key", f.principal, coordinator.OpOfferTask, `{"key":""}`, `{"giantswarm.io/idempotency-key":"another"}`, nonEmptyString},
		{"nonstring metadata", f.principal, coordinator.OpOfferTask, offerArgs, `{"giantswarm.io/idempotency-key":42}`, nonEmptyString},
		{"invalid fields", f.principal, coordinator.OpOfferTask, `{"key":"s","fields":{"x":3}}`, "", "field"},
		{"invalid deadline", f.principal, coordinator.OpOfferTask, `{"key":"s","deadline":"unknown"}`, "", argumentError},
		{"missing offer class", f.principal, coordinator.OpOfferTask, `{"key":"s","kind":"test","subject":"demo"}`, "", "class"},
		{"invalid capacity class", f.principal, coordinator.OpCapacity, `{"class":"unknown","kind":"test"}`, "", "class"},
		{"missing kind", f.principal, coordinator.OpCapacity, "{}", "", "kind"},
		{"bad handle", f.principal, coordinator.OpTask, `{"handle":3}`, "", "handle"},
		{"empty handle", f.principal, coordinator.OpTask, `{"handle":""}`, "", "handle is required"},
		{"missing cancel handle", f.principal, coordinator.OpCancelTask, "{}", "", "handle is required"},
		{"missing subject", f.principal, coordinator.OpListSessions, "{}", "", "subject is required"},
		{"bad subject", f.principal, coordinator.OpListSessions, `{"subject":1}`, "", argumentError},
		{"bad reason", f.principal, coordinator.OpCancelTask, `{"reason":42}`, "", argumentError},
		{"missing slots", f.member, coordinator.OpRegisterRunner, listArgs, "", "slots"},
		{"bad runner", f.member, coordinator.OpDeregisterRunner, `{"runner":3}`, "", argumentError},
		{"missing organization", f.member, coordinator.OpListRunners, "{}", "", "organization"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.tool(t, tc.token, tc.tool, tc.args, tc.meta)
			if !r.IsError || !strings.Contains(r.Content[0].Text, tc.want) {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}

type failedVerifier struct{ err error }

func (v failedVerifier) Verify(context.Context, string) (*auth.Token, error) { return nil, v.err }

func TestTransportRefusals(t *testing.T) {
	f := newFixture(t)
	exp := f.clk.Now().Add(time.Hour)
	wrong := authtest.PersonClaims(alice, nil, exp)
	wrong["aud"] = "another"
	wrongSubject := authtest.PrincipalClaims(clientID, exp)
	wrongSubject["sub"] = auth.DexClientSubject("other-principal")
	delegated := authtest.PrincipalClaims(clientID, exp)
	delegated["act"] = map[string]string{"sub": alice}
	for _, tc := range []struct {
		name, token string
		verifier    auth.Verifier
		status      int
		reason      string
	}{
		{"missing bearer", "", nil, 401, "anonymous"},
		{"runner key", "opaque-key", nil, 401, invalidToken},
		{"wrong audience", f.issuer.Sign(wrong), nil, 401, invalidToken},
		{"different issuer key", authtest.NewIssuer().Principal(clientID, exp), nil, 401, invalidToken},
		{"principal subject mismatch", f.issuer.Sign(wrongSubject), nil, 401, invalidToken},
		{"delegated", f.issuer.Sign(delegated), nil, 401, invalidToken},
		{"expired", f.issuer.Person(alice, nil, f.clk.Now()), nil, 401, "token_expired"},
		{"issuer address policy", f.principal, failedVerifier{fmt.Errorf("%w: address policy", auth.ErrInvalidToken)}, 401, invalidToken},
		{"policy failure", f.principal, failedVerifier{errors.New("issuer configuration refused")}, 401, invalidToken},
		{"issuer outage", f.principal, failedVerifier{auth.ErrIssuerUnavailable}, 503, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.verifier != nil {
				f.serve(tc.verifier)
			}
			counter := f.m.Refusals.WithLabelValues("/mcp", tc.reason)
			before := testutil.ToFloat64(counter)
			w := f.rpc(tc.token, "tools/list", "{}")
			if w.Code != tc.status || (w.Header().Get("Retry-After") != "") != (tc.status == 503) {
				t.Fatalf("HTTP %d, headers %v", w.Code, w.Header())
			}
			if tc.reason != "" && (testutil.ToFloat64(counter) != before+1 || w.Header().Get("WWW-Authenticate") == "") {
				t.Error("missing refusal count or challenge")
			}
		})
	}
	f.c = nil
	f.serve(f.issuer.Verifier(authtest.Audience, f.clk.Now))
	if w := f.rpc(f.member, "tools/list", "{}"); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("follower returned %d", w.Code)
	}
}
