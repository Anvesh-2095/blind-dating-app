package store

import "fmt"

// Key formats (§3). Both binaries derive keys through these functions so a
// format change cannot drift between writer and reader.
//
// NOTE ON BRACES: the design doc writes keys as queue:h3:7:{hex}, where {hex}
// is placeholder notation. Do NOT emit literal braces — in Redis Cluster,
// {...} is hash-tag syntax and would change slot assignment. Cluster is
// deferred (§3); when it arrives, add tags deliberately here and nowhere else.

const (
	WorkKey          = "mm:work"
	SessionExpiryKey = "session_expiry"
)

// QueueKey is the per-hex pool. ZSET: score = joined_at, member = user_id.
func QueueKey(resolution int, hex string) string {
	return fmt.Sprintf("queue:h3:%d:%s", resolution, hex)
}

// PayloadKey holds the JSON payload beside the queue entry (§3.3).
func PayloadKey(userID string) string { return "payload:" + userID }

// SearchingKey is the join lock. SET NX EX join_lock_ttl.
func SearchingKey(userID string) string { return "searching:" + userID }

// HeartbeatKey is the liveness marker the reaper sweeps on.
func HeartbeatKey(userID string) string { return "hb:" + userID }

// ClaimKey is the engine's pair claim. SET NX EX claim_ttl.
func ClaimKey(userID string) string { return "claim:" + userID }

// PromptedKey guards the EXHAUSTED prompt against re-publishing, and gates
// POST /pool/overnight (§4).
func PromptedKey(userID string) string { return "prompted:" + userID }

// MaxKSeenKey records that a user has actually been evaluated at k = max_k,
// which the EXHAUSTED prompt requires (§6.1).
func MaxKSeenKey(userID string) string { return "maxk_seen:" + userID }

// CooldownKey caches cooldown_until, write-through (§11).
func CooldownKey(userID string) string { return "cooldown:" + userID }

// NotifyChannel is the per-user Pub/Sub channel (§6.1).
func NotifyChannel(userID string) string { return "notify:" + userID }

// DeliveredKey marks a match already pushed over SSE, so the Notification
// Service can skip a redundant push (§6.3).
func DeliveredKey(sessionID string) string { return "delivered:" + sessionID }
