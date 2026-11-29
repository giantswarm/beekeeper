package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor"
	api "github.com/giantswarm/beekeeper/pkg/runnerapi"
)

const initialReconnectDelay = 250 * time.Millisecond

type heartbeat struct {
	interval, lease time.Duration
}

type process struct {
	heartbeat atomic.Pointer[heartbeat]
	client
	executor     executor.Executor
	pending      []string // startup snapshot from executor.Resumer
	log          *slog.Logger
	observations observations
	mu           sync.Mutex
	tasks        map[string]*session
	workers      sync.WaitGroup
}

// Run holds one stream until ctx ends. Sessions belong to the process and
// keep reporting across stream reconnects and coordinator handoffs.
func Run(ctx context.Context, cfg Config, exec executor.Executor, log *slog.Logger) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	key, err := ReadCredential(cfg.KeyFile)
	if err != nil {
		return err
	}
	w, err := cfg.watch()
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer httpClient.CloseIdleConnections()
	p := &process{
		client: client{httpClient, cfg, key}, executor: exec, log: log,
		observations: observations{usage: make(map[string]time.Time)}, tasks: make(map[string]*session),
	}
	ctx, stop := context.WithCancel(ctx)
	defer func() { stop(); p.workers.Wait() }()
	if resumer, ok := exec.(executor.Resumer); ok {
		p.pending, err = resumer.Pending()
		if err != nil {
			return fmt.Errorf("list recorded sessions: %w", err)
		}
	}
	delay := initialReconnectDelay
	var hostTokenDelay time.Duration
	for ctx.Err() == nil {
		// Publish before connecting. An old pressure snapshot must not open
		// placement before the host's current busy flag reaches the leader.
		err := p.observations.publish(ctx, p.client)
		if err == nil {
			var connected bool
			connected, err = p.stream(ctx, w)
			if connected {
				delay = initialReconnectDelay
				hostTokenDelay = 0
			}
		}
		if ctx.Err() != nil {
			break
		}
		var res *responseError
		if errors.As(err, &res) && res.code == http.StatusForbidden && res.reason == api.ReasonHostTokenInvalid {
			hostTokenDelay = p.waitForHostToken(ctx, w, hostTokenDelay)
			continue
		}
		if !retryable(err) {
			return err
		}
		p.log.Warn("runner reconnecting", "error", err, "after", delay)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		delay = min(5*time.Second, 2*delay)
	}
	return nil
}

// waitForHostToken returns the delay used for this refusal. A successful
// connection resets it to zero, so each refusal episode logs once.
func (p *process) waitForHostToken(ctx context.Context, w *fsnotify.Watcher, previous time.Duration) time.Duration {
	delay := min(2*previous, time.Minute)
	if previous == 0 {
		p.log.Warn("host token refused, waiting for renewal", "reason", api.ReasonHostTokenInvalid, "hostTokenFile", p.cfg.HostTokenFile)
		delay = initialReconnectDelay
	}
	timeout := time.After(delay)
	for {
		select {
		case <-ctx.Done():
		case <-timeout:
		case err := <-w.Errors:
			p.log.Debug("retrying after file watcher error", "error", err)
		case event := <-w.Events:
			if !fileChanged(event, p.cfg.HostTokenFile) {
				continue
			}
		}
		return delay
	}
}

func (p *process) stream(ctx context.Context, w *fsnotify.Watcher) (bool, error) {
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	// A silent peer or a half-open connection must eventually reconnect.
	watchdog := time.AfterFunc(2*api.PingInterval, closeStream)
	defer watchdog.Stop()
	resp, err := p.request(streamCtx, http.MethodGet, api.PathStream, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	dec := json.NewDecoder(resp.Body)
	var hello api.Message
	if err := dec.Decode(&hello); err != nil {
		return false, err
	}
	if hello.Type != api.MessageHello || hello.HeartbeatInterval == nil || hello.Lease == nil ||
		hello.HeartbeatInterval.Duration <= 0 || hello.HeartbeatInterval.Duration > hello.Lease.Duration/3 {
		return false, errors.New("invalid runner hello or heartbeat interval")
	}
	watchdog.Reset(2 * api.PingInterval)
	p.heartbeat.Store(&heartbeat{hello.HeartbeatInterval.Duration, hello.Lease.Duration})
	// Existing sessions also take the new leader's advertised lease.
	p.mu.Lock()
	for _, s := range p.tasks {
		s.notify()
	}
	p.mu.Unlock()
	p.log.Info("runner connected", "runner", hello.Runner, "lease", hello.Lease.Duration)
	if err := p.resumePending(ctx); err != nil {
		return true, err
	}
	messages := make(chan api.Message)
	readErr := make(chan error, 1)
	go func() {
		for {
			var m api.Message
			if err := dec.Decode(&m); err != nil {
				readErr <- err
				return
			}
			select {
			case messages <- m:
			case <-streamCtx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-streamCtx.Done():
			return true, streamCtx.Err()
		case err := <-readErr:
			return true, err
		case err := <-w.Errors:
			return true, err
		case event := <-w.Events:
			if p.cfg.inputEvent(event) {
				if err := p.observations.publish(ctx, p.client); err != nil {
					return true, err
				}
			}
		case m := <-messages:
			watchdog.Reset(2 * api.PingInterval)
			switch m.Type {
			case api.MessageOffer:
				if m.Offer == nil || m.Offer.Task == "" {
					return true, errors.New("empty runner offer")
				}
				if err := p.offer(ctx, *m.Offer); err != nil {
					return true, err
				}
			case api.MessageCancel:
				if s := p.session(m.Task); s != nil {
					s.requestCancel()
				}
			// Offers are answered synchronously. A withdrawal racing the
			// answer is resolved by the coordinator's conflict response.
			case api.MessageWithdraw, api.MessagePing:
			}
		}
	}
}

func (p *process) resumePending(ctx context.Context) error {
	for len(p.pending) > 0 {
		task := p.pending[0]
		// An executor may replay an interrupted start. Renew the placement
		// first so an expired task cannot start more work.
		r := api.SessionReport{Task: task, Phase: v1alpha1.SessionRunning}
		err := p.post(ctx, api.PathSession, r, nil)
		switch {
		case err == nil:
			p.track(ctx, r, func(ctx context.Context, report func(api.SessionReport)) error {
				return p.executor.(executor.Resumer).Resume(ctx, task, report)
			})
		case isStatus(err, http.StatusConflict):
			// The coordinator has already released the placement. Stop any
			// remote work still running under this executor's record.
			p.stopLostSession(ctx, task, p.heartbeat.Load().interval)
		default:
			return err // Keep this and the remaining records for the next connection.
		}
		p.pending = p.pending[1:]
	}
	return nil
}

func (p *process) session(task string) *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tasks[task]
}

func (p *process) offer(ctx context.Context, offer api.Offer) error {
	if old := p.session(offer.Task); old != nil {
		// A fast failure can be placed again on this runner before the
		// terminal POST returns. Let the previous placement finish first.
		if !old.terminal() {
			return nil
		}
		select {
		case <-old.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// A file-change notification and an offer can arrive together. Recheck
	// the host snapshot before deciding, even if the stream woke us first.
	if err := p.observations.publish(ctx, p.client); err != nil {
		return err
	}
	answer := api.Answer{Task: offer.Task, Accept: true}
	if p.observations.pressure.Busy {
		answer.Accept, answer.Reason = false, "busy, set by host"
	}
	var ack api.AnswerResponse
	if err := p.post(ctx, api.PathAnswer, answer, &ack); err != nil {
		// Host access or the offer can expire between delivery and answer.
		if isStatus(err, http.StatusConflict) || isStatus(err, http.StatusForbidden) {
			p.log.Warn("offer no longer available", "task", offer.Task, "error", err)
			return nil
		}
		return err
	}
	if answer.Accept {
		if ack.Session == "" {
			return errors.New("acceptance response has no session")
		}
		p.track(ctx, api.SessionReport{Task: offer.Task, Phase: v1alpha1.SessionStarted}, func(ctx context.Context, report func(api.SessionReport)) error {
			return p.executor.Start(ctx, offer, report)
		})
	}
	return nil
}
