package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

var (
	credentials = regexp.MustCompile(`(?i)(?:bearer\s+|basic\s+|(?:api[_-]?key|password|token|secret)\s*["']?\s*[:=]\s*["']?)[^\s"',;}]+|(?:github_pat_|gh[pousr]_|sk-)[A-Za-z0-9_-]{8,}|https?://[^\s/@]+:[^\s/@]+@`)
	privateKey  = regexp.MustCompile(`(?s)-----BEGIN [^-]*PRIVATE KEY-----.*?(?:-----END [^-]*PRIVATE KEY-----|$)`)
)

func redact(s string) string {
	return credentials.ReplaceAllString(privateKey.ReplaceAllString(s, "[redacted]"), "[redacted]")
}

// journal serializes the harness stream and confirmed pushes from the proxy.
// Only normalized events and redacted assistant text are persisted. CLI stderr,
// model requests, tool arguments and tool output can contain arbitrary credentials.
type journal struct {
	mu             sync.Mutex
	task, location string
	file           io.Writer
	report         func(runnerapi.SessionReport)
	progress       api.Progress
	result         *api.Result
	err            error
	completed      bool
}

func (j *journal) record(event, text string) {
	if j.err != nil {
		return
	}
	entry := struct {
		Event    string       `json:"event"`
		Text     string       `json:"text,omitempty"`
		Progress api.Progress `json:"progress"`
	}{event, text, j.progress}
	j.err = json.NewEncoder(j.file).Encode(entry)
}

func (j *journal) snapshot(phase api.SessionPhase) runnerapi.SessionReport {
	return runnerapi.SessionReport{Task: j.task, Phase: phase, Progress: j.progress, Transcript: api.Transcript{Location: j.location}}
}

func (j *journal) push() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.progress.Pushes++
	if j.progress.FirstPushAt == nil {
		t := metav1.Now()
		j.progress.FirstPushAt = &t
	}
	j.update("push", "")
}

func (j *journal) update(event, text string) {
	t := metav1.Now()
	j.progress.UpdatedAt = &t
	j.record(event, text)
	j.report(j.snapshot(api.SessionRunning))
}

func (j *journal) assistant(text string) {
	if text == "" {
		return
	}
	// A later assistant message supersedes an earlier answer. Do not
	// accidentally publish an intermediate result after a malformed final one.
	j.result = nil
	var result api.Result
	if json.Unmarshal([]byte(text), &result) == nil && strings.TrimSpace(result.Summary) != "" {
		redactResult(&result)
		j.result = &result
	}
	j.record("assistant", redact(text))
}

// redactResult redacts every text of a result the agent wrote.
func redactResult(r *api.Result) {
	for _, field := range []*string{&r.Summary, &r.Head, &r.Verdict, &r.Record, &r.Culprit} {
		*field = redact(*field)
	}
	for _, list := range [][]string{r.Commits, r.Findings, r.Questions} {
		for i := range list {
			list[i] = redact(list[i])
		}
	}
	for i := range r.Proofs {
		p := &r.Proofs[i]
		p.Item.Text, p.Item.Proof, p.Answer = redact(p.Item.Text), redact(p.Item.Proof), redact(p.Answer)
	}
}

type usage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
}

func (u usage) total() int64 { return u.Input + u.Output + u.CacheRead + u.CacheWrite }

func (j *journal) consume(harness string, line []byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	var e struct {
		Type    string
		Item    struct{ Type, Text string }
		Message struct {
			Role, StopReason string
			Content          []struct{ Type, Text string }
			Usage            struct{ TotalTokens int64 }
		}
		Usage           usage
		Result, Subtype string
		IsError         bool  `json:"is_error"`
		NumTurns        int32 `json:"num_turns"`
	}
	if err := json.Unmarshal(line, &e); err != nil {
		return errors.New("invalid harness JSON event")
	}
	before := j.progress
	switch harness {
	case codex:
		switch e.Type {
		case "item.completed":
			switch e.Item.Type {
			case "agent_message":
				j.assistant(e.Item.Text)
			case "command_execution", "mcp_tool_call", "file_change", "web_search", "collab_tool_call":
				j.progress.ToolCalls++
			}
		case "turn.completed":
			j.progress.Turns++
			j.progress.Tokens += e.Usage.total()
			j.completed = true
		case "turn.failed", "error":
			return errors.New("codex reported a failed turn")
		}
	case claude:
		switch e.Type {
		case "assistant":
			for _, block := range e.Message.Content {
				switch block.Type {
				case "tool_use":
					j.progress.ToolCalls++
				case "text":
					j.assistant(block.Text)
				}
			}
			j.progress.Turns++
		case "result":
			if e.IsError || e.Subtype != "success" {
				return errors.New("claude reported a failed turn")
			}
			j.assistant(e.Result)
			j.progress.Turns = e.NumTurns
			j.progress.Tokens = e.Usage.total()
			j.completed = true
		}
	case omp:
		switch e.Type {
		case "tool_execution_start":
			j.progress.ToolCalls++
		case "message_end":
			if e.Message.Role == "assistant" {
				if e.Message.StopReason == "error" || e.Message.StopReason == "aborted" {
					return errors.New("OMP reported a failed turn")
				}
				for _, block := range e.Message.Content {
					if block.Type == "text" {
						j.assistant(block.Text)
					}
				}
				j.progress.Turns++
				j.progress.Tokens += e.Message.Usage.TotalTokens
				j.completed = e.Message.StopReason == "stop" || e.Message.StopReason == "length"
			}
		}
	}
	if j.progress != before {
		j.update("progress", "")
	}
	if j.err != nil {
		return fmt.Errorf("write transcript: %w", j.err)
	}
	return nil
}
