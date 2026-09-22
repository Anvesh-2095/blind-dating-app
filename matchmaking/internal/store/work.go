package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrNoWork means no hex is currently due. Not a failure — the worker sleeps
// and tries again.
var ErrNoWork = errors.New("no hex due for processing")

// RegisterHex adds a hex to the work registry, scored with its next-due time.
//
// NX is essential: a hex already registered has a due time the engine set, and
// a fresh join must not reset it. Without NX, a busy hex would have its poll
// time pushed back by every new joiner and might never be processed.
//
// A ZSET rather than a SET (§3): a global active_hexes SET becomes a hot key —
// every join writes it and every worker reads all of it each tick. Scoring by
// due time means a worker reads only what it needs.
func (s *Store) RegisterHex(ctx context.Context, hex string, dueAt int64) error {
	err := s.rdb.ZAddNX(ctx, WorkKey, redis.Z{
		Score:  float64(dueAt),
		Member: hex,
	}).Err()
	if err != nil {
		return fmt.Errorf("register hex %s: %w", hex, err)
	}
	return nil
}

// LeaseHex claims the oldest due hex for leaseTTL. Returns ErrNoWork if none
// is due.
//
// now comes from Redis TIME, not the worker's clock — same reasoning as the
// ZSET score (§3).
func (s *Store) LeaseHex(ctx context.Context, now int64, leaseTTL time.Duration) (string, error) {
	expiry := now + int64(leaseTTL.Seconds())

	res, err := leaseWorkScript.Run(ctx, s.rdb,
		[]string{WorkKey},
		strconv.FormatInt(now, 10),
		strconv.FormatInt(expiry, 10),
	).Text()

	if errors.Is(err, redis.Nil) {
		return "", ErrNoWork
	}
	if err != nil {
		return "", fmt.Errorf("lease hex: %w", err)
	}
	return res, nil
}

// FinishHex closes out a processed hex. Returns true if it was rescheduled,
// false if it was deregistered because its queue is empty.
func (s *Store) FinishHex(ctx context.Context, hex string, nextDue int64) (bool, error) {
	n, err := finishHexScript.Run(ctx, s.rdb,
		[]string{QueueKey(s.resolution, hex), WorkKey},
		hex,
		strconv.FormatInt(nextDue, 10),
	).Int()
	if err != nil {
		return false, fmt.Errorf("finish hex %s: %w", hex, err)
	}
	return n == 1, nil
}

// ActiveHexes returns every hex currently registered for processing.
//
// Used by the ghost reaper to find queues worth sweeping. mm:work is the right
// source because a hex only appears here while someone is waiting in it, so
// this never walks the keyspace — SCAN with a pattern is discouraged in
// production and would be O(all keys) rather than O(active hexes).
func (s *Store) ActiveHexes(ctx context.Context) ([]string, error) {
	hexes, err := s.rdb.ZRange(ctx, WorkKey, 0, -1).Result()
	if err != nil {
		return nil, fmt.Errorf("list active hexes: %w", err)
	}
	return hexes, nil
}

// WorkDepth reports how many hexes are registered. Feeds metrics (§13).
func (s *Store) WorkDepth(ctx context.Context) (int64, error) {
	n, err := s.rdb.ZCard(ctx, WorkKey).Result()
	if err != nil {
		return 0, fmt.Errorf("work depth: %w", err)
	}
	return n, nil
}

// QueueDepth reports how many users are waiting in one hex. Feeds the
// queue-depth histogram (§13) and signals hexes too dense for the batch cap.
func (s *Store) QueueDepth(ctx context.Context, hex string) (int64, error) {
	n, err := s.rdb.ZCard(ctx, QueueKey(s.resolution, hex)).Result()
	if err != nil {
		return 0, fmt.Errorf("queue depth %s: %w", hex, err)
	}
	return n, nil
}
