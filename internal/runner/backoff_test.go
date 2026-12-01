package runner

import (
	"log/slog"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
)

func TestTokenBackoffCapsAtOneMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &process{log: slog.New(slog.DiscardHandler)}
		var delay time.Duration
		w := &fsnotify.Watcher{}
		for _, want := range []time.Duration{
			250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second,
			4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute,
		} {
			start := time.Now()
			delay = p.waitForToken(t.Context(), w, &responseError{code: http.StatusForbidden, reason: "token_expired"}, delay)
			if got := time.Since(start); got != want {
				t.Fatalf("waited %v, want %v", got, want)
			}
		}
	})
}
