package pace

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
)

const subName = "claude-1"

// now is halfway through the week that resets at weekEnd.
var (
	weekEnd = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	now     = weekEnd.Add(-84 * time.Hour)
)

func sub(weekly, short float64, observedAgo time.Duration) *v1alpha1.Subscription {
	s := &v1alpha1.Subscription{
		ObjectMeta: metav1.ObjectMeta{Name: subName},
		Spec:       v1alpha1.SubscriptionSpec{Provider: "anthropic"},
		Status: v1alpha1.SubscriptionStatus{Reading: &v1alpha1.Reading{
			Usage:          v1alpha1.Usage{Weekly: weekly, ShortWindow: short},
			WeeklyResetsAt: metav1.NewTime(weekEnd),
			ObservedAt:     metav1.NewTime(now.Add(-observedAgo)),
		}},
	}
	return s
}

func reservation(weekly, short float64, at time.Time) v1alpha1.Reservation {
	return v1alpha1.Reservation{Subscription: subName, Weekly: weekly, ShortWindow: short, At: metav1.NewTime(at)}
}

func TestCheck(t *testing.T) {
	cases := []struct {
		name         string
		sub          *v1alpha1.Subscription
		reserved     []v1alpha1.Reservation
		finishesWork bool
		at           time.Time
		fits         bool
		reason       string
		behind       float64
	}{
		{
			name: "unpaced always fits",
			sub:  &v1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "api"}, Spec: v1alpha1.SubscriptionSpec{Unpaced: true}},
			fits: true,
		},
		{
			name:   "no reading is no room",
			sub:    &v1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: subName}},
			reason: "subscription claude-1 has no reading",
		},
		{
			name:   "stale reading is no room",
			sub:    sub(10, 10, 45*time.Minute),
			reason: "subscription claude-1: reading is 45m0s old, older than 30m0s",
		},
		{
			name: "reading exactly at the stale age fits",
			sub:  sub(10, 10, 30*time.Minute),
			fits: true, behind: 40,
		},
		{
			name: "starting at even pace exactly fits",
			sub:  sub(50, 0, time.Minute),
			fits: true, behind: 0,
		},
		{
			name:   "starting just above even pace holds",
			sub:    sub(50.1, 0, time.Minute),
			reason: "subscription claude-1 ahead of pace: 50.1% of the week used at 50% elapsed",
			behind: -0.1,
		},
		{
			name: "starting behind pace fits with how far behind",
			sub:  sub(30, 0, time.Minute),
			fits: true, behind: 20,
		},
		{
			name:         "finishing work runs ahead of pace within its headroom",
			sub:          sub(55, 0, time.Minute),
			finishesWork: true,
			fits:         true, behind: -5,
		},
		{
			name:         "finishing work at the edge of its headroom fits",
			sub:          sub(60, 0, time.Minute),
			finishesWork: true,
			fits:         true, behind: -10,
		},
		{
			name:         "finishing work beyond its headroom holds",
			sub:          sub(61, 0, time.Minute),
			finishesWork: true,
			reason:       "subscription claude-1 ahead of pace by more than its headroom of 10%: 61% of the week used at 50% elapsed",
			behind:       -11,
		},
		{
			name: "short window below its stop fits",
			sub:  sub(10, 89.9, time.Minute),
			fits: true, behind: 40,
		},
		{
			name:   "short window at its stop holds",
			sub:    sub(10, 90, time.Minute),
			reason: "subscription claude-1: short window at 90%, stop at 90%",
			behind: 40,
		},
		{
			name:         "short window holds finishing work too",
			sub:          sub(10, 95, time.Minute),
			finishesWork: true,
			reason:       "subscription claude-1: short window at 95%, stop at 90%",
			behind:       40,
		},
		{
			name:     "a reservation after the reading counts",
			sub:      sub(49.5, 0, time.Minute),
			reserved: []v1alpha1.Reservation{reservation(1, 5, now.Add(-30*time.Second))},
			reason:   "no new headroom on claude-1: 49.5% of the week used and 1% reserved at 50% elapsed",
			behind:   -0.5,
		},
		{
			name:     "a reservation before the reading is in the reading",
			sub:      sub(49.5, 0, time.Minute),
			reserved: []v1alpha1.Reservation{reservation(1, 5, now.Add(-2*time.Minute))},
			fits:     true, behind: 0.5,
		},
		{
			name:     "a reservation at the reading's time is in the reading",
			sub:      sub(49.5, 0, time.Minute),
			reserved: []v1alpha1.Reservation{reservation(1, 5, now.Add(-time.Minute))},
			fits:     true, behind: 0.5,
		},
		{
			name:     "reservations fill the short window",
			sub:      sub(10, 86, time.Minute),
			reserved: []v1alpha1.Reservation{reservation(1, 5, now)},
			reason:   "subscription claude-1: short window at 91% (86% read, 5% reserved), stop at 90%",
			behind:   39,
		},
		{
			name: "the weekly window reset since the reading",
			sub: func() *v1alpha1.Subscription {
				s := sub(95, 10, 0)
				s.Status.Reading.ObservedAt = metav1.NewTime(weekEnd.Add(-10 * time.Minute))
				return s
			}(),
			reserved: []v1alpha1.Reservation{reservation(1, 5, weekEnd.Add(-time.Minute))},
			at:       weekEnd.Add(time.Minute),
			fits:     true, behind: 0.0099,
		},
		{
			name: "the short window reset since the reading",
			sub: func() *v1alpha1.Subscription {
				s := sub(10, 95, 10*time.Minute)
				s.Status.Reading.ShortWindowResetsAt = &metav1.Time{Time: now.Add(-time.Minute)}
				return s
			}(),
			reserved: []v1alpha1.Reservation{reservation(1, 5, now.Add(-5*time.Minute)), reservation(1, 5, now)},
			fits:     true, behind: 38,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			at := c.at
			if at.IsZero() {
				at = now
			}
			got := Check(c.sub, DefaultRules, c.reserved, c.finishesWork, at)
			if got.Fits != c.fits || got.Reason != c.reason {
				t.Errorf("Check() = fits %t, reason %q; want fits %t, reason %q", got.Fits, got.Reason, c.fits, c.reason)
			}
			if d := got.Behind - c.behind; d > 0.01 || d < -0.01 {
				t.Errorf("Behind = %v, want %v", got.Behind, c.behind)
			}
		})
	}
}

func TestRulesFor(t *testing.T) {
	stop, headroom := 80.0, 5.0
	spec := v1alpha1.SubscriptionSpec{
		WeekLength:        &metav1.Duration{Duration: 24 * time.Hour},
		ShortWindowStop:   &stop,
		Headroom:          &headroom,
		StaleAfter:        &metav1.Duration{Duration: time.Hour},
		ReservePerSession: &v1alpha1.Usage{Weekly: 2, ShortWindow: 10},
	}
	got := RulesFor(spec, DefaultRules)
	want := Rules{WeekLength: 24 * time.Hour, ShortWindowStop: 80, Headroom: 5, StaleAfter: time.Hour,
		ReservePerSession: v1alpha1.Usage{Weekly: 2, ShortWindow: 10}}
	if got != want {
		t.Errorf("RulesFor() = %+v, want %+v", got, want)
	}
	if got := RulesFor(v1alpha1.SubscriptionSpec{}, DefaultRules); got != DefaultRules {
		t.Errorf("RulesFor(empty) = %+v, want the defaults", got)
	}
}
