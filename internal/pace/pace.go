// Package pace decides whether a session may start on a subscription now.
//
// A subscription is a provider account. Its use comes from the newest reading
// a runner took through the provider's CLI, plus the headroom reserved for
// sessions started since that reading. A session starts only while:
//
//   - the reading is no older than the subscription's stale age;
//   - its weekly use is at or below even pace, the elapsed share of the week
//     (50% halfway through). Work that finishes something already started
//     may run ahead of even pace by the subscription's headroom;
//   - its short window, such as the five-hour one, is below its stop
//     threshold.
//
// Check is a pure function: the caller passes the clock.
package pace

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
)

// Rules are a subscription's pace rules.
type Rules struct {
	// WeekLength is the length of the weekly window.
	WeekLength time.Duration
	// ShortWindowStop is the short window's use, in percent, at which no
	// session starts.
	ShortWindowStop float64
	// Headroom is how far, in percent of the week, work that finishes
	// something already started may run ahead of even pace.
	Headroom float64
	// StaleAfter is the age at which a reading counts as no room.
	StaleAfter time.Duration
	// ReservePerSession is the headroom held for a session between its start
	// and the next reading.
	ReservePerSession v1alpha1.Usage
}

// DefaultRules are the rules for a subscription that sets none.
var DefaultRules = Rules{
	WeekLength:        7 * 24 * time.Hour,
	ShortWindowStop:   90,
	Headroom:          10,
	StaleAfter:        30 * time.Minute,
	ReservePerSession: v1alpha1.Usage{Weekly: 1, ShortWindow: 5},
}

// RulesFor returns a subscription's rules: its own where it sets them, and
// defaults for the rest.
func RulesFor(spec v1alpha1.SubscriptionSpec, defaults Rules) Rules {
	r := defaults
	if spec.WeekLength != nil && spec.WeekLength.Duration > 0 {
		r.WeekLength = spec.WeekLength.Duration
	}
	if spec.ShortWindowStop != nil {
		r.ShortWindowStop = *spec.ShortWindowStop
	}
	if spec.Headroom != nil {
		r.Headroom = *spec.Headroom
	}
	if spec.StaleAfter != nil && spec.StaleAfter.Duration > 0 {
		r.StaleAfter = spec.StaleAfter.Duration
	}
	if spec.ReservePerSession != nil {
		r.ReservePerSession = *spec.ReservePerSession
	}
	return r
}

// Verdict is whether a session may start on a subscription.
type Verdict struct {
	// Fits is true when a session may start.
	Fits bool
	// Reason says, when it doesn't fit, why, with its numbers.
	Reason string
	// Behind is how far, in percent of the week, the subscription's use is
	// behind even pace. Among the subscriptions that fit, the one furthest
	// behind goes first. It is 0 for an unpaced subscription.
	Behind float64
	// Unpaced is true for a subscription without a weekly budget.
	Unpaced bool
}

// Check decides whether a session may start on sub at now. reserved are the
// reservations held on sub by sessions that started or were offered; those
// older than the reading are included in it and don't count again.
// finishesWork is true for incident, repair and continuing tasks.
func Check(sub *v1alpha1.Subscription, rules Rules, reserved []v1alpha1.Reservation, finishesWork bool, now time.Time) Verdict {
	name := sub.Name
	if sub.Spec.Unpaced {
		return Verdict{Fits: true, Unpaced: true}
	}
	reading := sub.Status.Reading
	if reading == nil {
		return Verdict{Reason: fmt.Sprintf("subscription %s has no reading", name)}
	}
	if age := now.Sub(reading.ObservedAt.Time); age > rules.StaleAfter {
		return Verdict{Reason: fmt.Sprintf("subscription %s: reading is %s old, older than %s",
			name, age.Round(time.Second), rules.StaleAfter)}
	}

	weekStart, weekly := windowStart(reading.WeeklyResetsAt.Time, rules.WeekLength, now), reading.Weekly
	if !weekStart.Before(reading.WeeklyResetsAt.Time) {
		// The reading is from an earlier week: nothing of it counts now.
		weekly = 0
	}
	short, shortStart := reading.ShortWindow, time.Time{}
	if r := reading.ShortWindowResetsAt; r != nil && !now.Before(r.Time) {
		// The short window started again since the reading.
		short, shortStart = 0, r.Time
	}
	var reservedWeekly, reservedShort float64
	for _, res := range reserved {
		if !res.At.After(reading.ObservedAt.Time) {
			continue
		}
		if !res.At.Time.Before(weekStart) {
			reservedWeekly += res.Weekly
		}
		if !res.At.Time.Before(shortStart) {
			reservedShort += res.ShortWindow
		}
	}

	even := 100 * float64(now.Sub(weekStart)) / float64(rules.WeekLength)
	even = min(max(even, 0), 100)
	used := weekly + reservedWeekly
	shortUsed := short + reservedShort
	behind := even - used

	if shortUsed >= rules.ShortWindowStop {
		return Verdict{Behind: behind, Reason: fmt.Sprintf("subscription %s: short window at %s, stop at %s",
			name, percent(shortUsed, short, reservedShort), pct(rules.ShortWindowStop))}
	}
	limit, ahead := even, "ahead of pace"
	if finishesWork {
		limit, ahead = even+rules.Headroom, fmt.Sprintf("ahead of pace by more than its headroom of %s", pct(rules.Headroom))
	}
	if used > limit {
		if weekly <= limit {
			return Verdict{Behind: behind, Reason: fmt.Sprintf("no new headroom on %s: %s of the week used and %s reserved at %s elapsed",
				name, pct(weekly), pct(reservedWeekly), pct(even))}
		}
		return Verdict{Behind: behind, Reason: fmt.Sprintf("subscription %s %s: %s of the week used at %s elapsed",
			name, ahead, pct(used), pct(even))}
	}
	return Verdict{Fits: true, Behind: behind}
}

// windowStart returns the start of the weekly window that holds now, given
// when the reading's window resets.
func windowStart(resetsAt time.Time, length time.Duration, now time.Time) time.Time {
	start := resetsAt.Add(-length)
	for !now.Before(start.Add(length)) {
		start = start.Add(length)
	}
	return start
}

func percent(total, read, reserved float64) string {
	if reserved == 0 {
		return pct(total)
	}
	return fmt.Sprintf("%s (%s read, %s reserved)", pct(total), pct(read), pct(reserved))
}

// pct formats a percentage with at most one decimal.
func pct(v float64) string {
	return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64) + "%"
}
