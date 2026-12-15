package coordinator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/focus"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// The operations whose refusals are counted, by the tool or endpoint name.
const (
	OpContextBundle    = "context_bundle"
	OpOfferTask        = "offer_task"
	OpCancelTask       = "cancel_task"
	OpCapacity         = "capacity"
	OpTask             = "task"
	OpListSessions     = "list_sessions"
	OpRegisterRunner   = "register_runner"
	OpDeregisterRunner = "deregister_runner"
	OpListRunners      = "list_runners"
	OpUsage            = "usage"
)

// RunnerRef is an authenticated runner.
type RunnerRef struct {
	Organization string
	Namespace    string
	Name         string
	Host         string
	// serviceAccount is the runner's binding when it authenticated: its
	// ServiceAccount, or none for its host.
	serviceAccount string
}

func (r RunnerRef) caller() auth.Caller {
	return auth.Caller{Subject: "runner:" + r.Namespace + "/" + r.Name}
}

// boundTo reports whether a caller may act as a runner: its host, with
// their own token, if it has no ServiceAccount, or the ServiceAccount it is
// bound to.
func boundTo(r *v1alpha1.Runner, caller auth.Caller) bool {
	if sa := r.Spec.ServiceAccount; sa != "" {
		return caller.IsServiceAccount() && caller.Namespace == r.Namespace && caller.ServiceAccount == sa
	}
	return caller.IsPerson() && caller.Username == r.Spec.Host
}

// binding names who a runner authenticates as.
func binding(r *v1alpha1.Runner) string {
	if sa := r.Spec.ServiceAccount; sa != "" {
		return "ServiceAccount " + sa
	}
	return "its host " + r.Spec.Host
}

// Register registers a runner of an organization, or updates the
// registered one. The installation comes from the configuration. Missing
// Subscriptions are created with their provider.
//
//   - A member creates or updates their runner and becomes its host.
//     Another host's runner of the same name is a conflict. Binding a
//     cluster runner to a ServiceAccount records the host's groups for its
//     host check; binding it to another closes its stream.
//   - A ServiceAccount updates only the offer of the runner bound to it.
//     That offer is the runner's: a member who updates a runner bound to a
//     ServiceAccount changes its binding and kind, and keeps its offer.
func (c *Coordinator) Register(ctx context.Context, caller auth.Caller, req runnerapi.RegisterRequest) (runnerapi.RegisterResponse, error) {
	if err := c.enter(); err != nil {
		return runnerapi.RegisterResponse{}, err
	}
	defer c.mu.Unlock()

	org, ok := c.cfg.OrganizationNamed(req.Organization)
	if !ok {
		return runnerapi.RegisterResponse{}, fmt.Errorf("%w: no organization %q", ErrNotFound, req.Organization)
	}
	existing := c.runners[key{org.Namespace, req.Name}]
	var spec v1alpha1.RunnerSpec
	// takeOffer is whether the request's offer applies.
	takeOffer := true
	switch {
	case caller.IsServiceAccount():
		if existing == nil || !boundTo(existing.obj, caller) {
			return runnerapi.RegisterResponse{}, c.refuse(OpRegisterRunner, runnerapi.ReasonNotRegistered, caller,
				"no runner %s of %s is bound to %s", req.Name, req.Organization, caller.Subject)
		}
		if req.Kind != "" && req.Kind != existing.obj.Spec.Kind || req.ServiceAccount != "" && req.ServiceAccount != existing.obj.Spec.ServiceAccount {
			return runnerapi.RegisterResponse{}, c.refuse(OpRegisterRunner, "not_host", caller, "only runner %s's host changes its kind or ServiceAccount", req.Name)
		}
		spec = *existing.obj.Spec.DeepCopy()
	case caller.IsPerson():
		if err := c.member(ctx, OpRegisterRunner, caller, org.Namespace); err != nil {
			return runnerapi.RegisterResponse{}, err
		}
		if existing != nil && existing.obj.Spec.Host != caller.Username {
			return runnerapi.RegisterResponse{}, fmt.Errorf("%w: runner %s is another host's", ErrConflict, req.Name)
		}
		spec = v1alpha1.RunnerSpec{
			Host:           caller.Username,
			Installation:   c.cfg.Installation,
			Kind:           cmp.Or(req.Kind, v1alpha1.RunnerLocal),
			ServiceAccount: req.ServiceAccount,
		}
		if spec.ServiceAccount != "" {
			spec.HostGroups = slices.Clone(caller.Groups)
		}
		if existing != nil && existing.obj.Spec.ServiceAccount != "" {
			keepOffer(&spec, existing.obj.Spec)
			takeOffer = false
		}
	default:
		return runnerapi.RegisterResponse{}, c.refuse(OpRegisterRunner, "not_person", caller, "a runner's host is a person, not %s", caller.Subject)
	}
	if err := validateRegistration(req); err != nil {
		return runnerapi.RegisterResponse{}, err
	}
	if sa := spec.ServiceAccount; sa != "" {
		for k, r := range c.runners {
			if k.namespace == org.Namespace && r != existing && r.obj.Spec.ServiceAccount == sa {
				return runnerapi.RegisterResponse{}, fmt.Errorf("%w: ServiceAccount %s is bound to runner %s", ErrConflict, sa, k.name)
			}
		}
	}
	if takeOffer {
		if err := c.setOffer(ctx, org.Namespace, req, &spec); err != nil {
			return runnerapi.RegisterResponse{}, err
		}
	}
	if existing != nil {
		if err := c.update(ctx, existing, caller, spec); err != nil {
			return runnerapi.RegisterResponse{}, err
		}
	} else {
		r := &v1alpha1.Runner{ObjectMeta: metav1.ObjectMeta{Name: req.Name, Namespace: org.Namespace}, Spec: spec}
		if err := c.store.Create(ctx, r); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return runnerapi.RegisterResponse{}, fmt.Errorf("%w: runner %s exists", ErrConflict, req.Name)
			}
			return runnerapi.RegisterResponse{}, fmt.Errorf("create runner %s: %w", req.Name, err)
		}
		c.runners[keyOf(r)] = &runner{obj: r}
	}
	c.log.Info("[AUDIT] runner registered", "action", OpRegisterRunner, "outcome", "success", "subject", caller.Subject,
		"organization", org.Name, "runner", req.Name, "created", existing == nil, "serviceAccount", spec.ServiceAccount)
	c.reconcile(ctx)
	return runnerapi.RegisterResponse{Runner: req.Name, Created: existing == nil}, nil
}

// keepOffer copies a runner's offer into its new spec.
func keepOffer(spec *v1alpha1.RunnerSpec, from v1alpha1.RunnerSpec) {
	spec.Slots, spec.Focus, spec.Purposes = from.Slots, from.Focus, from.Purposes
	spec.Harnesses, spec.Capabilities, spec.Limits = from.Harnesses, from.Capabilities, from.Limits
}

// setOffer sets a registration's offer in spec, and creates the
// Subscriptions of its harnesses that don't exist yet.
func (c *Coordinator) setOffer(ctx context.Context, namespace string, req runnerapi.RegisterRequest, spec *v1alpha1.RunnerSpec) error {
	var missing []*v1alpha1.Subscription
	for _, h := range req.Harnesses {
		sub := c.subs[key{namespace, h.Subscription}]
		switch {
		case sub != nil:
			if err := sameProvider(sub, h.Provider); err != nil {
				return err
			}
		case h.Provider == "":
			return fmt.Errorf("%w: subscription %s doesn't exist yet: name its provider", ErrInvalid, h.Subscription)
		case !slices.ContainsFunc(missing, func(s *v1alpha1.Subscription) bool { return s.Name == h.Subscription }):
			missing = append(missing, &v1alpha1.Subscription{
				ObjectMeta: metav1.ObjectMeta{Name: h.Subscription, Namespace: namespace},
				Spec:       v1alpha1.SubscriptionSpec{Provider: h.Provider},
			})
		}
	}
	for _, sub := range missing {
		if err := c.createSubscription(ctx, sub); err != nil {
			return err
		}
	}

	spec.Slots = req.Slots
	spec.Focus = req.Focus
	spec.Purposes = req.Purposes
	spec.Capabilities = req.Capabilities
	spec.Limits = req.Limits
	spec.Harnesses = nil
	for _, h := range req.Harnesses {
		spec.Harnesses = append(spec.Harnesses, v1alpha1.Harness{Name: h.Name, Subscription: h.Subscription})
	}
	return nil
}

// update stores a registered runner's new spec. A runner bound to another
// credential loses its stream and its kept host token. A host who registers
// again and was refused is checked again at once.
func (c *Coordinator) update(ctx context.Context, r *runner, caller auth.Caller, spec v1alpha1.RunnerSpec) error {
	updated := r.obj.DeepCopy()
	updated.Spec = spec
	if err := c.store.Update(ctx, updated); err != nil {
		return fmt.Errorf("update runner %s: %w", updated.Name, err)
	}
	rebound := r.obj.Spec.ServiceAccount != spec.ServiceAccount
	r.obj = updated
	if rebound {
		r.host, r.accessRetryAt, r.recheckAt = nil, time.Time{}, time.Time{}
		if r.conn != nil {
			r.conn.close()
			r.conn = nil
			c.writeRunner(ctx, r, func(o *v1alpha1.Runner) { o.Status.Connected = false })
		}
	}
	if ha := r.obj.Status.HostAccess; caller.IsPerson() && ha != nil && !ha.Allowed {
		c.checkHost(ctx, r, c.clock.Now())
	}
	return nil
}

func validateRegistration(req runnerapi.RegisterRequest) error {
	var errs []error
	for _, msg := range validation.IsDNS1123Label(req.Name) {
		errs = append(errs, fmt.Errorf("name %q: %s", req.Name, msg))
	}
	switch req.Kind {
	case "", v1alpha1.RunnerLocal, v1alpha1.RunnerCluster, v1alpha1.RunnerResponder:
	default:
		errs = append(errs, fmt.Errorf("kind %q is none of local, cluster and responder", req.Kind))
	}
	if sa := req.ServiceAccount; sa != "" {
		if req.Kind != v1alpha1.RunnerCluster {
			errs = append(errs, errors.New("serviceAccount needs kind cluster"))
		}
		for _, msg := range validation.IsDNS1123Subdomain(sa) {
			errs = append(errs, fmt.Errorf("serviceAccount %q: %s", sa, msg))
		}
	}
	if req.Slots < 0 {
		errs = append(errs, errors.New("slots must not be negative"))
	}
	if _, err := focus.Parse(req.Focus); err != nil {
		errs = append(errs, fmt.Errorf("focus: %w", err))
	}
	if slices.Contains(req.Purposes, "") || slices.Contains(req.Capabilities, "") {
		errs = append(errs, errors.New("purposes and capabilities must not be empty strings"))
	}
	provided := map[string]int{} // a Subscription's first harness that names a provider
	for i, h := range req.Harnesses {
		if h.Name == "" {
			errs = append(errs, fmt.Errorf("harnesses[%d].name is required", i))
		}
		for _, msg := range validation.IsDNS1123Subdomain(h.Subscription) {
			errs = append(errs, fmt.Errorf("harnesses[%d].subscription %q: %s", i, h.Subscription, msg))
		}
		if h.Provider == "" {
			continue
		}
		if j, ok := provided[h.Subscription]; !ok {
			provided[h.Subscription] = i
		} else if p := req.Harnesses[j].Provider; p != h.Provider {
			errs = append(errs, fmt.Errorf("harnesses[%d] and [%d] name subscription %s with providers %q and %q", j, i, h.Subscription, p, h.Provider))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

// member checks that a person may use an organization's namespace.
func (c *Coordinator) member(ctx context.Context, op string, caller auth.Caller, namespace string) error {
	ok, reason, err := c.access.Review(ctx, caller, namespace)
	if err != nil {
		return fmt.Errorf("checking membership: %w", err)
	}
	if !ok {
		return c.refuse(op, "not_member", caller, "%s", reason)
	}
	return nil
}

// Deregister deregisters a runner for its host, who must still be a
// member, or for the ServiceAccount it is bound to. It deletes the Runner
// and closes its stream. Its offered tasks go back to Queued; its started
// ones end Lost with "runner deregistered".
func (c *Coordinator) Deregister(ctx context.Context, caller auth.Caller, organization, name string) error {
	if err := c.enter(); err != nil {
		return err
	}
	defer c.mu.Unlock()
	r, err := c.runnerNamed(organization, name)
	if err != nil {
		return err
	}
	switch {
	case caller.IsServiceAccount():
		if !boundTo(r.obj, caller) {
			return c.refuse(OpDeregisterRunner, "not_its_runner", caller, "%s deregisters only the runner bound to it", caller.Subject)
		}
	case !caller.IsPerson() || caller.Username != r.obj.Spec.Host:
		return c.refuse(OpDeregisterRunner, "not_host", caller, "only runner %s's host may deregister it", name)
	default:
		if err := c.member(ctx, OpDeregisterRunner, caller, r.obj.Namespace); err != nil {
			return err
		}
	}
	return c.deregister(ctx, r, caller)
}

func (c *Coordinator) runnerNamed(organization, name string) (*runner, error) {
	org, ok := c.cfg.OrganizationNamed(organization)
	if !ok {
		return nil, fmt.Errorf("%w: no organization %q", ErrNotFound, organization)
	}
	r := c.runners[key{org.Namespace, name}]
	if r == nil {
		return nil, fmt.Errorf("%w: no runner %s in %s", ErrNotFound, name, organization)
	}
	return r, nil
}

func (c *Coordinator) deregister(ctx context.Context, r *runner, by auth.Caller) error {
	if err := c.store.Delete(ctx, r.obj); err != nil {
		return fmt.Errorf("delete runner %s: %w", r.obj.Name, err)
	}
	c.forgetRunner(r)
	now := c.clock.Now()
	const reason = "runner deregistered"
	for _, t := range c.sortedTasks() {
		if t.obj.Namespace != r.obj.Namespace || t.obj.Status.Runner != r.obj.Name {
			continue
		}
		switch t.obj.Status.Phase {
		case v1alpha1.TaskOffered:
			if c.requeue(ctx, t, nil) == nil {
				c.m.Offers.WithLabelValues(c.organization(t.obj.Namespace), metrics.OfferWithdrawn).Inc()
			}
		case v1alpha1.TaskStarted, v1alpha1.TaskRunning:
			c.endSession(ctx, t, v1alpha1.SessionLost, reason, nil, v1alpha1.Transcript{}, false, now)
			_ = c.end(ctx, t, now, v1alpha1.TaskLost, reason, nil)
		}
	}
	c.log.Info("[AUDIT] runner deregistered", "action", OpDeregisterRunner, "outcome", "success", "subject", by.Subject,
		"namespace", r.obj.Namespace, "runner", r.obj.Name)
	c.reconcile(ctx)
	return nil
}

func (c *Coordinator) sortedTasks() []*task {
	ts := make([]*task, 0, len(c.tasks))
	for _, t := range c.tasks {
		ts = append(ts, t)
	}
	slices.SortFunc(ts, func(a, b *task) int {
		return cmp.Or(cmp.Compare(a.obj.Namespace, b.obj.Namespace), cmp.Compare(a.obj.Name, b.obj.Name))
	})
	return ts
}

// AuthenticateRunner finds an organization's runner by name and checks
// that the credential is its own: its host's token, for a runner without a
// ServiceAccount, or the ServiceAccount it is bound to. It keeps a host's
// newest token; a newer token for a host whose access was refused checks
// the host again at once.
func (c *Coordinator) AuthenticateRunner(ctx context.Context, cred auth.Credential, organization, name string) (RunnerRef, error) {
	if err := c.enter(); err != nil {
		return RunnerRef{}, err
	}
	defer c.mu.Unlock()
	org, ok := c.cfg.OrganizationNamed(organization)
	if !ok {
		return RunnerRef{}, unauthenticated(runnerapi.ReasonNotRegistered, "no organization %q", organization)
	}
	r := c.runners[key{org.Namespace, name}]
	switch {
	case r == nil:
		return RunnerRef{}, unauthenticated(runnerapi.ReasonNotRegistered, "no runner %s in %s", name, organization)
	case !boundTo(r.obj, cred.Caller):
		return RunnerRef{}, unauthenticated(runnerapi.ReasonRunnerMismatch, "runner %s authenticates as %s, not as %s", name, binding(r.obj), cred.Subject)
	}
	r.lastSeen = c.clock.Now()
	if cred.IsPerson() {
		c.keepHost(ctx, r, cred)
	}
	return RunnerRef{
		Organization: org.Name, Namespace: org.Namespace, Name: name,
		Host: r.obj.Spec.Host, serviceAccount: r.obj.Spec.ServiceAccount,
	}, nil
}

func (c *Coordinator) keepHost(ctx context.Context, r *runner, host auth.Credential) {
	if r.host != nil && !host.Expiry.After(r.host.Expiry) {
		return
	}
	r.host = &host
	r.accessRetryAt = time.Time{}
	now := c.clock.Now()
	if ha := r.obj.Status.HostAccess; ha != nil && !ha.Allowed && now.Before(host.Expiry) {
		c.checkHost(ctx, r, now)
		c.reconcile(ctx)
	}
}

// runnerOf finds an authenticated runner, unless it was deregistered or
// bound to another credential since.
func (c *Coordinator) runnerOf(ref RunnerRef) (*runner, error) {
	r := c.runners[key{ref.Namespace, ref.Name}]
	switch {
	case r == nil:
		return nil, unauthenticated(runnerapi.ReasonNotRegistered, "runner %s is no longer registered", ref.Name)
	case r.obj.Spec.Host != ref.Host || r.obj.Spec.ServiceAccount != ref.serviceAccount:
		return nil, unauthenticated(runnerapi.ReasonRunnerMismatch, "runner %s authenticates as %s now", ref.Name, binding(r.obj))
	}
	return r, nil
}

// Connect opens a runner's stream, replacing an older one, and checks its
// host. Offers the runner hasn't answered and cancels it hasn't confirmed
// are sent again; offers go back to the queue if the host was refused.
func (c *Coordinator) Connect(ctx context.Context, ref RunnerRef) (*Conn, error) {
	if err := c.enter(); err != nil {
		return nil, err
	}
	defer c.mu.Unlock()
	r, err := c.runnerOf(ref)
	if err != nil {
		return nil, err
	}
	if r.conn != nil {
		r.conn.close()
	}
	conn := newConn()
	r.conn = conn
	now := c.clock.Now()
	c.writeRunner(ctx, r, func(o *v1alpha1.Runner) {
		o.Status.Connected = true
		o.Status.LastSeen = timePtr(now)
	})
	// A connected runner's status says whether its host may take work
	// before any offer is due, also for a runner that has no slots.
	allowed := c.checkHost(ctx, r, now)
	for _, t := range c.sortedTasks() {
		if t.obj.Namespace != ref.Namespace || t.obj.Status.Runner != ref.Name {
			continue
		}
		switch p := t.obj.Status.Phase; {
		case p == v1alpha1.TaskOffered:
			if allowed {
				c.sendOffer(ctx, t, conn)
			} else if c.requeue(ctx, t, nil) == nil {
				c.m.Offers.WithLabelValues(ref.Organization, metrics.OfferWithdrawn).Inc()
			}
		case (p == v1alpha1.TaskStarted || p == v1alpha1.TaskRunning) && t.obj.Status.CancelRequestedAt != nil:
			conn.send(runnerapi.Message{Type: runnerapi.MessageCancel, Task: t.obj.Name, Reason: cancelReason(t.obj)})
		}
	}
	c.reconcile(ctx)
	return conn, nil
}

// Disconnect closes a runner's stream, unless a newer one replaced it.
func (c *Coordinator) Disconnect(ref RunnerRef, conn *Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn.close()
	r := c.runners[key{ref.Namespace, ref.Name}]
	if c.stopped || r == nil || r.conn != conn {
		return
	}
	r.conn = nil
	ctx, cancel := context.WithTimeout(c.ctx, wakeTimeout)
	defer cancel()
	now := c.clock.Now()
	c.writeRunner(ctx, r, func(o *v1alpha1.Runner) {
		o.Status.Connected = false
		o.Status.LastSeen = timePtr(now)
	})
	c.reconcile(ctx)
}

// ReportStatus keeps a runner's pressure.
func (c *Coordinator) ReportStatus(ctx context.Context, ref RunnerRef, report runnerapi.StatusReport) error {
	if err := c.enter(); err != nil {
		return err
	}
	defer c.mu.Unlock()
	r, err := c.runnerOf(ref)
	if err != nil {
		return err
	}
	now := c.clock.Now()
	p := report.Pressure
	if p.ObservedAt == nil {
		p.ObservedAt = timePtr(now)
	}
	c.writeRunner(ctx, r, func(o *v1alpha1.Runner) {
		o.Status.Pressure = &p
		o.Status.LastSeen = timePtr(now)
	})
	c.reconcile(ctx)
	return nil
}

// ReportUsage keeps a reading of one of the runner's subscriptions, unless
// it is older than the kept one.
func (c *Coordinator) ReportUsage(ctx context.Context, ref RunnerRef, u runnerapi.UsageReport) (runnerapi.UsageResponse, error) {
	if err := c.enter(); err != nil {
		return runnerapi.UsageResponse{}, err
	}
	defer c.mu.Unlock()
	r, err := c.runnerOf(ref)
	if err != nil {
		return runnerapi.UsageResponse{}, err
	}
	if !slices.ContainsFunc(r.obj.Spec.Harnesses, func(h v1alpha1.Harness) bool { return h.Subscription == u.Subscription }) {
		return runnerapi.UsageResponse{}, c.refuse(OpUsage, "not_its_subscription", ref.caller(),
			"subscription %q is none of runner %s's harnesses'", u.Subscription, ref.Name)
	}
	sub := c.subs[key{ref.Namespace, u.Subscription}]
	if sub == nil {
		return runnerapi.UsageResponse{}, fmt.Errorf("%w: no subscription %s", ErrNotFound, u.Subscription)
	}
	if u.ObservedAt.IsZero() || u.WeeklyResetsAt.IsZero() || u.Weekly < 0 || u.ShortWindow < 0 {
		return runnerapi.UsageResponse{}, fmt.Errorf("%w: a reading needs observedAt, weeklyResetsAt and use that isn't negative", ErrInvalid)
	}
	if rd := sub.Status.Reading; rd != nil && !u.ObservedAt.After(rd.ObservedAt.Time) {
		return runnerapi.UsageResponse{Kept: false}, nil
	}
	reading := &v1alpha1.Reading{
		Usage:          v1alpha1.Usage{Weekly: u.Weekly, ShortWindow: u.ShortWindow},
		WeeklyResetsAt: metav1.Time{Time: u.WeeklyResetsAt},
		ObservedAt:     metav1.Time{Time: u.ObservedAt},
		Runner:         ref.Name,
	}
	if u.ShortWindowResetsAt != nil {
		reading.ShortWindowResetsAt = timePtr(*u.ShortWindowResetsAt)
	}
	after, err := patchStatus(ctx, c.store, sub, func(o *v1alpha1.Subscription) { o.Status.Reading = reading })
	if err != nil {
		return runnerapi.UsageResponse{}, c.writeFailed(err, "Subscription", keyOf(sub), func() { delete(c.subs, keyOf(sub)) })
	}
	c.subs[keyOf(sub)] = after
	c.reconcile(ctx)
	return runnerapi.UsageResponse{Kept: true}, nil
}

// RunnerList is an organization's runners, as list_runners returns them.
type RunnerList struct {
	Count   int          `json:"count"`
	Runners []RunnerView `json:"runners"`
}

// RunnerView is a runner as list_runners shows it.
type RunnerView struct {
	Name         string             `json:"name"`
	Host         string             `json:"host"`
	Slots        int32              `json:"slots"`
	Used         int32              `json:"used"`
	Focus        string             `json:"focus"`
	Purposes     []string           `json:"purposes"`
	Harnesses    []v1alpha1.Harness `json:"harnesses"`
	Capabilities []string           `json:"capabilities"`
	Connected    bool               `json:"connected"`
	LastSeen     *time.Time         `json:"lastSeen"`
}

// ListRunners lists an organization's runners, by name, for its principal
// or a member.
func (c *Coordinator) ListRunners(ctx context.Context, caller auth.Caller, organization string) (RunnerList, error) {
	if err := c.enter(); err != nil {
		return RunnerList{}, err
	}
	defer c.mu.Unlock()
	if organization == "" && caller.Kind == auth.KindPrincipal {
		organization = caller.Organization
	}
	org, ok := c.cfg.OrganizationNamed(organization)
	if !ok {
		return RunnerList{}, fmt.Errorf("%w: no organization %q", ErrNotFound, organization)
	}
	if !caller.IsPrincipalOf(org.Namespace) {
		if !caller.IsPerson() {
			return RunnerList{}, c.refuse(OpListRunners, "not_member", caller, "%s is neither %s's principal nor a person", caller.Subject, organization)
		}
		if err := c.member(ctx, OpListRunners, caller, org.Namespace); err != nil {
			return RunnerList{}, err
		}
	}
	used := c.usedSlots()
	list := RunnerList{Runners: []RunnerView{}}
	for k, r := range c.runners {
		if k.namespace != org.Namespace {
			continue
		}
		v := RunnerView{
			Name: r.obj.Name, Host: r.obj.Spec.Host, Slots: r.obj.Spec.Slots, Used: used[k], Focus: r.obj.Spec.Focus,
			Purposes:     nonNil(r.obj.Spec.Purposes),
			Harnesses:    append([]v1alpha1.Harness{}, r.obj.Spec.Harnesses...),
			Capabilities: nonNil(r.obj.Spec.Capabilities),
			Connected:    r.conn != nil,
		}
		if ls := r.obj.Status.LastSeen; ls != nil {
			t := ls.UTC()
			v.LastSeen = &t
		}
		if !r.lastSeen.IsZero() && (v.LastSeen == nil || r.lastSeen.After(*v.LastSeen)) {
			t := r.lastSeen.UTC()
			v.LastSeen = &t
		}
		list.Runners = append(list.Runners, v)
	}
	slices.SortFunc(list.Runners, func(a, b RunnerView) int { return cmp.Compare(a.Name, b.Name) })
	list.Count = len(list.Runners)
	return list, nil
}

// usedSlots counts the slots tasks hold, by runner.
func (c *Coordinator) usedSlots() map[key]int32 {
	used := map[key]int32{}
	for _, t := range c.tasks {
		if t.obj.Status.Phase.HoldsSlot() && t.obj.Status.Runner != "" {
			used[key{t.obj.Namespace, t.obj.Status.Runner}]++
		}
	}
	return used
}
