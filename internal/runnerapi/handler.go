// Package runnerapi serves Beekeeper's runner API under /runner/v1: a
// member registers and deregisters runners with their own token, and a
// runner, as its host or as its ServiceAccount, sends its offer, holds its
// stream open, answers offers and reports its pressure, sessions and
// subscription usage. The wire types are in pkg/runnerapi.
//
// Every refusal is a 403, counted and logged as [AUDIT]. A process that
// isn't the leader, or an issuer that doesn't answer, is a 503 with
// Retry-After.
package runnerapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/giantswarm/mcp-toolkit/httpx"
	"k8s.io/utils/clock"

	"github.com/giantswarm/beekeeper/internal/auth"
	"github.com/giantswarm/beekeeper/internal/coordinator"
	"github.com/giantswarm/beekeeper/internal/metrics"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const (
	// maxBody bounds a request's body.
	maxBody = 1 << 20
	// retryAfter is the Retry-After of a 503, in seconds.
	retryAfter = "5"
	// writeTimeout bounds one write to a stream.
	writeTimeout = 30 * time.Second
	// streamLifetime bounds a stream. Beekeeper ends it cleanly, and the
	// runner reconnects at once, before a proxy's limit on a request's
	// duration resets it (Cilium's L7 proxy: an hour by default). A stream
	// lasts up to a tenth less, so runners that connected together don't
	// reconnect together.
	streamLifetime = 30 * time.Minute
)

// Options are a handler's dependencies.
type Options struct {
	// Coordinator returns the leader's coordinator, or nil while this
	// process isn't the leader.
	Coordinator func() *coordinator.Coordinator
	Auth        *auth.Authenticator
	// Clock ticks the stream's pings.
	Clock   clock.WithTicker
	Metrics *metrics.Metrics
	Log     *slog.Logger
}

// Handler serves the runner API.
type Handler struct {
	o Options
}

// New returns the runner API's handler.
func New(o Options) *Handler { return &Handler{o: o} }

// Mount adds the runner API's routes to mux.
func (h *Handler) Mount(mux *http.ServeMux) {
	route := func(method, path string, f http.HandlerFunc) {
		mux.HandleFunc(method+" "+runnerapi.PathPrefix+path, f)
	}
	route(http.MethodPost, runnerapi.PathRegister, h.register)
	route(http.MethodPost, runnerapi.PathDeregister, h.deregister)
	route(http.MethodGet, runnerapi.PathStream, h.stream)
	route(http.MethodPost, runnerapi.PathAnswer, h.answer)
	route(http.MethodPost, runnerapi.PathStatus, h.status)
	route(http.MethodPost, runnerapi.PathSession, h.session)
	route(http.MethodPost, runnerapi.PathUsage, h.usage)
}

// leader returns the coordinator, or answers 503.
func (h *Handler) leader(w http.ResponseWriter) *coordinator.Coordinator {
	c := h.o.Coordinator()
	if c == nil {
		unavailable(w, "this Beekeeper is not the leader")
	}
	return c
}

func unavailable(w http.ResponseWriter, detail string) {
	w.Header().Set("Retry-After", retryAfter)
	httpx.WriteProblem(w, httpx.Problem{Status: http.StatusServiceUnavailable, Detail: detail})
}

// refuse answers 403, counts the refusal and logs it.
func (h *Handler) refuse(w http.ResponseWriter, r *http.Request, reason string, err error) {
	h.o.Metrics.Refusals.WithLabelValues(r.URL.Path, reason).Inc()
	h.o.Log.Warn("[AUDIT] refused", "action", r.URL.Path, "outcome", "failure", "reason", reason, "detail", err.Error())
	httpx.WriteProblem(w, httpx.Problem{
		Status: http.StatusForbidden, Detail: err.Error(),
		Extensions: map[string]any{"reason": reason},
	})
}

func bearer(r *http.Request) string {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

// credential authenticates a runner's bearer: a person's own token or a
// ServiceAccount's.
func (h *Handler) credential(w http.ResponseWriter, r *http.Request) (auth.Credential, bool) {
	raw := bearer(r)
	if raw == "" {
		h.refuse(w, r, "anonymous", errors.New("no bearer token"))
		return auth.Credential{}, false
	}
	cred, err := h.o.Auth.Runner(r.Context(), raw)
	switch {
	case errors.Is(err, auth.ErrIssuerUnavailable):
		h.o.Log.Error("the token issuer is unavailable", "error", err)
		unavailable(w, "the token issuer is unavailable")
		return auth.Credential{}, false
	case errors.Is(err, auth.ErrExpiredToken):
		h.refuse(w, r, runnerapi.ReasonTokenExpired, err)
		return auth.Credential{}, false
	case errors.Is(err, auth.ErrInvalidToken):
		h.refuse(w, r, runnerapi.ReasonTokenInvalid, err)
		return auth.Credential{}, false
	case err != nil:
		h.fail(w, r, err)
		return auth.Credential{}, false
	}
	return cred, true
}

// runner authenticates a runner's bearer as the runner RunnerHeader names.
func (h *Handler) runner(w http.ResponseWriter, r *http.Request, c *coordinator.Coordinator) (coordinator.RunnerRef, bool) {
	cred, ok := h.credential(w, r)
	if !ok {
		return coordinator.RunnerRef{}, false
	}
	org, name, ok := strings.Cut(r.Header.Get(runnerapi.RunnerHeader), "/")
	if !ok || org == "" || name == "" || strings.Contains(name, "/") {
		httpx.WriteProblem(w, httpx.Problem{Status: http.StatusBadRequest, Detail: runnerapi.RunnerHeader + " must be <organization>/<name>"})
		return coordinator.RunnerRef{}, false
	}
	ref, err := c.AuthenticateRunner(r.Context(), cred, org, name)
	if err != nil {
		h.fail(w, r, err)
		return coordinator.RunnerRef{}, false
	}
	return ref, true
}

// fail answers a coordinator's error. Refusals it made are counted there;
// a credential that doesn't authenticate as the runner is counted here.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *coordinator.Refusal
	refused := errors.As(err, &refusal)
	p := httpx.Problem{Status: http.StatusInternalServerError, Detail: err.Error()}
	switch {
	case errors.Is(err, coordinator.ErrUnauthenticated):
		reason := "unauthenticated"
		if refused {
			reason = refusal.Reason
		}
		h.refuse(w, r, reason, err)
		return
	case errors.Is(err, coordinator.ErrInvalid):
		p.Status = http.StatusBadRequest
	case errors.Is(err, coordinator.ErrForbidden):
		p.Status = http.StatusForbidden
		if refused {
			p.Extensions = map[string]any{"reason": refusal.Reason}
		}
	case errors.Is(err, coordinator.ErrNotFound):
		p.Status = http.StatusNotFound
	case errors.Is(err, coordinator.ErrConflict):
		p.Status = http.StatusConflict
	case errors.Is(err, coordinator.ErrUnavailable):
		unavailable(w, p.Detail)
		return
	default:
		h.o.Log.Error("request failed", "path", r.URL.Path, "error", err)
		p.Detail = "internal error"
	}
	httpx.WriteProblem(w, p)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v); err != nil {
		httpx.WriteProblem(w, httpx.Problem{Status: http.StatusBadRequest, Detail: "invalid JSON body: " + err.Error()})
		return false
	}
	return true
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	c := h.leader(w)
	if c == nil {
		return
	}
	cred, ok := h.credential(w, r)
	if !ok {
		return
	}
	var req runnerapi.RegisterRequest
	if !decode(w, r, &req) {
		return
	}
	res, err := c.Register(r.Context(), cred.Caller, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	reply(w, status, res)
}

func (h *Handler) deregister(w http.ResponseWriter, r *http.Request) {
	c := h.leader(w)
	if c == nil {
		return
	}
	cred, ok := h.credential(w, r)
	if !ok {
		return
	}
	var req runnerapi.DeregisterRequest
	if !decode(w, r, &req) {
		return
	}
	if err := c.Deregister(r.Context(), cred.Caller, req.Organization, req.Runner); err != nil {
		h.fail(w, r, err)
		return
	}
	reply(w, http.StatusOK, struct{}{})
}

func (h *Handler) answer(w http.ResponseWriter, r *http.Request) {
	c := h.leader(w)
	if c == nil {
		return
	}
	ref, ok := h.runner(w, r, c)
	if !ok {
		return
	}
	var a runnerapi.Answer
	if !decode(w, r, &a) {
		return
	}
	res, err := c.Answer(r.Context(), ref, a)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	reply(w, http.StatusOK, res)
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	c := h.leader(w)
	if c == nil {
		return
	}
	ref, ok := h.runner(w, r, c)
	if !ok {
		return
	}
	var s runnerapi.StatusReport
	if !decode(w, r, &s) {
		return
	}
	if err := c.ReportStatus(r.Context(), ref, s); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) session(w http.ResponseWriter, r *http.Request) {
	c := h.leader(w)
	if c == nil {
		return
	}
	ref, ok := h.runner(w, r, c)
	if !ok {
		return
	}
	var s runnerapi.SessionReport
	if !decode(w, r, &s) {
		return
	}
	if err := c.ReportSession(r.Context(), ref, s); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) usage(w http.ResponseWriter, r *http.Request) {
	c := h.leader(w)
	if c == nil {
		return
	}
	ref, ok := h.runner(w, r, c)
	if !ok {
		return
	}
	var u runnerapi.UsageReport
	if !decode(w, r, &u) {
		return
	}
	res, err := c.ReportUsage(r.Context(), ref, u)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	reply(w, http.StatusOK, res)
}

// stream holds a runner's stream: a hello, then its offers, cancels and
// withdrawals as they happen, and a ping every runnerapi.PingInterval. In
// between it blocks. It ends cleanly after streamLifetime.
func (h *Handler) stream(w http.ResponseWriter, r *http.Request) {
	c := h.leader(w)
	if c == nil {
		return
	}
	ref, ok := h.runner(w, r, c)
	if !ok {
		return
	}
	conn, err := c.Connect(r.Context(), ref)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	defer c.Disconnect(ref, conn)

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", runnerapi.StreamContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	write := func(m runnerapi.Message) bool {
		// A paused stream can resume with offers from the previous leader.
		if h.o.Coordinator() != c {
			return false
		}
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		return enc.Encode(m) == nil && rc.Flush() == nil
	}
	ping := h.o.Clock.NewTicker(runnerapi.PingInterval)
	defer ping.Stop()
	end := h.o.Clock.NewTimer(streamLifetime - rand.N(streamLifetime/10)) // #nosec G404 -- spreads reconnects, guards nothing.
	defer end.Stop()
	interval, lease := c.Leases()
	hello := runnerapi.Message{
		Type: runnerapi.MessageHello, Runner: ref.Name,
		HeartbeatInterval: &runnerapi.Duration{Duration: interval}, Lease: &runnerapi.Duration{Duration: lease},
	}
	if !write(hello) {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-conn.Done():
			return
		case <-end.C():
			return
		case m := <-conn.Messages():
			if !write(m) {
				return
			}
		case <-ping.C():
			if !write(runnerapi.Message{Type: runnerapi.MessagePing}) {
				return
			}
		}
	}
}
