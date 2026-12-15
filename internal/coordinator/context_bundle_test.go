package coordinator_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/coordinator"
)

const (
	smallFinding = "minor"
	bundleHost   = "host-only"
	shortSummary = "short summary"
	bundleOrg    = "example"
	bundleNS     = "agents-example"
	bundleRepo   = "example/app"
	bundleIssue  = "https://github.com/example/app/issues/7"
	bundleConfig = `
installation: example
oidc: {issuerURL: https://dex.example.org, audience: beekeeper}
organizations:
  - {name: example, namespace: agents-example, principal: {clientID: example-principal}}
  - {name: other, namespace: agents-other, principal: {clientID: other-principal}}
`
)

func bundleCaller() auth.Caller {
	p := principal(bundleOrg)
	p.Namespace = bundleNS
	return p
}

func preview(t *testing.T, e *env, issue string) coordinator.ContextBundleResult {
	t.Helper()
	args := map[string]json.RawMessage{"repo": json.RawMessage(`"example/app"`)}
	if issue != "" {
		args["issue"], _ = json.Marshal(issue)
	}
	bundle, err := e.c.ContextBundle(e.ctx, bundleCaller(), args)
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

func saveEarlierTask(t *testing.T, e *env, ns, name, subject string, age time.Duration, summary, finding string) {
	t.Helper()
	at := metav1.NewTime(start.Add(-age))
	task := v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       v1alpha1.AgentTaskSpec{Subject: subject, Repo: bundleRepo, Kind: implement, Class: v1alpha1.ClassStarting},
		Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.TaskFailed, QueuedAt: &at, EndedAt: &at, Reason: "build failed",
			Runner: "runner-only", Host: bundleHost, Session: name + "-1",
			Result: &v1alpha1.Result{Summary: summary, Commits: []string{"123abcd"}, Findings: []string{finding}, Questions: []string{"retry?"}}},
	}
	session := v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: task.Status.Session},
		Spec:       v1alpha1.AgentSessionSpec{Task: name, Subject: subject, Host: bundleHost},
		Status:     v1alpha1.AgentSessionStatus{Transcript: v1alpha1.Transcript{Location: "sessions/" + name}},
	}
	if err := e.client.Create(e.ctx, &task); err != nil {
		t.Fatal(err)
	}
	if err := e.client.Create(e.ctx, &session); err != nil {
		t.Fatal(err)
	}
}

func TestContextBundleHistory(t *testing.T) {
	longSummary := strings.Repeat("改善<&", 4000)
	for _, tc := range []struct {
		name, issue, summary, finding string
		count, kept                   int
		truncated                     bool
	}{
		{"no issue", "", shortSummary, smallFinding, 2, 0, false},
		{"history", bundleIssue, shortSummary, smallFinding, 2, 2, false},
		{"five newest", bundleIssue, shortSummary, smallFinding, 8, 5, true},
		{"drop oldest before shortening", bundleIssue, strings.Repeat("a", 7500), smallFinding, 4, 2, true},
		{"shorten newest summary", bundleIssue, longSummary, smallFinding, 2, 1, true},
		{"oversize finding", bundleIssue, shortSummary, strings.Repeat("x", 17000), 2, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvWithConfig(t, bundleConfig)
			for i := range tc.count {
				saveEarlierTask(t, e, bundleNS, fmt.Sprintf("task-%d", i), bundleIssue, time.Duration(i+1)*time.Minute, tc.summary, tc.finding)
			}
			saveEarlierTask(t, e, "agents-other", "other-org", bundleIssue, 0, "private history", "")
			saveEarlierTask(t, e, bundleNS, "other-subject", "different", 0, "unrelated", "")
			e.restart()
			bundle := preview(t, e, tc.issue)
			if len(bundle.Contents) > 16*1024 {
				t.Fatalf("encoded bundle is %d bytes", len(bundle.Contents))
			}
			var b struct {
				Organization    string
				Truncated       bool
				EarlierSessions []struct {
					Handle, Kind, Class, State, Reason, Transcript string
					EndedAt                                        time.Time
					Result                                         coordinator.ResultView
				}
			}
			if err := json.Unmarshal(bundle.Contents, &b); err != nil {
				t.Fatal(err)
			}
			if b.Organization != bundleOrg || b.EarlierSessions == nil || len(b.EarlierSessions) != tc.kept || b.Truncated != tc.truncated {
				t.Fatalf("organization=%s sessions=%d truncated=%t", b.Organization, len(b.EarlierSessions), b.Truncated)
			}
			for i, s := range b.EarlierSessions {
				name := fmt.Sprintf("task-%d", i)
				if s.Handle != name || s.Kind != implement || s.Class != "starting" || s.State != "Failed" || s.Reason != "build failed" ||
					!s.EndedAt.Equal(start.Add(-time.Duration(i+1)*time.Minute)) || s.Transcript != "sessions/"+name ||
					!slices.Equal(s.Result.Commits, []string{"123abcd"}) || !slices.Equal(s.Result.Findings, []string{tc.finding}) ||
					!slices.Equal(s.Result.Questions, []string{"retry?"}) {
					t.Fatalf("unexpected history for %s", s.Handle)
				}
				if tc.summary == longSummary {
					if s.Result.Summary == "" || s.Result.Summary == longSummary || !strings.HasPrefix(longSummary, s.Result.Summary) {
						t.Fatal("expected a shortened prefix of the original summary")
					}
				} else if s.Result.Summary != tc.summary {
					t.Fatal("summary shortened before dropping older sessions")
				}
			}
			for _, unwanted := range []string{"runner-only", bundleHost, "private history", "other-subject"} {
				if strings.Contains(string(bundle.Contents), unwanted) {
					t.Fatalf("bundle contains %q", unwanted)
				}
			}
			if again := preview(t, e, tc.issue); string(again.Contents) != string(bundle.Contents) {
				t.Fatal("bundle changed on repeated read")
			}
		})
	}
}

func TestOfferContextBundle(t *testing.T) {
	for _, tc := range []struct {
		name, ref string
		invalid   bool
	}{
		{"assembled", "", false}, {"host", "host-file", false},
		{"invalid encoding", "bk1.!", true},
		{"invalid arguments", "bk1." + base64.RawURLEncoding.EncodeToString([]byte(`{"repo":"example/app","organization":"other"}`)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvWithConfig(t, bundleConfig)
			initial := preview(t, e, bundleIssue)
			spec := v1alpha1.AgentTaskSpec{Key: "new", Subject: bundleIssue, Kind: implement, Class: v1alpha1.ClassStarting, Repo: bundleRepo, Context: tc.ref}
			if tc.ref == "" {
				spec.Context = initial.Bundle
			}
			// Dispatch on a new leader after more history arrives.
			saveEarlierTask(t, e, bundleNS, "previous", bundleIssue, time.Minute, "retry", "")
			e.restart()
			ref, err := e.c.Offer(e.ctx, bundleCaller(), spec)
			if tc.invalid {
				if !errors.Is(err, coordinator.ErrInvalid) {
					t.Fatalf("offer error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r := e.ready(e.register(alice, registration(bundleOrg, "worker")))
			for _, replay := range []bool{false, true} {
				if replay {
					e.connect(r)
				}
				ms := drain(r.conn)
				if len(ms) != 1 || ms[0].Offer == nil || ms[0].Offer.Task != ref.Handle || ms[0].Offer.Context != spec.Context {
					t.Fatalf("runner messages = %+v", ms)
				}
				raw := ms[0].Offer.Bundle
				if tc.ref != "" {
					if raw != nil {
						t.Fatal("host reference has an attached bundle")
					}
					continue
				}
				if !json.Valid(raw) || !strings.Contains(string(raw), `"handle":"previous"`) || strings.Contains(string(raw), ref.Handle) ||
					string(raw) == string(initial.Contents) {
					t.Fatalf("assembled history = %s", raw)
				}
			}
		})
	}
}

// A review record that doesn't fit leaves the bundle before the newest
// session's summary is shortened: the record is on the pull request.
func TestContextBundleDropsAnOversizeRecordFirst(t *testing.T) {
	for _, tc := range []struct {
		name, record string
		truncated    bool
	}{
		{"record fits", reviewRecord, false},
		{"record too large", strings.Repeat("r", 17000), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvWithConfig(t, bundleConfig)
			saveEarlierTask(t, e, bundleNS, "review", bundleIssue, time.Minute, shortSummary, smallFinding)
			var task v1alpha1.AgentTask
			e.stored(bundleNS, "review", &task)
			task.Status.Result.Record, task.Status.Result.Verdict = tc.record, approved
			if err := e.client.Status().Update(e.ctx, &task); err != nil {
				t.Fatal(err)
			}
			e.restart()
			var b struct {
				Truncated       bool
				EarlierSessions []struct{ Result coordinator.ResultView }
			}
			if err := json.Unmarshal(preview(t, e, bundleIssue).Contents, &b); err != nil {
				t.Fatal(err)
			}
			want := tc.record
			if tc.truncated {
				want = ""
			}
			if b.Truncated != tc.truncated || len(b.EarlierSessions) != 1 {
				t.Fatalf("truncated %t, %d sessions", b.Truncated, len(b.EarlierSessions))
			}
			if r := b.EarlierSessions[0].Result; r.Summary != shortSummary || r.Record != want || r.Verdict != approved {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}
