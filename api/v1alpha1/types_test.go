package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

func TestClassRank(t *testing.T) {
	cases := []struct {
		class        TaskClass
		rank         int
		finishesWork bool
	}{
		{ClassIncident, 0, true},
		{ClassRepair, 1, true},
		{ClassContinuing, 2, true},
		{ClassStarting, 3, false},
		{"unknown", 4, false},
	}
	for _, c := range cases {
		t.Run(string(c.class), func(t *testing.T) {
			if got := c.class.Rank(); got != c.rank {
				t.Errorf("Rank() = %d, want %d", got, c.rank)
			}
			if got := c.class.FinishesWork(); got != c.finishesWork {
				t.Errorf("FinishesWork() = %t, want %t", got, c.finishesWork)
			}
			if got, want := c.class.Valid(), c.rank < len(Classes); got != want {
				t.Errorf("Valid() = %t, want %t", got, want)
			}
		})
	}
}

func TestTaskPhase(t *testing.T) {
	cases := []struct {
		phase     TaskPhase
		ended     bool
		holdsSlot bool
	}{
		{TaskQueued, false, false},
		{TaskOffered, false, true},
		{TaskStarted, false, true},
		{TaskRunning, false, true},
		{TaskSucceeded, true, false},
		{TaskFailed, true, false},
		{TaskLost, true, false},
		{TaskCanceled, true, false},
	}
	for _, c := range cases {
		t.Run(string(c.phase), func(t *testing.T) {
			if got := c.phase.Ended(); got != c.ended {
				t.Errorf("Ended() = %t, want %t", got, c.ended)
			}
			if got := c.phase.HoldsSlot(); got != c.holdsSlot {
				t.Errorf("HoldsSlot() = %t, want %t", got, c.holdsSlot)
			}
		})
	}
}

func TestSessionPhaseEnded(t *testing.T) {
	ended := map[SessionPhase]bool{
		SessionStarted:   false,
		SessionRunning:   false,
		SessionSucceeded: true,
		SessionFailed:    true,
		SessionLost:      true,
		SessionCanceled:  true,
	}
	for phase, want := range ended {
		if got := phase.Ended(); got != want {
			t.Errorf("%s.Ended() = %t, want %t", phase, got, want)
		}
	}
}

func TestAddToScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"Runner", "AgentTask", "AgentSession", "Subscription"} {
		for _, k := range []string{kind, kind + "List"} {
			if !scheme.Recognizes(GroupVersion.WithKind(k)) {
				t.Errorf("scheme does not recognize %s", k)
			}
		}
	}
}
