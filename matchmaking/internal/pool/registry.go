// Package pool implements the Spatial Pooling Service: join, re-attach, leave,
// the held SSE stream, and the fan-out that routes engine notifications to it.
package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"github.com/redis/go-redis/v9"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// notifyBuffer is 1 on purpose.
//
// A searching user receives at most one terminal event (MATCH) and possibly one
// EXHAUSTED prompt, seconds apart — there is no burst to absorb. A deeper buffer
// would only delay the moment a stalled reader is noticed.
const notifyBuffer = 1

// Registry routes engine notifications to the SSE stream holding each user.
//
// INVARIANT 5: ONE PubSub per instance, with channels added and removed as
// users join and leave — never one Subscribe() per user. In go-redis a
// connection in subscribe mode cannot serve normal commands, so every
// Subscribe() call allocates a dedicated TCP connection. At 10,000 concurrent
// searchers that is 10,000 connections against a default maxclients of 10,000:
// the service would fail precisely when it started succeeding.
//
// Per-user CHANNELS are still used (rather than one broadcast channel) so Redis
// does the filtering — this instance is never woken for a user it does not hold.
type Registry struct {
	// mu guards chans. It also serialises delivery against removal: Run sends
	// under RLock and Remove closes under Lock, which is what makes
	// close-during-send impossible. See Remove.
	mu    sync.RWMutex
	chans map[string]chan models.Notification

	ps  *redis.PubSub
	log *slog.Logger
}

// NewRegistry opens the instance's single PubSub connection.
//
// No channels are subscribed yet; Add attaches them. Call Run in a goroutine to
// start delivering.
func NewRegistry(ctx context.Context, rdb *redis.Client, log *slog.Logger) *Registry {
	return &Registry{
		chans: make(map[string]chan models.Notification),
		ps:    rdb.Subscribe(ctx),
		log:   log,
	}
}

// Add subscribes the user's notify channel and returns the stream to read from.
//
// Subscribing BEFORE returning matters: 04 §4.1 folds enqueue and stream into
// one request precisely so there is no window where a user is queued but
// nothing is listening. A match landing in such a gap publishes to zero
// subscribers and is lost, silently degrading that user to polling.
//
// Adding a user who is already present returns the existing channel rather than
// replacing it — a re-attach (invariant 8) must not orphan the stream the
// previous connection is still reading.
func (r *Registry) Add(ctx context.Context, userID string) (<-chan models.Notification, error) {
	r.mu.Lock()
	if existing, ok := r.chans[userID]; ok {
		r.mu.Unlock()
		return existing, nil
	}
	ch := make(chan models.Notification, notifyBuffer)
	r.chans[userID] = ch
	r.mu.Unlock()

	if err := r.ps.Subscribe(ctx, store.NotifyChannel(userID)); err != nil {
		// Roll back so the map never holds a user Redis is not feeding.
		r.mu.Lock()
		if cur, ok := r.chans[userID]; ok && cur == ch {
			delete(r.chans, userID)
			close(ch)
		}
		r.mu.Unlock()
		return nil, fmt.Errorf("subscribe notify channel for %s: %w", userID, err)
	}

	obs.SSEConnections.Inc()
	return ch, nil
}

// Remove unsubscribes the user and closes their channel. Idempotent.
//
// WHY THE CLOSE HAPPENS UNDER THE WRITE LOCK: Run sends to these channels from
// another goroutine, and sending on a closed channel PANICS the process — it is
// not a recoverable error. Deleting from the map under a lock and then closing
// outside it leaves a window where Run already holds the channel and sends into
// it after the close. Closing while holding the write lock, with Run sending
// only under the read lock, makes the two mutually exclusive by construction.
//
// This is only safe because Run's send is non-blocking; holding a lock across a
// blocking send would deadlock every other user on the instance.
//
// Idempotency is required, not defensive: leave-then-disconnect is the normal
// sequence, so Remove is routinely called twice for the same user.
func (r *Registry) Remove(ctx context.Context, userID string) {
	r.mu.Lock()
	ch, ok := r.chans[userID]
	if ok {
		delete(r.chans, userID)
		close(ch)
	}
	r.mu.Unlock()

	if !ok {
		return
	}
	obs.SSEConnections.Dec()

	if err := r.ps.Unsubscribe(ctx, store.NotifyChannel(userID)); err != nil {
		// Not fatal. A lingering subscription costs one wasted delivery that
		// dispatch will drop for want of a channel; the connection itself is
		// shared and unaffected.
		r.log.Warn("unsubscribe failed", "user_id", userID, "err", err)
	}
}

// Run delivers messages until ctx is cancelled or the PubSub closes.
// Intended to be called once per instance, in its own goroutine.
func (r *Registry) Run(ctx context.Context) {
	msgs := r.ps.Channel()
	r.log.Info("notification fan-out started")

	for {
		select {
		case <-ctx.Done():
			r.log.Info("notification fan-out stopping", "reason", ctx.Err())
			return
		case msg, ok := <-msgs:
			if !ok {
				r.log.Info("notification fan-out stopping", "reason", "pubsub closed")
				return
			}
			r.dispatch(msg)
		}
	}
}

// dispatch routes one message to the user named by its CHANNEL.
func (r *Registry) dispatch(msg *redis.Message) {
	userID, ok := store.UserIDFromNotifyChannel(msg.Channel)
	if !ok {
		r.log.Warn("message on an unexpected channel", "channel", msg.Channel)
		return
	}

	var n models.Notification
	if err := json.Unmarshal([]byte(msg.Payload), &n); err != nil {
		r.log.Warn("undecodable notification", "user_id", userID, "err", err)
		return
	}

	// RLock spans the send. See Remove for why that is load-bearing rather
	// than merely tidy.
	r.mu.RLock()
	defer r.mu.RUnlock()

	ch, held := r.chans[userID]
	if !held {
		// Normal: the user left, or was never on this instance. Redis fans a
		// publish out to every subscriber, and a lingering subscription after a
		// failed Unsubscribe lands here too.
		return
	}

	select {
	case ch <- n:
	default:
		// Buffer full means the SSE writer is not reading. Dropping is correct:
		// Kafka session-created is the durable record (04 §5.1), so the client
		// falls back to GET /pool/status and still finds its session. Blocking
		// here would stall delivery for every other user on this instance.
		r.log.Warn("notification dropped, stream not reading",
			"user_id", userID, "type", n.Type)
	}
}

// Count reports how many streams this instance holds. Feeds mm_sse_connections
// and the autoscaling signal (04 §12).
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.chans)
}

// Close shuts the PubSub and closes every remaining stream.
//
// Closing the channels is what lets held SSE writers observe end-of-stream and
// return, rather than blocking until their request context is cancelled.
func (r *Registry) Close() error {
	r.mu.Lock()
	for userID, ch := range r.chans {
		close(ch)
		delete(r.chans, userID)
	}
	r.mu.Unlock()

	obs.SSEConnections.Set(0)
	return r.ps.Close()
}
