// Package v1alpha1 holds Beekeeper's API: the runners that run agent
// sessions, the agent tasks muster Workflows offer, the sessions that run
// them and the provider subscriptions whose pace decides when a session may
// start.
//
// Every resource lives in its organization's namespace. Beekeeper writes
// them; people and workflows reach them only through Beekeeper's tools, which
// check the caller.
//
// +kubebuilder:object:generate=true
// +groupName=beekeeper.giantswarm.io
package v1alpha1
