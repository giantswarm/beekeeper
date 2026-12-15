package coordinator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/internal/placement"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// Handle is the name of the task a key offers in a namespace: `t-` and the
// first 20 hex digits of SHA-256(namespace, newline, key).
func Handle(namespace, key string) string {
	sum := sha256.Sum256([]byte(namespace + "\n" + key))
	return "t-" + hex.EncodeToString(sum[:])[:20]
}

// TaskRef is a task's handle and where it stands.
type TaskRef struct {
	Handle string             `json:"handle"`
	State  v1alpha1.TaskPhase `json:"state"`
	Reason string             `json:"reason"`
}

func ref(t *task) TaskRef {
	return TaskRef{Handle: t.obj.Name, State: phaseOf(t.obj), Reason: t.obj.Status.Reason}
}

func phaseOf(t *v1alpha1.AgentTask) v1alpha1.TaskPhase {
	if t.Status.Phase == "" {
		return v1alpha1.TaskQueued
	}
	return t.Status.Phase
}

// Offer offers a task for the organization's principal. The task's key is
// its idempotency key: offering it again returns the task it offered, as it
// stands.
func (c *Coordinator) Offer(ctx context.Context, caller auth.Caller, spec v1alpha1.AgentTaskSpec) (TaskRef, error) {
	if err := c.enter(); err != nil {
		return TaskRef{}, err
	}
	defer c.mu.Unlock()
	ns, err := c.PrincipalNamespace(OpOfferTask, caller)
	if err != nil {
		return TaskRef{}, err
	}
	if spec.Key == "" {
		return TaskRef{}, fmt.Errorf("%w: a task needs an idempotency key", ErrInvalid)
	}
	// A reserved context must be valid even on an idempotent retry.
	if strings.HasPrefix(spec.Context, contextPrefix) {
		if _, err := decodeContextRef(spec.Context); err != nil {
			return TaskRef{}, err
		}
	}
	k := key{ns, Handle(ns, spec.Key)}
	if t := c.tasks[k]; t != nil {
		return ref(t), nil
	}
	if err := validateTask(spec); err != nil {
		return TaskRef{}, err
	}
	now := c.clock.Now()
	obj := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Name: k.name, Namespace: ns},
		Spec:       spec,
		Status:     v1alpha1.AgentTaskStatus{Phase: v1alpha1.TaskQueued, QueuedAt: timePtr(now)},
	}
	if err := c.store.Create(ctx, obj); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return TaskRef{}, fmt.Errorf("%w: task %s exists but isn't known to the coordinator", ErrConflict, k.name)
		}
		return TaskRef{}, fmt.Errorf("create task: %w", err)
	}
	c.tasks[k] = &task{obj: obj, progressAt: now}
	c.log.Info("[AUDIT] task offered", "action", OpOfferTask, "outcome", "success", "subject", caller.Subject,
		"namespace", ns, "task", k.name, "kind", spec.Kind, "class", spec.Class, "subject_of_task", spec.Subject)
	c.reconcile(ctx)
	return ref(c.tasks[k]), nil
}

func validateTask(s v1alpha1.AgentTaskSpec) error {
	var errs []error
	if s.Kind == "" {
		errs = append(errs, errors.New("kind is required"))
	}
	if !s.Class.Valid() {
		errs = append(errs, fmt.Errorf("class %q is none of incident, repair, continuing and starting", s.Class))
	}
	if s.Subject == "" {
		errs = append(errs, errors.New("subject is required"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

// Cancel cancels a task for the organization's principal. A queued or
// offered task ends Canceled at once, its offer withdrawn. A started one
// records the request and gets a cancel on its runner's stream; it ends
// Canceled when the runner confirms, or when its lease expires. An ended
// task stays as it ended.
func (c *Coordinator) Cancel(ctx context.Context, caller auth.Caller, handle, reason string) (TaskRef, error) {
	if err := c.enter(); err != nil {
		return TaskRef{}, err
	}
	defer c.mu.Unlock()
	ns, err := c.PrincipalNamespace(OpCancelTask, caller)
	if err != nil {
		return TaskRef{}, err
	}
	t := c.tasks[key{ns, handle}]
	if t == nil {
		return TaskRef{}, c.unknownTask(OpCancelTask, caller, handle)
	}
	if t.obj.Status.Phase.Ended() {
		return ref(t), nil
	}
	if reason == "" {
		reason = "canceled by the workflow"
	}
	now := c.clock.Now()
	requested := func(o *v1alpha1.AgentTask) {
		if o.Status.CancelRequestedAt == nil {
			o.Status.CancelRequestedAt = timePtr(now)
			o.Status.CancelReason = reason
		}
	}
	switch phaseOf(t.obj) {
	case v1alpha1.TaskQueued:
		t.gate = ""
		err = c.writeTask(ctx, t, func(o *v1alpha1.AgentTask) {
			requested(o)
			o.Status.Phase, o.Status.Reason, o.Status.EndedAt = v1alpha1.TaskCanceled, reason, timePtr(now)
		})
	case v1alpha1.TaskOffered:
		runnerName := t.obj.Status.Runner
		err = c.writeTask(ctx, t, func(o *v1alpha1.AgentTask) {
			requested(o)
			o.Status.Phase, o.Status.Reason, o.Status.EndedAt = v1alpha1.TaskCanceled, reason, timePtr(now)
			o.Status.Reservation = nil
		})
		if err == nil {
			c.withdraw(ns, runnerName, handle)
			c.m.Offers.WithLabelValues(c.organization(ns), metrics.OfferWithdrawn).Inc()
		}
	default:
		if err = c.writeTask(ctx, t, requested); err == nil {
			if r := c.runners[key{ns, t.obj.Status.Runner}]; r != nil && r.conn != nil {
				r.conn.send(runnerapi.Message{Type: runnerapi.MessageCancel, Task: handle, Reason: cancelReason(t.obj)})
			}
		}
	}
	if err != nil {
		return TaskRef{}, err
	}
	c.log.Info("[AUDIT] task cancel", "action", OpCancelTask, "outcome", "success", "subject", caller.Subject,
		"namespace", ns, "task", handle, "phase", t.obj.Status.Phase)
	c.reconcile(ctx)
	return ref(t), nil
}

// Capacity says, for the organization's principal, whether a runner whose
// focus matches would take a task like probe now, and where. It is
// placement.Capacity on the live state.
func (c *Coordinator) Capacity(_ context.Context, caller auth.Caller, probe v1alpha1.AgentTaskSpec) (placement.Answer, error) {
	if err := c.enter(); err != nil {
		return placement.Answer{}, err
	}
	defer c.mu.Unlock()
	ns, err := c.PrincipalNamespace(OpCapacity, caller)
	if err != nil {
		return placement.Answer{}, err
	}
	now := c.clock.Now()
	t := v1alpha1.AgentTask{ObjectMeta: metav1.ObjectMeta{Namespace: ns}, Spec: probe}
	return placement.Capacity(c.input(now), c.policy, t), nil
}

// ProgressView is what a session has done so far.
type ProgressView struct {
	Turns     int32 `json:"turns"`
	ToolCalls int32 `json:"toolCalls"`
	Pushes    int32 `json:"pushes"`
	Tokens    int64 `json:"tokens"`
}

// TaskView is the task source a workflow follows.
type TaskView struct {
	Handle       string             `json:"handle"`
	State        v1alpha1.TaskPhase `json:"state"`
	Ended        bool               `json:"ended"`
	Outcome      string             `json:"outcome"`
	Reason       string             `json:"reason"`
	Runner       string             `json:"runner"`
	Host         string             `json:"host"`
	Harness      string             `json:"harness"`
	Provider     string             `json:"provider"`
	Subscription string             `json:"subscription"`
	// HeartbeatAge is the seconds since the live session's last heartbeat,
	// null without a live session.
	HeartbeatAge *int64       `json:"heartbeatAge"`
	Progress     ProgressView `json:"progress"`
	FirstPush    *time.Time   `json:"firstPush"`
	Result       *ResultView  `json:"result"`
	Placements   int32        `json:"placements"`
	// Verified says Beekeeper verified the record of the task's current
	// session: its runner reported the session's end itself. It is false
	// while the session runs, and for a session that ended by its lease.
	Verified bool `json:"verified"`
}

// ResultView is a session's structured result. A field the session left
// out is empty: an empty string, an empty list.
type ResultView struct {
	Summary   string      `json:"summary"`
	Commits   []string    `json:"commits"`
	Findings  []string    `json:"findings"`
	Questions []string    `json:"questions"`
	Head      string      `json:"head"`
	Verdict   string      `json:"verdict"`
	Record    string      `json:"record"`
	Proofs    []ProofView `json:"proofs"`
	Culprit   string      `json:"culprit"`
}

// ProofView is one acceptance criterion's proof.
type ProofView struct {
	Item   CriterionView `json:"item"`
	Answer string        `json:"answer"`
}

// CriterionView is an acceptance criterion.
type CriterionView struct {
	Text  string `json:"text"`
	Proof string `json:"proof"`
}

// Task returns a task's source for the organization's principal.
func (c *Coordinator) Task(_ context.Context, caller auth.Caller, handle string) (TaskView, error) {
	if err := c.enter(); err != nil {
		return TaskView{}, err
	}
	defer c.mu.Unlock()
	ns, err := c.PrincipalNamespace(OpTask, caller)
	if err != nil {
		return TaskView{}, err
	}
	t := c.tasks[key{ns, handle}]
	if t == nil {
		return TaskView{}, c.unknownTask(OpTask, caller, handle)
	}
	return c.view(t, c.clock.Now()), nil
}

func (c *Coordinator) view(t *task, now time.Time) TaskView {
	s := t.obj.Status
	p := s.Progress
	if t.pending != nil {
		p = *t.pending
	}
	v := TaskView{
		Handle:       t.obj.Name,
		State:        phaseOf(t.obj),
		Ended:        s.Phase.Ended(),
		Reason:       s.Reason,
		Runner:       s.Runner,
		Host:         s.Host,
		Harness:      s.Harness,
		Provider:     s.Provider,
		Subscription: s.Subscription,
		Progress:     ProgressView{Turns: p.Turns, ToolCalls: p.ToolCalls, Pushes: p.Pushes, Tokens: p.Tokens},
		Placements:   s.Placements,
	}
	if v.Ended {
		v.Outcome = strings.ToLower(string(s.Phase))
	}
	if s.Phase == v1alpha1.TaskStarted || s.Phase == v1alpha1.TaskRunning {
		age := int64(now.Sub(t.heartbeat) / time.Second)
		v.HeartbeatAge = &age
	}
	if p.FirstPushAt != nil {
		fp := p.FirstPushAt.UTC()
		v.FirstPush = &fp
	}
	v.Result = resultView(s.Result)
	if session := c.sessions[key{t.obj.Namespace, s.Session}]; session != nil && session.Spec.Task == t.obj.Name {
		v.Verified = session.Status.Verified
	}
	return v
}

func resultView(r *v1alpha1.Result) *ResultView {
	if r == nil {
		return nil
	}
	proofs := make([]ProofView, len(r.Proofs))
	for i, p := range r.Proofs {
		proofs[i] = ProofView{Item: CriterionView{Text: p.Item.Text, Proof: p.Item.Proof}, Answer: p.Answer}
	}
	return &ResultView{
		Summary: r.Summary, Commits: nonNil(r.Commits), Findings: nonNil(r.Findings), Questions: nonNil(r.Questions),
		Head: r.Head, Verdict: r.Verdict, Record: r.Record, Proofs: proofs, Culprit: r.Culprit,
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Answer takes a runner's answer to an offer. An accept starts the task and
// records its session, `<task>-<n>`. A decline puts the task back to Queued
// with the decline recorded, so it goes to another runner. A task not
// offered to this runner is a conflict.
func (c *Coordinator) Answer(ctx context.Context, ref RunnerRef, a runnerapi.Answer) (runnerapi.AnswerResponse, error) {
	if err := c.enter(); err != nil {
		return runnerapi.AnswerResponse{}, err
	}
	defer c.mu.Unlock()
	r, err := c.runnerOf(ref)
	if err != nil {
		return runnerapi.AnswerResponse{}, err
	}
	t := c.tasks[key{ref.Namespace, a.Task}]
	if t == nil || t.obj.Status.Phase != v1alpha1.TaskOffered || t.obj.Status.Runner != ref.Name {
		return runnerapi.AnswerResponse{}, fmt.Errorf("%w: task %s is not offered to runner %s", ErrConflict, a.Task, ref.Name)
	}
	now := c.clock.Now()
	org := c.organization(ref.Namespace)
	if !a.Accept {
		reason := a.Reason
		if reason == "" {
			reason = "declined"
		}
		if err := c.requeue(ctx, t, func(o *v1alpha1.AgentTask) { recordDecline(o, ref.Name, reason, now) }); err != nil {
			return runnerapi.AnswerResponse{}, err
		}
		c.m.Offers.WithLabelValues(org, metrics.OfferDeclined).Inc()
		c.reconcile(ctx)
		return runnerapi.AnswerResponse{}, nil
	}

	// Access can expire between receiving an offer and accepting it.
	if !c.checkHost(ctx, r, now) {
		if err := c.requeue(ctx, t, nil); err != nil {
			return runnerapi.AnswerResponse{}, err
		}
		c.withdraw(ref.Namespace, ref.Name, a.Task)
		c.m.Offers.WithLabelValues(org, metrics.OfferWithdrawn).Inc()
		c.reconcile(ctx)
		return runnerapi.AnswerResponse{}, c.refuse("answer", "host_access", ref.caller(), "the host may no longer accept this offer")
	}

	n := t.obj.Status.Placements + 1
	s := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: sessionName(t.obj.Name, n), Namespace: ref.Namespace},
		Spec: v1alpha1.AgentSessionSpec{
			Task: t.obj.Name, Subject: t.obj.Spec.Subject, Runner: ref.Name, Host: r.obj.Spec.Host,
			Harness: t.obj.Status.Harness, Model: a.Model, Subscription: t.obj.Status.Subscription,
			Kind: t.obj.Spec.Kind, Repo: t.obj.Spec.Repo, Branch: t.obj.Spec.Branch,
		},
		Status: v1alpha1.AgentSessionStatus{Phase: v1alpha1.SessionStarted, StartedAt: timePtr(now)},
	}
	if err := c.store.Create(ctx, s); err != nil && !apierrors.IsAlreadyExists(err) {
		return runnerapi.AnswerResponse{}, fmt.Errorf("create session: %w", err)
	}
	c.sessions[keyOf(s)] = s
	t.pending = nil
	if err := c.writeTask(ctx, t, func(o *v1alpha1.AgentTask) {
		o.Status.Phase = v1alpha1.TaskStarted
		o.Status.StartedAt = timePtr(now)
		o.Status.Session = s.Name
		o.Status.Placements = n
		o.Status.Progress = v1alpha1.Progress{}
	}); err != nil {
		return runnerapi.AnswerResponse{}, err
	}
	t.heartbeat, t.progressAt = now, now
	c.m.Offers.WithLabelValues(org, metrics.OfferAccepted).Inc()
	c.reconcile(ctx)
	return runnerapi.AnswerResponse{Session: s.Name}, nil
}

// ReportSession takes a started session's report, which is also its
// heartbeat. The first Running report makes the task Running. An outcome
// ends the task, except that a Failed within the placement-failure lease of
// the start places the task again, until it had MaxPlacements sessions.
// Progress is written at most every 30 seconds.
func (c *Coordinator) ReportSession(ctx context.Context, ref RunnerRef, rep runnerapi.SessionReport) error {
	if err := c.enter(); err != nil {
		return err
	}
	defer c.mu.Unlock()
	if _, err := c.runnerOf(ref); err != nil {
		return err
	}
	t := c.tasks[key{ref.Namespace, rep.Task}]
	if t == nil || (t.obj.Status.Phase != v1alpha1.TaskStarted && t.obj.Status.Phase != v1alpha1.TaskRunning) || t.obj.Status.Runner != ref.Name {
		return fmt.Errorf("%w: task %s has no started session on runner %s", ErrConflict, rep.Task, ref.Name)
	}
	now := c.clock.Now()
	t.heartbeat = now
	progress := mergeProgress(t, rep.Progress, now)
	s := c.sessions[key{ref.Namespace, t.obj.Status.Session}]

	switch rep.Phase {
	case v1alpha1.SessionStarted, v1alpha1.SessionRunning:
		changed := !sameProgress(progress, currentProgress(t))
		if changed {
			t.pending = &progress
		}
		switch {
		case rep.Phase == v1alpha1.SessionRunning && t.obj.Status.Phase == v1alpha1.TaskStarted:
			if err := c.writeTask(ctx, t, func(o *v1alpha1.AgentTask) { o.Status.Phase = v1alpha1.TaskRunning }); err != nil {
				return err
			}
		case changed && now.Sub(t.progressAt) >= progressEvery:
			if err := c.writeTask(ctx, t, func(*v1alpha1.AgentTask) {}); err != nil {
				return err
			}
		default:
			return nil
		}
		if s != nil {
			c.writeSession(ctx, s, func(o *v1alpha1.AgentSession) {
				o.Status.Phase = v1alpha1.SessionPhase(t.obj.Status.Phase)
				o.Status.Progress = t.obj.Status.Progress
				if rep.Transcript.Location != "" {
					o.Status.Transcript = rep.Transcript
				}
			})
		}
		return nil

	case v1alpha1.SessionSucceeded, v1alpha1.SessionCanceled:
		t.pending = &progress
		phase := v1alpha1.TaskPhase(rep.Phase)
		reason := rep.Reason
		if phase == v1alpha1.TaskCanceled && reason == "" {
			reason = cancelReason(t.obj)
		}
		c.endSession(ctx, t, rep.Phase, reason, rep.Result, rep.Transcript, true, now)
		if err := c.end(ctx, t, now, phase, reason, rep.Result); err != nil {
			return err
		}

	case v1alpha1.SessionFailed:
		t.pending = &progress
		reason := rep.Reason
		if reason == "" {
			reason = "session failed"
		}
		c.endSession(ctx, t, v1alpha1.SessionFailed, reason, rep.Result, rep.Transcript, true, now)
		started := t.obj.Status.StartedAt
		fast := started != nil && now.Sub(started.Time) < c.cfg.Leases.PlacementFailure.Duration
		switch {
		case fast && t.obj.Status.Placements < MaxPlacements && t.obj.Status.CancelRequestedAt == nil:
			c.log.Info("placement failure: placing the task again", "namespace", ref.Namespace, "task", t.obj.Name,
				"runner", ref.Name, "placements", t.obj.Status.Placements, "reason", reason)
			if err := c.requeue(ctx, t, nil); err != nil {
				return err
			}
		case fast:
			reason = fmt.Sprintf("%d sessions failed within %s of their start; the last: %s", t.obj.Status.Placements, c.cfg.Leases.PlacementFailure.Duration, reason)
			fallthrough
		default:
			if err := c.end(ctx, t, now, v1alpha1.TaskFailed, reason, rep.Result); err != nil {
				return err
			}
		}

	default:
		return fmt.Errorf("%w: %q is not a session's phase: report Running, Succeeded, Failed or Canceled", ErrInvalid, rep.Phase)
	}
	c.reconcile(ctx)
	return nil
}

func currentProgress(t *task) v1alpha1.Progress {
	if t.pending != nil {
		return *t.pending
	}
	return t.obj.Status.Progress
}

// mergeProgress takes a report's progress, keeping the first push's time.
func mergeProgress(t *task, p v1alpha1.Progress, now time.Time) v1alpha1.Progress {
	old := currentProgress(t)
	switch {
	case old.FirstPushAt != nil:
		p.FirstPushAt = old.FirstPushAt
	case p.FirstPushAt == nil && p.Pushes > 0:
		p.FirstPushAt = timePtr(now)
	}
	p.UpdatedAt = timePtr(now)
	return p
}

// sameProgress compares progress without its time of report.
func sameProgress(a, b v1alpha1.Progress) bool {
	a.UpdatedAt, b.UpdatedAt = nil, nil
	return a.Turns == b.Turns && a.ToolCalls == b.ToolCalls && a.Pushes == b.Pushes && a.Tokens == b.Tokens &&
		(a.FirstPushAt == nil) == (b.FirstPushAt == nil)
}
