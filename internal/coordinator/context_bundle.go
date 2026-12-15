package coordinator

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/internal/auth"
)

const (
	maxEarlierSessions = 5
	maxBundleBytes     = 16 * 1024
)

// ContextBundleResult carries a stateless reference and the current view of its contents.
type ContextBundleResult struct {
	Bundle   string          `json:"bundle"`
	Contents json.RawMessage `json:"contents"`
}

// ContextBundle previews an organization's bundle using only the leader's in-memory state.
func (c *Coordinator) ContextBundle(_ context.Context, caller auth.Caller, args map[string]json.RawMessage) (ContextBundleResult, error) {
	ns, err := c.PrincipalNamespace(OpContextBundle, caller)
	if err != nil {
		return ContextBundleResult{}, err
	}
	in, err := parseContextInputs(args)
	if err != nil {
		return ContextBundleResult{}, err
	}
	ref, err := in.reference()
	if err != nil {
		return ContextBundleResult{}, err
	}
	if err := c.enter(); err != nil {
		return ContextBundleResult{}, err
	}
	defer c.mu.Unlock()
	contents, err := c.assembleBundle(ns, "", in)
	return ContextBundleResult{Bundle: ref, Contents: contents}, err
}

type earlierSession struct {
	Handle     string             `json:"handle"`
	Kind       string             `json:"kind"`
	Class      v1alpha1.TaskClass `json:"class"`
	State      v1alpha1.TaskPhase `json:"state"`
	Reason     string             `json:"reason,omitempty"`
	EndedAt    *metav1.Time       `json:"endedAt,omitempty"`
	Transcript string             `json:"transcript,omitempty"`
	Result     *ResultView        `json:"result,omitempty"`
}

type bundleContents struct {
	Version      int    `json:"version"`
	Organization string `json:"organization"`
	contextInputs
	EarlierSessions []earlierSession `json:"earlierSessions"`
	Truncated       bool             `json:"truncated,omitempty"`
}

// assembleBundle runs with c.mu held. The task receiving an offer is never its own history.
func (c *Coordinator) assembleBundle(namespace, receivingTask string, in contextInputs) (json.RawMessage, error) {
	b := bundleContents{Version: 1, Organization: c.organization(namespace), contextInputs: in, EarlierSessions: []earlierSession{}}
	if in.Issue != "" {
		var matches []*v1alpha1.AgentTask
		for k, t := range c.tasks {
			if k.namespace == namespace && k.name != receivingTask && t.obj.Spec.Subject == in.Issue {
				matches = append(matches, t.obj)
			}
		}
		slices.SortFunc(matches, func(a, b *v1alpha1.AgentTask) int {
			return cmp.Or(queuedAt(b).Compare(queuedAt(a)), cmp.Compare(a.Name, b.Name))
		})
		b.Truncated = len(matches) > maxEarlierSessions
		for _, t := range matches[:min(len(matches), maxEarlierSessions)] {
			s := earlierSession{Handle: t.Name, Kind: t.Spec.Kind, Class: t.Spec.Class, State: phaseOf(t),
				Reason: t.Status.Reason, EndedAt: t.Status.EndedAt, Result: resultView(t.Status.Result)}
			if session := c.sessions[key{namespace, t.Status.Session}]; session != nil && session.Spec.Task == t.Name {
				s.Transcript = session.Status.Transcript.Location
			}
			b.EarlierSessions = append(b.EarlierSessions, s)
		}
	}
	return b.encode()
}

func (b bundleContents) encode() (json.RawMessage, error) {
	for {
		data, err := json.Marshal(b)
		if err != nil || len(data) <= maxBundleBytes {
			return data, err
		}
		b.Truncated = true
		n := len(b.EarlierSessions)
		if n == 0 {
			return nil, fmt.Errorf("%w: bundle metadata exceeds %d bytes", ErrInvalid, maxBundleBytes)
		}
		if result := b.EarlierSessions[0].Result; n == 1 && result != nil && (result.Summary != "" || result.Record != "") {
			// The review record is on the pull request; the summary says
			// what the session did, so it is kept as far as it fits.
			summary := result.Summary
			result.Summary, result.Record = "", ""
			base, err := json.Marshal(b)
			if err != nil {
				return nil, err
			}
			if room := maxBundleBytes - len(base); room >= 0 {
				result.Summary = summaryPrefix(summary, room)
				return json.Marshal(b)
			}
		}
		// The newest session can itself be too large even without its summary.
		b.EarlierSessions = b.EarlierSessions[:n-1]
	}
}

// summaryPrefix fits whole characters in the remaining encoded JSON string bytes.
func summaryPrefix(summary string, room int) string {
	runes := []rune(summary)
	n := sort.Search(min(len(runes), room), func(i int) bool {
		quoted, _ := json.Marshal(string(runes[:i+1]))
		return len(quoted)-2 > room // Exclude the surrounding quotes.
	})
	return string(runes[:n])
}
