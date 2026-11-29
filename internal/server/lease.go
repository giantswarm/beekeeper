package server

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/utils/clock"

	"github.com/giantswarm/beekeeper/internal/coordinator"
)

var errLeaseExpired = fmt.Errorf("%w: no fresh coordinator Lease renewal", coordinator.ErrUnavailable)

// client-go calls Get, Create and Update serially. HTTP handlers and the
// coordinator also read lastRenew, including while a Lease request is in flight.
type fencedLease struct {
	resourcelock.Interface
	clock         clock.PassiveClock
	renewDeadline time.Duration
	lastRenew     atomic.Pointer[time.Time]
	fetchedHolder string
}

func (l *fencedLease) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	record, raw, err := l.Interface.Get(ctx)
	l.fetchedHolder = ""
	if err == nil {
		l.fetchedHolder = record.HolderIdentity
		if l.fetchedHolder != l.Identity() {
			l.lastRenew.Store(nil)
		}
	}
	return record, raw, err
}

func (l *fencedLease) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	start := l.clock.Now()
	if err := l.Interface.Create(ctx, record); err != nil {
		return err
	}
	l.recordWrite(record.HolderIdentity, start)
	return nil
}

func (l *fencedLease) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	// tryRelease refreshes the Lease but checks the elector's cached holder.
	// Check the holder paired with the resourceVersion used for this update.
	if record.HolderIdentity == "" && l.fetchedHolder != l.Identity() {
		return fmt.Errorf("cannot release Lease held by %q as %q", l.fetchedHolder, l.Identity())
	}
	start := l.clock.Now()
	if err := l.Interface.Update(ctx, record); err != nil {
		return err
	}
	l.recordWrite(record.HolderIdentity, start)
	return nil
}

func (l *fencedLease) recordWrite(holder string, start time.Time) {
	if holder != l.Identity() {
		l.lastRenew.Store(nil)
		return
	}
	// A pause while awaiting a successful response must count toward the
	// deadline, too. The API server may have applied the write before it.
	l.lastRenew.Store(&start)
}

func (l *fencedLease) check() error {
	last := l.lastRenew.Load()
	if last == nil {
		return errLeaseExpired
	}
	now := l.clock.Now()
	// Some systems suspend their monotonic clock during sleep. Count elapsed
	// wall time as well, while retaining the deadline across backward jumps.
	if now.Sub(*last) >= l.renewDeadline || now.Sub(last.Round(0)) >= l.renewDeadline {
		return errLeaseExpired
	}
	return nil
}
