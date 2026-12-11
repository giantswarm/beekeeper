package coordinator

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
)

// observeSubscription takes what the watch of Subscriptions reports: one
// created, changed or deleted outside Beekeeper, such as through GitOps, or
// the coordinator's own write coming back.
//
// A Subscription's spec is people's and its status the coordinator's. The
// watch may report an older state than the coordinator's latest write, so
// of a Subscription it holds, it takes only the spec of a newer generation
// and keeps the status. One of another UID was deleted and created again,
// and replaces the one it holds.
func (c *Coordinator) observeSubscription(sub *v1alpha1.Subscription, deleted bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	k := keyOf(sub)
	held := c.subs[k]
	var change string
	switch {
	case deleted:
		if held == nil || held.UID != sub.UID {
			return
		}
		delete(c.subs, k)
		change = "deleted"
	case held == nil || held.UID != sub.UID:
		c.subs[k] = sub
		change = "created"
	case sub.Generation > held.Generation:
		sub.Status = held.Status
		c.subs[k] = sub
		change = "changed"
	default:
		return
	}
	c.log.Info("subscription "+change+" outside Beekeeper", "namespace", k.namespace, "name", k.name,
		"provider", sub.Spec.Provider, "unpaced", sub.Spec.Unpaced, "generation", sub.Generation)
	ctx, cancel := context.WithTimeout(c.ctx, wakeTimeout)
	defer cancel()
	c.reconcile(ctx)
}

// createSubscription creates a Subscription a registration's harness names.
// One created outside Beekeeper that the watch hasn't reported yet exists
// already: it is read instead, and must be of the harness's provider.
func (c *Coordinator) createSubscription(ctx context.Context, sub *v1alpha1.Subscription) error {
	err := c.store.Create(ctx, sub)
	if err == nil {
		c.subs[keyOf(sub)] = sub
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create subscription %s: %w", sub.Name, err)
	}
	stored := &v1alpha1.Subscription{}
	if err := c.store.Get(ctx, client.ObjectKeyFromObject(sub), stored); err != nil {
		return fmt.Errorf("read subscription %s: %w", sub.Name, err)
	}
	c.subs[keyOf(stored)] = stored
	return sameProvider(stored, sub.Spec.Provider)
}

// sameProvider refuses a harness that names another provider's
// Subscription. A harness that names no provider takes the Subscription's.
func sameProvider(sub *v1alpha1.Subscription, provider string) error {
	if provider != "" && sub.Spec.Provider != provider {
		return fmt.Errorf("%w: subscription %s is %s's, not %s's", ErrConflict, sub.Name, sub.Spec.Provider, provider)
	}
	return nil
}
