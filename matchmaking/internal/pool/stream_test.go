package pool

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
)

func init() { gin.SetMode(gin.TestMode) }

// newTestStream wires a Stream to a recorder, returning the stream, the
// recorder, and a cancel func that simulates the client disconnecting.
func newTestStream(t *testing.T, ping time.Duration) (*Stream, *httptest.ResponseRecorder, context.CancelFunc) {
	t.Helper()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	reqCtx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/pool/join", nil).WithContext(reqCtx)

	return NewStream(c, ping), rec, cancel
}

// TestStreamHeaders — X-Accel-Buffering is the one people forget, and its
// absence silently converts a live stream into a single delivery at the end.
func TestStreamHeaders(t *testing.T) {
	_, rec, cancel := newTestStream(t, time.Second)
	defer cancel()

	want := map[string]string{
		"Content-Type":      "text/event-stream",
		"Cache-Control":     "no-cache",
		"Connection":        "keep-alive",
		"X-Accel-Buffering": "no",
	}
	for header, value := range want {
		if got := rec.Header().Get(header); got != value {
			t.Errorf("header %s = %q, want %q", header, got, value)
		}
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}

// TestStreamFrameFormat pins the exact bytes on the wire.
//
// THE TRAILING BLANK LINE IS THE POINT. Without it a client holds a half-read
// frame forever — no error, no timeout, the event simply never arrives. That
// failure is invisible from the server side, so this assertion is the only
// thing standing between it and production.
func TestStreamFrameFormat(t *testing.T) {
	s, rec, cancel := newTestStream(t, time.Second)
	defer cancel()

	if err := s.Send(models.EventMatch, models.MatchEvent{
		SessionID: "9c8b7a6d",
		RequestID: "a1b2c3d4",
	}); err != nil {
		t.Fatal(err)
	}

	got := rec.Body.String()
	want := "event: match\n" +
		`data: {"session_id":"9c8b7a6d","request_id":"a1b2c3d4"}` + "\n" +
		"\n"

	if got != want {
		t.Errorf("frame mismatch\n got: %q\nwant: %q", got, want)
	}
	if !strings.HasSuffix(got, "\n\n") {
		t.Error("frame must end with a blank line or the client never sees the event")
	}
}

// TestStreamPayloadStaysOnOneLine — a raw newline inside data: would split one
// event into two malformed frames. json.Marshal escapes them; this proves it.
func TestStreamPayloadStaysOnOneLine(t *testing.T) {
	s, rec, cancel := newTestStream(t, time.Second)
	defer cancel()

	if err := s.Send("test", map[string]string{"text": "line one\nline two"}); err != nil {
		t.Fatal(err)
	}

	body := rec.Body.String()
	// event line + data line + terminating blank = exactly 3 newlines.
	if n := strings.Count(body, "\n"); n != 3 {
		t.Errorf("frame has %d newlines, want 3 — payload leaked a raw newline: %q", n, body)
	}
}

// TestStreamRunStopsOnCallback — a MATCH is terminal (T7 returns stop=true).
func TestStreamRunStopsOnCallback(t *testing.T) {
	s, rec, cancel := newTestStream(t, time.Minute)
	defer cancel()

	notifications := make(chan models.Notification, 1)
	notifications <- models.Notification{Type: models.EventMatch, SessionID: "s1"}

	err := s.Run(context.Background(), notifications, func(n models.Notification) bool {
		_ = s.Send(models.EventMatch, models.MatchEvent{SessionID: n.SessionID})
		return true // terminal
	})
	if err != nil {
		t.Fatalf("clean stop should return nil, got %v", err)
	}
	if !strings.Contains(rec.Body.String(), `"session_id":"s1"`) {
		t.Error("the match event was not written")
	}
}

// TestStreamRunContinuesOnExhausted — EXHAUSTED must NOT close the stream. The
// user stays queued while deciding and the engine keeps evaluating them at
// k=max (04 §7), so a match arriving mid-dialog is free upside.
func TestStreamRunContinuesOnExhausted(t *testing.T) {
	s, _, cancel := newTestStream(t, time.Minute)

	notifications := make(chan models.Notification, 1)
	notifications <- models.Notification{Type: models.EventExhausted}

	seen := make(chan struct{})
	go func() {
		_ = s.Run(context.Background(), notifications, func(n models.Notification) bool {
			close(seen)
			return false // keep the connection open
		})
	}()

	select {
	case <-seen:
	case <-time.After(time.Second):
		t.Fatal("callback was never invoked")
	}

	// Still running — only the disconnect below should end it.
	cancel()
}

// TestStreamRunDetectsDisconnect — a write to a dead connection succeeds into
// the kernel buffer, so the request context is the ONLY reliable signal.
func TestStreamRunDetectsDisconnect(t *testing.T) {
	s, _, cancel := newTestStream(t, time.Minute)

	done := make(chan error, 1)
	go func() {
		done <- s.Run(context.Background(), make(chan models.Notification), func(models.Notification) bool {
			return false
		})
	}()

	cancel() // client goes away

	select {
	case err := <-done:
		if !errors.Is(err, ErrClientGone) {
			t.Errorf("got %v, want ErrClientGone", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not notice the disconnect")
	}
}

// TestStreamRunStopsOnShutdown — the SIGTERM drain (04 §2.2) cancels the server
// context; held streams must unwind rather than hang the shutdown.
func TestStreamRunStopsOnShutdown(t *testing.T) {
	s, _, cancel := newTestStream(t, time.Minute)
	defer cancel()

	srvCtx, shutdown := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- s.Run(srvCtx, make(chan models.Notification), func(models.Notification) bool {
			return false
		})
	}()

	shutdown()

	select {
	case err := <-done:
		if !errors.Is(err, ErrClientGone) {
			t.Errorf("got %v, want ErrClientGone", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run ignored server shutdown")
	}
}

// TestStreamPings — SSE has no protocol keepalive, so proxies reap an idle
// connection. 04 §4.6 requires an explicit ping.
func TestStreamPings(t *testing.T) {
	s, rec, cancel := newTestStream(t, 20*time.Millisecond)

	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	_ = s.Run(context.Background(), make(chan models.Notification), func(models.Notification) bool {
		return false
	})

	if n := strings.Count(rec.Body.String(), "event: ping"); n < 2 {
		t.Errorf("got %d pings in 150ms at a 20ms interval, want at least 2", n)
	}
}

// TestStreamZeroPingIntervalDoesNotPanic — time.NewTicker panics on a
// non-positive duration. A misconfigured SSE_PING must not take the process
// down mid-request.
func TestStreamZeroPingIntervalDoesNotPanic(t *testing.T) {
	s, _, cancel := newTestStream(t, 0)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Run(context.Background(), make(chan models.Notification), func(models.Notification) bool {
			return false
		})
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run hung with a zero ping interval")
	}
}
