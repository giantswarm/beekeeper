package coordinator_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	issueOne     = "https://github.com/giantswarm/beekeeper/issues/1"
	repoApp      = "giantswarm/app"
	repoChart    = "giantswarm/chart"
	reviewRecord = "## Review\n\nLooks right."
	approved     = "approved"
	agentProof   = "agent"
)

func work(subject, repo, branch string) taskOpt {
	return func(s *v1alpha1.AgentTaskSpec) { s.Subject, s.Repo, s.Branch = subject, repo, branch }
}

func kind(k string) taskOpt {
	return func(s *v1alpha1.AgentTaskSpec) { s.Kind = k }
}

func withResult(r v1alpha1.Result) func(*runnerapi.SessionReport) {
	return func(rep *runnerapi.SessionReport) { rep.Result = &r }
}

// A workflow reads a task's result under the field names its gates use:
// result.head, result.verdict, result.record, result.proofs and
// result.culprit, next to verified.
func TestTheTaskCarriesTheResultTheGatesRead(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
	h := e.run(r, bumblebee, "review", kind("review"), work(issueOne, repoApp, "issue-1"))
	if v := e.task(bumblebee, h); v.Verified {
		t.Fatal("a running session is verified")
	}
	e.report(r, h, v1alpha1.SessionSucceeded, withResult(v1alpha1.Result{
		Summary: "reviewed", Commits: []string{"c1"}, Head: "c1", Verdict: approved, Record: reviewRecord,
		Proofs:  []v1alpha1.Proof{{Item: v1alpha1.Criterion{Text: "the alert stays quiet", Proof: "alert-window"}, Answer: agentProof}},
		Culprit: "b0",
	}))
	data, err := json.Marshal(e.task(bumblebee, h))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Verified bool
		Result   map[string]any
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"summary": "reviewed", "commits": []any{"c1"}, "findings": []any{}, "questions": []any{},
		"head": "c1", "verdict": approved, "record": reviewRecord, "culprit": "b0",
		"proofs": []any{map[string]any{"item": map[string]any{"text": "the alert stays quiet", "proof": "alert-window"}, "answer": agentProof}},
	}
	if diff := cmp.Diff(want, got.Result); diff != "" || !got.Verified {
		t.Fatalf("verified %t, result: %s", got.Verified, diff)
	}

	var stored v1alpha1.AgentSession
	e.stored(bumblebeeNS, h+"-1", &stored)
	if !stored.Status.Verified || stored.Spec.Kind != "review" || stored.Spec.Repo != repoApp || stored.Spec.Branch != "issue-1" ||
		stored.Status.Result == nil || stored.Status.Result.Proofs[0].Answer != agentProof {
		t.Errorf("session = %+v %+v", stored.Spec, stored.Status)
	}
}

// A result the session left empty reads as empty strings and lists, never
// null, so a gate's comparison doesn't fail on a missing field.
func TestAnEmptyResultHasEveryField(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
	h := e.run(r, bumblebee, "k")
	e.report(r, h, v1alpha1.SessionSucceeded, withResult(v1alpha1.Result{Summary: "done"}))
	data, err := json.Marshal(e.task(bumblebee, h).Result)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"summary":"done","commits":[],"findings":[],"questions":[],"head":"","verdict":"","record":"","proofs":[],"culprit":""}`
	if string(data) != want {
		t.Fatalf("result = %s", data)
	}
}

// Beekeeper verifies a session whose runner reported its end itself,
// whatever the outcome. A session that ended by its lease, by its runner's
// removal, or by a cancel its runner never confirmed has no record of its
// own and stays unverified, also after a leader change.
func TestVerifiedSessions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		end      func(e *env, r *runner, h string)
		outcome  v1alpha1.TaskPhase
		verified bool
	}{
		{"succeeded", func(e *env, r *runner, h string) { e.report(r, h, v1alpha1.SessionSucceeded) }, v1alpha1.TaskSucceeded, true},
		{"failed", func(e *env, r *runner, h string) {
			e.step(20 * time.Second)
			e.report(r, h, v1alpha1.SessionRunning)
			e.step(15 * time.Second) // past the placement-failure lease of 30s
			e.report(r, h, v1alpha1.SessionFailed)
		}, v1alpha1.TaskFailed, true},
		{"canceled by its runner", func(e *env, r *runner, h string) {
			if _, err := e.c.Cancel(e.ctx, principal(bumblebee), h, ""); err != nil {
				t.Fatal(err)
			}
			e.report(r, h, v1alpha1.SessionCanceled)
		}, v1alpha1.TaskCanceled, true},
		{"lost at its lease", func(e *env, r *runner, h string) {
			e.disconnect(r)
			e.step(lease)
		}, v1alpha1.TaskLost, false},
		{"canceled at its lease", func(e *env, r *runner, h string) {
			if _, err := e.c.Cancel(e.ctx, principal(bumblebee), h, ""); err != nil {
				t.Fatal(err)
			}
			e.disconnect(r)
			e.step(lease)
		}, v1alpha1.TaskCanceled, false},
		{"its runner deregistered", func(e *env, r *runner, h string) {
			if err := e.c.Deregister(e.ctx, person(alice), bumblebee, "laptop"); err != nil {
				t.Fatal(err)
			}
		}, v1alpha1.TaskLost, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
			h := e.run(r, bumblebee, "k")
			tc.end(e, r, h)
			for _, leader := range []string{"this leader", "the next leader"} {
				if v := e.task(bumblebee, h); v.State != tc.outcome || v.Verified != tc.verified {
					t.Errorf("%s: %s, verified %t", leader, v.State, v.Verified)
				}
				e.restart()
			}
		})
	}
}

// list_sessions lists a subject's sessions in the principal's organization,
// oldest first, optionally narrowed to a repository and branch. A task
// placed again after a fast failure has one session per placement.
func TestListSessions(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop", slots(4))))
	atlasRunner := e.ready(e.register(bob, registration(atlas, "laptop")))

	impl := e.offer(bumblebee, "impl", work(issueOne, repoApp, "issue-1")).Handle
	drain(r.conn)
	e.accept(r, impl)
	e.step(5 * time.Second)
	e.report(r, impl, v1alpha1.SessionFailed, func(rep *runnerapi.SessionReport) { rep.Reason = "harness crashed" })
	drain(r.conn)
	e.accept(r, impl)
	e.report(r, impl, v1alpha1.SessionRunning)
	e.step(20 * time.Second)
	e.report(r, impl, v1alpha1.SessionSucceeded, func(rep *runnerapi.SessionReport) {
		rep.Progress = v1alpha1.Progress{Turns: 3, Pushes: 1}
		rep.Transcript = v1alpha1.Transcript{Location: "sessions/impl"}
	})
	e.step(time.Second)
	chart := e.run(r, bumblebee, "chart", work(issueOne, repoChart, "issue-1"))
	e.step(time.Second)
	e.run(r, bumblebee, "other", work("https://github.com/giantswarm/beekeeper/issues/2", repoApp, "issue-2"))
	e.run(atlasRunner, atlas, "atlas", work(issueOne, repoApp, "issue-1"))

	list := func(f coordinator.SessionFilter) []string {
		t.Helper()
		l, err := e.c.ListSessions(e.ctx, principal(bumblebee), f)
		if err != nil {
			t.Fatal(err)
		}
		if l.Count != len(l.Items) {
			t.Errorf("count %d of %d items", l.Count, len(l.Items))
		}
		names := []string{}
		for _, s := range l.Items {
			names = append(names, s.Name)
		}
		return names
	}
	for _, tc := range []struct {
		name   string
		filter coordinator.SessionFilter
		want   []string
	}{
		{"subject", coordinator.SessionFilter{Subject: issueOne}, []string{impl + "-1", impl + "-2", chart + "-1"}},
		{"repository", coordinator.SessionFilter{Subject: issueOne, Repo: repoApp}, []string{impl + "-1", impl + "-2"}},
		{"branch", coordinator.SessionFilter{Subject: issueOne, Repo: repoChart, Branch: "issue-1"}, []string{chart + "-1"}},
		{"none", coordinator.SessionFilter{Subject: issueOne, Branch: "main"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, list(tc.filter)); diff != "" {
				t.Error(diff)
			}
		})
	}

	l, err := e.c.ListSessions(e.ctx, principal(bumblebee), coordinator.SessionFilter{Subject: issueOne})
	if err != nil {
		t.Fatal(err)
	}
	first, second, running := l.Items[0], l.Items[1], l.Items[2]
	if first.State != v1alpha1.SessionFailed || first.Outcome == "" || first.Reason != "harness crashed" || !first.Verified {
		t.Errorf("fast failure = %+v", first)
	}
	if second.State != v1alpha1.SessionSucceeded || !second.Verified || second.Kind != implement || second.Runner != r.ref.Name || second.Host != alice ||
		second.Model == "" || second.Progress.Pushes != 1 || second.Transcript != "sessions/impl" ||
		second.StartedAt == nil || second.EndedAt == nil || !second.EndedAt.Equal(start.Add(25*time.Second)) {
		t.Errorf("succeeded = %+v", second)
	}
	if running.Ended || running.Outcome != "" || running.Verified || running.State != v1alpha1.SessionRunning {
		t.Errorf("running = %+v", running)
	}

	if _, err := e.c.ListSessions(e.ctx, principal(bumblebee), coordinator.SessionFilter{}); !errors.Is(err, coordinator.ErrInvalid) {
		t.Errorf("without a subject: %v", err)
	}
	if _, err := e.c.ListSessions(e.ctx, person(alice), coordinator.SessionFilter{Subject: issueOne}); !errors.Is(err, coordinator.ErrForbidden) {
		t.Errorf("a person: %v", err)
	}
}
