// Package events defines the outbound event contract and a no-op producer.
//
// Pooling and the engine both emit events, but neither should need a running
// Kafka broker to build or test. NewNoop logs what it would have published and
// returns nil; swapping in a real producer later is one line in each main().
//
// Kafka is the DURABLE record (04 §5.1). Redis Pub/Sub carries the low-latency
// nudge to whichever pooling instance holds a user's SSE stream, and is
// fire-and-forget — a dropped Pub/Sub message costs latency, because the client
// falls back to polling and still finds its session. A dropped Kafka event
// would cost the session itself. Do not confuse the two.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
)

// Topics. One topic, many consumer groups — the engine must not know who its
// consumers are (04 §5.2). SessionCreated alone is read by the Chat Service
// (opens the session), the Notification Service (push for absent users) and
// User & Profile Core (evicts the overnight-queue row, 04 §14.2).
const (
	TopicSessionCreated    = "session-created"
	TopicOvernightEnrolled = "overnight-enrolled"
)

// Producer publishes an event. Implementations must be safe for concurrent use:
// the engine runs a worker per core and every one of them commits pairs.
type Producer interface {
	// Publish sends value to topic under key.
	//
	// key is the Kafka PARTITION key, not an identifier. Kafka guarantees
	// ordering only within a partition, so anything whose order matters must
	// share a key — see 03_SYSTEM_ARCHITECTURE.md §2.5, where telemetry and
	// moderation events partitioned by anything other than match_id would let
	// two consumers process one conversation out of order.
	Publish(ctx context.Context, topic, key string, value any) error

	// Close flushes anything buffered. A real producer batches, so skipping
	// this on shutdown silently drops the tail.
	Close() error
}

// SessionCreated is emitted when the engine commits a pair (04 §5 step 8).
//
// RawScore travels alongside EffectiveScore deliberately. Tuning the distance
// penalty later is impossible without the unpenalised value: if k=1 and k=2
// matches almost never form the penalty is too steep, and if they form at the
// same rate as k=0 it is too shallow — neither is answerable from the effective
// score alone (04 §12).
type SessionCreated struct {
	SessionID string `json:"session_id"`
	UserA     string `json:"user_a"`
	UserB     string `json:"user_b"`

	// HexA and HexB are each user's home cell. Present in 04 §5 step 8's
	// payload; without them no consumer can tell where a match formed, which is
	// half of the match-rate-by-k analysis.
	HexA string `json:"hex_a"`
	HexB string `json:"hex_b"`

	// Ring is the grid distance between the pair, 0..MaxK. Indexes the distance
	// penalty that produced EffectiveScore.
	Ring int `json:"ring"`

	RawScore       float64 `json:"raw_score"`
	EffectiveScore float64 `json:"effective_score"`

	// Attempt is derived from the ZSET score, never stored (04 §5.1).
	Attempt int `json:"attempt"`

	// CreatedAt is Unix seconds from Redis TIME, never a worker's clock
	// (invariant 1).
	CreatedAt int64 `json:"created_at"`

	// RequestIDA and RequestIDB correlate the session back to each user's
	// original join request, across service boundaries.
	RequestIDA string `json:"request_id_a"`
	RequestIDB string `json:"request_id_b"`
}

// OvernightEnrolled is emitted when a user accepts the exhausted prompt.
//
// Pooling holds no Postgres connection (invariant 3), so it cannot write the
// overnight_queue row itself. Spring Boot owns Postgres and performs the insert
// on consuming this. Enrollment is not latency-sensitive (04 §14.1).
type OvernightEnrolled struct {
	UserID string `json:"user_id"`

	// H3Res7 is the user's live-path home cell, carried through unchanged.
	//
	// CHANGED 2026-09-22 from h3_res5. The original interface (04 §14.1) asked
	// for a resolution-5 cell, which pooling cannot produce: the payload strips
	// lat/lng (04 §3.3), and res-7 to res-5 conversion is unreliable because H3
	// parents do not cleanly contain their children.
	//
	// That is not merely an implementation inconvenience — it is the same
	// geometry that ruled out hierarchical roll-up for the live path (decision
	// 23), and grouping the overnight pool by res-5 cell would reintroduce the
	// boundary-stranding problem from 01 §3.3 Reason 3: two users either side
	// of a res-5 edge would never be compared.
	//
	// The batch therefore expands k-rings from res 7 in memory, exactly as the
	// live engine does, instead of hard-partitioning by parent cell.
	H3Res7 string `json:"h3_res7"`

	EnrolledAt int64 `json:"enrolled_at"`
}

// noopProducer logs instead of publishing.
type noopProducer struct {
	log *slog.Logger
}

// NewNoop returns a Producer that logs what it would have published.
//
// This is what lets T6 through T14 be built and tested with no broker running.
func NewNoop(logger *slog.Logger) Producer {
	logger.Info("event producer: no-op (nothing will reach Kafka)")
	return &noopProducer{log: logger}
}

func (p *noopProducer) Publish(ctx context.Context, topic, key string, value any) error {
	blob, err := json.Marshal(value)
	if err != nil {
		// Worth failing loudly: a value that will not marshal here would not
		// reach a real broker either, and finding that out at the swap-in is
		// worse than finding it now.
		return fmt.Errorf("marshal event for topic %s: %w", topic, err)
	}

	// Prefer the request-scoped logger so request_id is carried through on the
	// pooling side. In the engine the context carries none and this resolves to
	// the process default — which NewLogger installed, so it is the same
	// handler either way.
	obs.FromContext(ctx).Info("event not published (no-op producer)",
		"topic", topic,
		"key", key,
		// RawMessage keeps the payload as nested JSON rather than a escaped
		// string, so the log line stays machine-readable.
		"payload", json.RawMessage(blob),
	)
	return nil
}

func (p *noopProducer) Close() error {
	p.log.Info("event producer closed (no-op)")
	return nil
}
