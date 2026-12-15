// Package executor is the boundary between an accepting runner and its sessions.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// Executor runs agent sessions on one runner. The runner calls it after it
// accepted an offer; it never talks to Beekeeper itself.
type Executor interface {
	// Start starts a session for the offer and returns once the session runs
	// or fails to start. The session reports progress and its outcome through
	// report until it ends; report is safe to call from any goroutine. A
	// terminal report means the session no longer runs: one that lost sight
	// of its work stops it before it reports.
	Start(ctx context.Context, offer runnerapi.Offer, report func(runnerapi.SessionReport)) error
	// Cancel stops the task's session. The session's final report is
	// Canceled once the executor observed it stopped.
	Cancel(ctx context.Context, task string) error
}

// Resumer is implemented by executors whose sessions survive a runner restart.
type Resumer interface {
	// Pending lists recorded tasks that may still owe the coordinator an outcome.
	Pending() ([]string, error)
	// Resume reattaches to the recorded task after the coordinator confirms
	// ownership. Its context and report callback have the same lifetime as Start's.
	Resume(ctx context.Context, task string, report func(runnerapi.SessionReport)) error
}

// ResultFields tells a session what its closing JSON object contains, the
// fields of v1alpha1.Result. It ends the sentence that asks for the object.
const ResultFields = "containing summary (a nonempty string); commits, findings and questions (arrays of strings); " +
	"and, where your task calls for them: head (the SHA of the branch head you leave, or reviewed or tested), " +
	"verdict (a string, such as approved or changed for a test, or proven for a proof), record (a review record in Markdown), " +
	"proofs (an array of {item: {text, proof}, answer}, the proof plan you confirmed), and culprit (the SHA of the commit a bisect found)."

// TaskPayload encodes the offer and its bundle for the session's first message.
// An attached bundle is authoritative. Only host references need a resolver.
func TaskPayload(ctx context.Context, offer runnerapi.Offer, resolve func(context.Context, string) (json.RawMessage, error)) ([]byte, error) {
	bundle := offer.Bundle
	if len(bundle) == 0 && offer.Context != "" {
		if resolve == nil {
			return nil, errors.New("context bundle resolver required")
		}
		var err error
		bundle, err = resolve(ctx, offer.Context)
		if err != nil {
			return nil, fmt.Errorf("resolve context bundle: %w", err)
		}
	}
	offer.Bundle = nil // The session receives the bundle once, beside the offer.
	return json.Marshal(struct {
		Offer  runnerapi.Offer `json:"offer"`
		Bundle json.RawMessage `json:"bundle,omitempty"`
	}{offer, bundle})
}
