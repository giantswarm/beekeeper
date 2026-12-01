// Package placement decides which queued agent task goes to which runner.
//
// Place is a pure function: it takes every input as a value, the clock
// included, does no I/O, and returns its decisions. Beekeeper runs it whenever
// an input changes, and Capacity answers a queue's gate with the same rules.
//
// The rules:
//
//   - Order: class (incident, repair, continuing, starting), then the task's
//     priority (lower first, unset last), then age (older first).
//   - Matching: a runner of the task's organization that is connected, whose
//     host may still work, whose purposes take the task's kind, whose focus
//     matches the task's fields, that has the task's required capabilities
//     and a harness for it, that hasn't just declined it, that has a free
//     slot, whose pressure is within bounds, and one of whose subscriptions
//     is on pace for the task's class.
//   - Affinity: a task prefers its preferred runner, and a continuing task
//     without one the runner of its subject's last session. While that
//     runner is held only by something that passes (a full slot, pressure,
//     pace, a reconnect), the task waits for it up to the affinity wait; then
//     any matching runner takes it.
//   - Choice: among the runners and subscriptions that fit, preferred
//     capabilities first, then the preferred provider (and the provider to
//     avoid last), then paced subscriptions before unpaced ones, then the
//     subscription furthest behind its pace, then the runner with the most
//     free slots.
//   - A task that waits gets the reason of the runners that came closest,
//     naming the gate with its numbers, such as `no free slot with docker:
//     laptop-a 2/2`.
package placement

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/focus"
	"github.com/giantswarm/beekeeper/internal/pace"
)

// Gate names the check that holds a task. It labels metrics.
type Gate string

// The gates, in the order a runner is checked.
const (
	GateNoRunner   Gate = "no_runner"
	GateOffline    Gate = "offline"
	GateHost       Gate = "host"
	GatePurpose    Gate = "purpose"
	GateFocus      Gate = "focus"
	GateCapability Gate = "capability"
	GateHarness    Gate = "harness"
	GateDeclined   Gate = "declined"
	GateSlot       Gate = "slot"
	GatePressure   Gate = "pressure"
	GatePace       Gate = "pace"
	GateAffinity   Gate = "affinity"
)

// stages lists the per-runner gates in the order they are checked. A runner
// that fails a later gate came closer to taking the task.
var stages = []Gate{GateOffline, GateHost, GatePurpose, GateFocus, GateCapability, GateHarness, GateDeclined, GateSlot, GatePressure, GatePace}

// Limits are the default pressure bounds for runners that set none.
type Limits struct {
	MaxLoad            float64
	MinFreeMemory      resource.Quantity
	MinFreeDisk        resource.Quantity
	MinGitHubRemaining int32
}

// Policy holds placement's configuration.
type Policy struct {
	// AffinityWait is how long a task waits for its preferred runner.
	AffinityWait time.Duration
	// DeclineBackoff is how long a runner that declined a task isn't offered
	// it again.
	DeclineBackoff time.Duration
	// Limits are the default pressure bounds.
	Limits Limits
	// Pace are the default pace rules.
	Pace pace.Rules
}

// DefaultPolicy is placement's default configuration.
var DefaultPolicy = Policy{
	AffinityWait:   5 * time.Minute,
	DeclineBackoff: 10 * time.Minute,
	Limits: Limits{
		MaxLoad:            0.9,
		MinFreeMemory:      resource.MustParse("2Gi"),
		MinFreeDisk:        resource.MustParse("10Gi"),
		MinGitHubRemaining: 500,
	},
	Pace: pace.DefaultRules,
}

// Input is everything placement decides on.
type Input struct {
	// Now is the clock.
	Now time.Time
	// Tasks are the tasks to place and those that hold slots or
	// reservations. Only queued ones are placed.
	Tasks []v1alpha1.AgentTask
	// Runners are the registered runners, with their live status.
	Runners []v1alpha1.Runner
	// Sessions are recent sessions, for each subject's last runner.
	Sessions []v1alpha1.AgentSession
	// Subscriptions are the subscriptions with their newest readings.
	Subscriptions []v1alpha1.Subscription
}

// Offer places a task on a runner.
type Offer struct {
	Namespace    string
	Task         string
	Runner       string
	Harness      string
	Subscription string
	Provider     string
	// Reservation is the headroom to hold on the subscription, unset for an
	// unpaced one.
	Reservation *v1alpha1.Reservation
}

// Hold keeps a task queued.
type Hold struct {
	Namespace string
	Task      string
	Gate      Gate
	Reason    string
}

// Expiry fails a task that wasn't started by its deadline.
type Expiry struct {
	Namespace string
	Task      string
	Reason    string
}

// Decisions are what Place decided, each queued task once.
type Decisions struct {
	Offers  []Offer
	Holds   []Hold
	Expired []Expiry
}

type key struct{ namespace, name string }

type state struct {
	in       Input
	policy   Policy
	runners  map[string][]*v1alpha1.Runner // by namespace
	used     map[key]int32                 // slots in use, by runner
	reserved map[key][]v1alpha1.Reservation
	subs     map[key]*v1alpha1.Subscription
	last     map[key]string // the runner of each subject's last session
}

// Place decides, for every queued task in order, whether it is offered to a
// runner, waits, or has passed its deadline.
func Place(in Input, policy Policy) Decisions {
	s := newState(in, policy)
	var d Decisions
	for _, t := range queued(in.Tasks) {
		if dl := t.Spec.Deadline; dl != nil && !in.Now.Before(dl.Time) {
			d.Expired = append(d.Expired, Expiry{Namespace: t.Namespace, Task: t.Name,
				Reason: "not started by its deadline " + dl.UTC().Format(time.RFC3339)})
			continue
		}
		offer, hold := s.place(t)
		if offer != nil {
			s.commit(*offer)
			d.Offers = append(d.Offers, *offer)
		} else {
			d.Holds = append(d.Holds, *hold)
		}
	}
	return d
}

func newState(in Input, policy Policy) *state {
	s := &state{
		in:       in,
		policy:   policy,
		runners:  map[string][]*v1alpha1.Runner{},
		used:     map[key]int32{},
		reserved: map[key][]v1alpha1.Reservation{},
		subs:     map[key]*v1alpha1.Subscription{},
		last:     map[key]string{},
	}
	for i := range in.Runners {
		r := &in.Runners[i]
		s.runners[r.Namespace] = append(s.runners[r.Namespace], r)
	}
	for ns := range s.runners {
		slices.SortFunc(s.runners[ns], func(a, b *v1alpha1.Runner) int { return cmp.Compare(a.Name, b.Name) })
	}
	for i := range in.Subscriptions {
		sub := &in.Subscriptions[i]
		s.subs[key{sub.Namespace, sub.Name}] = sub
	}
	for _, t := range in.Tasks {
		if t.Status.Phase.HoldsSlot() && t.Status.Runner != "" {
			s.used[key{t.Namespace, t.Status.Runner}]++
		}
		if res := t.Status.Reservation; res != nil {
			k := key{t.Namespace, res.Subscription}
			s.reserved[k] = append(s.reserved[k], *res)
		}
	}
	lastAt := map[key]time.Time{}
	for _, sess := range in.Sessions {
		at := sess.CreationTimestamp.Time
		if sess.Status.StartedAt != nil {
			at = sess.Status.StartedAt.Time
		}
		k := key{sess.Namespace, sess.Spec.Subject}
		if prev, ok := lastAt[k]; !ok || at.After(prev) {
			lastAt[k], s.last[k] = at, sess.Spec.Runner
		}
	}
	return s
}

// queued returns the tasks waiting for placement, in placement order.
func queued(tasks []v1alpha1.AgentTask) []v1alpha1.AgentTask {
	var q []v1alpha1.AgentTask
	for _, t := range tasks {
		if t.Status.Phase == "" || t.Status.Phase == v1alpha1.TaskQueued {
			q = append(q, t)
		}
	}
	slices.SortStableFunc(q, func(a, b v1alpha1.AgentTask) int {
		if c := cmp.Compare(a.Spec.Class.Rank(), b.Spec.Class.Rank()); c != 0 {
			return c
		}
		if c := comparePriority(a.Spec.Priority, b.Spec.Priority); c != 0 {
			return c
		}
		if c := compareTime(queuedAt(a), queuedAt(b)); c != 0 {
			return c
		}
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return q
}

func comparePriority(a, b *int32) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return cmp.Compare(*a, *b)
}

func compareTime(a, b time.Time) int {
	switch {
	case a.IsZero() && b.IsZero():
		return 0
	case a.IsZero():
		return 1
	case b.IsZero():
		return -1
	}
	return a.Compare(b)
}

func queuedAt(t v1alpha1.AgentTask) time.Time {
	if t.Status.QueuedAt != nil {
		return t.Status.QueuedAt.Time
	}
	return t.CreationTimestamp.Time
}

// candidate is a runner and one of its subscriptions that could take a task.
type candidate struct {
	runner  *v1alpha1.Runner
	harness v1alpha1.Harness
	sub     *v1alpha1.Subscription
	verdict pace.Verdict
	free    int32
}

// miss is why a runner can't take a task: the gate it failed and the detail.
type miss struct {
	runner *v1alpha1.Runner
	stage  int
	detail string
	pace   []string
}

func (s *state) place(t v1alpha1.AgentTask) (*Offer, *Hold) {
	hold := func(g Gate, reason string) (*Offer, *Hold) {
		return nil, &Hold{Namespace: t.Namespace, Task: t.Name, Gate: g, Reason: reason}
	}
	runners := s.runners[t.Namespace]
	if len(runners) == 0 {
		return hold(GateNoRunner, "no runner is registered")
	}
	var all []candidate
	var misses []miss
	byRunner := map[string][]candidate{}
	missOf := map[string]miss{}
	for _, r := range runners {
		cands, m := s.evaluate(t, r)
		if len(cands) > 0 {
			all = append(all, cands...)
			byRunner[r.Name] = cands
			continue
		}
		misses = append(misses, m)
		missOf[r.Name] = m
	}

	if preferred, why := s.preferredRunner(t); preferred != "" {
		if cands := byRunner[preferred]; len(cands) > 0 {
			return s.offer(t, best(t, cands)), nil
		}
		if m, ok := missOf[preferred]; ok && transient(m.stage) {
			if wait := s.policy.AffinityWait - s.in.Now.Sub(queuedAt(t)); wait > 0 {
				return hold(GateAffinity, fmt.Sprintf("waiting up to %s for runner %s, %s: %s",
					wait.Round(time.Second), preferred, why, m.own()))
			}
		}
	}
	if len(all) > 0 {
		return s.offer(t, best(t, all)), nil
	}
	furthest := 0
	for _, m := range misses {
		furthest = max(furthest, m.stage)
	}
	var closest []miss
	for _, m := range misses {
		if m.stage == furthest {
			closest = append(closest, m)
		}
	}
	return hold(stages[furthest], describe(t, closest))
}

// preferredRunner returns the runner a task prefers and why.
func (s *state) preferredRunner(t v1alpha1.AgentTask) (string, string) {
	if r := t.Spec.Prefer.Runner; r != "" {
		return r, "the task's preferred runner"
	}
	if t.Spec.Class == v1alpha1.ClassContinuing {
		if r := s.last[key{t.Namespace, t.Spec.Subject}]; r != "" {
			return r, "the runner of the subject's last session"
		}
	}
	return "", ""
}

// transient reports whether a runner held at this stage may take the task
// soon without anyone changing its registration.
func transient(stage int) bool {
	switch stages[stage] {
	case GateOffline, GateSlot, GatePressure, GatePace:
		return true
	}
	return false
}

// evaluate checks a runner against a task. It returns the runner's
// subscriptions that fit, or why none does.
func (s *state) evaluate(t v1alpha1.AgentTask, r *v1alpha1.Runner) ([]candidate, miss) {
	fail := func(g Gate, detail string) ([]candidate, miss) {
		return nil, miss{runner: r, stage: slices.Index(stages, g), detail: detail}
	}
	if !r.Status.Connected {
		return fail(GateOffline, "not connected")
	}
	if ha := r.Status.HostAccess; ha != nil && !ha.Allowed {
		return fail(GateHost, ha.Reason)
	}
	if r.Spec.Kind == v1alpha1.RunnerResponder && t.Spec.Class != v1alpha1.ClassIncident {
		return fail(GatePurpose, "takes incidents only")
	}
	if len(r.Spec.Purposes) > 0 && !slices.Contains(r.Spec.Purposes, t.Spec.Kind) {
		return fail(GatePurpose, "takes "+strings.Join(r.Spec.Purposes, ", "))
	}
	f, err := focus.Parse(r.Spec.Focus)
	if err != nil {
		return fail(GateFocus, err.Error())
	}
	if !f.Match(t.Spec.Fields) {
		return fail(GateFocus, "focus "+f.String())
	}
	if missing := missingCapabilities(r, t.Spec.Requires.Capabilities); len(missing) > 0 {
		return fail(GateCapability, "lacks "+strings.Join(missing, ", "))
	}
	var harnesses []v1alpha1.Harness
	for _, h := range r.Spec.Harnesses {
		if want := t.Spec.Requires.Harness; want != "" && h.Name != want {
			continue
		}
		if s.subs[key{r.Namespace, h.Subscription}] != nil {
			harnesses = append(harnesses, h)
		}
	}
	if len(harnesses) == 0 {
		return fail(GateHarness, "no harness")
	}
	for _, dec := range t.Status.Declines {
		if dec.Runner == r.Name && s.in.Now.Sub(dec.At.Time) < s.policy.DeclineBackoff {
			return fail(GateDeclined, dec.Reason)
		}
	}
	used := s.used[key{r.Namespace, r.Name}]
	free := r.Spec.Slots - used
	if free <= 0 {
		return fail(GateSlot, fmt.Sprintf("%d/%d", used, r.Spec.Slots))
	}
	if detail := s.pressure(r); detail != "" {
		return fail(GatePressure, detail)
	}
	var cands []candidate
	var paceReasons []string
	for _, h := range harnesses {
		sub := s.subs[key{r.Namespace, h.Subscription}]
		v := pace.Check(sub, pace.RulesFor(sub.Spec, s.policy.Pace), s.reserved[key{r.Namespace, sub.Name}], t.Spec.Class.FinishesWork(), s.in.Now)
		if v.Fits {
			cands = append(cands, candidate{runner: r, harness: h, sub: sub, verdict: v, free: free})
		} else if !slices.Contains(paceReasons, v.Reason) {
			paceReasons = append(paceReasons, v.Reason)
		}
	}
	if len(cands) == 0 {
		_, m := fail(GatePace, strings.Join(paceReasons, "; "))
		m.pace = paceReasons
		return nil, m
	}
	return cands, miss{}
}

func missingCapabilities(r *v1alpha1.Runner, required []string) []string {
	var missing []string
	for _, c := range required {
		if !slices.Contains(r.Spec.Capabilities, c) {
			missing = append(missing, c)
		}
	}
	return missing
}

// pressure returns why a runner's pressure is out of bounds, or "".
func (s *state) pressure(r *v1alpha1.Runner) string {
	p := r.Status.Pressure
	if p == nil {
		return "has not reported its pressure"
	}
	if p.Busy {
		return "busy, set by its host"
	}
	l, def := r.Spec.Limits, s.policy.Limits
	maxLoad := def.MaxLoad
	if l.MaxLoad != nil {
		maxLoad = *l.MaxLoad
	}
	if p.Load > maxLoad {
		return fmt.Sprintf("load %.2f per CPU above %.2f", p.Load, maxLoad)
	}
	if detail := below("free memory", p.FreeMemory, l.MinFreeMemory, def.MinFreeMemory); detail != "" {
		return detail
	}
	if detail := below("free disk", p.FreeDisk, l.MinFreeDisk, def.MinFreeDisk); detail != "" {
		return detail
	}
	minGitHub := def.MinGitHubRemaining
	if l.MinGitHubRemaining != nil {
		minGitHub = *l.MinGitHubRemaining
	}
	if g := p.GitHubRemaining; g != nil && *g < minGitHub {
		return fmt.Sprintf("host's GitHub budget %d below %d", *g, minGitHub)
	}
	return ""
}

func below(what string, have, limit *resource.Quantity, def resource.Quantity) string {
	if limit != nil {
		def = *limit
	}
	if have != nil && have.Cmp(def) < 0 {
		return fmt.Sprintf("%s %s below %s", what, bytes(*have), bytes(def))
	}
	return ""
}

// bytes formats a quantity in GiB, or MiB below one GiB.
func bytes(q resource.Quantity) string {
	const mib, gib = 1 << 20, 1 << 30
	v := q.Value()
	if v < gib {
		return fmt.Sprintf("%d MiB", v/mib)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(v)/gib), ".0") + " GiB"
}

// best picks the candidate that goes first.
func best(t v1alpha1.AgentTask, cands []candidate) candidate {
	return slices.MinFunc(cands, func(a, b candidate) int {
		return cmp.Or(
			-cmp.Compare(preferredCapabilities(t, a.runner), preferredCapabilities(t, b.runner)),
			cmp.Compare(providerRank(t, a.sub.Spec.Provider), providerRank(t, b.sub.Spec.Provider)),
			compareBool(a.verdict.Unpaced, b.verdict.Unpaced),
			-cmp.Compare(a.verdict.Behind, b.verdict.Behind),
			-cmp.Compare(a.free, b.free),
			cmp.Compare(a.runner.Name, b.runner.Name),
			cmp.Compare(a.harness.Name, b.harness.Name),
		)
	})
}

func preferredCapabilities(t v1alpha1.AgentTask, r *v1alpha1.Runner) int {
	n := 0
	for _, c := range t.Spec.Prefer.Capabilities {
		if slices.Contains(r.Spec.Capabilities, c) {
			n++
		}
	}
	return n
}

// providerRank is 0 for the preferred provider, 2 for the one to avoid and 1
// for every other.
func providerRank(t v1alpha1.AgentTask, provider string) int {
	switch {
	case t.Spec.Prefer.Provider != "" && provider == t.Spec.Prefer.Provider:
		return 0
	case t.Spec.Prefer.ProviderOtherThan != "" && provider == t.Spec.Prefer.ProviderOtherThan:
		return 2
	}
	return 1
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

func (s *state) offer(t v1alpha1.AgentTask, c candidate) *Offer {
	o := &Offer{
		Namespace:    t.Namespace,
		Task:         t.Name,
		Runner:       c.runner.Name,
		Harness:      c.harness.Name,
		Subscription: c.sub.Name,
		Provider:     c.sub.Spec.Provider,
	}
	if !c.sub.Spec.Unpaced {
		reserve := pace.RulesFor(c.sub.Spec, s.policy.Pace).ReservePerSession
		o.Reservation = &v1alpha1.Reservation{
			Subscription: c.sub.Name,
			Weekly:       reserve.Weekly,
			ShortWindow:  reserve.ShortWindow,
		}
		o.Reservation.At.Time = s.in.Now
	}
	return o
}

// commit counts an offer's slot and reservation for the tasks after it.
func (s *state) commit(o Offer) {
	s.used[key{o.Namespace, o.Runner}]++
	if o.Reservation != nil {
		k := key{o.Namespace, o.Subscription}
		s.reserved[k] = append(s.reserved[k], *o.Reservation)
	}
}

// own says why the runner can't take the task, in its own words.
func (m miss) own() string {
	if stages[m.stage] == GateSlot {
		return "no free slot (" + m.detail + ")"
	}
	return m.detail
}

// describe says why the runners that came closest can't take a task.
func describe(t v1alpha1.AgentTask, misses []miss) string {
	gate := stages[misses[0].stage]
	each := func(sep string, f func(m miss) string) string {
		parts := make([]string, 0, len(misses))
		for _, m := range misses {
			parts = append(parts, f(m))
		}
		return strings.Join(parts, sep)
	}
	detail := func(m miss) string { return m.runner.Name + ": " + m.detail }
	switch gate {
	case GateOffline:
		if len(misses) == 1 {
			return "runner " + misses[0].runner.Name + " is not connected"
		}
		return "no runner is connected"
	case GateHost:
		return "no runner's host may take work: " + each("; ", detail)
	case GatePurpose:
		return fmt.Sprintf("no runner takes %s %s tasks", t.Spec.Class, t.Spec.Kind)
	case GateFocus:
		return "no runner's focus matches " + fields(t.Spec.Fields)
	case GateCapability:
		return "no runner" + withFocus(misses) + " has " + strings.Join(t.Spec.Requires.Capabilities, " and ")
	case GateHarness:
		if h := t.Spec.Requires.Harness; h != "" {
			return "no runner" + withFocus(misses) + " has harness " + h
		}
		return "no runner" + withFocus(misses) + " has a harness with a subscription"
	case GateDeclined:
		return "every matching runner declined: " + each("; ", detail)
	case GateSlot:
		slots := each(", ", func(m miss) string { return m.runner.Name + " " + m.detail })
		if caps := t.Spec.Requires.Capabilities; len(caps) > 0 {
			return "no free slot with " + strings.Join(caps, " and ") + ": " + slots
		}
		return "no runner" + withFocus(misses) + " has a free slot: " + slots
	case GatePressure:
		return "no matching runner is within its pressure bounds: " + each("; ", detail)
	case GatePace:
		var reasons []string
		for _, m := range misses {
			for _, r := range m.pace {
				if !slices.Contains(reasons, r) {
					reasons = append(reasons, r)
				}
			}
		}
		return strings.Join(reasons, "; ")
	}
	return string(gate)
}

// withFocus names the focus of the runners, if any has one.
func withFocus(misses []miss) string {
	var focuses []string
	for _, m := range misses {
		if f := strings.TrimSpace(m.runner.Spec.Focus); f != "" && !slices.Contains(focuses, f) {
			focuses = append(focuses, f)
		}
	}
	if len(focuses) == 0 {
		return ""
	}
	return " with focus " + strings.Join(focuses, " or ")
}

// fields formats a task's fields as qualifiers, sorted by field.
func fields(f map[string][]string) string {
	if len(f) == 0 {
		return "a task without fields"
	}
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(f)) {
		vs := make([]string, 0, len(f[k]))
		for _, v := range f[k] {
			if strings.ContainsAny(v, " ,") {
				v = `"` + v + `"`
			}
			vs = append(vs, v)
		}
		parts = append(parts, k+":"+strings.Join(vs, ","))
	}
	return strings.Join(parts, " ")
}
