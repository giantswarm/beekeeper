package local

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	api "github.com/giantswarm/beekeeper/api/v1alpha1"
	"github.com/giantswarm/beekeeper/pkg/runnerapi"
)

// Claude and the platform's OMP provider both use the Messages API. Run the
// shipped CLI binaries to exercise their real configuration and output formats.
func TestDockerMessages(t *testing.T) {
	if os.Getenv("BEEKEEPER_LOCAL_DOCKER_TEST") != "1" {
		t.Skip("requires Docker and pinned platform images")
	}
	server := httptest.NewServer(http.HandlerFunc(messagesFixture))
	defer server.Close()
	for _, name := range []string{claude, omp} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			p := Profile{Harness: name, Provider: "anthropic", Model: "claude-sonnet-4-5", Subscription: testSub, Origin: server.URL}
			e, err := New(Config{Directory: filepath.Join(t.TempDir(), "sessions"), Profiles: []Profile{p}})
			if err != nil {
				t.Fatal(err)
			}
			reports := make(chan runnerapi.SessionReport, 32)
			o := runnerapi.Offer{Task: "messages", Kind: "test", Subject: "Return a result", Harness: name, Provider: p.Provider, Subscription: testSub}
			if err := e.Start(ctx, o, func(r runnerapi.SessionReport) { reports <- r }); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = e.Cancel(context.Background(), o.Task) }()
			for {
				select {
				case r := <-reports:
					if !r.Phase.Ended() {
						continue
					}
					if r.Phase != api.SessionSucceeded || r.Result == nil || r.Result.Summary != "Finished" || r.Progress.Turns < 1 {
						b, _ := os.ReadFile(r.Transcript.Location) // #nosec G304 -- path produced by this session.
						t.Fatalf("report %+v transcript %s", r, b)
					}
					return
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		})
	}
}

func messagesFixture(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/messages" {
		http.NotFound(w, r)
		return
	}
	var request struct{ Stream bool }
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	msg := map[string]any{eventType: messageField, "id": "msg_1", "model": "claude-sonnet-4-5", "role": "assistant", "stop_reason": nil, "content": []any{}, usageField: map[string]int{"input_tokens": 11, outputTokens: 0}}
	if !request.Stream {
		msg["stop_reason"] = "end_turn"
		msg["content"] = []map[string]string{{eventType: textField, textField: testResult}}
		w.Header().Set("Content-Type", jsonMedia)
		_ = json.NewEncoder(w).Encode(msg)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(typ string, fields map[string]any) {
		fields[eventType] = typ
		data, _ := json.Marshal(fields)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, data)
	}
	emit("message_start", map[string]any{messageField: msg})
	emit("content_block_start", map[string]any{indexField: 0, "content_block": map[string]string{eventType: textField, textField: ""}})
	emit("content_block_delta", map[string]any{indexField: 0, "delta": map[string]string{eventType: "text_delta", textField: testResult}})
	emit("content_block_stop", map[string]any{indexField: 0})
	emit("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, usageField: map[string]int{outputTokens: 4}})
	emit("message_stop", map[string]any{})
}
