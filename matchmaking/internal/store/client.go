package store

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
)

// Store wraps the Redis client. Both binaries use it; pooling additionally
// uses the shared PubSub (§6.1).
type Store struct {
	rdb        *redis.Client
	resolution int
}

func New(ctx context.Context, cfg *config.Config) (*Store, error) {
	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,

		// Pool sizing: normal commands only. The PubSub connection is
		// separate and does not come from this pool.
		PoolSize:     20,
		MinIdleConns: 5,

		DialTimeout:  3 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})

	// Fail fast at boot rather than on the first user request.
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		return nil, fmt.Errorf("redis ping failed at %s: %w", cfg.RedisAddr, err)
	}

	return &Store{rdb: rdb, resolution: cfg.H3Resolution}, nil
}

func (s *Store) Close() error { return s.rdb.Close() }

// Raw exposes the underlying client. Needed for pipelines and for creating
// the shared PubSub; avoid using it to bypass the methods in this package.
func (s *Store) Raw() *redis.Client { return s.rdb }

// Now returns Unix seconds from the Redis server clock.
//
// §3 requires this rather than time.Now(): multiple pooling instances would
// otherwise write ZSET scores from drifting local clocks, and the attempt
// number is derived from those scores (§6.1). A few seconds of skew would
// move users up and down the ladder for no reason.
func (s *Store) Now(ctx context.Context) (int64, error) {
	t, err := s.rdb.Time(ctx).Result()
	if err != nil {
		return 0, fmt.Errorf("redis TIME: %w", err)
	}
	return t.Unix(), nil
}
