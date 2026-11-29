package coordinator

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/placement"
)

// labelOrganization labels every series with its organization.
const labelOrganization = "organization"

var (
	holdsDesc = prometheus.NewDesc("beekeeper_holds",
		"Queued tasks, by the gate that holds them.", []string{labelOrganization, "gate"}, nil)
	slotsDesc = prometheus.NewDesc("beekeeper_runner_slots",
		"Runner slots, used and total.", []string{labelOrganization, "runner", "state"}, nil)
	tasksDesc = prometheus.NewDesc("beekeeper_tasks",
		"Tasks, by phase.", []string{labelOrganization, "phase"}, nil)
	staleSessionsDesc = prometheus.NewDesc("beekeeper_invariant_sessions_without_fresh_heartbeat",
		"Started or running tasks whose session's heartbeat is older than the lease. Must stay 0.", nil, nil)
	notOfferedDesc = prometheus.NewDesc("beekeeper_invariant_tasks_not_offered_in_time",
		"Queued tasks that placement would offer, but whose offer hasn't reached the runner within the offer-answer lease. Must stay 0.", nil, nil)
)

// gates are placement's gates, so every series exists from the start.
var gates = []placement.Gate{
	placement.GateNoRunner, placement.GateOffline, placement.GateHost, placement.GatePurpose, placement.GateFocus,
	placement.GateCapability, placement.GateHarness, placement.GateDeclined, placement.GateSlot, placement.GatePressure,
	placement.GatePace, placement.GateAffinity,
}

var phases = []v1alpha1.TaskPhase{
	v1alpha1.TaskQueued, v1alpha1.TaskOffered, v1alpha1.TaskStarted, v1alpha1.TaskRunning,
	v1alpha1.TaskSucceeded, v1alpha1.TaskFailed, v1alpha1.TaskLost, v1alpha1.TaskCanceled,
}

// Collector computes the gauges of the live state and the invariants on
// every scrape, from the current leader's coordinator. It reports nothing
// while this process isn't the leader.
type Collector struct {
	current func() *Coordinator
}

// NewCollector collects from the coordinator current returns, or nothing
// when it returns nil.
func NewCollector(current func() *Coordinator) *Collector { return &Collector{current: current} }

// Describe implements prometheus.Collector.
func (*Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{holdsDesc, slotsDesc, tasksDesc, staleSessionsDesc, notOfferedDesc} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (col *Collector) Collect(ch chan<- prometheus.Metric) {
	c := col.current()
	if c == nil {
		return
	}
	if err := c.enter(); err != nil {
		return
	}
	defer c.mu.Unlock()
	now := c.clock.Now()

	type orgGate struct{ org, gate string }
	type orgPhase struct{ org, phase string }
	holds, tasks := map[orgGate]int{}, map[orgPhase]int{}
	for _, o := range c.cfg.Organizations {
		for _, g := range gates {
			holds[orgGate{o.Name, string(g)}] = 0
		}
		for _, p := range phases {
			tasks[orgPhase{o.Name, string(p)}] = 0
		}
	}
	stale := 0
	lease := c.cfg.Leases.Heartbeat.Duration
	for _, t := range c.tasks {
		org := c.organization(t.obj.Namespace)
		tasks[orgPhase{org, string(phaseOf(t.obj))}]++
		switch phaseOf(t.obj) {
		case v1alpha1.TaskQueued:
			if t.gate != "" {
				holds[orgGate{org, string(t.gate)}]++
			}
		case v1alpha1.TaskStarted, v1alpha1.TaskRunning:
			if now.Sub(t.heartbeat) > lease {
				stale++
			}
		}
	}
	for k, n := range holds {
		ch <- prometheus.MustNewConstMetric(holdsDesc, prometheus.GaugeValue, float64(n), k.org, k.gate)
	}
	for k, n := range tasks {
		ch <- prometheus.MustNewConstMetric(tasksDesc, prometheus.GaugeValue, float64(n), k.org, k.phase)
	}
	used := c.usedSlots()
	for k, r := range c.runners {
		org := c.organization(k.namespace)
		ch <- prometheus.MustNewConstMetric(slotsDesc, prometheus.GaugeValue, float64(used[k]), org, k.name, "used")
		ch <- prometheus.MustNewConstMetric(slotsDesc, prometheus.GaugeValue, float64(r.obj.Spec.Slots), org, k.name, "total")
	}
	ch <- prometheus.MustNewConstMetric(staleSessionsDesc, prometheus.GaugeValue, float64(stale))
	ch <- prometheus.MustNewConstMetric(notOfferedDesc, prometheus.GaugeValue, float64(c.notOfferedInTime()))
}

// notOfferedInTime counts the queued tasks placement would offer now, and
// would have for longer than the offer-answer lease, as seen by successive
// scrapes. The coordinator offers on every input change and timer, so a
// task here means an input or instant it missed.
func (c *Coordinator) notOfferedInTime() int {
	now := c.clock.Now()
	d := placement.Place(c.input(now), c.policy)
	seen := map[key]bool{}
	n := 0
	for _, o := range d.Offers {
		k := key{o.Namespace, o.Task}
		seen[k] = true
		since, ok := c.offerable[k]
		if !ok {
			c.offerable[k] = now
			continue
		}
		if now.Sub(since) > c.cfg.Leases.OfferAnswer.Duration {
			n++
		}
	}
	for k := range c.offerable {
		if !seen[k] {
			delete(c.offerable, k)
		}
	}
	return n
}
