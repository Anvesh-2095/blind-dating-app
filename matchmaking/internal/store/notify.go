package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
)

// Notify pushes a notification to whichever pooling instance holds this user's
// SSE stream (§6.1).
//
// FIRE AND FORGET. PUBLISH reports how many subscribers received it, and with
// zero subscribers the message is simply dropped — no queue, no retry, no
// persistence. That is acceptable ONLY because Kafka session-created is the
// durable record: a dropped nudge costs the client a fallback to
// GET /pool/status, which finds the session via matched:{user_id}. Degraded
// latency, not lost data.
//
// Never use this as a system of record. The engine cannot know which instance
// holds a given stream, which is why this is Pub/Sub and not a direct write.
func (s *Store) Notify(ctx context.Context, userID string, n models.Notification) error {
	blob, err := json.Marshal(n)
	if err != nil {
		return fmt.Errorf("marshal notification for %s: %w", userID, err)
	}

	// The subscriber count is deliberately ignored. Zero means the user is not
	// holding a stream right now — they went to the background, or their
	// connection dropped and hb has not lapsed yet — and neither is an error.
	if err := s.rdb.Publish(ctx, NotifyChannel(userID), blob).Err(); err != nil {
		return fmt.Errorf("publish to %s: %w", NotifyChannel(userID), err)
	}
	return nil
}
