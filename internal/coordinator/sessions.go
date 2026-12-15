package coordinator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
)

// SessionFilter selects a subject's sessions. Repo and Branch, when set,
// narrow them to the sessions that worked there, as one subject's work can
// span several repositories and branches.
type SessionFilter struct {
	Subject string `json:"subject"`
	Repo    string `json:"repo,omitempty"`
	Branch  string `json:"branch,omitempty"`
}

// SessionView is one agent session as a workflow reads it.
type SessionView struct {
	Name         string                `json:"name"`
	Task         string                `json:"task"`
	Kind         string                `json:"kind"`
	Subject      string                `json:"subject"`
	Repo         string                `json:"repo"`
	Branch       string                `json:"branch"`
	Runner       string                `json:"runner"`
	Host         string                `json:"host"`
	Harness      string                `json:"harness"`
	Model        string                `json:"model"`
	Subscription string                `json:"subscription"`
	State        v1alpha1.SessionPhase `json:"state"`
	Ended        bool                  `json:"ended"`
	Outcome      string                `json:"outcome"`
	Reason       string                `json:"reason"`
	StartedAt    *time.Time            `json:"startedAt"`
	EndedAt      *time.Time            `json:"endedAt"`
	Progress     ProgressView          `json:"progress"`
	Transcript   string                `json:"transcript"`
	// Verified says Beekeeper holds the session's own record of its end,
	// reported by its runner.
	Verified bool `json:"verified"`
}

// SessionList is a subject's sessions, oldest first.
type SessionList struct {
	Count int           `json:"count"`
	Items []SessionView `json:"items"`
}

// ListSessions lists, for the organization's principal, the sessions of a
// subject, as long as Beekeeper keeps them.
func (c *Coordinator) ListSessions(_ context.Context, caller auth.Caller, f SessionFilter) (SessionList, error) {
	if err := c.enter(); err != nil {
		return SessionList{}, err
	}
	defer c.mu.Unlock()
	ns, err := c.PrincipalNamespace(OpListSessions, caller)
	if err != nil {
		return SessionList{}, err
	}
	if f.Subject == "" {
		return SessionList{}, fmt.Errorf("%w: subject is required", ErrInvalid)
	}
	items := []SessionView{}
	for k, s := range c.sessions {
		if k.namespace != ns || s.Spec.Subject != f.Subject {
			continue
		}
		v := c.sessionView(s)
		if f.Repo != "" && v.Repo != f.Repo || f.Branch != "" && v.Branch != f.Branch {
			continue
		}
		items = append(items, v)
	}
	slices.SortFunc(items, func(a, b SessionView) int {
		return cmp.Or(startedAt(a).Compare(startedAt(b)), cmp.Compare(a.Name, b.Name))
	})
	return SessionList{Count: len(items), Items: items}, nil
}

func startedAt(v SessionView) time.Time {
	if v.StartedAt == nil {
		return time.Time{}
	}
	return *v.StartedAt
}

// sessionView runs with c.mu held. A session recorded before sessions kept
// their task's kind, repository and branch takes them from its task.
func (c *Coordinator) sessionView(s *v1alpha1.AgentSession) SessionView {
	spec, status := s.Spec, s.Status
	progress := status.Progress
	t := c.tasks[key{s.Namespace, spec.Task}]
	if t != nil && spec.Kind == "" {
		spec.Kind, spec.Repo, spec.Branch = t.obj.Spec.Kind, t.obj.Spec.Repo, t.obj.Spec.Branch
	}
	if t != nil && t.obj.Status.Session == s.Name && !status.Phase.Ended() {
		progress = currentProgress(t)
	}
	v := SessionView{
		Name: s.Name, Task: spec.Task, Kind: spec.Kind, Subject: spec.Subject, Repo: spec.Repo, Branch: spec.Branch,
		Runner: spec.Runner, Host: spec.Host, Harness: spec.Harness, Model: spec.Model, Subscription: spec.Subscription,
		State: status.Phase, Ended: status.Phase.Ended(), Reason: status.Reason,
		Progress:   ProgressView{Turns: progress.Turns, ToolCalls: progress.ToolCalls, Pushes: progress.Pushes, Tokens: progress.Tokens},
		Transcript: status.Transcript.Location, Verified: status.Verified,
	}
	if v.Ended {
		v.Outcome = strings.ToLower(string(status.Phase))
	}
	if status.StartedAt != nil {
		at := status.StartedAt.UTC()
		v.StartedAt = &at
	}
	if status.EndedAt != nil {
		at := status.EndedAt.UTC()
		v.EndedAt = &at
	}
	return v
}
