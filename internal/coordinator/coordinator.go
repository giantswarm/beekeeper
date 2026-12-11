// Package coordinator is the elected leader's live state of an
// installation's runners, tasks, sessions and subscriptions.
//
// It is the only writer of their status. Every input change (an offered or
// canceled task, a registered runner, a stream opened or closed, an answer,
// a session report, a pressure or usage report, a Subscription created,
// changed or deleted outside Beekeeper) runs placement.Place and
// acts on its decisions at once: an offer is persisted, then sent on the
// runner's stream. One timer wakes it at the next instant a decision can
// change on its own: an offer's answer window, a heartbeat lease, the end
// of an affinity wait or a decline backoff, a deadline, a reading going
// stale, a host token expiring, a refused host to check again, or
// retention. Nothing polls.
//
// Its Go API is what the MCP tools and the runner API call. Every call says
// who calls; the coordinator checks it, so no transport can forget to.
package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/internal/placement"
	"github.com/giantswarm/beekeeper/internal/store"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// MaxPlacements is how many sessions a task gets: a session that fails
// within the placement-failure lease of its start places the task again,
// until the task has had this many.
const MaxPlacements = 3

const (
	// progressEvery is how often a session's progress is written at most.
	progressEvery = 30 * time.Second
	// retryAfter is when the coordinator tries again after a failed write
	// or access check.
	retryAfter = 5 * time.Second
	// hostRecheck is how often the refused host of a runner bound to a
	// ServiceAccount is checked again: no token renewal checks it.
	hostRecheck = time.Minute
	// wakeTimeout bounds the writes of one timer wake.
	wakeTimeout = 30 * time.Second
	// streamBuffer is how many messages wait for a runner's stream before
	// the stream is closed as stuck.
	streamBuffer = 64
)

// The errors a call fails with. Transports map them to their own: HTTP
// statuses, MCP errors.
var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrForbidden       = errors.New("forbidden")
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflict")
	ErrInvalid         = errors.New("invalid")
	ErrUnavailable     = errors.New("unavailable")
)

// Options are a coordinator's dependencies.
type Options struct {
	Config  *config.Config
	Store   *store.Store
	Access  auth.AccessReviewer
	Clock   clock.WithDelayedExecution
	Metrics *metrics.Metrics
	Log     *slog.Logger
}

type key struct{ namespace, name string }

func keyOf(o client.Object) key { return key{o.GetNamespace(), o.GetName()} }

// task is an AgentTask with what the coordinator keeps in memory only.
type task struct {
	obj *v1alpha1.AgentTask
	// heartbeat is when a started task's session last reported.
	heartbeat time.Time
	// offerSince starts an offered task's answer window.
	offerSince time.Time
	// gate holds a queued task.
	gate placement.Gate
	// pending is progress not yet written, and progressAt when progress
	// was last written.
	pending    *v1alpha1.Progress
	progressAt time.Time
}

// runner is a Runner with its stream and its host's newest token. A runner
// bound to a ServiceAccount has no host token.
type runner struct {
	obj      *v1alpha1.Runner
	conn     *Conn
	host     *auth.Credential
	lastSeen time.Time // latest authenticated request, including session heartbeats
	// accessRetryAt is when to check the host again after a check failed.
	accessRetryAt time.Time
	// recheckAt is when to check the refused host of a runner bound to a
	// ServiceAccount again.
	recheckAt time.Time
}

// Coordinator is the leader's live state.
type Coordinator struct {
	cfg    *config.Config
	policy placement.Policy
	store  *store.Store
	access auth.AccessReviewer
	clock  clock.WithDelayedExecution
	m      *metrics.Metrics
	log    *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	// wakeCh and wakes hand fired timers to the loop; done closes when it
	// exits.
	wakeCh chan struct{}
	wakes  atomic.Int64
	done   chan struct{}

	mu      sync.Mutex
	settled *sync.Cond
	stopped bool
	tasks   map[key]*task
	runners map[key]*runner
	// sessions and subs are as stored.
	sessions map[key]*v1alpha1.AgentSession
	subs     map[key]*v1alpha1.Subscription
	// unwatch stops the watch of Subscriptions.
	unwatch func()
	timer   clock.Timer
	// timerAt is when the timer fires, zero when none is armed.
	timerAt time.Time
	// failed is set when a write failed, to wake again soon.
	failed bool
	// offerable is, for the invariant, since when placement would offer a
	// queued task that wasn't offered.
	offerable map[key]time.Time
}

// Start loads every resource of the organizations' namespaces and starts
// coordinating them. Each started task's heartbeat lease and each offer's
// answer window start now, so runners have time to reconnect to a new
// leader. It watches Subscriptions, which people also write, from then on.
// The coordinator stops when ctx ends or Stop is called.
func Start(ctx context.Context, o Options) (*Coordinator, error) {
	c := &Coordinator{
		cfg:       o.Config,
		policy:    o.Config.Policy(),
		store:     o.Store,
		access:    o.Access,
		clock:     o.Clock,
		m:         o.Metrics,
		log:       o.Log,
		wakeCh:    make(chan struct{}, 1),
		done:      make(chan struct{}),
		tasks:     map[key]*task{},
		runners:   map[key]*runner{},
		sessions:  map[key]*v1alpha1.AgentSession{},
		subs:      map[key]*v1alpha1.Subscription{},
		offerable: map[key]time.Time{},
	}
	c.settled = sync.NewCond(&c.mu)
	c.ctx, c.cancel = context.WithCancel(context.WithoutCancel(ctx))

	// What the watch reports waits for the lock, so it applies after the
	// load.
	c.mu.Lock()
	if err := c.load(ctx); err != nil {
		c.stopped = true
		c.mu.Unlock()
		c.cancel()
		return nil, err
	}
	// No runner holds a stream to a leader that just started.
	for _, r := range c.runners {
		c.writeRunner(ctx, r, func(o *v1alpha1.Runner) { o.Status.Connected = false })
	}
	c.reconcile(ctx)
	c.mu.Unlock()

	go c.loop()
	go func() {
		select {
		case <-ctx.Done():
			c.Stop()
		case <-c.done:
		}
	}()
	c.log.Info("coordinating", "runners", len(c.runners), "tasks", len(c.tasks))
	return c, nil
}

// load watches Subscriptions, then reads every resource. A change between
// the two comes through the watch, so none is missed.
func (c *Coordinator) load(ctx context.Context) error {
	unwatch, err := c.store.WatchSubscriptions(ctx, c.observeSubscription)
	if err != nil {
		return err
	}
	snap, err := c.store.Load(ctx)
	if err != nil {
		unwatch()
		return fmt.Errorf("load: %w", err)
	}
	c.unwatch = unwatch
	now := c.clock.Now()
	for i := range snap.Runners {
		r := &snap.Runners[i]
		c.runners[keyOf(r)] = &runner{obj: r}
	}
	for i := range snap.Tasks {
		t := &task{obj: &snap.Tasks[i], heartbeat: now, offerSince: now, progressAt: now}
		c.tasks[keyOf(t.obj)] = t
	}
	for i := range snap.Sessions {
		c.sessions[keyOf(&snap.Sessions[i])] = &snap.Sessions[i]
	}
	for i := range snap.Subscriptions {
		c.subs[keyOf(&snap.Subscriptions[i])] = &snap.Subscriptions[i]
	}
	return nil
}

// Stop closes every stream, stops the timer and the watch. Later calls fail
// with ErrUnavailable.
func (c *Coordinator) Stop() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		<-c.done
		return
	}
	c.stopped = true
	if c.timer != nil {
		c.timer.Stop()
	}
	for _, r := range c.runners {
		if r.conn != nil {
			r.conn.close()
		}
	}
	c.settled.Broadcast()
	c.mu.Unlock()
	c.unwatch()
	c.cancel()
	<-c.done
}

// Settle waits until the coordinator has handled every timer that fired.
// Tests call it after moving a fake clock.
func (c *Coordinator) Settle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.wakes.Load() > 0 && !c.stopped {
		c.settled.Wait()
	}
}

// loop handles fired timers. Between them it blocks: an idle coordinator
// does no work.
func (c *Coordinator) loop() {
	defer close(c.done)
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.wakeCh:
		}
		c.mu.Lock()
		c.wakes.Store(0)
		if !c.stopped {
			c.timer, c.timerAt = nil, time.Time{}
			ctx, cancel := context.WithTimeout(c.ctx, wakeTimeout)
			c.reconcile(ctx)
			cancel()
		}
		c.settled.Broadcast()
		c.mu.Unlock()
	}
}

// fire is the timer's callback. It runs on the clock's goroutine, so it
// only hands the wake to the loop.
func (c *Coordinator) fire() {
	c.wakes.Add(1)
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

// enter takes the lock of a call, unless the coordinator stopped.
func (c *Coordinator) enter() error {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return fmt.Errorf("%w: the coordinator stopped", ErrUnavailable)
	}
	return nil
}

// Leases are the configured heartbeat lease and the interval at which a
// runner sends heartbeats, a third of it.
func (c *Coordinator) Leases() (heartbeatInterval, lease time.Duration) {
	l := c.cfg.Leases.Heartbeat.Duration
	return l / 3, l
}

// patchStatus writes the status mutate makes of a copy of before, if it
// changed anything, and returns what was stored.
func patchStatus[T client.Object](ctx context.Context, s *store.Store, before T, mutate func(T)) (T, error) {
	after := before.DeepCopyObject().(T)
	mutate(after)
	if equality.Semantic.DeepEqual(before, after) {
		return before, nil
	}
	if err := s.PatchStatus(ctx, before, after); err != nil {
		return before, err
	}
	return after, nil
}

// writeFailed logs a failed write and arranges a retry. An object deleted
// outside Beekeeper is forgotten.
func (c *Coordinator) writeFailed(err error, what string, k key, forget func()) error {
	if apierrors.IsNotFound(err) {
		c.log.Warn("forgetting a resource deleted outside Beekeeper", "kind", what, "namespace", k.namespace, "name", k.name)
		forget()
		return fmt.Errorf("%w: %s %s was deleted", ErrNotFound, what, k.name)
	}
	c.log.Error("write failed", "kind", what, "namespace", k.namespace, "name", k.name, "error", err)
	c.failed = true
	return fmt.Errorf("write %s %s: %w", what, k.name, err)
}

// writeTask writes a task's status, with its pending progress.
func (c *Coordinator) writeTask(ctx context.Context, t *task, mutate func(*v1alpha1.AgentTask)) error {
	pending := t.pending
	after, err := patchStatus(ctx, c.store, t.obj, func(o *v1alpha1.AgentTask) {
		if pending != nil {
			o.Status.Progress = *pending
		}
		mutate(o)
	})
	if err != nil {
		k := keyOf(t.obj)
		return c.writeFailed(err, "AgentTask", k, func() { delete(c.tasks, k) })
	}
	if pending != nil && after != t.obj {
		t.pending, t.progressAt = nil, c.clock.Now()
	}
	t.obj = after
	return nil
}

// writeRunner writes a runner's status.
func (c *Coordinator) writeRunner(ctx context.Context, r *runner, mutate func(*v1alpha1.Runner)) {
	after, err := patchStatus(ctx, c.store, r.obj, mutate)
	if err != nil {
		k := keyOf(r.obj)
		_ = c.writeFailed(err, "Runner", k, func() { c.forgetRunner(r) })
		return
	}
	r.obj = after
}

// writeSession writes a session's status.
func (c *Coordinator) writeSession(ctx context.Context, s *v1alpha1.AgentSession, mutate func(*v1alpha1.AgentSession)) {
	after, err := patchStatus(ctx, c.store, s, mutate)
	if err != nil {
		k := keyOf(s)
		_ = c.writeFailed(err, "AgentSession", k, func() { delete(c.sessions, k) })
		return
	}
	c.sessions[keyOf(s)] = after
}

func (c *Coordinator) forgetRunner(r *runner) {
	if r.conn != nil {
		r.conn.close()
	}
	delete(c.runners, keyOf(r.obj))
}

// organization names a namespace's organization for metrics and views.
func (c *Coordinator) organization(namespace string) string {
	o, _ := c.cfg.Organization(namespace)
	return o.Name
}

// Refusal is a refused call and the reason it is counted by. It wraps
// ErrForbidden, ErrNotFound or ErrUnauthenticated.
type Refusal struct {
	Reason string
	err    error
}

func (r *Refusal) Error() string { return r.err.Error() }

func (r *Refusal) Unwrap() error { return r.err }

// refuse logs and counts a refused call and returns its error.
func (c *Coordinator) refuse(op, reason string, caller auth.Caller, format string, args ...any) error {
	return c.audit(op, reason, caller, fmt.Errorf("%w: "+format, append([]any{ErrForbidden}, args...)...))
}

// unauthenticated is a credential that doesn't authenticate as a runner.
// The transport counts it, by its own endpoint.
func unauthenticated(reason, format string, args ...any) error {
	return &Refusal{Reason: reason, err: fmt.Errorf("%w: "+format, append([]any{ErrUnauthenticated}, args...)...)}
}

// unknownTask logs and counts a principal naming a handle its organization
// doesn't have. The answer is the same whether another organization has the
// handle or none does, so guessing is visible without becoming an oracle.
func (c *Coordinator) unknownTask(op string, caller auth.Caller, handle string) error {
	return c.audit(op, "not_found", caller, fmt.Errorf("%w: no task %s", ErrNotFound, handle))
}

func (c *Coordinator) audit(op, reason string, caller auth.Caller, err error) error {
	c.m.Refusals.WithLabelValues(op, reason).Inc()
	c.log.Warn("[AUDIT] refused", "action", op, "outcome", "failure", "reason", reason, "subject", caller.Subject, "detail", err.Error())
	return &Refusal{Reason: reason, err: err}
}

// PrincipalNamespace checks that the caller is an organization's principal and
// returns its namespace.
func (c *Coordinator) PrincipalNamespace(op string, caller auth.Caller) (string, error) {
	if caller.Kind != auth.KindPrincipal || !caller.IsPrincipalOf(caller.Namespace) {
		return "", c.refuse(op, "not_principal", caller, "%s takes the organization's principal only, not %s", op, caller.Subject)
	}
	if _, ok := c.cfg.Organization(caller.Namespace); !ok {
		return "", c.refuse(op, "unknown_organization", caller, "%s is the principal of no configured organization", caller.Subject)
	}
	return caller.Namespace, nil
}

func timePtr(t time.Time) *metav1.Time { return &metav1.Time{Time: t} }

// Conn is a runner's open stream: the messages to send it.
type Conn struct {
	msgs      chan runnerapi.Message
	done      chan struct{}
	closeOnce sync.Once
}

func newConn() *Conn {
	return &Conn{msgs: make(chan runnerapi.Message, streamBuffer), done: make(chan struct{})}
}

// Messages are the messages to write to the stream.
func (s *Conn) Messages() <-chan runnerapi.Message { return s.msgs }

// Done closes when the stream must end: a new stream replaced it, its
// runner was deregistered, or the coordinator stopped.
func (s *Conn) Done() <-chan struct{} { return s.done }

func (s *Conn) close() { s.closeOnce.Do(func() { close(s.done) }) }

// send queues a message without blocking. A stream too far behind is
// closed: its runner reconnects and gets its offers again.
func (s *Conn) send(m runnerapi.Message) {
	select {
	case <-s.done:
	case s.msgs <- m:
	default:
		s.close()
	}
}
