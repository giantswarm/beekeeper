package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Harness is an agent CLI a runner can run, logged in to one subscription.
type Harness struct {
	// Name is the harness, such as claude, codex or gemini.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Subscription is the name of the Subscription the harness is logged in
	// to, in the runner's namespace.
	// +kubebuilder:validation:MinLength=1
	Subscription string `json:"subscription"`
}

// RunnerSpec is what a runner's host registered. A cluster runner bound to
// a ServiceAccount sends its own offer: its slots, focus, purposes,
// harnesses, capabilities and limits.
type RunnerSpec struct {
	// Host is the person who registered the runner and is responsible for
	// it: the username Kubernetes knows them by. Sessions run and push as
	// the host.
	// +kubebuilder:validation:MinLength=1
	Host string `json:"host"`
	// Installation is the installation the runner is registered on.
	// +kubebuilder:validation:MinLength=1
	Installation string `json:"installation"`
	// Kind says where the runner runs.
	// +kubebuilder:default=local
	Kind RunnerKind `json:"kind,omitempty"`
	// Slots is how many sessions the runner runs at once.
	// +kubebuilder:validation:Minimum=0
	Slots int32 `json:"slots"`
	// Focus is a board filter in GitHub's syntax, such as `team:Bumblebee`
	// or `kind:"Bug 🐞"`, matched against a task's fields. Empty matches
	// every task.
	// +optional
	Focus string `json:"focus,omitempty"`
	// Purposes are the task kinds the runner takes, such as review. Empty
	// takes every kind.
	// +optional
	Purposes []string `json:"purposes,omitempty"`
	// Harnesses are the agent CLIs the runner can run, each with its
	// subscription.
	// +optional
	Harnesses []Harness `json:"harnesses,omitempty"`
	// Capabilities are what the runner can run beyond a harness, such as
	// docker or agentlab.
	// +optional
	Capabilities []string `json:"capabilities,omitempty"`
	// Limits bound the runner's pressure for it to get offers.
	// +optional
	Limits PressureLimits `json:"limits,omitempty"`
	// ServiceAccount is the ServiceAccount, in the runner's namespace, that
	// a cluster runner authenticates as. Without it, the runner
	// authenticates as its host. A ServiceAccount is bound to at most one
	// Runner per namespace.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	ServiceAccount string `json:"serviceAccount,omitempty"`
	// HostGroups are the host's groups when they last registered the
	// runner. A cluster runner's host check uses them. A runner without a
	// ServiceAccount leaves them empty: its host check uses the host's
	// token.
	// +optional
	HostGroups []string `json:"hostGroups,omitempty"`
}

// RunnerStatus is what Beekeeper last learnt about a runner.
type RunnerStatus struct {
	// Connected is true while the runner holds its stream open.
	// +optional
	Connected bool `json:"connected,omitempty"`
	// LastSeen is when the runner last reached Beekeeper.
	// +optional
	LastSeen *metav1.Time `json:"lastSeen,omitempty"`
	// Pressure is the runner's latest report.
	// +optional
	Pressure *Pressure `json:"pressure,omitempty"`
	// HostAccess says whether the host may still use the organization's
	// namespace, as Beekeeper last checked: when the runner connected, or
	// before an offer.
	// +optional
	HostAccess *HostAccess `json:"hostAccess,omitempty"`
	// Conditions are the runner's conditions.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// HostAccess is the result of Beekeeper's latest check of a runner's host.
type HostAccess struct {
	// Allowed is true when the host's login was valid and the host may use
	// the organization's namespace.
	Allowed bool `json:"allowed"`
	// Reason says why access was refused.
	// +optional
	Reason string `json:"reason,omitempty"`
	// CheckedAt is when Beekeeper checked.
	CheckedAt metav1.Time `json:"checkedAt"`
}

// Runner is a process on a laptop, a build machine or in a cluster that runs
// an organization's agent sessions. An idle runner is one process waiting on
// its stream to Beekeeper.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=beekeeper
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.spec.host`
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.kind`
// +kubebuilder:printcolumn:name="ServiceAccount",type=string,JSONPath=`.spec.serviceAccount`
// +kubebuilder:printcolumn:name="Slots",type=integer,JSONPath=`.spec.slots`
// +kubebuilder:printcolumn:name="Connected",type=boolean,JSONPath=`.status.connected`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Runner struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RunnerSpec   `json:"spec,omitempty"`
	Status RunnerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RunnerList is a list of runners.
type RunnerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Runner `json:"items"`
}
