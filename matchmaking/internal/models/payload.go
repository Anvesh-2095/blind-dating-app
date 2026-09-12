package models

// Vectors carries one slice per trait category.
//
// A nil slice means "this user has no data for this category" and drives the
// dynamic weight normalization in §7.2. Go marshals a nil slice to JSON null
// and unmarshals null back to nil, so absence survives the round trip through
// Redis without a separate presence flag.
//
// This is a struct rather than a map[string][]float64 deliberately: the field
// set is fixed by the profile schema, a typo in a map key would fail silently
// at runtime, and struct field access needs no hashing in the engine's hot loop.
type Vectors struct {
	Music    []float64 `json:"music"`
	Books    []float64 `json:"books"`
	Cinema   []float64 `json:"cinema"`
	Travel   []float64 `json:"travel"`
	ChatOwn  []float64 `json:"chat_own"`
	ChatPref []float64 `json:"chat_pref"`
}

// JoinRequest is the body the API Gateway POSTs to /api/v1/pool/join.
//
// Note there is no user_id field. Identity comes from the verified JWT's sub
// claim (§4) — accepting it from the body would let any authenticated caller
// enqueue as anyone else.
type JoinRequest struct {
	RequestID string  `json:"request_id" binding:"required"`
	Gender    string  `json:"gender"     binding:"required"`
	Target    string  `json:"target"     binding:"required"`
	Age       int     `json:"age"        binding:"required,gte=18,lte=120"`
	AgeMin    int     `json:"age_min"    binding:"required,gte=18,lte=120"`
	AgeMax    int     `json:"age_max"    binding:"required,gte=18,lte=120"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`

	Seen    []string `json:"seen"`
	Vectors Vectors  `json:"vectors"`
}

// QueuePayload is what actually lives in Redis at payload:{user_id}.
//
// Lat/lng are absent: they existed only to derive Hex, and keeping raw
// coordinates in a queue the engine reads would be storing precise location
// for no purpose.
type QueuePayload struct {
	UserID    string `json:"user_id"`
	RequestID string `json:"request_id"`

	Gender string `json:"gender"`
	Target string `json:"target"`
	Age    int    `json:"age"`
	AgeMin int    `json:"age_min"`
	AgeMax int    `json:"age_max"`

	// Hex is the user's home cell. The engine needs it for the
	// center-hex-owns-the-claim rule (§6) — a user pulled in from a ring is a
	// candidate but never a claimant.
	Hex string `json:"hex"`

	// JoinedAt is Unix seconds from Redis TIME, never an app-server clock.
	// It duplicates the ZSET score on purpose: the engine reads payloads via
	// MGET and would otherwise need a second ZSCORE per user to derive the
	// attempt number (§6.1).
	JoinedAt int64 `json:"joined_at"`

	Seen    []string `json:"seen"`
	Vectors Vectors  `json:"vectors"`
}

// ToPayload builds the stored payload from a validated request.
// userID comes from the JWT, hex and joinedAt from the pooling service.
func (r *JoinRequest) ToPayload(userID, hex string, joinedAt int64) *QueuePayload {
	return &QueuePayload{
		UserID:    userID,
		RequestID: r.RequestID,
		Gender:    r.Gender,
		Target:    r.Target,
		Age:       r.Age,
		AgeMin:    r.AgeMin,
		AgeMax:    r.AgeMax,
		Hex:       hex,
		JoinedAt:  joinedAt,
		Seen:      r.Seen,
		Vectors:   r.Vectors,
	}
}

// --- SSE event payloads (§4) ---

const (
	EventQueued    = "queued"
	EventMatch     = "match"
	EventExhausted = "exhausted"
	EventPing      = "ping"
)

type QueuedEvent struct {
	Hex      string `json:"hex"`
	JoinedAt int64  `json:"joined_at"`
}

type MatchEvent struct {
	SessionID string `json:"session_id"`
	RequestID string `json:"request_id"`
}

type ExhaustedEvent struct {
	Options []string `json:"options"`
}

// Notification is what the engine PUBLISHes to notify:{user_id} (§6.1).
// Type is one of EventMatch or EventExhausted; the pooling instance holding
// the stream relays it to the client.
type Notification struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// StatusResponse backs GET /api/v1/pool/status, the polling fallback for
// clients that cannot hold an SSE stream (§5).
type StatusResponse struct {
	State     string `json:"state"` // "searching" | "matched" | "not_found"
	Hex       string `json:"hex,omitempty"`
	JoinedAt  int64  `json:"joined_at,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Prompted  bool   `json:"prompted,omitempty"`
}
