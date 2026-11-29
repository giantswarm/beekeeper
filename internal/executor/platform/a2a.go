package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	pb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// The runner supplies an authenticated connection to its configured A2A edge.
// No address or credential from a task or tool response is used to dial.
func versioned(ctx context.Context) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set("a2a-version", "1.0")
	return metadata.NewOutgoingContext(ctx, md)
}

type observation struct {
	state pb.TaskState
	text  string
}

func partsText(parts []*pb.Part) string {
	var text strings.Builder
	for _, p := range parts {
		text.WriteString(p.GetText())
	}
	return text.String()
}

func fromStatus(s *pb.TaskStatus) observation {
	return observation{s.GetState(), partsText(s.GetMessage().GetParts())}
}

func fromTask(task *pb.Task) observation {
	o := fromStatus(task.GetStatus())
	if o.text == "" {
		var texts []string
		for _, artifact := range task.GetArtifacts() {
			if text := partsText(artifact.GetParts()); text != "" {
				texts = append(texts, text)
			}
		}
		o.text = strings.Join(texts, "\n")
	}
	return o
}

func eventStatus(event *pb.StreamResponse) (id, contextID string, o observation) {
	if task := event.GetTask(); task != nil {
		return task.GetId(), task.GetContextId(), fromTask(task)
	}
	update := event.GetStatusUpdate()
	return update.GetTaskId(), update.GetContextId(), fromStatus(update.GetStatus())
}

func (o observation) phase() api.SessionPhase {
	switch o.state {
	case pb.TaskState_TASK_STATE_COMPLETED:
		return api.SessionSucceeded
	case pb.TaskState_TASK_STATE_CANCELED:
		return api.SessionCanceled
	case pb.TaskState_TASK_STATE_FAILED, pb.TaskState_TASK_STATE_REJECTED, pb.TaskState_TASK_STATE_INPUT_REQUIRED, pb.TaskState_TASK_STATE_AUTH_REQUIRED:
		return api.SessionFailed
	default:
		return ""
	}
}

// trailingObject finds the opening brace of the final object, ignoring braces
// in JSON strings. Scanning from the end keeps arbitrary prose out of the JSON
// and avoids repeatedly decoding overlapping candidates.
func trailingObject(reply string) string {
	text := strings.TrimSpace(reply)
	text = strings.TrimSpace(strings.TrimSuffix(text, "```"))
	if !strings.HasSuffix(text, "}") {
		return ""
	}
	depth := 0
	quoted := false
	for i := len(text) - 1; i >= 0; i-- {
		switch {
		case text[i] == '"':
			end := i
			for i > 0 && text[i-1] == '\\' {
				i--
			}
			if (end-i)%2 == 0 {
				quoted = !quoted
			}
		case !quoted && text[i] == '}':
			depth++
		case !quoted && text[i] == '{':
			depth--
			if depth == 0 {
				return text[i:]
			}
		}
	}
	return ""
}

func (o observation) outcome(report runnerapi.SessionReport) runnerapi.SessionReport {
	report.Phase = o.phase()
	if report.Phase == api.SessionSucceeded {
		var result api.Result
		object := trailingObject(o.text)
		if object == "" || json.Unmarshal([]byte(object), &result) != nil || result.Summary == "" {
			result = api.Result{Summary: o.text}
		}
		report.Result = &result
	} else {
		report.Reason = o.state.String()
		if o.text != "" {
			report.Reason += ": " + o.text
		}
	}
	return report
}

func (r turnRef) check(id, contextID string) error {
	if id != r.ID || contextID != r.Context {
		return errors.New("A2A response belongs to a different task or context")
	}
	return nil
}

func (e *Executor) subscribe(ctx context.Context, ref turnRef) (observation, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := e.config.A2A.SubscribeToTask(versioned(ctx), &pb.SubscribeToTaskRequest{Tenant: ref.Tenant, Id: ref.ID})
	if err != nil {
		return observation{}, err
	}
	for {
		event, err := stream.Recv()
		if err != nil {
			return observation{}, err
		}
		if event.GetTask() == nil && event.GetStatusUpdate() == nil {
			continue
		}
		id, contextID, o := eventStatus(event)
		if err := ref.check(id, contextID); err != nil {
			return observation{}, err
		}
		if o.phase() != "" {
			return o, nil
		}
	}
}

func (e *Executor) recorded(ctx context.Context, ref turnRef) (observation, error) {
	var noHistory int32
	task, err := e.config.A2A.GetTask(versioned(ctx), &pb.GetTaskRequest{Tenant: ref.Tenant, Id: ref.ID, HistoryLength: &noHistory})
	if err != nil {
		return observation{}, err
	}
	return fromTask(task), ref.check(task.GetId(), task.GetContextId())
}

func transient(err error) bool {
	code := status.Code(err)
	return errors.Is(err, io.EOF) || code == codes.Unavailable || code == codes.DeadlineExceeded
}

func (e *Executor) follow(ctx context.Context, ref turnRef, first observation) (observation, error) {
	if first.phase() != "" {
		return first, nil
	}
	for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
		o, err := e.subscribe(ctx, ref)
		if err == nil {
			// kagent can put the final reply in artifacts on the recorded task.
			if o.state == pb.TaskState_TASK_STATE_COMPLETED && o.text == "" {
				if stored, readErr := e.recorded(ctx, ref); readErr == nil && stored.state == o.state {
					return stored, nil
				}
			}
			return o, nil
		}
		if ctx.Err() != nil || (!transient(err) && status.Code(err) != codes.FailedPrecondition) {
			return observation{}, err
		}
		// A late subscriber can be refused because the turn already ended.
		// A dropped stream can also have missed the final event.
		o, readErr := e.recorded(ctx, ref)
		if readErr == nil && o.phase() != "" {
			return o, nil
		}
		if readErr != nil && !transient(readErr) {
			return observation{}, readErr
		}
		if !transient(err) && readErr == nil {
			return observation{}, fmt.Errorf("A2A subscription ended without an outcome: %w", errors.Join(err, readErr))
		}
		select {
		case <-ctx.Done():
			return observation{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}
