package server

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/config"
	"github.com/giantswarm/beekeeper/internal/store"
)

func testFencedLease(id string, leases *kubefake.Clientset, clk clock.PassiveClock) *fencedLease {
	return &fencedLease{
		Interface:     replicaLock(id, config.LeaderElection{Namespace: "election", Name: "test"}, leases),
		clock:         clk,
		renewDeadline: 10 * time.Second,
	}
}

func TestLeaseRenewDeadline(t *testing.T) {
	ctx := t.Context()
	clk := clocktesting.NewFakeClock(time.Now())
	leases := kubefake.NewSimpleClientset()
	lease := testFencedLease("first", leases, clk)
	record := resourcelock.LeaderElectionRecord{HolderIdentity: lease.Identity()}
	if lease.check() == nil {
		t.Fatal("coordinating before acquisition")
	}
	if err := lease.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	clk.Step(lease.renewDeadline - time.Nanosecond)
	if err := lease.check(); err != nil {
		t.Fatalf("fenced before the deadline: %v", err)
	}
	if _, _, err := lease.Get(ctx); err != nil {
		t.Fatal(err)
	}
	failRenewal := true
	leases.PrependReactor("update", "leases", func(kubetesting.Action) (bool, runtime.Object, error) {
		if failRenewal {
			return true, nil, errors.New("renewal unavailable")
		}
		return false, nil, nil
	})
	if err := lease.Update(ctx, record); err == nil {
		t.Fatal("expected renewal to fail")
	}
	clk.Step(time.Nanosecond)
	if lease.check() == nil {
		t.Fatal("a read or failed renewal extended the deadline")
	}
	failRenewal = false
	if err := lease.Update(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := lease.check(); err != nil {
		t.Fatalf("still fenced after renewal: %v", err)
	}
	// A successful response delivered after a stall is already stale.
	leases.PrependReactor("update", "leases", func(kubetesting.Action) (bool, runtime.Object, error) {
		clk.Step(lease.renewDeadline)
		return false, nil, nil
	})
	if err := lease.Update(ctx, record); err != nil {
		t.Fatal(err)
	}
	if lease.check() == nil {
		t.Fatal("a delayed response extended the deadline")
	}
}

func TestStaleLeaseRelease(t *testing.T) {
	ctx := t.Context()
	leases := kubefake.NewSimpleClientset()
	old := testFencedLease("first", leases, clock.RealClock{})
	if err := old.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: old.Identity()}); err != nil {
		t.Fatal(err)
	}
	next := testFencedLease("second", leases, clock.RealClock{})
	if _, _, err := next.Get(ctx); err != nil {
		t.Fatal(err)
	}
	if err := next.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: next.Identity()}); err != nil {
		t.Fatal(err)
	}
	// tryRelease fetches the successor's resourceVersion, then tries to
	// release based on the elector's memory of holding the Lease.
	if _, _, err := old.Get(ctx); err != nil {
		t.Fatal(err)
	}
	leases.ClearActions()
	if err := old.Update(ctx, resourcelock.LeaderElectionRecord{}); err == nil || len(leases.Actions()) != 0 {
		t.Fatalf("stale release: error %v, client actions %v", err, leases.Actions())
	}
	record, _, err := next.Get(ctx)
	if err != nil || record.HolderIdentity != next.Identity() {
		t.Fatalf("successor's Lease after stale release: %v, %v", record, err)
	}
}

func TestLeaseExpiresDuringCreate(t *testing.T) {
	ctx := t.Context()
	clk := clocktesting.NewFakeClock(time.Now())
	lease := testFencedLease("first", kubefake.NewSimpleClientset(), clk)
	if err := lease.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: lease.Identity()}); err != nil {
		t.Fatal(err)
	}
	scheme, err := store.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	resources := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.Runner{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				// The API server drops status on create.
				obj.(*v1alpha1.Runner).Status = v1alpha1.RunnerStatus{}
				err := c.Create(ctx, obj, opts...)
				clk.Step(lease.renewDeadline)
				return err
			},
		}).Build()
	s := store.New(resources, resources, nil, []string{"example"}).WithWriteCheck(lease.check)
	r := &v1alpha1.Runner{ObjectMeta: metav1.ObjectMeta{Name: "runner", Namespace: "example"}}
	r.Status.Connected = true
	if err := s.Create(ctx, r); !errors.Is(err, errLeaseExpired) {
		t.Fatalf("expected the status update after create to be fenced, got %v", err)
	}
	var stored v1alpha1.Runner
	if err := resources.Get(ctx, client.ObjectKeyFromObject(r), &stored); err != nil || stored.Status.Connected {
		t.Fatalf("expected the new runner with empty status: %+v, %v", stored.Status, err)
	}
}
