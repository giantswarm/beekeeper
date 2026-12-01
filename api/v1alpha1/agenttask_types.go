package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// TaskPhase is where an agent task stands.
// +kubebuilder:validation:Enum=Queued;Offered;Started;Running;Succeeded;Failed;Lost;Canceled
type TaskPhase string

const (
	// TaskQueued waits for placement; the status's reason says why.
	TaskQueued TaskPhase = "Queued"
	// TaskOffered is offered to a runner, which hasn't answered yet.
	TaskOffered TaskPhase = "Offered"
	// TaskStarted was accepted, and the runner's executor started its session.
	TaskStarted TaskPhase = "Started"
	// TaskRunning has a session that streams heartbeats and progress.
	TaskRunning TaskPhase = "Running"
	// TaskSucceeded ended with its session's result.
	TaskSucceeded TaskPhase = "Succeeded"
	// TaskFailed ended without success; the status's reason says why.
	TaskFailed TaskPhase = "Failed"
	// TaskLost lost its session: the heartbeat lease expired.
	TaskLost TaskPhase = "Lost"
	// TaskCanceled was canceled by the workflow that offered it, and its
	// session, if one started, was stopped.
	TaskCanceled TaskPhase = "Canceled"
)

// Ended reports whether the phase is an outcome. An ended task never changes
// phase again; a retry is a new task, which the workflow offers.
func (p TaskPhase) Ended() bool {
	switch p {
	case TaskSucceeded, TaskFailed, TaskLost, TaskCanceled:
		return true
	}
	return false
}

// HoldsSlot reports whether a task in this phase holds a slot on its runner.
func (p TaskPhase) HoldsSlot() bool {
	switch p {
	case TaskOffered, TaskStarted, TaskRunning:
		return true
	}
	return false
}

// TaskRequirements must all hold on the runner that takes a task.
type TaskRequirements struct {
	// Capabilities the runner must have, such as docker.
	// +optional
	Capabilities []string `json:"capabilities,omitempty"`
	// Harness the session must run in. Empty takes any.
	// +optional
	Harness string `json:"harness,omitempty"`
}

// TaskPreferences steer placement among runners that fit, and never hold a
// task back on their own, except that a preferred runner gets a short wait.
type TaskPreferences struct {
	// Runner is the runner to offer the task to first. A continuing task
	// without one prefers the runner of its subject's last session.
	// +optional
	Runner string `json:"runner,omitempty"`
	// Provider is the provider whose subscriptions go first.
	// +optional
	Provider string `json:"provider,omitempty"`
	// ProviderOtherThan is a provider whose subscriptions go last, as a
	// review prefers a provider other than the implementer's.
	// +optional
	ProviderOtherThan string `json:"providerOtherThan,omitempty"`
	// Capabilities go first among runners that fit, such as a test target's.
	// +optional
	Capabilities []string `json:"capabilities,omitempty"`
}

// AgentTaskSpec is what a workflow offered.
type AgentTaskSpec struct {
	// Key is the offer's idempotency key. Offering the same key again returns
	// the same task.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
	// Kind is the work, such as implement, review or test.
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`
	// Class orders the task for placement.
	Class TaskClass `json:"class"`
	// Priority is the task's priority, lower first, as a board's priority
	// field orders its options. Unset sorts after every set priority.
	// +optional
	Priority *int32 `json:"priority,omitempty"`
	// Subject is what the task is about, such as an issue. A continuing task
	// prefers the runner of its subject's last session.
	// +kubebuilder:validation:MinLength=1
	Subject string `json:"subject"`
	// Repo is the repository the session works in, as owner/name.
	// +optional
	Repo string `json:"repo,omitempty"`
	// Branch is the branch the session works on.
	// +optional
	Branch string `json:"branch,omitempty"`
	// Fields are the subject's board fields, such as team, matched against
	// runners' focus. A field may have several values.
	// +optional
	Fields map[string][]string `json:"fields,omitempty"`
	// Requires must hold on the runner.
	// +optional
	Requires TaskRequirements `json:"requires,omitempty"`
	// Prefer steers placement among runners that fit.
	// +optional
	Prefer TaskPreferences `json:"prefer,omitempty"`
	// Context is a reference to the task's context bundle, which the runner
	// fetches when it accepts the offer.
	// +optional
	Context string `json:"context,omitempty"`
	// Deadline is the latest time a session may start. A task not started by
	// then fails.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty"`
	// Inputs are further arguments for the session, as the workflow passed them.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	Inputs *runtime.RawExtension `json:"inputs,omitempty"`
}

// Decline is a runner's refusal of an offer.
type Decline struct {
	// Runner that declined.
	Runner string `json:"runner"`
	// Reason the runner gave.
	Reason string `json:"reason"`
	// At is when it declined.
	At metav1.Time `json:"at"`
}

// Reservation is subscription headroom held for a session between readings,
// so two runners on one subscription don't both spend its last headroom.
type Reservation struct {
	// Subscription the headroom is held on.
	Subscription string `json:"subscription"`
	// Weekly is the share of the weekly window held, in percent.
	Weekly float64 `json:"weekly"`
	// ShortWindow is the share of the short window held, in percent.
	ShortWindow float64 `json:"shortWindow"`
	// At is when it was reserved. A reading taken after it includes the
	// session's use, which ends the reservation.
	At metav1.Time `json:"at"`
}

// AgentTaskStatus is where a task stands and what it led to.
type AgentTaskStatus struct {
	// Phase is where the task stands.
	// +optional
	Phase TaskPhase `json:"phase,omitempty"`
	// Reason says, while the task is queued, why it waits, naming the gate
	// with its numbers; once it failed, why it failed.
	// +optional
	Reason string `json:"reason,omitempty"`
	// QueuedAt is when the task was offered, by Beekeeper's clock. Within a
	// class and priority, older tasks go first.
	// +optional
	QueuedAt *metav1.Time `json:"queuedAt,omitempty"`
	// Runner is the runner the task is offered to or runs on.
	// +optional
	Runner string `json:"runner,omitempty"`
	// Host is the runner's host, as whom the session runs.
	// +optional
	Host string `json:"host,omitempty"`
	// Harness is the harness the session runs in.
	// +optional
	Harness string `json:"harness,omitempty"`
	// Subscription is the subscription the session runs on.
	// +optional
	Subscription string `json:"subscription,omitempty"`
	// Provider is the subscription's provider.
	// +optional
	Provider string `json:"provider,omitempty"`
	// Session is the name of the task's current AgentSession.
	// +optional
	Session string `json:"session,omitempty"`
	// Placements counts the sessions started for this task: one, unless a
	// session failed within seconds of its start and the task was placed
	// again.
	// +optional
	Placements int32 `json:"placements,omitempty"`
	// OfferedAt is when the current offer was made.
	// +optional
	OfferedAt *metav1.Time `json:"offeredAt,omitempty"`
	// StartedAt is when the session started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// EndedAt is when the task ended.
	// +optional
	EndedAt *metav1.Time `json:"endedAt,omitempty"`
	// Progress is what the session has done so far.
	// +optional
	Progress Progress `json:"progress,omitempty"`
	// Result is the session's structured result.
	// +optional
	Result *Result `json:"result,omitempty"`
	// Reservation is the headroom held on the session's subscription.
	// +optional
	Reservation *Reservation `json:"reservation,omitempty"`
	// CancelRequestedAt is when the workflow asked to cancel the task. A started
	// session is canceled once its runner confirms; a task whose runner
	// never confirms ends Canceled, not Lost, when its lease expires.
	// +optional
	CancelRequestedAt *metav1.Time `json:"cancelRequestedAt,omitempty"`
	// CancelReason is the reason the workflow gave for the cancel.
	// +optional
	CancelReason string `json:"cancelReason,omitempty"`
	// Declines are the runners' refusals, the latest per runner.
	// +optional
	// +listType=map
	// +listMapKey=runner
	Declines []Decline `json:"declines,omitempty"`
}

// AgentTask is a piece of agent work a workflow offered, such as "implement issue
// X in repo Y with this context". Beekeeper places it on a runner of the
// task's organization, and the workflow follows its status.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=beekeeper
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.kind`
// +kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.class`
// +kubebuilder:printcolumn:name="Subject",type=string,JSONPath=`.spec.subject`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Runner",type=string,JSONPath=`.status.runner`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.reason`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type AgentTask struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentTaskSpec   `json:"spec,omitempty"`
	Status AgentTaskStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentTaskList is a list of agent tasks.
type AgentTaskList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentTask `json:"items"`
}
