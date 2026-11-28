package store_test

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/store"
)

const (
	ns     = "org-bumblebee"
	laptop = "laptop"
)

func newStore(t *testing.T) (*store.Store, client.Client) {
	t.Helper()
	scheme, err := store.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.Runner{}, &v1alpha1.AgentTask{}, &v1alpha1.AgentSession{}, &v1alpha1.Subscription{}).
		Build()
	return store.New(c, c, []string{ns}), c
}

func TestCreateWritesStatus(t *testing.T) {
	s, c := newStore(t)
	ctx := context.Background()
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Name: "t-1", Namespace: ns},
		Spec:       v1alpha1.AgentTaskSpec{Key: "k", Kind: "implement", Class: v1alpha1.ClassStarting, Subject: "s"},
		Status:     v1alpha1.AgentTaskStatus{Phase: v1alpha1.TaskQueued, Reason: "waiting"},
	}
	if err := s.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	var got v1alpha1.AgentTask
	if err := c.Get(ctx, client.ObjectKeyFromObject(task), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.TaskQueued || got.Status.Reason != "waiting" {
		t.Errorf("status = %+v", got.Status)
	}

	after := got.DeepCopy()
	after.Status.Phase = v1alpha1.TaskOffered
	after.Status.Reason = ""
	after.Status.Runner = laptop
	if err := s.PatchStatus(ctx, &got, after); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(task), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.TaskOffered || got.Status.Reason != "" || got.Status.Runner != laptop {
		t.Errorf("patched status = %+v", got.Status)
	}

	snap, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Tasks) != 1 || snap.Tasks[0].Status.Runner != laptop {
		t.Errorf("snapshot = %+v", snap)
	}

	if err := s.Delete(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, &got); err != nil {
		t.Errorf("deleting a deleted task: %v", err)
	}
}

func TestOtherNamespacesAreRefused(t *testing.T) {
	s, _ := newStore(t)
	sub := &v1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "kube-system"}, Spec: v1alpha1.SubscriptionSpec{Provider: "anthropic"}}
	if err := s.Create(context.Background(), sub); !apierrors.IsForbidden(err) {
		t.Errorf("create in kube-system: %v", err)
	}
	if err := s.Delete(context.Background(), sub); !apierrors.IsForbidden(err) {
		t.Errorf("delete in kube-system: %v", err)
	}
}
