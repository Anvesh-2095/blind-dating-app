package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
)

var ErrNotQueued = errors.New("user is not in a queue")

// Enqueue writes the payload and adds the user to their hex's ZSET (§3.3).
//
// Pipelined: both commands travel in one round trip. This is not atomic — a
// crash between them could leave a payload with no queue entry. That orphan
// is harmless: it carries payloadTTL and expires on its own, and nothing reads
// a payload without first finding the user in a queue.
func (s *Store) Enqueue(ctx context.Context, p *models.QueuePayload, payloadTTL time.Duration) error {
	blob, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}

	qKey := QueueKey(s.resolution, p.Hex)

	pipe := s.rdb.TxPipeline()
	pipe.Set(ctx, PayloadKey(p.UserID), blob, payloadTTL)
	pipe.ZAdd(ctx, qKey, redis.Z{Score: float64(p.JoinedAt), Member: p.UserID})
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("enqueue %s: %w", p.UserID, err)
	}
	return nil
}

// Dequeue removes a user from their hex queue and deletes their payload.
// Idempotent — removing someone already gone is not an error.
func (s *Store) Dequeue(ctx context.Context, userID, hex string) error {
	pipe := s.rdb.TxPipeline()
	pipe.ZRem(ctx, QueueKey(s.resolution, hex), userID)
	pipe.Del(ctx, PayloadKey(userID))
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("dequeue %s: %w", userID, err)
	}
	return nil
}

// JoinedAt returns the user's queue score, i.e. when they joined.
// Returns ErrNotQueued if they are not in that hex's ZSET.
//
// This is what makes re-attach O(1) (§2.2, §3.3).
func (s *Store) JoinedAt(ctx context.Context, userID, hex string) (int64, error) {
	score, err := s.rdb.ZScore(ctx, QueueKey(s.resolution, hex), userID).Result()
	if errors.Is(err, redis.Nil) {
		return 0, ErrNotQueued
	}
	if err != nil {
		return 0, fmt.Errorf("zscore %s: %w", userID, err)
	}
	return int64(score), nil
}

// GetPayload reads a single stored payload.
func (s *Store) GetPayload(ctx context.Context, userID string) (*models.QueuePayload, error) {
	blob, err := s.rdb.Get(ctx, PayloadKey(userID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNotQueued
	}
	if err != nil {
		return nil, fmt.Errorf("get payload %s: %w", userID, err)
	}

	var p models.QueuePayload
	if err := json.Unmarshal(blob, &p); err != nil {
		return nil, fmt.Errorf("unmarshal payload %s: %w", userID, err)
	}
	return &p, nil
}

// OldestN returns up to n user IDs from a hex queue, oldest first.
//
// §6 step 3: the ZSET score gives fairness for free — anyone deferred past
// the cap is by definition newer than everyone processed.
func (s *Store) OldestN(ctx context.Context, hex string, n int64) ([]string, error) {
	ids, err := s.rdb.ZRange(ctx, QueueKey(s.resolution, hex), 0, n-1).Result()
	if err != nil {
		return nil, fmt.Errorf("zrange %s: %w", hex, err)
	}
	return ids, nil
}

// QueueMembers returns every user in a hex queue, oldest first.
//
// Unlike OldestN this applies no cap: the ghost reaper must consider everyone,
// because a dead user sitting past the batch cap still occupies a slot and
// would never be reached by the engine.
func (s *Store) QueueMembers(ctx context.Context, hex string) ([]string, error) {
	ids, err := s.rdb.ZRange(ctx, QueueKey(s.resolution, hex), 0, -1).Result()
	if err != nil {
		return nil, fmt.Errorf("list queue members %s: %w", hex, err)
	}
	return ids, nil
}

// GetPayloads bulk-reads payloads for the engine's gather step (§6).
// Missing entries are skipped, not errors — a user may have been dequeued
// between the ZRANGE and this call.
func (s *Store) GetPayloads(ctx context.Context, userIDs []string) ([]*models.QueuePayload, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}

	keys := make([]string, len(userIDs))
	for i, id := range userIDs {
		keys[i] = PayloadKey(id)
	}

	vals, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("mget payloads: %w", err)
	}

	out := make([]*models.QueuePayload, 0, len(vals))
	for _, v := range vals {
		str, ok := v.(string) // nil for a missing key
		if !ok {
			continue
		}
		var p models.QueuePayload
		if err := json.Unmarshal([]byte(str), &p); err != nil {
			continue // corrupt entry: skip rather than fail the whole batch
		}
		out = append(out, &p)
	}
	return out, nil
}
