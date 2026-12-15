package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SessionPhase is where an agent session stands.
// +kubebuilder:validation:Enum=Started;Running;Succeeded;Failed;Lost;Canceled
type SessionPhase string

const (
	// SessionStarted was started by the runner's executor.
	SessionStarted SessionPhase = "Started"
	// SessionRunning streams heartbeats and progress.
	SessionRunning SessionPhase = "Running"
	// SessionSucceeded ended with a result.
	SessionSucceeded SessionPhase = "Succeeded"
	// SessionFailed ended without success.
	SessionFailed SessionPhase = "Failed"
	// SessionLost stopped sending heartbeats before its lease expired.
	SessionLost SessionPhase = "Lost"
	// SessionCanceled was stopped by a cancel.
	SessionCanceled SessionPhase = "Canceled"
)

// Ended reports whether the phase is an outcome.
func (p SessionPhase) Ended() bool {
	switch p {
	case SessionSucceeded, SessionFailed, SessionLost, SessionCanceled:
		return true
	}
	return false
}

// Transcript says where a session's turns are kept.
type Transcript struct {
	// Location is where the turns are: Beekeeper's session store for a
	// local session, the platform's session for a platform one.
	// +optional
	Location string `json:"location,omitempty"`
}

// AgentSessionSpec is what a session is: one record wherever it runs.
type AgentSessionSpec struct {
	// Task is the AgentTask the session runs.
	// +kubebuilder:validation:MinLength=1
	Task string `json:"task"`
	// Subject is the task's subject, so a later task of the same subject
	// can find the runner and transcript of its last session.
	// +kubebuilder:validation:MinLength=1
	Subject string `json:"subject"`
	// Runner is the runner the session runs on.
	// +kubebuilder:validation:MinLength=1
	Runner string `json:"runner"`
	// Host is the runner's host, as whom the session runs and pushes.
	// +kubebuilder:validation:MinLength=1
	Host string `json:"host"`
	// Harness is the agent CLI the session runs in.
	// +optional
	Harness string `json:"harness,omitempty"`
	// Model is the model the harness uses.
	// +optional
	Model string `json:"model,omitempty"`
	// Subscription is the subscription the session runs on.
	// +optional
	Subscription string `json:"subscription,omitempty"`
	// Kind is the task's kind, such as implement or review.
	// +optional
	Kind string `json:"kind,omitempty"`
	// Repo is the repository the session works in, as owner/name.
	// +optional
	Repo string `json:"repo,omitempty"`
	// Branch is the branch the session works on.
	// +optional
	Branch string `json:"branch,omitempty"`
}

// AgentSessionStatus is how a session went.
type AgentSessionStatus struct {
	// Phase is where the session stands.
	// +optional
	Phase SessionPhase `json:"phase,omitempty"`
	// Reason says why the session failed or was lost.
	// +optional
	Reason string `json:"reason,omitempty"`
	// StartedAt is when the executor started the session.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// EndedAt is when the session ended.
	// +optional
	EndedAt *metav1.Time `json:"endedAt,omitempty"`
	// Progress is what the session has done so far.
	// +optional
	Progress Progress `json:"progress,omitempty"`
	// Result is the session's structured result.
	// +optional
	Result *Result `json:"result,omitempty"`
	// Transcript says where the session's turns are kept.
	// +optional
	Transcript Transcript `json:"transcript,omitempty"`
	// Verified is set when Beekeeper holds the session's own record of its
	// end: the runner it was placed on reported its outcome, progress and
	// result over the runner API, authenticated as that runner. A session
	// that ended by its lease or by its runner's removal has no such record.
	// Signed session records will make this the record's signature, checked
	// against the runner's key.
	// +optional
	Verified bool `json:"verified,omitempty"`
}

// AgentSession is one agent session, local or in the platform. Its liveness
// always comes through its runner's heartbeats.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=beekeeper
// +kubebuilder:printcolumn:name="Task",type=string,JSONPath=`.spec.task`
// +kubebuilder:printcolumn:name="Runner",type=string,JSONPath=`.spec.runner`
// +kubebuilder:printcolumn:name="Harness",type=string,JSONPath=`.spec.harness`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type AgentSession struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentSessionSpec   `json:"spec,omitempty"`
	Status AgentSessionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentSessionList is a list of agent sessions.
type AgentSessionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentSession `json:"items"`
}
