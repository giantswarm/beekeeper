package placement

import (
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
)

// now is halfway through the week that resets at weekEnd: even pace is 50%.
var (
	now     = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	weekEnd = now.Add(84 * time.Hour)
)

const (
	ns        = "org-bumblebee"
	claude    = "claude"
	anthropic = "anthropic"
	claude1   = "claude-1"
)

func ago(d time.Duration) *metav1.Time { return &metav1.Time{Time: now.Add(-d)} }

type runnerOpt func(*v1alpha1.Runner)

func runner(name string, opts ...runnerOpt) v1alpha1.Runner {
	free := resource.MustParse("100Gi")
	gh := int32(5000)
	r := v1alpha1.Runner{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1alpha1.RunnerSpec{
			Host: "host-" + name, Installation: "gazelle", Kind: v1alpha1.RunnerLocal, Slots: 1,
			Harnesses: []v1alpha1.Harness{{Name: claude, Subscription: claude1}},
		},
		Status: v1alpha1.RunnerStatus{
			Connected: true,
			Pressure:  &v1alpha1.Pressure{Load: 0.2, FreeMemory: &free, FreeDisk: &free, GitHubRemaining: &gh},
		},
	}
	for _, o := range opts {
		o(&r)
	}
	return r
}

func slots(n int32) runnerOpt { return func(r *v1alpha1.Runner) { r.Spec.Slots = n } }
func focusOn(f string) runnerOpt {
	return func(r *v1alpha1.Runner) { r.Spec.Focus = f }
}
func purposes(p ...string) runnerOpt { return func(r *v1alpha1.Runner) { r.Spec.Purposes = p } }
func capabilities(c ...string) runnerOpt {
	return func(r *v1alpha1.Runner) { r.Spec.Capabilities = c }
}
func harnesses(pairs ...string) runnerOpt {
	return func(r *v1alpha1.Runner) {
		r.Spec.Harnesses = nil
		for i := 0; i+1 < len(pairs); i += 2 {
			r.Spec.Harnesses = append(r.Spec.Harnesses, v1alpha1.Harness{Name: pairs[i], Subscription: pairs[i+1]})
		}
	}
}
func offline() runnerOpt { return func(r *v1alpha1.Runner) { r.Status.Connected = false } }
func responder() runnerOpt {
	return func(r *v1alpha1.Runner) { r.Spec.Kind = v1alpha1.RunnerResponder }
}
func hostRefused(reason string) runnerOpt {
	return func(r *v1alpha1.Runner) {
		r.Status.HostAccess = &v1alpha1.HostAccess{Allowed: false, Reason: reason, CheckedAt: *ago(0)}
	}
}
func hostAllowed() runnerOpt {
	return func(r *v1alpha1.Runner) {
		r.Status.HostAccess = &v1alpha1.HostAccess{Allowed: true, CheckedAt: *ago(0)}
	}
}
func pressure(f func(*v1alpha1.Pressure)) runnerOpt {
	return func(r *v1alpha1.Runner) { f(r.Status.Pressure) }
}
func noPressure() runnerOpt { return func(r *v1alpha1.Runner) { r.Status.Pressure = nil } }
func minFreeDisk(q string) runnerOpt {
	return func(r *v1alpha1.Runner) { v := resource.MustParse(q); r.Spec.Limits.MinFreeDisk = &v }
}
func runnerNamespace(n string) runnerOpt { return func(r *v1alpha1.Runner) { r.Namespace = n } }

type taskOpt func(*v1alpha1.AgentTask)

func task(name string, opts ...taskOpt) v1alpha1.AgentTask {
	t := v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1alpha1.AgentTaskSpec{
			Key: name, Kind: "implement", Class: v1alpha1.ClassStarting, Subject: "giantswarm/beekeeper#1",
			Fields: map[string][]string{"team": {"Bumblebee"}},
		},
		Status: v1alpha1.AgentTaskStatus{Phase: v1alpha1.TaskQueued, QueuedAt: ago(time.Minute)},
	}
	for _, o := range opts {
		o(&t)
	}
	return t
}

func class(c v1alpha1.TaskClass) taskOpt { return func(t *v1alpha1.AgentTask) { t.Spec.Class = c } }
func kind(k string) taskOpt              { return func(t *v1alpha1.AgentTask) { t.Spec.Kind = k } }
func priority(p int32) taskOpt           { return func(t *v1alpha1.AgentTask) { t.Spec.Priority = &p } }
func queuedAgo(d time.Duration) taskOpt {
	return func(t *v1alpha1.AgentTask) { t.Status.QueuedAt = ago(d) }
}
func taskFields(kv ...string) taskOpt {
	return func(t *v1alpha1.AgentTask) {
		t.Spec.Fields = map[string][]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			t.Spec.Fields[kv[i]] = append(t.Spec.Fields[kv[i]], kv[i+1])
		}
	}
}
func requires(c ...string) taskOpt {
	return func(t *v1alpha1.AgentTask) { t.Spec.Requires.Capabilities = c }
}
func requiresHarness(h string) taskOpt {
	return func(t *v1alpha1.AgentTask) { t.Spec.Requires.Harness = h }
}
func prefer(f func(*v1alpha1.TaskPreferences)) taskOpt {
	return func(t *v1alpha1.AgentTask) { f(&t.Spec.Prefer) }
}
func declined(runner, reason string, d time.Duration) taskOpt {
	return func(t *v1alpha1.AgentTask) {
		t.Status.Declines = append(t.Status.Declines, v1alpha1.Decline{Runner: runner, Reason: reason, At: *ago(d)})
	}
}
func phase(p v1alpha1.TaskPhase, runner string) taskOpt {
	return func(t *v1alpha1.AgentTask) { t.Status.Phase, t.Status.Runner = p, runner }
}
func reserved(sub string, weekly, short float64, d time.Duration) taskOpt {
	return func(t *v1alpha1.AgentTask) {
		t.Status.Reservation = &v1alpha1.Reservation{Subscription: sub, Weekly: weekly, ShortWindow: short, At: *ago(d)}
	}
}
func deadline(d time.Duration) taskOpt {
	return func(t *v1alpha1.AgentTask) { t.Spec.Deadline = &metav1.Time{Time: now.Add(d)} }
}
func taskNamespace(n string) taskOpt { return func(t *v1alpha1.AgentTask) { t.Namespace = n } }

func subscription(name, provider string, weekly, short float64) v1alpha1.Subscription {
	return v1alpha1.Subscription{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       v1alpha1.SubscriptionSpec{Provider: provider},
		Status: v1alpha1.SubscriptionStatus{Reading: &v1alpha1.Reading{
			Usage:          v1alpha1.Usage{Weekly: weekly, ShortWindow: short},
			WeeklyResetsAt: metav1.Time{Time: weekEnd},
			ObservedAt:     *ago(2 * time.Minute),
		}},
	}
}

func unpaced(name, provider string) v1alpha1.Subscription {
	return v1alpha1.Subscription{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       v1alpha1.SubscriptionSpec{Provider: provider, Unpaced: true},
	}
}

func session(name, subject, runner string, started time.Duration) v1alpha1.AgentSession {
	return v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       v1alpha1.AgentSessionSpec{Task: name, Subject: subject, Runner: runner, Host: "host-" + runner},
		Status:     v1alpha1.AgentSessionStatus{Phase: v1alpha1.SessionSucceeded, StartedAt: ago(started)},
	}
}

// render turns decisions into one line each, offers first, in order.
func render(d Decisions) []string {
	var out []string
	for _, o := range d.Offers {
		line := fmt.Sprintf("offer %s to %s on %s/%s", o.Task, o.Runner, o.Harness, o.Subscription)
		if o.Namespace != ns {
			line += " in " + o.Namespace
		}
		out = append(out, line)
	}
	for _, h := range d.Holds {
		out = append(out, fmt.Sprintf("hold %s [%s] %s", h.Task, h.Gate, h.Reason))
	}
	for _, e := range d.Expired {
		out = append(out, fmt.Sprintf("expire %s: %s", e.Task, e.Reason))
	}
	return out
}
