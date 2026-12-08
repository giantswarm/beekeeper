package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// errStreamEnded is a stream that Beekeeper ended cleanly: it does so within
// half an hour, and when its leadership moves. The runner reconnects as after
// any lost stream, without a warning.
var errStreamEnded = errors.New("the server ended the stream")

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
// keep reporting across stream reconnects and coordinator handoffs. A
// runner with an offer registers it first, and again after a refusal with
// not_registered.
func Run(ctx context.Context, cfg Config, exec executor.Executor, log *slog.Logger) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	c, err := newClient(cfg)
	if err != nil {
		return err
	}
	defer c.http.CloseIdleConnections()
	w, err := cfg.watch()
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	p := &process{
		client: c, executor: exec, log: log,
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
	var tokenDelay time.Duration
	register := cfg.Offer != nil
	for ctx.Err() == nil {
		var err error
		if register {
			err = p.register(ctx)
			register = err != nil
		}
		// Publish before connecting. An old pressure snapshot must not open
		// placement before the host's current busy flag reaches the leader.
		if err == nil {
			err = p.observations.publish(ctx, p.client)
		}
		if err == nil {
			var connected bool
			connected, err = p.stream(ctx, w)
			if connected {
				delay = initialReconnectDelay
				tokenDelay = 0
			}
		}
		if ctx.Err() != nil {
			break
		}
		if reason, ok := tokenRefused(err); ok {
			if reason == api.ReasonNotRegistered {
				// A runner registered anew has no pressure or readings yet.
				p.observations.forget()
				register = cfg.Offer != nil
			}
			tokenDelay = p.waitForToken(ctx, w, err, tokenDelay)
			continue
		}
		if !retryable(err) {
			return err
		}
		level := slog.LevelWarn
		if errors.Is(err, errStreamEnded) {
			level = slog.LevelInfo
		}
		p.log.Log(ctx, level, "runner reconnecting", "error", err, "after", delay)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		delay = min(5*time.Second, 2*delay)
	}
	return nil
}

// waitForToken waits until the token or login file is replaced or the
// delay ends, and returns the delay used for this refusal. A successful
// connection resets it to zero, so each refusal episode logs once.
func (p *process) waitForToken(ctx context.Context, w *fsnotify.Watcher, refusal error, previous time.Duration) time.Duration {
	delay := min(2*previous, time.Minute)
	if previous == 0 {
		switch reason, _ := tokenRefused(refusal); {
		case reason == reasonLoginRequired:
			p.log.Warn("the host's login lapsed: run `beekeeper runner login --config "+p.cfg.path+"`", "error", refusal)
		case reason == reasonRefreshFailed:
			p.log.Warn("refreshing the host's login failed, retrying; if it keeps failing, run `beekeeper runner login --config "+p.cfg.path+"`", "error", refusal)
		case p.cfg.Login != nil:
			p.log.Warn("runner refused, waiting for a new login or its registration", "reason", reason, "loginFile", p.cfg.Login.File)
		default:
			p.log.Warn("runner refused, waiting for a new token or its registration", "reason", reason, "tokenFile", p.cfg.TokenFile)
		}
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
			if !fileChanged(event, p.cfg.credentialFile()) {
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
			if errors.Is(err, io.EOF) {
				// Only a response that ended between two messages ends in
				// io.EOF; a reset or a cut connection is another error.
				err = errStreamEnded
			}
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
