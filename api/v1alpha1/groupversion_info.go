package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is the API group and version of Beekeeper's resources.
var GroupVersion = schema.GroupVersion{Group: "beekeeper.giantswarm.io", Version: "v1alpha1"}

var (
	// SchemeBuilder registers Beekeeper's types with a scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	// AddToScheme adds Beekeeper's types to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion,
		&Runner{}, &RunnerList{},
		&AgentTask{}, &AgentTaskList{},
		&AgentSession{}, &AgentSessionList{},
		&Subscription{}, &SubscriptionList{},
	)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}
