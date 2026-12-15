// Package platform runs an accepted offer as one kagent session and A2A turn.
package platform

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"sync"
	"syscall"
	"time"

	pb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// ErrRefused identifies an explicit policy or grant refusal. A retry with
// another identity would change who owns the session.
var ErrRefused = errors.New("platform access refused")

// Profile maps an advertised placement to an agent and its workspace-manager workspace.
type Profile struct {
	Harness, Subscription, Provider string
	Agent, Workspace                string
}

type Config struct {
	Organization string
	// StateDir is private and exclusive to one runner and caller identity.
	StateDir string
	Profiles []Profile
	// Supply clients for the same caller. WorkspaceManager is required only
	// for write and can connect on its first tool call. The caller's transport
	// owns its per-service credentials, refresh and address policy.
	AgentManager, WorkspaceManager ToolCaller
	A2A                            pb.A2AServiceClient
	ResolveContext                 func(context.Context, string) (json.RawMessage, error)
	// GitAccess is the runner's git access. Under none (or empty) sessions
	// start without a workspace; write authorizes the profile's workspace and
	// passes its grant. read is refused, see ParseGitAccess.
	GitAccess executor.GitAccess
}

type Executor struct {
	config   Config
	profiles map[[3]string]Profile
	mu       sync.Mutex
	active   map[string]*live
}

type live struct {
	ready chan struct{}
	// Published by closing ready.
	ref      *turnRef
	startErr error
	stop     context.CancelCauseFunc
}

var _ executor.Executor = (*Executor)(nil)
var _ executor.Resumer = (*Executor)(nil)

func New(cfg Config) (*Executor, error) {
	if cfg.Organization == "" || cfg.StateDir == "" || cfg.AgentManager == nil || cfg.A2A == nil || len(cfg.Profiles) == 0 {
		return nil, errors.New("platform executor requires an organization, state directory, agent-manager, A2A client and profiles")
	}
	access, err := ParseGitAccess(string(cfg.GitAccess))
	if err != nil {
		return nil, err
	}
	cfg.GitAccess = access
	if access == executor.GitWrite && cfg.WorkspaceManager == nil {
		return nil, errors.New("git access write requires a workspace-manager")
	}
	e := &Executor{config: cfg, profiles: make(map[[3]string]Profile), active: make(map[string]*live)}
	for _, p := range cfg.Profiles {
		key := [3]string{p.Harness, p.Subscription, p.Provider}
		if access == executor.GitWrite && p.Workspace == "" {
			return nil, errors.New("git access write requires a workspace for each profile")
		}
		if p.Agent == "" || p.Harness == "" || p.Subscription == "" || p.Provider == "" {
			return nil, errors.New("incomplete platform profile")
		}
		if _, exists := e.profiles[key]; exists {
			return nil, errors.New("duplicate platform profile")
		}
		e.profiles[key] = p
	}
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() || fi.Mode().Perm()&0077 != 0 {
		return nil, errors.New("platform state directory must be private to the runner")
	}
	return e, nil
}

// ParseGitAccess reads a runner's git access for the platform executor. It
// refuses read: a workspace grant cannot be narrowed to read-only, so a read
// session would get whatever the grant allows, pushing included.
func ParseGitAccess(s string) (executor.GitAccess, error) {
	access, err := executor.ParseGitAccess(s)
	if err != nil {
		return "", fmt.Errorf("git access: %w", err)
	}
	if access == executor.GitRead {
		return "", errors.New("git access read is not supported by the platform executor: a workspace grant cannot be narrowed to read-only; use none or write")
	}
	return access, nil
}

// Start takes a session-lifetime context. Canceling that context detaches the
// observer for shutdown. Only Cancel requests that the remote turn stop.
func (e *Executor) Start(ctx context.Context, offer runnerapi.Offer, report func(runnerapi.SessionReport)) error {
	return e.attach(ctx, offer.Task, &offer, report)
}

// Resume reattaches an already accepted task after a restart. A recorded turn
// needs no new MCP call. A start whose reply was lost reuses its request ID.
func (e *Executor) Resume(ctx context.Context, task string, report func(runnerapi.SessionReport)) error {
	return e.attach(ctx, task, nil, report)
}

func (e *Executor) attach(ctx context.Context, task string, offer *runnerapi.Offer, report func(runnerapi.SessionReport)) error {
	if task == "" || report == nil {
		return errors.New("platform task and report callback required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, stop := context.WithCancelCause(ctx)
	s := &live{ready: make(chan struct{}), stop: stop}
	e.mu.Lock()
	if e.active[task] != nil {
		e.mu.Unlock()
		stop(nil)
		return errors.New("task already has an active platform session")
	}
	e.active[task] = s
	e.mu.Unlock()

	r, first, err := e.open(ctx, task, offer)
	s.ref, s.startErr = r.Turn, err
	close(s.ready)
	if err != nil {
		stop(nil)
		e.forget(task, s)
		return err
	}
	go e.watch(ctx, s, r, first, report)
	return nil
}

func (e *Executor) open(ctx context.Context, task string, offer *runnerapi.Offer) (record, observation, error) {
	r, err := e.load(task)
	fresh := offer != nil && (errors.Is(err, os.ErrNotExist) || err == nil && r.Ended)
	if fresh {
		p, ok := e.profiles[[3]string{offer.Harness, offer.Subscription, offer.Provider}]
		if !ok {
			return record{}, observation{}, errors.New("no platform profile for offered harness, subscription and provider")
		}
		message, err := e.message(ctx, *offer)
		if err != nil {
			return record{}, observation{}, err
		}
		r = record{Task: task, Organization: e.config.Organization, Agent: p.Agent, Workspace: p.Workspace, Message: message, RequestID: rand.Text()}
		if err := e.save(r); err != nil {
			return r, observation{}, err
		}
	} else if err != nil {
		return r, observation{}, err
	}
	if r.ReplayBlocked {
		// A previous ambiguous start may already exist. Only a newly
		// accepted offer can authorize another attempt with the same key.
		if offer == nil {
			return r, observation{}, errors.New("previous platform error requires a newly accepted offer")
		}
		r.ReplayBlocked = false
		if err := e.save(r); err != nil {
			return r, observation{}, err
		}
	}
	if r.Turn != nil {
		return r, observation{}, nil
	}
	ref, first, err := e.startTurn(ctx, r)
	if err != nil && !lostReply(err) {
		if fresh && errors.Is(err, ErrRefused) {
			e.remove(r)
		} else {
			r.ReplayBlocked = true
			err = errors.Join(err, e.save(r))
		}
	}
	if err != nil {
		return r, observation{}, err
	}
	r.Turn, r.Message = ref, ""
	return r, first, e.save(r)
}

// Only transport interruption leaves a start automatically replayable. In
// particular a caller's HTTP address policy can return an opaque error.
func lostReply(err error) bool {
	if errors.Is(err, ErrRefused) {
		return false
	}
	netErr, ok := errors.AsType[net.Error](err)
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || ok && netErr.Timeout()
}

func (e *Executor) forget(task string, s *live) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active[task] == s {
		delete(e.active, task)
	}
}

func (e *Executor) remove(r record) {
	if err := os.Remove(e.path(r.Task)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Error("remove platform session record", "task", r.Task, "error", err)
	}
}

// retire removes a settled placement's record. A new placement can start
// meanwhile; never unlink its intent.
func (e *Executor) retire(r record) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.unchanged(r); ok {
		e.remove(r)
	}
}

// block keeps an unaddressable start for a newly accepted offer only, so
// Pending no longer lists it.
func (e *Executor) block(r record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	current, ok := e.unchanged(r)
	if !ok || current.Turn != nil {
		return nil // Another placement took the start over meanwhile.
	}
	current.ReplayBlocked = true
	return e.save(current)
}

// unchanged returns the task's current record if it is still r's start and
// no session uses it. The caller holds e.mu.
func (e *Executor) unchanged(r record) (record, bool) {
	if e.active[r.Task] != nil {
		return record{}, false
	}
	current, err := e.load(r.Task)
	return current, err == nil && current.RequestID == r.RequestID
}

func (e *Executor) watch(ctx context.Context, s *live, r record, first observation, report func(runnerapi.SessionReport)) {
	defer s.stop(nil)
	base := runnerapi.SessionReport{Task: r.Task, Phase: api.SessionRunning, Progress: api.Progress{Turns: 1},
		Transcript: api.Transcript{Location: "kagent://" + r.Turn.Tenant + "/sessions/" + url.PathEscape(r.Turn.Session)}}
	report(base)
	o, err := e.follow(ctx, *r.Turn, first)
	if err != nil && ctx.Err() == nil {
		// The turn may still run. The session ends only once it has stopped,
		// or the task would end, and could be placed again, while it works.
		o, err = e.stopLost(ctx, *r.Turn, err)
	}
	if stopped, ok := errors.AsType[*observedStop](context.Cause(ctx)); ok {
		o, err = stopped.outcome, nil
	} else if ctx.Err() != nil {
		e.forget(r.Task, s)
		return // The record stays, so a restart resumes the turn.
	}
	r.Ended = true
	if err := e.save(r); err != nil {
		slog.Error("record settled platform turn", "task", r.Task, "error", err)
	}
	e.forget(r.Task, s)
	if err != nil {
		base.Phase, base.Reason = api.SessionFailed, err.Error()
		report(base)
	} else {
		report(o.outcome(base))
	}
	e.retire(r) // A new placement can start from inside the reporting callback.
}

// stopLost stops a turn the session lost sight of: following it failed in a
// way a retry would not fix, while the turn may still run. It cancels the turn
// until kagent reports it settled or no longer knows it, retrying with backoff
// until then or until ctx ends. A turn that settled on its own answers with
// its outcome; one that was canceled or is gone fails with the lost error.
func (e *Executor) stopLost(ctx context.Context, ref turnRef, lost error) (observation, error) {
	lost = fmt.Errorf("follow A2A turn: %w", lost)
	for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
		o, err := e.cancelTurn(ctx, ref)
		switch {
		case status.Code(err) == codes.NotFound:
			return observation{}, fmt.Errorf("%w; kagent no longer knows the turn", lost)
		case err == nil && o.phase() == api.SessionCanceled:
			return observation{}, fmt.Errorf("%w; the turn was canceled", lost)
		case err == nil && o.phase() != "":
			return o, nil
		case err != nil:
			slog.Warn("canceling a platform turn the session lost", "tenant", ref.Tenant,
				"session", ref.Session, "turn", ref.ID, "lost", lost, "error", err)
		}
		select {
		case <-ctx.Done():
			return observation{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}

type observedStop struct{ outcome observation }

func (o *observedStop) Error() string { return o.outcome.state.String() }

// Cancel leaves the conversation in kagent. A terminal CancelTask reply or
// subscription event is evidence of the outcome, including a completion that
// raced cancellation.
func (e *Executor) Cancel(ctx context.Context, task string) error {
	e.mu.Lock()
	s := e.active[task]
	e.mu.Unlock()
	if s == nil {
		return e.cancelRecorded(ctx, task)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ready:
	}
	if s.ref == nil {
		return s.startErr
	}
	o, err := e.cancelTurn(ctx, *s.ref)
	if err == nil && o.phase() != "" {
		s.stop(&observedStop{outcome: o})
	}
	return err
}

// cancelRecorded stops a recorded turn that no live session follows, as after
// a placement that was lost while the runner was down. No session reports its
// outcome, so the record is retired once the turn is settled or gone: a later
// start must not list the task again.
func (e *Executor) cancelRecorded(ctx context.Context, task string) error {
	r, err := e.load(task)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Ended {
		e.retire(r)
		return nil
	}
	if r.Turn == nil {
		// The start's reply was lost, so a session it created cannot be
		// addressed. Only a newly accepted offer may replay the start.
		return errors.Join(errors.New("lost platform start may have left a session that cannot be canceled"), e.block(r))
	}
	o, err := e.cancelTurn(ctx, *r.Turn)
	if status.Code(err) == codes.NotFound {
		// kagent no longer knows the turn, for example after its session
		// was deleted. It also answers so for another caller's turn.
		slog.Warn("retiring the record of a platform turn kagent does not know", "task", task,
			"tenant", r.Turn.Tenant, "session", r.Turn.Session, "turn", r.Turn.ID)
		e.retire(r)
		return nil
	}
	if err != nil || o.phase() == "" {
		return err // Failed or not settled yet: keep the record for the next attempt.
	}
	e.retire(r)
	return nil
}

// cancelTurn asks kagent to cancel the turn. A turn that finished concurrently
// can no longer be canceled; its stored outcome answers instead.
func (e *Executor) cancelTurn(ctx context.Context, ref turnRef) (observation, error) {
	cancelled, err := e.config.A2A.CancelTask(versioned(ctx), &pb.CancelTaskRequest{Tenant: ref.Tenant, Id: ref.ID})
	if status.Code(err) == codes.FailedPrecondition {
		stored, readErr := e.recorded(ctx, ref)
		if readErr != nil || stored.phase() == "" {
			return observation{}, errors.Join(err, readErr)
		}
		return stored, nil
	}
	if err != nil {
		return observation{}, fmt.Errorf("cancel A2A turn: %w", err)
	}
	if err := ref.check(cancelled.GetId(), cancelled.GetContextId()); err != nil {
		return observation{}, err
	}
	return fromTask(cancelled), nil
}
