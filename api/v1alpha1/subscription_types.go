package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SubscriptionSpec is a provider account and the rules for its pace. An unset
// rule takes Beekeeper's default.
type SubscriptionSpec struct {
	// Provider is the account's provider, such as anthropic, openai or google.
	// +kubebuilder:validation:MinLength=1
	Provider string `json:"provider"`
	// Unpaced marks an account without a weekly budget, such as an API key:
	// it has no pace and no short window, and every reading fits.
	// +optional
	Unpaced bool `json:"unpaced,omitempty"`
	// WeekLength is the length of the weekly window. Default: 168h.
	// +optional
	WeekLength *metav1.Duration `json:"weekLength,omitempty"`
	// ShortWindowStop is the short window's use, in percent, at which no
	// session starts.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	ShortWindowStop *float64 `json:"shortWindowStop,omitempty"`
	// Headroom is how far, in percent of the week, a task that finishes
	// started work may run ahead of even pace.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	Headroom *float64 `json:"headroom,omitempty"`
	// StaleAfter is the age at which a reading counts as no room.
	// +optional
	StaleAfter *metav1.Duration `json:"staleAfter,omitempty"`
	// ReservePerSession is the headroom held for a session between its
	// start and the next reading.
	// +optional
	ReservePerSession *Usage `json:"reservePerSession,omitempty"`
}

// Usage is a share of a subscription's windows, in percent.
type Usage struct {
	// Weekly is the share of the weekly window.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Weekly float64 `json:"weekly,omitempty"`
	// ShortWindow is the share of the short window, such as five hours.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ShortWindow float64 `json:"shortWindow,omitempty"`
}

// Reading is a subscription's use as the provider's CLI reported it to a
// runner. The provider's numbers cover all use of the account.
type Reading struct {
	Usage `json:",inline"`
	// WeeklyResetsAt is when the weekly window starts again.
	WeeklyResetsAt metav1.Time `json:"weeklyResetsAt"`
	// ShortWindowResetsAt is when the short window starts again.
	// +optional
	ShortWindowResetsAt *metav1.Time `json:"shortWindowResetsAt,omitempty"`
	// ObservedAt is when the provider's numbers were read.
	ObservedAt metav1.Time `json:"observedAt"`
	// Runner is the runner that read them.
	// +optional
	Runner string `json:"runner,omitempty"`
}

// SubscriptionStatus holds a subscription's newest reading.
type SubscriptionStatus struct {
	// Reading is the newest reading of any runner. An older one never
	// replaces it.
	// +optional
	Reading *Reading `json:"reading,omitempty"`
}

// Subscription is a provider account, the login inside an agent CLI. Several
// runners, on one machine or many, may share one.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=beekeeper
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.provider`
// +kubebuilder:printcolumn:name="Weekly",type=number,JSONPath=`.status.reading.weekly`
// +kubebuilder:printcolumn:name="Short",type=number,JSONPath=`.status.reading.shortWindow`
// +kubebuilder:printcolumn:name="Observed",type=date,JSONPath=`.status.reading.observedAt`
type Subscription struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SubscriptionSpec   `json:"spec,omitempty"`
	Status SubscriptionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SubscriptionList is a list of subscriptions.
type SubscriptionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Subscription `json:"items"`
}
