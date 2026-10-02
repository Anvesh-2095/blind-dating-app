package config

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Config holds every tunable value for both binaries.
// It is built once at startup and treated as read-only thereafter.
type Config struct {
	// --- server ---
	Port          string
	ShutdownDrain time.Duration

	// LogLevel is debug, info, warn or error. An unrecognised value falls back
	// to info and warns rather than failing the boot — losing log verbosity is
	// not worth refusing to start over.
	LogLevel string

	// --- redis ---
	RedisAddr     string
	RedisPassword string
	RedisDB       int

	// --- auth ---
	JWTPublicKeyPath string

	// --- spatial ---
	H3Resolution int
	MaxK         int

	// --- matching ladder ---
	BatchTick       time.Duration
	AttemptsPerK    int
	ScoreFloors     []float64
	DistancePenalty []float64
	BatchCapPerSide int

	// CategoryWeights is kept as the RAW string. scoring.ParseWeights validates
	// it and main fails the boot on error — parsing here would make config
	// import scoring for one call, and this is the only consumer.
	CategoryWeights string

	// EngineWorkers is how many goroutines lease hexes concurrently. Defaults
	// to NumCPU: the work is CPU-bound vector maths, so more workers than
	// cores just adds scheduling overhead.
	EngineWorkers int

	// --- ttls ---
	JoinLockTTL  time.Duration
	HeartbeatTTL time.Duration
	ClaimTTL     time.Duration
	WorkLeaseTTL time.Duration
	PromptedTTL  time.Duration
	MaxKSeenTTL  time.Duration
	SSEPing      time.Duration
	PayloadTTL   time.Duration
	DeliveredTTL time.Duration

	// MatchedTTL bounds how long GET /pool/status can still report a match.
	// Written by the engine at commit; read by the polling fallback. Long
	// enough that a backgrounded client can come back and learn its session id,
	// short enough that the key is not a leak.
	MatchedTTL time.Duration

	// ReaperInterval is how often the ghost sweep runs. It should be
	// comfortably longer than HeartbeatTTL: sweeping faster than heartbeats
	// expire just burns Redis round trips finding nothing.
	ReaperInterval time.Duration
}

// Load reads the environment and returns a validated Config.
// It returns an error rather than exiting so main() decides how to fail.
func Load() (*Config, error) {
	cfg := &Config{
		Port:          getEnv("PORT", "8080"),
		ShutdownDrain: getEnvDuration("SHUTDOWN_DRAIN", 60*time.Second),
		LogLevel:      getEnv("LOG_LEVEL", "info"),

		RedisAddr:     getEnv("REDIS_ADDR", "localhost:6379"),
		RedisPassword: getEnv("REDIS_PASSWORD", ""),
		RedisDB:       getEnvInt("REDIS_DB", 0),

		JWTPublicKeyPath: getEnv("JWT_PUBLIC_KEY_PATH", ""),

		H3Resolution: getEnvInt("H3_RESOLUTION", 7),
		MaxK:         getEnvInt("MAX_K", 2),

		BatchTick:       getEnvDuration("BATCH_TICK", 15*time.Second),
		AttemptsPerK:    getEnvInt("ATTEMPTS_PER_K", 2),
		ScoreFloors:     getEnvFloats("SCORE_FLOORS", []float64{0.75, 0.65, 0.60, 0.50, 0.45, 0.35}),
		DistancePenalty: getEnvFloats("DISTANCE_PENALTY", []float64{0.00, 0.05, 0.10}),
		BatchCapPerSide: getEnvInt("BATCH_CAP_PER_SIDE", 500),

		CategoryWeights: getEnv("CATEGORY_WEIGHTS", ""),
		EngineWorkers:   getEnvInt("ENGINE_WORKERS", runtime.NumCPU()),

		JoinLockTTL:  getEnvDuration("JOIN_LOCK_TTL", 900*time.Second),
		HeartbeatTTL: getEnvDuration("HEARTBEAT_TTL", 30*time.Second),
		ClaimTTL:     getEnvDuration("CLAIM_TTL", 10*time.Second),
		WorkLeaseTTL: getEnvDuration("WORK_LEASE_TTL", 30*time.Second),
		PromptedTTL:  getEnvDuration("PROMPTED_TTL", 600*time.Second),
		MaxKSeenTTL:  getEnvDuration("MAXK_SEEN_TTL", 900*time.Second),
		SSEPing:      getEnvDuration("SSE_PING", 20*time.Second),

		PayloadTTL:   getEnvDuration("PAYLOAD_TTL", 900*time.Second),
		DeliveredTTL: getEnvDuration("DELIVERED_TTL", 300*time.Second),
		MatchedTTL:   getEnvDuration("MATCHED_TTL", 300*time.Second),

		ReaperInterval: getEnvDuration("REAPER_INTERVAL", 30*time.Second),
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if c.H3Resolution < 0 || c.H3Resolution > 15 {
		return fmt.Errorf("H3_RESOLUTION must be 0-15, got %d", c.H3Resolution)
	}
	if c.MaxK < 0 {
		return fmt.Errorf("MAX_K must be >= 0, got %d", c.MaxK)
	}

	// One floor per attempt: (MaxK + 1) ring levels x AttemptsPerK each.
	wantFloors := (c.MaxK + 1) * c.AttemptsPerK
	if len(c.ScoreFloors) != wantFloors {
		return fmt.Errorf(
			"SCORE_FLOORS needs %d entries for MAX_K=%d and ATTEMPTS_PER_K=%d, got %d",
			wantFloors, c.MaxK, c.AttemptsPerK, len(c.ScoreFloors))
	}

	// Floors must decrease monotonically (§8).
	for i := 1; i < len(c.ScoreFloors); i++ {
		if c.ScoreFloors[i] > c.ScoreFloors[i-1] {
			return fmt.Errorf(
				"SCORE_FLOORS must be non-increasing: index %d (%.2f) > index %d (%.2f)",
				i, c.ScoreFloors[i], i-1, c.ScoreFloors[i-1])
		}
	}

	// One penalty per ring level, 0..MaxK inclusive (§7.3).
	if len(c.DistancePenalty) != c.MaxK+1 {
		return fmt.Errorf(
			"DISTANCE_PENALTY needs %d entries for MAX_K=%d, got %d",
			c.MaxK+1, c.MaxK, len(c.DistancePenalty))
	}

	if c.BatchCapPerSide < 1 {
		return fmt.Errorf("BATCH_CAP_PER_SIDE must be >= 1, got %d", c.BatchCapPerSide)
	}

	// The attempt ladder divides by this (§6.1). Integer division by zero
	// panics, and a panic in a request path takes the whole instance down.
	if c.BatchTick <= 0 {
		return fmt.Errorf("BATCH_TICK must be > 0, got %v", c.BatchTick)
	}
	if c.AttemptsPerK < 1 {
		return fmt.Errorf("ATTEMPTS_PER_K must be >= 1, got %d", c.AttemptsPerK)
	}

	// time.NewTicker panics on a non-positive duration, and a panic in the
	// reaper goroutine takes the whole instance down with it.
	if c.ReaperInterval <= 0 {
		return fmt.Errorf("REAPER_INTERVAL must be > 0, got %v", c.ReaperInterval)
	}

	// Zero workers starts an engine that leases nothing and matches nobody,
	// while passing every health check.
	if c.EngineWorkers < 1 {
		return fmt.Errorf("ENGINE_WORKERS must be >= 1, got %d", c.EngineWorkers)
	}
	if c.HeartbeatTTL >= c.JoinLockTTL {
		return fmt.Errorf("HEARTBEAT_TTL (%v) must be shorter than JOIN_LOCK_TTL (%v)",
			c.HeartbeatTTL, c.JoinLockTTL)
	}

	if c.PayloadTTL < c.JoinLockTTL {
		return fmt.Errorf("PAYLOAD_TTL (%v) must be >= JOIN_LOCK_TTL (%v): "+
			"a payload expiring before its queue entry would strand the user",
			c.PayloadTTL, c.JoinLockTTL)
	}
	
	return nil
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback
	}
	// Accept "15s" / "2m" first, then bare seconds as a fallback.
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second
	}
	return fallback
}

func getEnvFloats(key string, fallback []float64) []float64 {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback
	}
	parts := strings.Split(v, ",")
	out := make([]float64, 0, len(parts))
	for _, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return fallback
		}
		out = append(out, f)
	}
	return out
}
