package coordinator_test

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/internal/placement"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

func TestOfferIsIdempotentAndPrincipalOnly(t *testing.T) {
	e := newEnv(t)
	a := e.offer(bumblebee, "run-1/implement")
	if !regexp.MustCompile(`^t-[0-9a-f]{20}$`).MatchString(a.Handle) || a.Handle != coordinator.Handle(bumblebeeNS, "run-1/implement") {
		t.Errorf("handle = %s", a.Handle)
	}
	if a.State != v1alpha1.TaskQueued || a.Reason != noRunner {
		t.Errorf("offer = %+v", a)
	}
	if b := e.offer(bumblebee, "run-1/implement"); b.Handle != a.Handle {
		t.Errorf("offering the key again made %s, want %s", b.Handle, a.Handle)
	}
	if b := e.offer(atlas, "run-1/implement"); b.Handle == a.Handle {
		t.Error("another organization's key gave the same handle")
	}

	spec := v1alpha1.AgentTaskSpec{Key: "k", Kind: implement, Class: v1alpha1.ClassStarting, Subject: "s"}
	callers := map[string]auth.Caller{
		"a member":          person(alice),
		"no one":            {},
		"a stray principal": {Kind: auth.KindPrincipal, Namespace: "kube-system", Subject: "client:stray"},
	}
	for name, caller := range callers {
		if _, err := e.c.Offer(e.ctx, caller, spec); !errors.Is(err, coordinator.ErrForbidden) {
			t.Errorf("offer_task by %s: error = %v, want ErrForbidden", name, err)
		}
		if _, err := e.c.Cancel(e.ctx, caller, a.Handle, ""); !errors.Is(err, coordinator.ErrForbidden) {
			t.Errorf("cancel_task by %s: error = %v", name, err)
		}
		if _, err := e.c.Capacity(e.ctx, caller, spec); !errors.Is(err, coordinator.ErrForbidden) {
			t.Errorf("capacity by %s: error = %v", name, err)
		}
		if _, err := e.c.Task(e.ctx, caller, a.Handle); !errors.Is(err, coordinator.ErrForbidden) {
			t.Errorf("task by %s: error = %v", name, err)
		}
	}
	if n := testutil.ToFloat64(e.m.Refusals.WithLabelValues(coordinator.OpOfferTask, "not_principal")); n != 2 {
		t.Errorf("offer_task refusals = %v, want 2", n)
	}
	for _, bad := range []v1alpha1.AgentTaskSpec{
		{Kind: implement, Class: v1alpha1.ClassStarting, Subject: "s"},
		{Key: "x", Class: v1alpha1.ClassStarting, Subject: "s"},
		{Key: "x", Kind: implement, Class: "urgent", Subject: "s"},
		{Key: "x", Kind: implement, Class: v1alpha1.ClassStarting},
	} {
		if _, err := e.c.Offer(e.ctx, principal(bumblebee), bad); !errors.Is(err, coordinator.ErrInvalid) {
			t.Errorf("offer %+v: error = %v, want ErrInvalid", bad, err)
		}
	}
}

func TestLeaseExpiryLosesTheTaskOnlyOnceItPasses(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
	h := e.run(r, bumblebee, "k")

	e.step(20 * time.Second)
	e.report(r, h, v1alpha1.SessionRunning) // the last heartbeat
	e.disconnect(r)                         // the stream drops; no more heartbeats

	e.step(lease - time.Second)
	v := e.task(bumblebee, h)
	if v.State != v1alpha1.TaskRunning || v.HeartbeatAge == nil || *v.HeartbeatAge != 29 {
		t.Fatalf("a second before the lease passes: %+v", v)
	}
	e.step(time.Second)
	v = e.task(bumblebee, h)
	if v.State != v1alpha1.TaskLost || v.Outcome != "lost" || v.Reason != "no heartbeat for 30s" || v.HeartbeatAge != nil {
		t.Fatalf("once the lease passed: %+v", v)
	}
	var s v1alpha1.AgentSession
	e.stored(bumblebeeNS, h+"-1", &s)
	if s.Status.Phase != v1alpha1.SessionLost || s.Status.EndedAt == nil {
		t.Errorf("session = %+v", s.Status)
	}
}

func TestAnotherOrganizationsRunnerNeverGetsTheTask(t *testing.T) {
	e := newEnv(t)
	other := e.ready(e.register(bob, registration(atlas, "atlas-laptop", slots(4))))
	h := e.offer(bumblebee, "k").Handle

	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskQueued || v.Reason != noRunner {
		t.Errorf("task = %+v", v)
	}
	if ms := drain(other.conn); len(ms) != 0 {
		t.Errorf("atlas's runner got %+v", ms)
	}
	if _, err := e.c.Answer(e.ctx, other.ref, runnerapi.Answer{Task: h, Accept: true}); !errors.Is(err, coordinator.ErrConflict) {
		t.Errorf("atlas's runner accepting bumblebee's task: %v", err)
	}
	if err := e.c.ReportSession(e.ctx, other.ref, runnerapi.SessionReport{Task: h, Phase: v1alpha1.SessionRunning}); !errors.Is(err, coordinator.ErrConflict) {
		t.Errorf("atlas's runner reporting bumblebee's task: %v", err)
	}
	if _, err := e.c.Task(e.ctx, principal(atlas), h); !errors.Is(err, coordinator.ErrNotFound) {
		t.Errorf("atlas's principal reading bumblebee's task: %v", err)
	}
	if _, err := e.c.Cancel(e.ctx, principal(atlas), h, ""); !errors.Is(err, coordinator.ErrNotFound) {
		t.Errorf("atlas's principal canceling bumblebee's task: %v", err)
	}
	for _, op := range []string{coordinator.OpTask, coordinator.OpCancelTask} {
		if n := testutil.ToFloat64(e.m.Refusals.WithLabelValues(op, "not_found")); n != 1 {
			t.Errorf("%s refusals for another organization's handle = %v, want 1", op, n)
		}
	}
	if _, err := e.c.ListRunners(e.ctx, principal(bumblebee), atlas); !errors.Is(err, coordinator.ErrForbidden) {
		t.Errorf("bumblebee's principal listing atlas's runners: %v", err)
	}
	if a, _ := e.c.Capacity(e.ctx, principal(bumblebee), v1alpha1.AgentTaskSpec{Kind: implement}); a.Available {
		t.Errorf("capacity counts atlas's runner: %+v", a)
	}
	if _, err := e.c.ReportUsage(e.ctx, other.ref, runnerapi.UsageReport{Subscription: "not-mine", ObservedAt: start, WeeklyResetsAt: start}); !errors.Is(err, coordinator.ErrForbidden) {
		t.Errorf("a reading of another runner's subscription: %v", err)
	}
}

func TestRunnerAuthentication(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, registration(bumblebee, "laptop"))

	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey("wrong"), e.hostToken(alice, time.Hour)); !errors.Is(err, coordinator.ErrUnauthenticated) {
		t.Errorf("a wrong key: %v", err)
	}
	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey(r.key), e.hostToken(bob, time.Hour)); !errors.Is(err, coordinator.ErrForbidden) {
		t.Errorf("another person's host token: %v", err)
	}
	if err := e.c.Deregister(e.ctx, person(bob), bumblebee, "laptop"); !errors.Is(err, coordinator.ErrForbidden) {
		t.Errorf("deregistered by someone else: %v", err)
	}
	if err := e.c.DeregisterRunner(e.ctx, r.ref, bumblebee, "laptop"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey(r.key), e.hostToken(alice, time.Hour)); !errors.Is(err, coordinator.ErrUnauthenticated) {
		t.Errorf("a deregistered runner's key: %v", err)
	}
	if err := e.client.Get(e.ctx, client.ObjectKey{Namespace: bumblebeeNS, Name: "laptop"}, &v1alpha1.Runner{}); !apierrors.IsNotFound(err) {
		t.Errorf("the deregistered runner is still stored: %v", err)
	}
}

func TestAnExpiredHostTokenMeansNoOffer(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, registration(bumblebee, "laptop"))
	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey(r.key), e.hostToken(alice, time.Hour+10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	e.ready(r)
	e.step(time.Hour + 10*time.Minute)
	e.usage(r, claude1, 10) // the reading went stale meanwhile

	var stored v1alpha1.Runner
	e.stored(bumblebeeNS, "laptop", &stored)
	if ha := stored.Status.HostAccess; ha == nil || ha.Allowed || !strings.HasPrefix(ha.Reason, "host token expired at ") {
		t.Fatalf("hostAccess = %+v", ha)
	}
	h := e.offer(bumblebee, "k").Handle
	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskQueued || !strings.Contains(v.Reason, "host token expired") {
		t.Errorf("task = %+v", v)
	}
	if ms := drain(r.conn); len(offers(ms)) != 0 {
		t.Errorf("offers with an expired host token: %+v", ms)
	}

	// A fresh token checks the host again, and the task is offered.
	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey(r.key), e.hostToken(alice, time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := offers(drain(r.conn)); len(got) != 1 || got[0] != h {
		t.Errorf("offers after a fresh token = %v", got)
	}
	e.stored(bumblebeeNS, "laptop", &stored)
	if ha := stored.Status.HostAccess; ha == nil || !ha.Allowed {
		t.Errorf("hostAccess after a fresh token = %+v", ha)
	}
}

func TestARefusedAccessReviewMeansNoOffer(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
	e.access.deny(alice, "alice left bumblebee")

	h := e.offer(bumblebee, "k").Handle
	if ms := drain(r.conn); len(offers(ms)) != 0 {
		t.Errorf("offers to a refused host: %+v", ms)
	}
	v := e.task(bumblebee, h)
	if v.State != v1alpha1.TaskQueued || v.Reason != "no runner's host may take work: laptop: alice left bumblebee" {
		t.Errorf("task = %+v", v)
	}
	var stored v1alpha1.Runner
	e.stored(bumblebeeNS, "laptop", &stored)
	if ha := stored.Status.HostAccess; ha == nil || ha.Allowed || ha.Reason != "alice left bumblebee" {
		t.Errorf("hostAccess = %+v", ha)
	}

	// An access check that fails is tried again shortly.
	e.access.allow(alice)
	e.access.fail(errors.New("API down"))
	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey(r.key), e.hostToken(alice, 2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := offers(drain(r.conn)); len(got) != 0 {
		t.Errorf("offers while the check fails = %v", got)
	}
	e.access.fail(nil)
	e.step(5 * time.Second)
	if got := offers(drain(r.conn)); len(got) != 1 || got[0] != h {
		t.Errorf("offers once the check works = %v", got)
	}
}

func TestCancel(t *testing.T) {
	t.Run("a queued task ends Canceled", func(t *testing.T) {
		e := newEnv(t)
		h := e.offer(bumblebee, "k").Handle
		ref, err := e.c.Cancel(e.ctx, principal(bumblebee), h, "not needed")
		if err != nil || ref.State != v1alpha1.TaskCanceled {
			t.Fatalf("cancel = %+v, %v", ref, err)
		}
		if v := e.task(bumblebee, h); !v.Ended || v.Outcome != "canceled" || v.Reason != "not needed" {
			t.Errorf("task = %+v", v)
		}
	})

	t.Run("an offered task ends Canceled and its offer is withdrawn", func(t *testing.T) {
		e := newEnv(t)
		r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
		h := e.offer(bumblebee, "k").Handle
		drain(r.conn)
		if ref, err := e.c.Cancel(e.ctx, principal(bumblebee), h, ""); err != nil || ref.State != v1alpha1.TaskCanceled {
			t.Fatalf("cancel = %+v, %v", ref, err)
		}
		if ms := drain(r.conn); len(ms) != 1 || ms[0].Type != runnerapi.MessageWithdraw || ms[0].Task != h {
			t.Errorf("messages = %+v", ms)
		}
		if _, err := e.c.Answer(e.ctx, r.ref, runnerapi.Answer{Task: h, Accept: true}); !errors.Is(err, coordinator.ErrConflict) {
			t.Errorf("accepting a withdrawn offer: %v", err)
		}
	})

	t.Run("a running task ends Canceled when the runner confirms", func(t *testing.T) {
		e := newEnv(t)
		r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
		h := e.run(r, bumblebee, "k")
		ref, err := e.c.Cancel(e.ctx, principal(bumblebee), h, superseded)
		if err != nil || ref.State != v1alpha1.TaskRunning {
			t.Fatalf("cancel = %+v, %v", ref, err)
		}
		if ms := drain(r.conn); len(ms) != 1 || ms[0].Type != runnerapi.MessageCancel || ms[0].Task != h || ms[0].Reason != superseded {
			t.Errorf("messages = %+v", ms)
		}
		var stored v1alpha1.AgentTask
		e.stored(bumblebeeNS, h, &stored)
		if stored.Status.CancelRequestedAt == nil || stored.Status.CancelReason != superseded {
			t.Errorf("status = %+v", stored.Status)
		}
		// A reconnecting runner gets the cancel again.
		e.connect(r)
		if ms := drain(r.conn); len(ms) != 1 || ms[0].Type != runnerapi.MessageCancel {
			t.Errorf("messages after reconnecting = %+v", ms)
		}
		e.report(r, h, v1alpha1.SessionCanceled)
		if v := e.task(bumblebee, h); v.State != v1alpha1.TaskCanceled || v.Reason != superseded {
			t.Errorf("task = %+v", v)
		}
	})

	t.Run("a canceled task whose lease expires ends Canceled, not Lost", func(t *testing.T) {
		e := newEnv(t)
		r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
		h := e.run(r, bumblebee, "k")
		if _, err := e.c.Cancel(e.ctx, principal(bumblebee), h, ""); err != nil {
			t.Fatal(err)
		}
		e.disconnect(r)
		e.step(lease)
		if v := e.task(bumblebee, h); v.State != v1alpha1.TaskCanceled || v.Reason != "canceled by the workflow" {
			t.Errorf("task = %+v", v)
		}
	})
}

func TestADeclineGoesToAnotherRunner(t *testing.T) {
	e := newEnv(t)
	a := e.ready(e.register(alice, registration(bumblebee, laptopA)))
	b := e.ready(e.register(bob, registration(bumblebee, "laptop-b")))
	h := e.offer(bumblebee, "k").Handle
	if got := offers(drain(a.conn)); len(got) != 1 {
		t.Fatalf("offers to laptop-a = %v", got)
	}
	if _, err := e.c.Answer(e.ctx, a.ref, runnerapi.Answer{Task: h, Reason: "busy with a release"}); err != nil {
		t.Fatal(err)
	}
	if got := offers(drain(b.conn)); len(got) != 1 || got[0] != h {
		t.Fatalf("offers to laptop-b = %v", got)
	}
	var stored v1alpha1.AgentTask
	e.stored(bumblebeeNS, h, &stored)
	if d := stored.Status.Declines; len(d) != 1 || d[0].Runner != laptopA || d[0].Reason != "busy with a release" {
		t.Errorf("declines = %+v", d)
	}
	if stored.Status.Phase != v1alpha1.TaskOffered || stored.Status.Runner != "laptop-b" {
		t.Errorf("status = %+v", stored.Status)
	}
	if n := testutil.ToFloat64(e.m.Offers.WithLabelValues(bumblebee, "declined")); n != 1 {
		t.Errorf("declined offers = %v", n)
	}
}

func TestAMissedAnswerCountsAsADecline(t *testing.T) {
	e := newEnv(t)
	a := e.ready(e.register(alice, registration(bumblebee, laptopA)))
	b := e.ready(e.register(bob, registration(bumblebee, "laptop-b")))
	h := e.offer(bumblebee, "k").Handle
	drain(a.conn)

	e.step(lease - time.Second)
	if v := e.task(bumblebee, h); v.State != v1alpha1.TaskOffered || v.Runner != laptopA {
		t.Fatalf("before the answer window ends: %+v", v)
	}
	e.step(time.Second)
	if ms := drain(a.conn); len(ms) != 1 || ms[0].Type != runnerapi.MessageWithdraw {
		t.Errorf("laptop-a's messages = %+v", ms)
	}
	if got := offers(drain(b.conn)); len(got) != 1 || got[0] != h {
		t.Errorf("offers to laptop-b = %v", got)
	}
	var stored v1alpha1.AgentTask
	e.stored(bumblebeeNS, h, &stored)
	if d := stored.Status.Declines; len(d) != 1 || d[0].Runner != laptopA || d[0].Reason != "no answer within 30s" {
		t.Errorf("declines = %+v", d)
	}
	if n := testutil.ToFloat64(e.m.Offers.WithLabelValues(bumblebee, "unanswered")); n != 1 {
		t.Errorf("unanswered offers = %v", n)
	}
}

func TestPlacementFailure(t *testing.T) {
	t.Run("a fast failure places the task again, up to three sessions", func(t *testing.T) {
		e := newEnv(t)
		r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
		h := e.offer(bumblebee, "k").Handle
		for n := 1; n <= coordinator.MaxPlacements; n++ {
			if got := offers(drain(r.conn)); len(got) != 1 {
				t.Fatalf("placement %d: offers = %v", n, got)
			}
			if s := e.accept(r, h); s != h+"-"+string(rune('0'+n)) {
				t.Errorf("session = %s", s)
			}
			e.step(5 * time.Second)
			e.report(r, h, v1alpha1.SessionFailed, func(rep *runnerapi.SessionReport) { rep.Reason = "harness not logged in" })
		}
		v := e.task(bumblebee, h)
		if v.State != v1alpha1.TaskFailed || v.Placements != 3 ||
			v.Reason != "3 sessions failed within 30s of their start; the last: harness not logged in" {
			t.Errorf("task = %+v", v)
		}
		if got := offers(drain(r.conn)); len(got) != 0 {
			t.Errorf("offered after the last placement: %v", got)
		}
	})

	t.Run("a later failure ends the task", func(t *testing.T) {
		e := newEnv(t)
		r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
		h := e.run(r, bumblebee, "k")
		e.step(20 * time.Second)
		e.report(r, h, v1alpha1.SessionRunning)
		e.step(15 * time.Second) // past the placement-failure lease of 30s
		e.report(r, h, v1alpha1.SessionFailed, func(rep *runnerapi.SessionReport) {
			rep.Reason = "tests fail"
			rep.Result = &v1alpha1.Result{Summary: "could not fix the tests"}
		})
		v := e.task(bumblebee, h)
		if v.State != v1alpha1.TaskFailed || v.Placements != 1 || v.Reason != "tests fail" || v.Result == nil || v.Result.Summary != "could not fix the tests" {
			t.Errorf("task = %+v", v)
		}
	})
}

func TestReservationsSurviveALeaderRestart(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, registration(bumblebee, "laptop", slots(2)))
	e.pressure(r)
	e.usage(r, claude1, 49.5) // 0.5% from even pace: room for one session's 1%
	e.connect(r)
	first := e.offer(bumblebee, "first").Handle
	if got := offers(drain(r.conn)); len(got) != 1 || got[0] != first {
		t.Fatalf("offers = %v", got)
	}

	e.restart()
	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey(r.key), e.hostToken(alice, time.Hour)); err != nil {
		t.Fatal(err)
	}
	var stored v1alpha1.Runner
	e.stored(bumblebeeNS, "laptop", &stored)
	if stored.Status.Connected {
		t.Error("a new leader thinks the runner is still connected")
	}
	e.connect(r)
	if got := offers(drain(r.conn)); len(got) != 1 || got[0] != first {
		t.Errorf("the unanswered offer isn't sent again on reconnecting: %v", got)
	}
	second := e.offer(bumblebee, "second")
	want := "no new headroom on claude-1: 49.5% of the week used and 1% reserved at 50% elapsed"
	if second.State != v1alpha1.TaskQueued || second.Reason != want {
		t.Errorf("second task = %+v, want held by the first one's reservation", second)
	}
	if v := e.task(bumblebee, first); v.State != v1alpha1.TaskOffered {
		t.Errorf("first task = %+v", v)
	}
	// The offer's answer window started again with the new leader.
	e.step(lease - time.Second)
	e.accept(r, first)
}

func TestSucceeded(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
	h := e.run(r, bumblebee, "k")
	e.step(10 * time.Second)
	e.report(r, h, v1alpha1.SessionRunning, func(rep *runnerapi.SessionReport) {
		rep.Progress = v1alpha1.Progress{Turns: 4, ToolCalls: 9, Pushes: 1, Tokens: 1200}
	})
	v := e.task(bumblebee, h)
	if v.Progress.Pushes != 1 || v.FirstPush == nil || !v.FirstPush.Equal(start.Add(10*time.Second)) {
		t.Errorf("progress = %+v, first push %v", v.Progress, v.FirstPush)
	}
	var stored v1alpha1.AgentTask
	e.stored(bumblebeeNS, h, &stored)
	if stored.Status.Progress.Turns != 1 {
		t.Errorf("progress written within 30s of the last write: %+v", stored.Status.Progress)
	}
	e.step(25 * time.Second) // 35s since progress was last written
	e.report(r, h, v1alpha1.SessionRunning, func(rep *runnerapi.SessionReport) { rep.Progress = v1alpha1.Progress{Turns: 5, Pushes: 1} })
	e.stored(bumblebeeNS, h, &stored)
	if stored.Status.Progress.Turns != 5 {
		t.Errorf("progress not written after 30s: %+v", stored.Status.Progress)
	}
	e.report(r, h, v1alpha1.SessionSucceeded, func(rep *runnerapi.SessionReport) {
		rep.Progress = v1alpha1.Progress{Turns: 6, Pushes: 2}
		rep.Result = &v1alpha1.Result{Summary: "done", Commits: []string{"abc123"}}
		rep.Transcript = v1alpha1.Transcript{Location: "sessions/" + h}
	})
	v = e.task(bumblebee, h)
	if v.State != v1alpha1.TaskSucceeded || v.Outcome != "succeeded" || v.Result == nil || v.Result.Commits[0] != "abc123" || v.Progress.Turns != 6 {
		t.Errorf("task = %+v", v)
	}
	var s v1alpha1.AgentSession
	e.stored(bumblebeeNS, h+"-1", &s)
	if s.Status.Phase != v1alpha1.SessionSucceeded || s.Status.Transcript.Location != "sessions/"+h || s.Spec.Model != "opus" || s.Spec.Host != alice {
		t.Errorf("session = %+v %+v", s.Spec, s.Status)
	}
	if err := e.c.ReportSession(e.ctx, r.ref, runnerapi.SessionReport{Task: h, Phase: v1alpha1.SessionRunning}); !errors.Is(err, coordinator.ErrConflict) {
		t.Errorf("a report for an ended task: %v", err)
	}
}

func TestDeregisterRequeuesOffersAndLosesStartedTasks(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop", slots(2))))
	running := e.run(r, bumblebee, "running")
	offered := e.offer(bumblebee, "offered").Handle
	if err := e.c.Deregister(e.ctx, person(alice), bumblebee, "laptop"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.conn.Done():
	default:
		t.Error("the deregistered runner's stream is open")
	}
	if v := e.task(bumblebee, running); v.State != v1alpha1.TaskLost || v.Reason != "runner deregistered" {
		t.Errorf("running task = %+v", v)
	}
	if v := e.task(bumblebee, offered); v.State != v1alpha1.TaskQueued || v.Runner != "" || v.Reason != noRunner {
		t.Errorf("offered task = %+v", v)
	}
}

func TestRegister(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, registration(bumblebee, "laptop"))
	var sub v1alpha1.Subscription
	e.stored(bumblebeeNS, claude1, &sub)
	if sub.Spec.Provider != "anthropic" {
		t.Errorf("subscription = %+v", sub.Spec)
	}
	var stored v1alpha1.Runner
	e.stored(bumblebeeNS, "laptop", &stored)
	if stored.Spec.Host != alice || stored.Spec.Installation != "example" || stored.Spec.Kind != v1alpha1.RunnerLocal || stored.Spec.KeyHash != auth.HashRunnerKey(r.key) {
		t.Errorf("runner = %+v", stored.Spec)
	}

	tests := []struct {
		name string
		host string
		req  runnerapi.RegisterRequest
		err  error
	}{
		{"the same name again", alice, registration(bumblebee, "laptop"), coordinator.ErrConflict},
		{"another host's name", bob, func() runnerapi.RegisterRequest {
			req := registration(bumblebee, "laptop")
			req.Replace = true
			return req
		}(), coordinator.ErrConflict},
		{"an unknown organization", alice, registration("nobody", "laptop"), coordinator.ErrNotFound},
		{"a bad name", alice, registration(bumblebee, "Laptop_1"), coordinator.ErrInvalid},
		{"a bad focus", alice, registration(bumblebee, "x", func(r *runnerapi.RegisterRequest) { r.Focus = `team:"open` }), coordinator.ErrInvalid},
		{"a new subscription without a provider", alice, registration(bumblebee, "x", func(r *runnerapi.RegisterRequest) {
			r.Harnesses = []runnerapi.Harness{{Name: "codex", Subscription: "codex-1"}}
		}), coordinator.ErrInvalid},
		{"another provider for a subscription", alice, registration(bumblebee, "x", func(r *runnerapi.RegisterRequest) {
			r.Harnesses = []runnerapi.Harness{{Name: "codex", Subscription: claude1, Provider: "openai"}}
		}), coordinator.ErrConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := e.c.Register(e.ctx, person(tt.host), tt.req); !errors.Is(err, tt.err) {
				t.Errorf("error = %v, want %v", err, tt.err)
			}
		})
	}

	e.access.deny(bob, "bob is no member")
	if _, err := e.c.Register(e.ctx, person(bob), registration(bumblebee, "bobs")); !errors.Is(err, coordinator.ErrForbidden) {
		t.Errorf("a non-member registers: %v", err)
	}
	if _, err := e.c.Register(e.ctx, principal(bumblebee), registration(bumblebee, "bots")); !errors.Is(err, coordinator.ErrForbidden) {
		t.Errorf("the principal registers: %v", err)
	}

	e.connect(r)
	replace := registration(bumblebee, "laptop", slots(3))
	replace.Replace = true
	res, err := e.c.Register(e.ctx, person(alice), replace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey(r.key), e.hostToken(alice, time.Hour)); !errors.Is(err, coordinator.ErrUnauthenticated) {
		t.Errorf("the old key after a rotation: %v", err)
	}
	if err := e.c.DeregisterRunner(e.ctx, r.ref, bumblebee, "laptop"); !errors.Is(err, coordinator.ErrUnauthenticated) {
		t.Errorf("deregister authenticated before rotation: %v", err)
	}
	if _, err := e.c.AuthenticateRunner(e.ctx, auth.HashRunnerKey(res.Key), e.hostToken(alice, time.Hour)); err != nil {
		t.Errorf("the new key: %v", err)
	}
	select {
	case <-r.conn.Done():
	default:
		t.Error("the stream of the old key is open")
	}

	list, err := e.c.ListRunners(e.ctx, person(alice), bumblebee)
	if err != nil || list.Count != 1 || list.Runners[0].Slots != 3 || list.Runners[0].Connected {
		t.Errorf("list = %+v, %v", list, err)
	}
	if _, err := e.c.ListRunners(e.ctx, person(bob), bumblebee); !errors.Is(err, coordinator.ErrForbidden) {
		t.Errorf("a non-member lists runners: %v", err)
	}
	if list, err := e.c.ListRunners(e.ctx, principal(bumblebee), bumblebee); err != nil || list.Count != 1 {
		t.Errorf("the principal lists runners: %+v, %v", list, err)
	}
}

func TestUsageKeepsTheNewestReading(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, registration(bumblebee, "laptop"))
	if res := e.usage(r, claude1, 10); !res.Kept {
		t.Error("the first reading isn't kept")
	}
	res, err := e.c.ReportUsage(e.ctx, r.ref, runnerapi.UsageReport{
		Subscription: claude1, Weekly: 90, WeeklyResetsAt: start.Add(84 * time.Hour), ObservedAt: start.Add(-time.Hour),
	})
	if err != nil || res.Kept {
		t.Errorf("an older reading: %+v, %v", res, err)
	}
	var sub v1alpha1.Subscription
	e.stored(bumblebeeNS, claude1, &sub)
	if rd := sub.Status.Reading; rd == nil || rd.Weekly != 10 || rd.Runner != "laptop" {
		t.Errorf("reading = %+v", rd)
	}
}

func TestRetention(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
	h := e.run(r, bumblebee, "k")
	e.report(r, h, v1alpha1.SessionSucceeded)

	e.step(168*time.Hour - time.Second)
	e.stored(bumblebeeNS, h, &v1alpha1.AgentTask{})
	e.step(time.Second)
	if err := e.client.Get(e.ctx, client.ObjectKey{Namespace: bumblebeeNS, Name: h}, &v1alpha1.AgentTask{}); !apierrors.IsNotFound(err) {
		t.Errorf("the task is kept past retention: %v", err)
	}
	e.stored(bumblebeeNS, h+"-1", &v1alpha1.AgentSession{})
	e.step(720*time.Hour - 168*time.Hour)
	if err := e.client.Get(e.ctx, client.ObjectKey{Namespace: bumblebeeNS, Name: h + "-1"}, &v1alpha1.AgentSession{}); !apierrors.IsNotFound(err) {
		t.Errorf("the session is kept past retention: %v", err)
	}
}

func TestAnIdleCoordinatorArmsOneTimerAtMost(t *testing.T) {
	e := newEnv(t)
	if n := e.clk.Waiters(); n != 0 {
		t.Errorf("an empty coordinator waits on %d timers", n)
	}
	r := e.ready(e.register(alice, registration(bumblebee, "laptop")))
	if n := e.clk.Waiters(); n != 1 {
		t.Errorf("a coordinator with a connected runner waits on %d timers, want 1 (its host token's expiry)", n)
	}
	h := e.run(r, bumblebee, "k")
	for range 20 {
		e.step(10 * time.Second)
		e.report(r, h, v1alpha1.SessionRunning)
		if n := e.clk.Waiters(); n != 1 {
			t.Fatalf("a coordinator with a running task waits on %d timers, want 1", n)
		}
	}
}

func TestMetrics(t *testing.T) {
	e := newEnv(t)
	r := e.ready(e.register(alice, registration(bumblebee, "laptop", withCapabilities(docker))))
	e.run(r, bumblebee, "running")
	e.offer(bumblebee, "held", requires(docker))
	e.reg.MustRegister(coordinator.NewCollector(func() *coordinator.Coordinator { return e.c }))

	for _, tt := range []struct {
		name, labels string
		want         float64
	}{
		{"beekeeper_tasks", `organization="bumblebee",phase="Running"`, 1},
		{"beekeeper_tasks", `organization="bumblebee",phase="Queued"`, 1},
		{"beekeeper_holds", `gate="slot",organization="bumblebee"`, 1},
		{"beekeeper_runner_slots", `organization="bumblebee",runner="laptop",state="used"`, 1},
		{"beekeeper_runner_slots", `organization="bumblebee",runner="laptop",state="total"`, 1},
		{"beekeeper_offers_total", `organization="bumblebee",outcome="offered"`, 1},
		{"beekeeper_offers_total", `organization="bumblebee",outcome="accepted"`, 1},
		{"beekeeper_invariant_sessions_without_fresh_heartbeat", ``, 0},
		{"beekeeper_invariant_tasks_not_offered_in_time", ``, 0},
	} {
		if got := gauge(t, e, tt.name, tt.labels); got != tt.want {
			t.Errorf("%s{%s} = %v, want %v", tt.name, tt.labels, got, tt.want)
		}
	}
	if n := testutil.CollectAndCount(e.m.TimeToPlace); n != 1 {
		t.Errorf("time to place has %d series", n)
	}
	if a, err := e.c.Capacity(e.ctx, principal(bumblebee), v1alpha1.AgentTaskSpec{Kind: implement}); err != nil || a.Available || a.Gate != placement.GateSlot {
		t.Errorf("capacity = %+v, %v", a, err)
	}
}

// gauge reads one sample from the registry's text exposition.
func gauge(t *testing.T, e *env, name, labels string) float64 {
	t.Helper()
	mfs, err := e.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			var parts []string
			for _, l := range m.GetLabel() {
				parts = append(parts, l.GetName()+`="`+l.GetValue()+`"`)
			}
			if strings.Join(parts, ",") != labels {
				continue
			}
			switch {
			case m.GetGauge() != nil:
				return m.GetGauge().GetValue()
			case m.GetCounter() != nil:
				return m.GetCounter().GetValue()
			}
		}
	}
	t.Fatalf("no sample %s{%s}", name, labels)
	return 0
}

func TestPendingOfferRequiresCurrentHostAccess(t *testing.T) {
	for _, action := range []string{"reconnect", "accept"} {
		t.Run(action, func(t *testing.T) {
			e := newEnv(t)
			r := e.ready(e.register(alice, registration(bumblebee, laptopA)))
			task := e.offer(bumblebee, "pending")
			if task.State != v1alpha1.TaskOffered {
				t.Fatalf("expected pending offer, got %+v", task)
			}
			e.access.deny(alice, "membership revoked")
			if action == "reconnect" {
				e.connect(r)
				if got := offers(drain(r.conn)); len(got) != 0 {
					t.Fatalf("replayed offers after membership ended: %v", got)
				}
			} else {
				_, err := e.c.Answer(e.ctx, r.ref, runnerapi.Answer{Task: task.Handle, Accept: true})
				if !errors.Is(err, coordinator.ErrForbidden) {
					t.Fatalf("accept after membership ended: %v", err)
				}
			}
			if got := e.task(bumblebee, task.Handle); got.State != v1alpha1.TaskQueued || got.Placements != 0 {
				t.Errorf("after membership ended: %+v", got)
			}
		})
	}
}
