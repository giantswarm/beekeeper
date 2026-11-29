// Package fake runs timed, in-memory sessions for exercising the runner API.
package fake

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

type Executor struct {
	duration time.Duration
	mu       sync.Mutex
	tasks    map[string]context.CancelFunc
}

func New(duration time.Duration) *Executor {
	return &Executor{duration: duration, tasks: make(map[string]context.CancelFunc)}
}

func (e *Executor) Start(ctx context.Context, offer runnerapi.Offer, report func(runnerapi.SessionReport)) error {
	e.mu.Lock()
	if _, exists := e.tasks[offer.Task]; exists {
		e.mu.Unlock()
		return errors.New("fake session already running")
	}
	session, cancel := context.WithCancel(ctx)
	e.tasks[offer.Task] = cancel
	e.mu.Unlock()

	report(runnerapi.SessionReport{Task: offer.Task, Phase: v1alpha1.SessionRunning})
	go func() {
		defer cancel()
		timer := time.NewTimer(e.duration)
		defer timer.Stop()
		out := runnerapi.SessionReport{Task: offer.Task}
		select {
		case <-timer.C:
			out.Phase = v1alpha1.SessionSucceeded
			out.Result = &v1alpha1.Result{Summary: "Fake session completed"}
		case <-session.Done():
			out.Phase = v1alpha1.SessionCanceled
		}
		e.mu.Lock()
		delete(e.tasks, offer.Task)
		e.mu.Unlock()
		if ctx.Err() == nil {
			report(out)
		}
	}()
	return nil
}

func (e *Executor) Cancel(_ context.Context, task string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if cancel := e.tasks[task]; cancel != nil {
		cancel()
	}
	return nil
}
