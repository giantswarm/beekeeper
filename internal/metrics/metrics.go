// Package metrics holds Beekeeper's Prometheus counters and histograms. The
// gauges of live state, and the invariants, are computed on every scrape by
// the coordinator's collector.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

// The outcomes of an offer.
const (
	OfferOffered    = "offered"
	OfferAccepted   = "accepted"
	OfferDeclined   = "declined"
	OfferUnanswered = "unanswered"
	OfferWithdrawn  = "withdrawn"
)

// Metrics are Beekeeper's counters and histograms.
type Metrics struct {
	// Offers counts offers by organization and outcome.
	Offers *prometheus.CounterVec
	// Refusals counts refused calls by endpoint or tool, and reason.
	Refusals *prometheus.CounterVec
	// TimeToPlace is the time from a task's queueing to its offer.
	TimeToPlace prometheus.Histogram
}

// New registers Beekeeper's metrics with reg.
func New(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		Offers: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "beekeeper_offers_total",
			Help: "Offers of agent tasks to runners, by outcome: offered, accepted, declined, unanswered or withdrawn.",
		}, []string{"organization", "outcome"}),
		Refusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "beekeeper_refusals_total",
			Help: "Refused calls, by endpoint or tool and reason.",
		}, []string{"endpoint", "reason"}),
		TimeToPlace: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "beekeeper_time_to_place_seconds",
			Help:    "Time from a task's queueing to its offer.",
			Buckets: prometheus.ExponentialBuckets(0.1, 4, 10),
		}),
	}
	reg.MustRegister(m.Offers, m.Refusals, m.TimeToPlace)
	return m
}
