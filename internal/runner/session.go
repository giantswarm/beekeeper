package runner

import (
	"context"
	"sync"
	"time"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

type session struct {
	mu         sync.Mutex
	latest     api.SessionReport
	update     chan struct{}
	cancel     chan struct{}
	cancelOnce sync.Once
	done       chan struct{}
}

func (s *session) requestCancel() { s.cancelOnce.Do(func() { close(s.cancel) }) }

func (s *session) snapshot() api.SessionReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latest
}

func (s *session) terminal() bool { return s.snapshot().Phase.Ended() }

// Keep one snapshot even if an executor reports faster than the coordinator
// can receive it. The first terminal report wins, including during retries.
func (s *session) report(r api.SessionReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.latest.Phase.Ended() {
		return
	}
	r.Task = s.latest.Task
	r.Progress = *r.Progress.DeepCopy()
	r.Result = r.Result.DeepCopy()
	s.latest = r
	s.notify()
}

func (s *session) notify() {
	select {
	case s.update <- struct{}{}:
	default:
	}
}

func (p *process) track(ctx context.Context, initial api.SessionReport, attach func(context.Context, func(api.SessionReport)) error) {
	s := &session{
		latest: initial,
		update: make(chan struct{}, 1), cancel: make(chan struct{}), done: make(chan struct{}),
	}
	p.mu.Lock()
	p.tasks[initial.Task] = s
	p.mu.Unlock()

	ctx, stop := context.WithCancel(ctx)
	p.workers.Go(func() {
		if err := attach(ctx, s.report); err != nil {
			s.report(api.SessionReport{Phase: v1alpha1.SessionFailed, Reason: err.Error()})
			return
		}
		s.mu.Lock()
		if s.latest.Phase == v1alpha1.SessionStarted {
			s.latest.Phase = v1alpha1.SessionRunning
			s.notify()
		}
		s.mu.Unlock()

		// Start can take time to allocate a workspace. A stream cancel
		// during startup must reach the executor once the session exists.
		select {
		case <-ctx.Done():
			return
		case <-s.cancel:
		}
		for ctx.Err() == nil && !s.terminal() {
			interval := p.heartbeat.Load().interval
			call, cancel := context.WithTimeout(ctx, interval)
			err := p.executor.Cancel(call, initial.Task)
			cancel()
			if err == nil {
				return
			}
			p.log.Warn("canceling session", "task", initial.Task, "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(interval):
			}
		}
	})
	p.workers.Go(func() {
		defer func() {
			stop()
			p.mu.Lock()
			delete(p.tasks, initial.Task)
			close(s.done)
			p.mu.Unlock()
		}()
		p.reportSession(ctx, s)
	})
}

func (p *process) reportSession(ctx context.Context, s *session) {
	hb := p.heartbeat.Load()
	tick := time.NewTicker(hb.interval)
	defer tick.Stop()
	lastAck := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.update:
		case <-tick.C:
		}
		if ctx.Err() != nil {
			return
		}
		r := s.snapshot()
		sent := time.Now()
		remaining := time.Until(lastAck.Add(hb.lease))
		if current := p.heartbeat.Load(); hb != current {
			hb = current
			tick.Reset(hb.interval)
		}
		call, cancel := context.WithTimeout(ctx, min(hb.interval, remaining))
		err := p.post(call, api.PathSession, r, nil)
		cancel()
		if err == nil {
			if r.Phase.Ended() {
				return
			}
			lastAck = sent
			continue
		}
		if ctx.Err() != nil {
			return
		}
		p.log.Warn("reporting session", "task", r.Task, "error", err)
		if !retryable(err) || time.Since(lastAck) >= hb.lease {
			// The coordinator no longer recognizes the placement or its
			// lease expired. Stop any work still running at the executor.
			if !s.terminal() {
				p.stopLostSession(ctx, r.Task, hb.interval)
			}
			return
		}
	}
}

func (p *process) stopLostSession(ctx context.Context, task string, timeout time.Duration) {
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := p.executor.Cancel(call, task); err != nil {
		p.log.Warn("stopping lost session", "task", task, "error", err)
	}
}
