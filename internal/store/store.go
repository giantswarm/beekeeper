// Package store reads and writes Beekeeper's four resources through
// controller-runtime's client, limited to the organizations' namespaces.
//
// The coordinator is the only writer of task, session and runner status. It
// loads everything once when it is elected, with a consistent read, and
// then keeps its own state, writing through the store on every change.
// People also declare and change Subscriptions, through GitOps or kubectl,
// so the coordinator watches those.
package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
)

// NewScheme returns a scheme with Kubernetes' built-in types, which include
// SubjectAccessReview and Lease, and Beekeeper's.
func NewScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, nil
}

// CacheOptions limits a cache to the organizations' namespaces.
func CacheOptions(namespaces []string) cache.Options {
	m := make(map[string]cache.Config, len(namespaces))
	for _, ns := range namespaces {
		m[ns] = cache.Config{}
	}
	return cache.Options{DefaultNamespaces: m}
}

// Snapshot is every resource in the organizations' namespaces.
type Snapshot struct {
	Runners       []v1alpha1.Runner
	Tasks         []v1alpha1.AgentTask
	Sessions      []v1alpha1.AgentSession
	Subscriptions []v1alpha1.Subscription
}

// Store reads and writes the resources of the organizations' namespaces.
type Store struct {
	client     client.Client
	reader     client.Reader
	informers  cache.Informers
	namespaces []string
	checkWrite func() error
}

// New returns a store that writes with c, loads with reader and watches
// with informers. reader should read the API directly so a new leader sees
// its predecessor's last writes. informers, the manager's cache, must cover
// the namespaces; a store without them can't watch.
func New(c client.Client, reader client.Reader, informers cache.Informers, namespaces []string) *Store {
	return &Store{client: c, reader: reader, informers: informers, namespaces: slices.Clone(namespaces)}
}

// WithWriteCheck returns a store that checks leadership before each API write.
func (s Store) WithWriteCheck(check func() error) *Store {
	s.checkWrite = check
	return &s
}

// Load lists every resource in the namespaces.
func (s *Store) Load(ctx context.Context) (Snapshot, error) {
	var snap Snapshot
	for _, ns := range s.namespaces {
		var runners v1alpha1.RunnerList
		var tasks v1alpha1.AgentTaskList
		var sessions v1alpha1.AgentSessionList
		var subs v1alpha1.SubscriptionList
		for _, l := range []client.ObjectList{&runners, &tasks, &sessions, &subs} {
			if err := s.reader.List(ctx, l, client.InNamespace(ns)); err != nil {
				return Snapshot{}, fmt.Errorf("list %T in %s: %w", l, ns, err)
			}
		}
		snap.Runners = append(snap.Runners, runners.Items...)
		snap.Tasks = append(snap.Tasks, tasks.Items...)
		snap.Sessions = append(snap.Sessions, sessions.Items...)
		snap.Subscriptions = append(snap.Subscriptions, subs.Items...)
	}
	return snap, nil
}

// Get reads obj from the API, like Load.
func (s *Store) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	if err := s.inNamespaces(key.Namespace, key.Name); err != nil {
		return err
	}
	return s.reader.Get(ctx, key, obj)
}

// WatchSubscriptions calls on with every Subscription of the namespaces the
// cache holds, then with each one created, changed or deleted, until stop
// is called. A changed Subscription comes as it is now; a deleted one as it
// was last seen. on runs on the watch's goroutine and owns sub.
func (s *Store) WatchSubscriptions(ctx context.Context, on func(sub *v1alpha1.Subscription, deleted bool)) (stop func(), err error) {
	if s.informers == nil {
		return nil, errors.New("watch subscriptions: the store has no cache")
	}
	inf, err := s.informers.GetInformer(ctx, &v1alpha1.Subscription{})
	if err != nil {
		return nil, fmt.Errorf("watch subscriptions: %w", err)
	}
	pass := func(obj any, deleted bool) {
		if tomb, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
			obj = tomb.Obj
		}
		if sub, ok := obj.(*v1alpha1.Subscription); ok && slices.Contains(s.namespaces, sub.Namespace) {
			on(sub.DeepCopy(), deleted)
		}
	}
	reg, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { pass(obj, false) },
		UpdateFunc: func(_, obj any) { pass(obj, false) },
		DeleteFunc: func(obj any) { pass(obj, true) },
	})
	if err != nil {
		return nil, fmt.Errorf("watch subscriptions: %w", err)
	}
	return func() { _ = inf.RemoveEventHandler(reg) }, nil
}

// Create creates obj with its status: the API drops a new object's status,
// so it is written after the create. obj is updated to what was stored.
func (s *Store) Create(ctx context.Context, obj client.Object) error {
	if err := s.guard(obj); err != nil {
		return err
	}
	want := obj.DeepCopyObject().(client.Object)
	if err := s.client.Create(ctx, obj); err != nil {
		return err
	}
	if !copyStatus(obj, want) {
		return nil
	}
	if err := s.guard(obj); err != nil {
		return err
	}
	return s.client.Status().Update(ctx, obj)
}

// Update writes obj's spec and metadata.
func (s *Store) Update(ctx context.Context, obj client.Object) error {
	if err := s.guard(obj); err != nil {
		return err
	}
	return s.client.Update(ctx, obj)
}

// PatchStatus writes the difference between before's and after's status as
// a merge patch, so a status write never conflicts with a spec write. after
// is updated to what was stored.
func (s *Store) PatchStatus(ctx context.Context, before, after client.Object) error {
	if err := s.guard(after); err != nil {
		return err
	}
	return s.client.Status().Patch(ctx, after, client.MergeFrom(before))
}

// Delete deletes obj. An object that is already gone is no error.
func (s *Store) Delete(ctx context.Context, obj client.Object) error {
	if err := s.guard(obj); err != nil {
		return err
	}
	return client.IgnoreNotFound(s.client.Delete(ctx, obj))
}

// guard checks the object's namespace and the writer's leadership.
func (s *Store) guard(obj client.Object) error {
	if err := s.inNamespaces(obj.GetNamespace(), obj.GetName()); err != nil {
		return err
	}
	if s.checkWrite != nil {
		return s.checkWrite()
	}
	return nil
}

// inNamespaces refuses an object outside the organizations' namespaces.
func (s *Store) inNamespaces(namespace, name string) error {
	if !slices.Contains(s.namespaces, namespace) {
		return apierrors.NewForbidden(v1alpha1.GroupVersion.WithResource("").GroupResource(), name,
			fmt.Errorf("namespace %q is no organization's", namespace))
	}
	return nil
}

// copyStatus copies src's status to dst and reports whether the type has
// one.
func copyStatus(dst, src client.Object) bool {
	switch d := dst.(type) {
	case *v1alpha1.Runner:
		d.Status = *src.(*v1alpha1.Runner).Status.DeepCopy()
	case *v1alpha1.AgentTask:
		d.Status = *src.(*v1alpha1.AgentTask).Status.DeepCopy()
	case *v1alpha1.AgentSession:
		d.Status = *src.(*v1alpha1.AgentSession).Status.DeepCopy()
	case *v1alpha1.Subscription:
		d.Status = *src.(*v1alpha1.Subscription).Status.DeepCopy()
	default:
		return false
	}
	return true
}
