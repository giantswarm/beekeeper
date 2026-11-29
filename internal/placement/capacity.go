package placement

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
)

// probeName can't collide with a task: it isn't a valid resource name.
const probeName = "<capacity probe>"

// Answer is whether a runner could take a hypothetical task now.
type Answer struct {
	// Available is true when a runner would take the task now.
	Available bool `json:"available"`
	// Gate and Reason say, when none would, what holds it.
	Gate   Gate   `json:"gate"`
	Reason string `json:"reason"`
	// Runner, Harness, Subscription and Provider say where it would go.
	Runner       string `json:"runner"`
	Harness      string `json:"harness"`
	Subscription string `json:"subscription"`
	Provider     string `json:"provider"`
}

// Capacity asks placement about a hypothetical task, queued now behind the
// tasks already queued, and answers where it would go or what holds it. A
// task without a class is a starting one.
func Capacity(in Input, policy Policy, probe v1alpha1.AgentTask) Answer {
	probe.Name = probeName
	if probe.Spec.Class == "" {
		probe.Spec.Class = v1alpha1.ClassStarting
	}
	probe.Spec.Deadline = nil
	probe.Status = v1alpha1.AgentTaskStatus{Phase: v1alpha1.TaskQueued, QueuedAt: &metav1.Time{Time: in.Now}}
	in.Tasks = append(append([]v1alpha1.AgentTask(nil), in.Tasks...), probe)

	d := Place(in, policy)
	for _, o := range d.Offers {
		if o.Task == probeName && o.Namespace == probe.Namespace {
			return Answer{Available: true, Runner: o.Runner, Harness: o.Harness, Subscription: o.Subscription, Provider: o.Provider}
		}
	}
	for _, h := range d.Holds {
		if h.Task == probeName && h.Namespace == probe.Namespace {
			return Answer{Gate: h.Gate, Reason: h.Reason}
		}
	}
	return Answer{Gate: GateNoRunner, Reason: "no runner is registered"}
}
