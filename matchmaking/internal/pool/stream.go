package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
)

// ErrClientGone reports that the held connection went away. Expected, not a
// failure: a dropped connection does NOT dequeue the user (invariant 7) — their
// hb key is left to lapse on its own TTL so a reconnect can resume the same
// queue position.
var ErrClientGone = errors.New("client disconnected")

// Stream writes Server-Sent Events down one held connection.
//
// SSE rather than WebSocket (04 §4.6): the traffic is genuinely one-directional
// — the server pushes match and exhausted, while the client's replies (choose
// overnight, exit, heartbeat) are ordinary POSTs. SSE is plain HTTP, so it
// needs no upgrade handshake and no third-party library.
//
// A Stream belongs to exactly one request goroutine and is NOT safe for
// concurrent use. Everything reaches it through Run's single loop.
type Stream struct {
	w            gin.ResponseWriter
	reqCtx       context.Context
	pingInterval time.Duration

	// err holds the first write failure. Run's onEvent callback returns only a
	// stop bool and cannot report an error, so Send records it here and Run
	// surfaces it on return.
	err error
}

// NewStream sets the SSE headers and opens the response.
//
// Headers are flushed immediately so the client sees 200 and knows the stream
// is live, rather than waiting on the first event.
func NewStream(c *gin.Context, pingInterval time.Duration) *Stream {
	h := c.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	// Without this nginx buffers the whole response before forwarding any of
	// it, turning a live stream into one delivery at the very end.
	h.Set("X-Accel-Buffering", "no")

	c.Writer.WriteHeader(http.StatusOK)
	c.Writer.Flush()

	return &Stream{
		w:            c.Writer,
		reqCtx:       c.Request.Context(),
		pingInterval: pingInterval,
	}
}

// Send writes one event and flushes it.
//
// Frame format is exact:
//
//	event: match\n
//	data: {"session_id":"..."}\n
//	\n
//
// THE TRAILING BLANK LINE TERMINATES THE EVENT. Without it the client holds a
// half-read frame indefinitely — no error anywhere, the event simply never
// arrives.
//
// A write error means the client is gone. It is returned, never retried.
func (s *Stream) Send(event string, data any) error {
	if s.err != nil {
		return s.err
	}

	// json.Marshal produces compact output with newlines inside strings escaped
	// as \n, so the payload is always a single line. A raw newline here would
	// split one event into two malformed frames.
	blob, err := json.Marshal(data)
	if err != nil {
		s.err = fmt.Errorf("marshal %s event: %w", event, err)
		return s.err
	}

	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, blob); err != nil {
		s.err = fmt.Errorf("write %s event: %w", event, err)
		return s.err
	}

	// Go buffers the response body. Without this the event waits in memory
	// until the buffer fills or the handler returns — which for a stream held
	// open for the length of a search means the client sees nothing at all.
	s.w.Flush()
	return nil
}

// Run pumps notifications and pings until the stream ends.
//
// Returns nil for a clean stop (onEvent said so), ErrClientGone when the
// connection dropped or the server is shutting down, or a write error.
//
// Run decides nothing about WHAT to send — onEvent owns that (T7), so this
// stays free of business rules.
func (s *Stream) Run(
	ctx context.Context,
	notifications <-chan models.Notification,
	onEvent func(models.Notification) (stop bool),
) error {
	// SSE has no protocol-level keepalive, so an idle connection looks dead to
	// proxies and gets reaped. A periodic comment-free ping keeps it open
	// (04 §4.6).
	interval := s.pingInterval
	if interval <= 0 {
		// time.NewTicker panics on a non-positive duration, and a
		// misconfigured value should not take the process down.
		interval = 20 * time.Second
	}
	ping := time.NewTicker(interval)
	defer ping.Stop()

	for {
		select {
		// Client disconnected. Go's HTTP server cancels this when the
		// connection drops — and it is the ONLY reliable signal, because a
		// write to a dead connection succeeds into the kernel buffer and only
		// errors much later, if ever.
		case <-s.reqCtx.Done():
			return ErrClientGone

		// Server shutting down (the SIGTERM drain, 04 §2.2).
		case <-ctx.Done():
			return ErrClientGone

		case n, ok := <-notifications:
			if !ok {
				// Registry.Remove or Close closed the channel.
				return ErrClientGone
			}
			if stop := onEvent(n); stop {
				return s.err
			}
			if s.err != nil {
				// onEvent called Send and it failed; the callback's signature
				// has no way to say so.
				return s.err
			}

		case <-ping.C:
			if err := s.Send(models.EventPing, struct{}{}); err != nil {
				return err
			}
		}
	}
}

// Err reports the first write failure, if any.
func (s *Stream) Err() error { return s.err }
