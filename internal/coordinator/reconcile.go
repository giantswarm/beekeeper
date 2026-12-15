package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/internal/pace"
	"github.com/giantswarm/beekeeper/internal/placement"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// reconcile acts on everything that is due now, places queued tasks and
// arms the timer for the next instant a decision can change. The caller
// holds the lock.
func (c *Coordinator) reconcile(ctx context.Context) {
	now := c.clock.Now()
	c.expireOffers(ctx, now)
	c.expireLeases(ctx, now)
	c.checkHosts(ctx, now)
	c.retain(ctx, now)
	// A host refused before an offer changes placement's input: place
	// again, at most once per runner.
	for range len(c.runners) + 1 {
		if !c.apply(ctx, now, placement.Place(c.input(now), c.policy)) {
			break
		}
	}
	c.arm(now)
}

// input is placement's view of the live state.
func (c *Coordinator) input(now time.Time) placement.Input {
	in := placement.Input{Now: now}
	for _, t := range c.tasks {
		in.Tasks = append(in.Tasks, *t.obj)
	}
	for _, r := range c.runners {
		o := *r.obj
		o.Status.Connected = r.conn != nil
		if ha := c.liveAccess(r, now); ha != nil {
			o.Status.HostAccess = ha
		}
		in.Runners = append(in.Runners, o)
	}
	for _, s := range c.sessions {
		in.Sessions = append(in.Sessions, *s)
	}
	for _, s := range c.subs {
		in.Subscriptions = append(in.Subscriptions, *s)
	}
	return in
}

// liveAccess is a refusal of the runner's host known without asking the
// API: a missing or expired host token, or a check to retry. A runner bound
// to a ServiceAccount has no host token. Nil defers to the stored check.
func (c *Coordinator) liveAccess(r *runner, now time.Time) *v1alpha1.HostAccess {
	bound := r.obj.Spec.ServiceAccount != ""
	switch {
	case !bound && r.host == nil:
		return &v1alpha1.HostAccess{Reason: "no host token since Beekeeper started", CheckedAt: *timePtr(now)}
	case !bound && !now.Before(r.host.Expiry):
		return &v1alpha1.HostAccess{Reason: "host token expired at " + r.host.Expiry.UTC().Format(time.RFC3339), CheckedAt: *timePtr(now)}
	case now.Before(r.accessRetryAt):
		return &v1alpha1.HostAccess{Reason: "checking the host's access failed; retrying", CheckedAt: *timePtr(now)}
	}
	return nil
}

// hostOf is who a runner's host check reviews: the host as their kept token
// says, or, for a runner bound to a ServiceAccount, as they last registered
// it.
func hostOf(r *runner) auth.Caller {
	if r.obj.Spec.ServiceAccount == "" {
		return r.host.Caller
	}
	return auth.Caller{Kind: auth.KindPerson, Username: r.obj.Spec.Host, Groups: r.obj.Spec.HostGroups, Subject: r.obj.Spec.Host}
}

// checkHost checks, when a runner connects and before an offer, that a
// SubjectAccessReview allows the host and, unless the runner is bound to a
// ServiceAccount, that the host's token is unexpired, and records the
// result.
func (c *Coordinator) checkHost(ctx context.Context, r *runner, now time.Time) bool {
	if ha := c.liveAccess(r, now); ha != nil {
		c.recordAccess(ctx, r, *ha)
		return false
	}
	ok, reason, err := c.access.Review(ctx, hostOf(r), r.obj.Namespace)
	if err != nil {
		c.log.Error("checking a runner's host failed", "namespace", r.obj.Namespace, "runner", r.obj.Name, "host", r.obj.Spec.Host, "error", err)
		r.accessRetryAt = now.Add(retryAfter)
		c.recordAccess(ctx, r, *c.liveAccess(r, now))
		return false
	}
	r.recheckAt = time.Time{}
	if !ok && r.obj.Spec.ServiceAccount != "" {
		r.recheckAt = now.Add(hostRecheck)
	}
	c.recordAccess(ctx, r, v1alpha1.HostAccess{Allowed: ok, Reason: reason, CheckedAt: *timePtr(now)})
	return ok
}

// recheck reports whether the refused host of a runner bound to a
// ServiceAccount is due to be checked again. A new leader checks it at once.
func recheck(r *runner, now time.Time) bool {
	ha := r.obj.Status.HostAccess
	return r.obj.Spec.ServiceAccount != "" && ha != nil && !ha.Allowed && r.accessRetryAt.IsZero() && !now.Before(r.recheckAt)
}

// recordAccess writes a host check whose result changed.
func (c *Coordinator) recordAccess(ctx context.Context, r *runner, ha v1alpha1.HostAccess) {
	if old := r.obj.Status.HostAccess; old != nil && old.Allowed == ha.Allowed && old.Reason == ha.Reason {
		return
	}
	if !ha.Allowed {
		c.log.Info("runner's host may not take work", "namespace", r.obj.Namespace, "runner", r.obj.Name, "host", r.obj.Spec.Host, "reason", ha.Reason)
	}
	c.writeRunner(ctx, r, func(o *v1alpha1.Runner) { o.Status.HostAccess = &ha })
}

// apply acts on placement's decisions. It reports whether a host was
// refused, which changes placement's input.
func (c *Coordinator) apply(ctx context.Context, now time.Time, d placement.Decisions) bool {
	for _, e := range d.Expired {
		if t := c.tasks[key{e.Namespace, e.Task}]; t != nil {
			_ = c.end(ctx, t, now, v1alpha1.TaskFailed, e.Reason, nil)
		}
	}
	for _, h := range d.Holds {
		t := c.tasks[key{h.Namespace, h.Task}]
		if t == nil {
			continue
		}
		t.gate = h.Gate
		_ = c.writeTask(ctx, t, func(o *v1alpha1.AgentTask) {
			o.Status.Phase = v1alpha1.TaskQueued
			o.Status.Reason = h.Reason
		})
	}
	for _, o := range d.Offers {
		t, r := c.tasks[key{o.Namespace, o.Task}], c.runners[key{o.Namespace, o.Runner}]
		if t == nil || r == nil || r.conn == nil {
			continue
		}
		if !c.checkHost(ctx, r, now) {
			return true
		}
		c.offer(ctx, t, r, o, now)
	}
	return false
}

// offer persists an offer, then sends it on the runner's stream.
func (c *Coordinator) offer(ctx context.Context, t *task, r *runner, o placement.Offer, now time.Time) {
	err := c.writeTask(ctx, t, func(a *v1alpha1.AgentTask) {
		a.Status.Phase = v1alpha1.TaskOffered
		a.Status.Reason = ""
		a.Status.Runner = o.Runner
		a.Status.Host = r.obj.Spec.Host
		a.Status.Harness = o.Harness
		a.Status.Subscription = o.Subscription
		a.Status.Provider = o.Provider
		a.Status.Reservation = o.Reservation
		a.Status.OfferedAt = timePtr(now)
	})
	if err != nil {
		return
	}
	t.offerSince = now
	t.gate = ""
	if !c.sendOffer(ctx, t, r.conn) {
		return
	}
	c.m.Offers.WithLabelValues(c.organization(o.Namespace), metrics.OfferOffered).Inc()
	c.m.TimeToPlace.Observe(now.Sub(queuedAt(t.obj)).Seconds())
}

// sendOffer also runs on reconnect, after checking the runner's host access.
func (c *Coordinator) sendOffer(ctx context.Context, task *task, conn *Conn) bool {
	t := task.obj
	o := &runnerapi.Offer{
		Task:         t.Name,
		Kind:         t.Spec.Kind,
		Class:        t.Spec.Class,
		Subject:      t.Spec.Subject,
		Repo:         t.Spec.Repo,
		Branch:       t.Spec.Branch,
		Harness:      t.Status.Harness,
		Subscription: t.Status.Subscription,
		Provider:     t.Status.Provider,
		Context:      t.Spec.Context,
	}
	if in := t.Spec.Inputs; in != nil && len(in.Raw) > 0 && json.Valid(in.Raw) {
		o.Inputs = in.Raw
	}
	if dl := t.Spec.Deadline; dl != nil {
		d := dl.UTC()
		o.Deadline = &d
	}
	if strings.HasPrefix(o.Context, contextPrefix) {
		in, err := decodeContextRef(o.Context)
		if err == nil {
			o.Bundle, err = c.assembleBundle(t.Namespace, t.Name, in)
		}
		if err != nil {
			// A restored task may predate validation of the reserved prefix.
			_ = c.end(ctx, task, c.clock.Now(), v1alpha1.TaskFailed, err.Error(), nil)
			return false
		}
	}
	conn.send(runnerapi.Message{Type: runnerapi.MessageOffer, Offer: o})
	return true
}

func queuedAt(t *v1alpha1.AgentTask) time.Time {
	if t.Status.QueuedAt != nil {
		return t.Status.QueuedAt.Time
	}
	return t.CreationTimestamp.Time
}

// expireOffers counts an offer unanswered within its window as a decline.
func (c *Coordinator) expireOffers(ctx context.Context, now time.Time) {
	window := c.cfg.Leases.OfferAnswer.Duration
	for _, t := range c.tasks {
		if t.obj.Status.Phase != v1alpha1.TaskOffered || now.Before(t.offerSince.Add(window)) {
			continue
		}
		name := t.obj.Status.Runner
		reason := "no answer within " + window.String()
		if err := c.requeue(ctx, t, func(o *v1alpha1.AgentTask) { recordDecline(o, name, reason, now) }); err != nil {
			continue
		}
		c.withdraw(t.obj.Namespace, name, t.obj.Name)
		c.m.Offers.WithLabelValues(c.organization(t.obj.Namespace), metrics.OfferUnanswered).Inc()
	}
}

// expireLeases ends a started task whose session sent no heartbeat within
// the lease: Lost, or Canceled when a cancel was requested.
func (c *Coordinator) expireLeases(ctx context.Context, now time.Time) {
	lease := c.cfg.Leases.Heartbeat.Duration
	for _, t := range c.tasks {
		if p := t.obj.Status.Phase; p != v1alpha1.TaskStarted && p != v1alpha1.TaskRunning || now.Before(t.heartbeat.Add(lease)) {
			continue
		}
		phase, reason := v1alpha1.TaskLost, "no heartbeat for "+lease.String()
		if t.obj.Status.CancelRequestedAt != nil {
			phase, reason = v1alpha1.TaskCanceled, cancelReason(t.obj)
		}
		c.log.Info("lease expired", "namespace", t.obj.Namespace, "task", t.obj.Name, "runner", t.obj.Status.Runner, "phase", phase)
		c.endSession(ctx, t, v1alpha1.SessionPhase(phase), reason, nil, v1alpha1.Transcript{}, false, now)
		_ = c.end(ctx, t, now, phase, reason, nil)
	}
}

func cancelReason(t *v1alpha1.AgentTask) string {
	if t.Status.CancelReason != "" {
		return t.Status.CancelReason
	}
	return "canceled"
}

// checkHosts records that a runner's host token expired, so its status says
// why it gets no offer, and checks a refused host again once a failed check
// is due to be retried. The refused host of a runner bound to a
// ServiceAccount is checked again every hostRecheck.
func (c *Coordinator) checkHosts(ctx context.Context, now time.Time) {
	for _, r := range c.runners {
		switch {
		case r.obj.Spec.ServiceAccount == "" && r.host != nil && !now.Before(r.host.Expiry):
			c.recordAccess(ctx, r, *c.liveAccess(r, now))
		case !r.accessRetryAt.IsZero() && !now.Before(r.accessRetryAt):
			r.accessRetryAt = time.Time{}
			if ha := r.obj.Status.HostAccess; ha != nil && !ha.Allowed {
				c.checkHost(ctx, r, now)
			}
		case recheck(r, now):
			c.checkHost(ctx, r, now)
		}
	}
}

// retain deletes tasks and sessions that ended longer ago than retention.
func (c *Coordinator) retain(ctx context.Context, now time.Time) {
	for k, t := range c.tasks {
		if at, ok := endedAt(t.obj.Status.Phase.Ended(), t.obj.Status.EndedAt, t.obj.CreationTimestamp.Time); ok && !now.Before(at.Add(c.cfg.Retention.Tasks.Duration)) {
			if err := c.store.Delete(ctx, t.obj); err != nil {
				_ = c.writeFailed(err, "AgentTask", k, func() {})
				continue
			}
			delete(c.tasks, k)
		}
	}
	for k, s := range c.sessions {
		if at, ok := endedAt(s.Status.Phase.Ended(), s.Status.EndedAt, s.CreationTimestamp.Time); ok && !now.Before(at.Add(c.cfg.Retention.Sessions.Duration)) {
			if err := c.store.Delete(ctx, s); err != nil {
				_ = c.writeFailed(err, "AgentSession", k, func() {})
				continue
			}
			delete(c.sessions, k)
		}
	}
}

func endedAt(ended bool, at *metav1.Time, created time.Time) (time.Time, bool) {
	if !ended {
		return time.Time{}, false
	}
	if at != nil {
		return at.Time, true
	}
	return created, true
}

// arm sets the timer to the next instant a decision can change.
func (c *Coordinator) arm(now time.Time) {
	next := c.next(now)
	if c.failed {
		c.failed = false
		if retry := now.Add(retryAfter); next.IsZero() || retry.Before(next) {
			next = retry
		}
	}
	if c.timer != nil && next.Equal(c.timerAt) {
		return
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.timerAt = next
	if !next.IsZero() {
		c.timer = c.clock.AfterFunc(next.Sub(now), c.fire)
	}
}

// next is the earliest instant after now at which a decision can change
// without an input changing, or zero.
func (c *Coordinator) next(now time.Time) time.Time {
	var next time.Time
	at := func(t time.Time) {
		if t.After(now) && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	queued := false
	for _, t := range c.tasks {
		s := t.obj.Status
		switch s.Phase {
		case "", v1alpha1.TaskQueued:
			queued = true
			if dl := t.obj.Spec.Deadline; dl != nil {
				at(dl.Time)
			}
			if t.gate == placement.GateAffinity {
				at(queuedAt(t.obj).Add(c.policy.AffinityWait))
			}
			for _, d := range s.Declines {
				at(d.At.Add(c.policy.DeclineBackoff))
			}
		case v1alpha1.TaskOffered:
			at(t.offerSince.Add(c.cfg.Leases.OfferAnswer.Duration))
		case v1alpha1.TaskStarted, v1alpha1.TaskRunning:
			at(t.heartbeat.Add(c.cfg.Leases.Heartbeat.Duration))
		default:
			if end, ok := endedAt(true, s.EndedAt, t.obj.CreationTimestamp.Time); ok {
				at(end.Add(c.cfg.Retention.Tasks.Duration))
			}
		}
	}
	for _, s := range c.sessions {
		if end, ok := endedAt(s.Status.Phase.Ended(), s.Status.EndedAt, s.CreationTimestamp.Time); ok {
			at(end.Add(c.cfg.Retention.Sessions.Duration))
		}
	}
	for _, r := range c.runners {
		if r.host != nil {
			at(r.host.Expiry)
		}
		at(r.accessRetryAt)
		if recheck(r, r.recheckAt) {
			at(r.recheckAt)
		}
	}
	if queued {
		// A reading going stale or a window starting again changes pace.
		for _, s := range c.subs {
			rd := s.Status.Reading
			if s.Spec.Unpaced || rd == nil {
				continue
			}
			at(rd.ObservedAt.Add(pace.RulesFor(s.Spec, c.policy.Pace).StaleAfter))
			at(rd.WeeklyResetsAt.Time)
			if rd.ShortWindowResetsAt != nil {
				at(rd.ShortWindowResetsAt.Time)
			}
		}
	}
	return next
}

// end ends a task.
func (c *Coordinator) end(ctx context.Context, t *task, now time.Time, phase v1alpha1.TaskPhase, reason string, result *v1alpha1.Result) error {
	t.gate = ""
	return c.writeTask(ctx, t, func(o *v1alpha1.AgentTask) {
		o.Status.Phase = phase
		o.Status.Reason = reason
		o.Status.EndedAt = timePtr(now)
		if result != nil {
			o.Status.Result = result
		}
	})
}

// requeue puts a task back to Queued, without its runner and reservation.
func (c *Coordinator) requeue(ctx context.Context, t *task, mutate func(*v1alpha1.AgentTask)) error {
	return c.writeTask(ctx, t, func(o *v1alpha1.AgentTask) {
		o.Status.Phase = v1alpha1.TaskQueued
		o.Status.Reason = ""
		o.Status.Runner = ""
		o.Status.Host = ""
		o.Status.Harness = ""
		o.Status.Subscription = ""
		o.Status.Provider = ""
		o.Status.Reservation = nil
		o.Status.OfferedAt = nil
		o.Status.StartedAt = nil
		if mutate != nil {
			mutate(o)
		}
	})
}

// recordDecline keeps a runner's latest refusal of a task.
func recordDecline(t *v1alpha1.AgentTask, runner, reason string, now time.Time) {
	t.Status.Declines = slices.DeleteFunc(t.Status.Declines, func(d v1alpha1.Decline) bool { return d.Runner == runner })
	t.Status.Declines = append(t.Status.Declines, v1alpha1.Decline{Runner: runner, Reason: reason, At: *timePtr(now)})
}

// withdraw tells a runner an offer is no longer its to answer.
func (c *Coordinator) withdraw(namespace, runnerName, taskName string) {
	if r := c.runners[key{namespace, runnerName}]; r != nil && r.conn != nil {
		r.conn.send(runnerapi.Message{Type: runnerapi.MessageWithdraw, Task: taskName})
	}
}

// endSession ends a task's current session, if it is still live. reported
// says the session's runner reported the end itself, which verifies it.
func (c *Coordinator) endSession(ctx context.Context, t *task, phase v1alpha1.SessionPhase, reason string, result *v1alpha1.Result, transcript v1alpha1.Transcript, reported bool, now time.Time) {
	s := c.sessions[key{t.obj.Namespace, t.obj.Status.Session}]
	if s == nil || s.Status.Phase.Ended() {
		return
	}
	progress := t.obj.Status.Progress
	if t.pending != nil {
		progress = *t.pending
	}
	c.writeSession(ctx, s, func(o *v1alpha1.AgentSession) {
		o.Status.Phase = phase
		o.Status.Reason = reason
		o.Status.EndedAt = timePtr(now)
		o.Status.Progress = progress
		if result != nil {
			o.Status.Result = result
		}
		if transcript.Location != "" {
			o.Status.Transcript = transcript
		}
		o.Status.Verified = reported
	})
}

// sessionName is the name of a task's n-th session.
func sessionName(task string, n int32) string { return fmt.Sprintf("%s-%d", task, n) }
