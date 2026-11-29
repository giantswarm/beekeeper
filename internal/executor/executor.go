// Package executor is the boundary between an accepting runner and its sessions.
package executor

import (
	"context"

	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// Executor runs agent sessions on one runner. The runner calls it after it
// accepted an offer; it never talks to Beekeeper itself.
type Executor interface {
	// Start starts a session for the offer and returns once the session runs
	// or fails to start. The session reports progress and its outcome through
	// report until it ends; report is safe to call from any goroutine.
	Start(ctx context.Context, offer runnerapi.Offer, report func(runnerapi.SessionReport)) error
	// Cancel stops the task's session. The session's final report is
	// Canceled once the executor observed it stopped.
	Cancel(ctx context.Context, task string) error
}
