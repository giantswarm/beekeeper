package coordinator_test

import (
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	apiKey        = "api-key"
	shared1       = "shared-1"
	noHarness     = "no runner has a harness with a subscription"
	aheadOfPace   = "ahead of pace"
	anthropic     = "anthropic"
	openai        = "openai"
	builder       = "builder"
	claudeHarness = "claude"
	codexHarness  = "codex"
)

// declared is a Subscription as people declare it, through GitOps or
// kubectl: the API gives it a UID and its first generation.
func declared(name, provider string, unpaced bool) *v1alpha1.Subscription {
	return &v1alpha1.Subscription{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bumblebeeNS, UID: types.UID(name + "-uid"), Generation: 1},
		Spec:       v1alpha1.SubscriptionSpec{Provider: provider, Unpaced: unpaced},
	}
}

func harness(subscription, provider string) func(*runnerapi.RegisterRequest) {
	return func(r *runnerapi.RegisterRequest) {
		r.Harnesses = []runnerapi.Harness{{Name: codexHarness, Subscription: subscription, Provider: provider}}
	}
}

// declare stores a Subscription and reports it through the watch.
func (e *env) declare(sub *v1alpha1.Subscription) {
	e.t.Helper()
	if err := e.client.Create(e.ctx, sub); err != nil {
		e.t.Fatal(err)
	}
	e.subs.Add(sub.DeepCopy())
}

// edit changes a stored Subscription's spec as people do, in its next
// generation, and returns the old and the new one. The fake client stores
// neither edit's status change, which is the coordinator's, nor the
// generation, so the test counts generations. The watch reports nothing
// yet.
func (e *env) edit(name string, generation int64, edit func(*v1alpha1.Subscription)) (before, after *v1alpha1.Subscription) {
	e.t.Helper()
	var sub v1alpha1.Subscription
	e.stored(bumblebeeNS, name, &sub)
	sub.Generation = generation - 1
	before = sub.DeepCopy()
	edit(&sub)
	if err := e.client.Update(e.ctx, &sub); err != nil {
		e.t.Fatal(err)
	}
	after = sub.DeepCopy()
	after.Generation = generation
	edit(after)
	return before, after
}

func (e *env) offered(r *runner, want ...string) {
	e.t.Helper()
	if got := offers(drain(r.conn)); strings.Join(got, ",") != strings.Join(want, ",") {
		e.t.Fatalf("offers to %s = %v, want %v", r.ref.Name, got, want)
	}
}

func (e *env) queued(handle, reason string) {
	e.t.Helper()
	if v := e.task(bumblebee, handle); v.State != v1alpha1.TaskQueued || !strings.Contains(v.Reason, reason) {
		e.t.Fatalf("task %s = %s %q, want queued with %q", handle, v.State, v.Reason, reason)
	}
}

func TestAChangedSubscriptionTakesEffectWithoutARestart(t *testing.T) {
	e := newEnv(t)
	r := e.register(alice, registration(bumblebee, "laptop", slots(3)))
	e.pressure(r)
	e.usage(r, claude1, 90) // far ahead of even pace, 50%
	e.connect(r)
	first := e.offer(bumblebee, "first").Handle
	e.queued(first, aheadOfPace)

	// The watch may report a change before the coordinator's own reading:
	// the change takes effect, and the reading stays.
	paced, unpaced := e.edit(claude1, 2, func(s *v1alpha1.Subscription) {
		s.Spec.Unpaced = true
		s.Status = v1alpha1.SubscriptionStatus{}
	})
	e.subs.Update(paced, unpaced)
	e.offered(r, first)

	// An older generation reported late changes nothing.
	e.subs.Update(unpaced, paced)
	second := e.offer(bumblebee, "second").Handle
	e.offered(r, second)

	// Paced again, the reading it kept, 90%, holds the next task back.
	_, pacedAgain := e.edit(claude1, 3, func(s *v1alpha1.Subscription) {
		s.Spec.Unpaced = false
		s.Status = v1alpha1.SubscriptionStatus{}
	})
	e.subs.Update(unpaced, pacedAgain)
	e.queued(e.offer(bumblebee, "third").Handle, aheadOfPace)
}

func TestASubscriptionDeclaredOutsideBeekeeper(t *testing.T) {
	e := newEnv(t)
	// A harness that names no provider needs an existing Subscription.
	if _, err := e.c.Register(e.ctx, person(alice), registration(bumblebee, builder, harness(apiKey, ""))); !errors.Is(err, coordinator.ErrInvalid) {
		t.Fatalf("a harness naming an undeclared Subscription: %v", err)
	}

	key := declared(apiKey, openai, true)
	e.declare(key)
	r := e.register(alice, registration(bumblebee, builder, harness(apiKey, ""), slots(3)))
	e.pressure(r)
	e.connect(r)
	// Unpaced, it needs no reading.
	h := e.offer(bumblebee, "first").Handle
	e.offered(r, h)

	// A deletion reported late for a Subscription since created again
	// doesn't forget the new one.
	stale := key.DeepCopy()
	stale.UID = "an-older-uid"
	e.subs.Delete(stale)
	h = e.offer(bumblebee, "second").Handle
	e.offered(r, h)

	if err := e.client.Delete(e.ctx, key); err != nil {
		t.Fatal(err)
	}
	e.subs.Delete(key)
	e.queued(e.offer(bumblebee, "third").Handle, noHarness)
	if _, err := e.c.Register(e.ctx, person(alice), registration(bumblebee, "another", harness(apiKey, ""))); !errors.Is(err, coordinator.ErrInvalid) {
		t.Errorf("a harness naming a deleted Subscription: %v", err)
	}
}

func TestRegisterTakesASubscriptionTheWatchHasNotReported(t *testing.T) {
	e := newEnv(t)
	// Stored, but the watch hasn't reported them yet.
	for _, sub := range []*v1alpha1.Subscription{declared(apiKey, openai, true), declared("anthropic-key", "anthropic", true)} {
		if err := e.client.Create(e.ctx, sub); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := e.c.Register(e.ctx, person(alice), registration(bumblebee, "other", harness("anthropic-key", openai))); !errors.Is(err, coordinator.ErrConflict) {
		t.Errorf("a harness naming another provider's Subscription: %v", err)
	}
	if err := e.client.Get(e.ctx, client.ObjectKey{Namespace: bumblebeeNS, Name: "other"}, &v1alpha1.Runner{}); !apierrors.IsNotFound(err) {
		t.Errorf("the refused runner: %v", err)
	}

	r := e.register(alice, registration(bumblebee, builder, harness(apiKey, openai)))
	e.pressure(r)
	e.connect(r)
	h := e.offer(bumblebee, "k").Handle
	e.offered(r, h)
	var stored v1alpha1.Subscription
	e.stored(bumblebeeNS, apiKey, &stored)
	if !stored.Spec.Unpaced || stored.UID != declared(apiKey, openai, true).UID {
		t.Errorf("the declared Subscription = %+v", stored)
	}
}

func TestANewLeaderWatchesSubscriptions(t *testing.T) {
	e := newEnv(t)
	e.restart()
	// The fake informer keeps the stopped leader's handler too.
	e.declare(declared(apiKey, openai, true))
	r := e.register(alice, registration(bumblebee, builder, harness(apiKey, "")))
	e.pressure(r)
	e.connect(r)
	h := e.offer(bumblebee, "k").Handle
	e.offered(r, h)
}
