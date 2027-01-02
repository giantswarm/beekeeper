package local

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/executor"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

type Config struct {
	// Directory is the private session store of this runner's OS user.
	Directory string
	Profiles  []Profile
	// GitName and GitEmail are the host's public commit identity.
	GitName, GitEmail string
	// GitAccess is the runner's git access. Empty is none.
	GitAccess executor.GitAccess `json:"-"`
	// GitTransport carries the host-authenticated request to GitHub.
	// Nil uses the default HTTPS transport.
	GitTransport http.RoundTripper `json:"-"`
	// ResolveContext reads the already-authorized context bundle by reference.
	ResolveContext func(context.Context, string) (json.RawMessage, error) `json:"-"`
	// Muster gives profiles with a workspace their git, with MusterToken,
	// the runner login's token for Muster.Audience.
	Muster          *Muster
	MusterToken     func(context.Context) (string, error) `json:"-"`
	MusterTransport http.RoundTripper                     `json:"-"`
}

// Executor owns only the sessions running on this machine.
type Executor struct {
	dir               string
	gitName, gitEmail string
	gitAccess         executor.GitAccess
	gitTransport      http.RoundTripper
	resolve           func(context.Context, string) (json.RawMessage, error)
	muster            *musterClient
	profiles          map[[3]string]Profile
	mu                sync.Mutex
	active            map[string]*session
}

var _ executor.Executor = (*Executor)(nil)

type session struct {
	cancel    context.CancelFunc
	started   chan error
	created   chan struct{}
	mu        sync.Mutex
	container string
	removed   bool
	finished  bool
}

func New(config Config) (*Executor, error) {
	if !filepath.IsAbs(config.Directory) {
		return nil, errors.New("session directory must be absolute")
	}
	access, err := executor.ParseGitAccess(string(config.GitAccess))
	if err != nil {
		return nil, fmt.Errorf("git access: %w", err)
	}
	if err := os.MkdirAll(config.Directory, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(config.Directory)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("session directory must be a private directory")
	}
	e := &Executor{
		dir: config.Directory, gitName: config.GitName, gitEmail: config.GitEmail,
		gitAccess: access, gitTransport: config.GitTransport, resolve: config.ResolveContext,
		profiles: make(map[[3]string]Profile), active: make(map[string]*session),
	}
	if config.Muster != nil {
		if e.muster, err = newMusterClient(*config.Muster, config.MusterToken, config.MusterTransport); err != nil {
			return nil, err
		}
	}
	for _, p := range config.Profiles {
		if p.Workspace != "" && e.muster == nil {
			return nil, fmt.Errorf("profile %s/%s/%s has a workspace but the executor no muster", p.Harness, p.Subscription, p.Provider)
		}
		if p.Image == "" {
			p.Image = platformImages[p.Harness]
		}
		p.Toolchains = maps.Clone(p.Toolchains)
		if p.Toolchains == nil {
			p.Toolchains = make(map[string]string)
		}
		if _, ok := p.Toolchains["net"]; !ok {
			p.Toolchains["net"] = netImage
		}
		if err := p.validate(); err != nil {
			return nil, err
		}
		key := [3]string{p.Harness, p.Subscription, p.Provider}
		if _, exists := e.profiles[key]; exists {
			return nil, fmt.Errorf("duplicate profile %q", key)
		}
		e.profiles[key] = p
	}
	return e, nil
}

func (e *Executor) Start(ctx context.Context, offer runnerapi.Offer, report func(runnerapi.SessionReport)) error {
	profile, ok := e.profiles[[3]string{offer.Harness, offer.Subscription, offer.Provider}]
	if !ok {
		return errors.New("no local profile for offered harness, subscription and provider")
	}
	if offer.Task == "" || report == nil || offer.Repo != "" && !validRepo(offer.Repo) ||
		offer.Branch != "" && (offer.Repo == "" || strings.HasPrefix(offer.Branch, "-")) {
		return errors.New("invalid local offer")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	if _, ok := e.active[offer.Task]; ok {
		e.mu.Unlock()
		return errors.New("task already has a local session")
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &session{cancel: cancel, started: make(chan error, 1), created: make(chan struct{})}
	e.active[offer.Task] = s
	e.mu.Unlock()
	go func() {
		terminal, err := e.run(ctx, s, profile, offer, report)
		cancel()
		// If setup failed before create, there is no container to cancel.
		s.finishCreate()
		s.mu.Lock()
		s.finished = true
		clean := s.container == "" || s.removed
		s.mu.Unlock()
		if clean {
			e.forget(offer.Task, s)
		}
		if terminal.Phase != "" {
			report(terminal)
		} else {
			s.started <- err
		}
	}()
	return <-s.started
}

func (e *Executor) forget(task string, s *session) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active[task] == s {
		delete(e.active, task)
	}
}

// finishCreate is only called by the session goroutine.
func (s *session) finishCreate() {
	select {
	case <-s.created:
	default:
		close(s.created)
	}
}

// remove is safe to retry if the local daemon was unavailable.
func (s *session) remove(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.container == "" || s.removed {
		return nil
	}
	_, err := exec.CommandContext(ctx, "docker", "rm", "--force", "--volumes", s.container).Output() // #nosec G204 -- ID returned by Docker.
	if err != nil {
		return fmt.Errorf("remove session container %s: %w", s.container, dockerError(err))
	}
	s.removed = true
	return nil
}

func (e *Executor) Cancel(ctx context.Context, task string) error {
	e.mu.Lock()
	s := e.active[task]
	e.mu.Unlock()
	if s == nil {
		return nil
	}
	s.cancel()
	select {
	case <-s.created:
		if err := s.remove(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		finished := s.finished
		s.mu.Unlock()
		if finished {
			e.forget(task, s)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Executor) prompt(ctx context.Context, offer runnerapi.Offer) ([]byte, error) {
	data, err := executor.TaskPayload(ctx, offer, e.resolve)
	if err != nil {
		return nil, err
	}
	return append([]byte("Perform the offered task in this workspace. End with a JSON object "+executor.ResultFields+"\n"), data...), nil
}

func (e *Executor) run(ctx context.Context, s *session, p Profile, o runnerapi.Offer, report func(runnerapi.SessionReport)) (runnerapi.SessionReport, error) {
	var terminal runnerapi.SessionReport
	started := false
	prompt, runErr := e.prompt(ctx, o)
	if runErr != nil {
		return terminal, runErr
	}
	dir, runErr := os.MkdirTemp(e.dir, "session-")
	if runErr != nil {
		return terminal, runErr
	}
	taskFile := filepath.Join(dir, "task")
	runErr = os.WriteFile(taskFile, prompt, 0600)
	if runErr != nil {
		return terminal, runErr
	}
	defer func() { _ = os.Remove(taskFile) }()
	// The bind mount exposes this single file to the container UID. Its
	// private parent directory prevents any other host user from reaching it.
	runErr = os.Chmod(taskFile, 0444) // #nosec G302 -- read-only single-file mount inside a 0700 directory.
	if runErr != nil {
		return terminal, runErr
	}
	location := filepath.Join(dir, "transcript.jsonl")
	file, runErr := os.OpenFile(location, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600) // #nosec G304 -- private generated directory.
	if runErr != nil {
		return terminal, runErr
	}
	defer func() { _ = file.Close() }()
	login := gitLogin
	if p.Workspace != "" && o.Repo != "" && e.gitAccess.Authenticated() {
		if login, runErr = e.workspaceLogin(ctx, p.Workspace, o.Task, o.Repo); runErr != nil {
			return terminal, runErr
		}
	}
	j := &journal{task: o.Task, location: location, file: file, report: report}
	proxyCtx, closeProxy := context.WithCancel(ctx)
	socket, shutdown, runErr := serveSocket(proxyCtx, sessionProxy{profile: p, repo: o.Repo, branch: o.Branch, access: e.gitAccess, gitTransport: e.gitTransport, login: login, pushed: j.push})
	if runErr != nil {
		closeProxy()
		return terminal, runErr
	}
	defer func() { closeProxy(); shutdown() }()
	// Finish create even if canceled. The returned ID is then available for
	// removal, including when the cancel raced Docker's creation of the container.
	createCtx, done := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	out, runErr := exec.CommandContext(createCtx, "docker", containerArgs(p, o, e.gitAccess, taskFile, socket, e.gitName, e.gitEmail)...).Output() // #nosec G204 -- trusted profiles, argument vector, fixed executable.
	done()
	if runErr != nil {
		runErr = fmt.Errorf("create session container: %w", dockerError(runErr))
		return terminal, runErr
	}
	id := strings.TrimSpace(string(out))
	s.container = id
	s.finishCreate()
	runErr = follow(ctx, id, func(line []byte) error {
		if !started {
			if string(line) != "beekeeper-harness-ready" {
				return errors.New("unexpected output during local checkout")
			}
			started = true
			s.started <- nil
			j.mu.Lock()
			j.update("started", "")
			j.mu.Unlock()
			return nil
		}
		return j.consume(p.Harness, line)
	})
	cleanupCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	stopErr := s.remove(cleanupCtx)
	finish()
	closeProxy()
	shutdown()
	j.mu.Lock()
	defer j.mu.Unlock()
	if !started {
		if runErr == nil {
			runErr = errors.New("container exited before the harness started")
		}
		return terminal, errors.Join(runErr, stopErr)
	}
	terminal = j.snapshot(api.SessionFailed)
	switch {
	case stopErr != nil:
		terminal.Reason = stopErr.Error()
	case ctx.Err() != nil:
		terminal.Phase = api.SessionCanceled
		terminal.Reason = "session canceled"
	case runErr != nil:
		terminal.Reason = runErr.Error()
	case !j.completed || j.result == nil:
		terminal.Reason = "harness exited without a completed turn and structured result"
	default:
		terminal.Phase = api.SessionSucceeded
		terminal.Result = j.result
	}
	j.record(string(terminal.Phase), terminal.Reason)
	if j.err != nil {
		terminal.Phase = api.SessionFailed
		terminal.Result = nil
		terminal.Reason = "could not persist transcript"
	}
	return terminal, stopErr
}

func dockerError(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return err
}

func follow(ctx context.Context, id string, consume func([]byte) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "start", "--attach", id) // #nosec G204 -- ID returned by Docker.
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	lines := bufio.NewScanner(pipe)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		if err = consume(lines.Bytes()); err != nil {
			break
		}
	}
	if err == nil {
		err = lines.Err()
	}
	if err != nil {
		cancel()
	}
	return errors.Join(err, cmd.Wait())
}

func serveSocket(ctx context.Context, h http.Handler) (string, func(), error) {
	// Keep the socket path short enough for sockaddr_un even with a deep store path.
	dir, err := os.MkdirTemp("", "bk-")
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "session.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	if err := os.Chmod(path, 0666); err != nil { // #nosec G302 -- socket inside a private directory, bind-mounted by itself.
		_ = l.Close()
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	server := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() { _ = server.Serve(l) }()
	closeServer := sync.OnceFunc(func() {
		// The owner cancels the base context first, interrupting upstream work.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
		}
		_ = os.RemoveAll(dir)
	})
	return path, closeServer, nil
}
