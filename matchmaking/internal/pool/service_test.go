package pool

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/events"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/spatial"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// Guwahati — the same reference point the spatial tests use.
const (
	testLat = 26.1445
	testLng = 91.7362
)

func testConfig() *config.Config {
	return &config.Config{
		H3Resolution: 7,
		MaxK:         2,
		BatchTick:    15 * time.Second,
		AttemptsPerK: 2,
		JoinLockTTL:  900 * time.Second,
		PayloadTTL:   900 * time.Second,
		HeartbeatTTL: 30 * time.Second,
		PromptedTTL:  600 * time.Second,
		SSEPing:      20 * time.Second,
	}
}

// newTestService wires a real Service against the live Redis, and cleans up
// every key it touches.
func newTestService(t *testing.T) (*Service, *store.Store, context.Context) {
	t.Helper()

	rdb := testRedis(t) // skips when REDIS_ADDR is unset
	cfg := testConfig()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	st, err := store.New(ctx, &config.Config{
		RedisAddr:    rdb.Options().Addr,
		H3Resolution: cfg.H3Resolution,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ix, err := spatial.NewIndexer(cfg.H3Resolution)
	if err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry(ctx, rdb, testLogger())
	go reg.Run(ctx)
	t.Cleanup(func() { _ = reg.Close() })

	svc := NewService(st, ix, reg, events.NewNoop(testLogger()), cfg, testLogger())
	return svc, st, ctx
}

func uniqueUser(t *testing.T, prefix string) string {
	t.Helper()
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

func joinRequest() *models.JoinRequest {
	return &models.JoinRequest{
		RequestID: "req-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Gender:    "M",
		Target:    "F",
		Age:       24,
		AgeMin:    21,
		AgeMax:    30,
		Latitude:  testLat,
		Longitude: testLng,
		Vectors: models.Vectors{
			"music":     {0.1, 0.4},
			"books":     nil, // absent — drives I_k = 0
			"date_idea": {0.7, 0.2},
			"chat_own":  {0.3, 0.1},
			"chat_pref": {0.7, 0.2},
		},
	}
}

// Scenario 1 — a fresh join creates every key 04 §4.4 says it should.
func TestServiceJoinCreatesAllKeys(t *testing.T) {
	svc, st, ctx := newTestService(t)
	userID := uniqueUser(t, "join")
	t.Cleanup(func() { _ = svc.Leave(context.Background(), userID) })

	res, err := svc.Join(ctx, userID, joinRequest())
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if res.Reattached {
		t.Error("a first join must not report Reattached")
	}
	if res.Hex == "" || res.JoinedAt == 0 || res.Notifications == nil {
		t.Fatalf("incomplete JoinResult: %+v", res)
	}

	rdb := st.Raw()

	// queue:h3:7:{hex} — member is user_id, score is joined_at (04 §3.4).
	score, err := rdb.ZScore(ctx, store.QueueKey(7, res.Hex), userID).Result()
	if err != nil {
		t.Fatalf("user not in the hex queue: %v", err)
	}
	if int64(score) != res.JoinedAt {
		t.Errorf("ZSET score = %d, want joined_at %d", int64(score), res.JoinedAt)
	}

	for _, key := range []string{
		store.PayloadKey(userID),
		store.SearchingKey(userID),
		store.HeartbeatKey(userID),
	} {
		n, err := rdb.Exists(ctx, key).Result()
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			t.Errorf("key %s was not created", key)
		}
	}

	// mm:work — registered so a worker will actually look at this hex.
	if _, err := rdb.ZScore(ctx, store.WorkKey, res.Hex).Result(); err != nil {
		t.Errorf("hex %s not registered in mm:work: %v", res.Hex, err)
	}

	// The payload must carry the server-derived hex, not anything client-sent.
	payload, err := st.GetPayload(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Hex != res.Hex {
		t.Errorf("payload hex = %s, want %s", payload.Hex, res.Hex)
	}
	if payload.UserID != userID {
		t.Errorf("payload user_id = %s, want %s", payload.UserID, userID)
	}
}

// Scenario 2 — THE RE-ATTACH INVARIANT (8 and 9).
//
// A second join must preserve joined_at exactly. Re-stamping it would reset
// queue position and restart the attempt ladder on every reconnect, which is
// the whole reason a failed SET NX is not an error.
func TestServiceJoinReattachesWithSameJoinedAt(t *testing.T) {
	svc, st, ctx := newTestService(t)
	userID := uniqueUser(t, "reattach")
	t.Cleanup(func() { _ = svc.Leave(context.Background(), userID) })

	first, err := svc.Join(ctx, userID, joinRequest())
	if err != nil {
		t.Fatal(err)
	}

	// A real reconnect lands at least a second later; make sure a re-stamp
	// would be visible if it happened.
	time.Sleep(1100 * time.Millisecond)

	second, err := svc.Join(ctx, userID, joinRequest())
	if err != nil {
		t.Fatalf("re-attach must not error: %v", err)
	}

	if !second.Reattached {
		t.Error("second join must report Reattached")
	}
	if second.JoinedAt != first.JoinedAt {
		t.Errorf("joined_at changed on re-attach: %d -> %d (queue position lost)",
			first.JoinedAt, second.JoinedAt)
	}
	if second.Hex != first.Hex {
		t.Errorf("hex changed on re-attach: %s -> %s", first.Hex, second.Hex)
	}

	// Still exactly one queue member — never ZADDed twice.
	n, err := st.Raw().ZCard(ctx, store.QueueKey(7, first.Hex)).Result()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("ZCARD = %d after re-attach, want 1", n)
	}
}

// Scenario 3 — leave clears everything and lets the ZSET auto-delete.
func TestServiceLeaveClearsEverything(t *testing.T) {
	svc, st, ctx := newTestService(t)
	userID := uniqueUser(t, "leave")

	res, err := svc.Join(ctx, userID, joinRequest())
	if err != nil {
		t.Fatal(err)
	}

	if err := svc.Leave(ctx, userID); err != nil {
		t.Fatalf("leave: %v", err)
	}

	rdb := st.Raw()
	for _, key := range []string{
		store.PayloadKey(userID),
		store.SearchingKey(userID),
		store.HeartbeatKey(userID),
		store.PromptedKey(userID),
		store.MaxKSeenKey(userID),
	} {
		n, err := rdb.Exists(ctx, key).Result()
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("key %s survived Leave", key)
		}
	}

	if n, err := rdb.ZCard(ctx, store.QueueKey(7, res.Hex)).Result(); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Errorf("ZCARD = %d after leave, want 0", n)
	}

	if svc.registry.Count() != 0 {
		t.Error("stream was not removed from the registry")
	}

	// Idempotent — Leave runs on every stream teardown and must tolerate
	// being called twice.
	if err := svc.Leave(ctx, userID); err != nil {
		t.Errorf("second Leave should be a no-op, got %v", err)
	}
	if err := svc.Leave(ctx, "never-joined-at-all"); err != nil {
		t.Errorf("Leave on an unknown user should be a no-op, got %v", err)
	}
}

// Scenario 4 — /overnight before the prompt has fired.
func TestServiceOvernightRequiresPrompt(t *testing.T) {
	svc, st, ctx := newTestService(t)
	userID := uniqueUser(t, "overnight")
	t.Cleanup(func() { _ = svc.Leave(context.Background(), userID) })

	if _, err := svc.Join(ctx, userID, joinRequest()); err != nil {
		t.Fatal(err)
	}

	err := svc.Overnight(ctx, userID)
	if !errors.Is(err, ErrNotPrompted) {
		t.Fatalf("got %v, want ErrNotPrompted — ungated, a user could skip the live search", err)
	}

	// Nothing may have changed: a rejected enrollment must leave the user
	// searching, not half out of the queue.
	if s, serr := svc.Status(ctx, userID); serr != nil {
		t.Fatal(serr)
	} else if s.State != StateSearching {
		t.Errorf("state = %q after a rejected overnight, want %q", s.State, StateSearching)
	}

	// Once the engine has fired the prompt, the gate opens.
	if _, err := st.MarkPrompted(ctx, userID, svc.cfg.PromptedTTL); err != nil {
		t.Fatal(err)
	}
	if err := svc.Overnight(ctx, userID); err != nil {
		t.Fatalf("overnight after the prompt should succeed: %v", err)
	}

	// Enrollment leaves the live queue — the slot is consumed at batch
	// creation, so staying in both would risk a second session (04 §14.2).
	if s, serr := svc.Status(ctx, userID); serr != nil {
		t.Fatal(serr)
	} else if s.State != StateNotFound {
		t.Errorf("state = %q after enrolling, want %q", s.State, StateNotFound)
	}
}

// TestServiceOvernightCarriesRes7Hex pins the amended §14.1 interface.
//
// The event must carry the user's own res-7 cell. Deriving a res-5 parent here
// would reintroduce the geometry that ruled out hierarchical roll-up.
func TestServiceOvernightCarriesRes7Hex(t *testing.T) {
	svc, st, ctx := newTestService(t)
	userID := uniqueUser(t, "overnight-hex")
	t.Cleanup(func() { _ = svc.Leave(context.Background(), userID) })

	captured := &capturingProducer{}
	svc.events = captured

	joined, err := svc.Join(ctx, userID, joinRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkPrompted(ctx, userID, svc.cfg.PromptedTTL); err != nil {
		t.Fatal(err)
	}
	if err := svc.Overnight(ctx, userID); err != nil {
		t.Fatal(err)
	}

	if captured.topic != events.TopicOvernightEnrolled {
		t.Fatalf("published to %q, want %q", captured.topic, events.TopicOvernightEnrolled)
	}
	enrolled, ok := captured.value.(events.OvernightEnrolled)
	if !ok {
		t.Fatalf("published %T, want events.OvernightEnrolled", captured.value)
	}
	if enrolled.H3Res7 != joined.Hex {
		t.Errorf("event carries hex %q, want the user's own res-7 cell %q",
			enrolled.H3Res7, joined.Hex)
	}
	if enrolled.UserID != userID {
		t.Errorf("event user_id = %q, want %q", enrolled.UserID, userID)
	}
	if enrolled.EnrolledAt == 0 {
		t.Error("enrolled_at must come from Redis TIME, not be left zero")
	}
}

// TestServiceStatusReportsMatched covers the key added for the polling
// fallback. Before matched:{user_id} existed this state was unreachable: commit
// clears the queue entry, so a matched user read as not_found with no session
// id — which contradicted 04 §5.1's justification for fire-and-forget Pub/Sub.
func TestServiceStatusReportsMatched(t *testing.T) {
	svc, st, ctx := newTestService(t)
	userID := uniqueUser(t, "matched")
	t.Cleanup(func() {
		_ = svc.Leave(context.Background(), userID)
		_ = st.Raw().Del(context.Background(), store.MatchedKey(userID)).Err()
	})

	if _, err := svc.Join(ctx, userID, joinRequest()); err != nil {
		t.Fatal(err)
	}

	// Simulate the engine's commit: record the session, then clear the user.
	const sessionID = "9c8b7a6d-5e4f-3a2b-1c0d-9e8f7a6b5c4d"
	if err := st.MarkMatched(ctx, userID, sessionID, svc.cfg.MatchedTTL); err != nil {
		t.Fatal(err)
	}
	if err := svc.Leave(ctx, userID); err != nil {
		t.Fatal(err)
	}

	got, err := svc.Status(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateMatched {
		t.Fatalf("state = %q, want %q — the polling fallback cannot find the session otherwise",
			got.State, StateMatched)
	}
	if got.SessionID != sessionID {
		t.Errorf("session_id = %q, want %q", got.SessionID, sessionID)
	}
}

// capturingProducer records the last published event.
type capturingProducer struct {
	topic string
	key   string
	value any
}

func (p *capturingProducer) Publish(_ context.Context, topic, key string, value any) error {
	p.topic, p.key, p.value = topic, key, value
	return nil
}
func (p *capturingProducer) Close() error { return nil }

// Scenario 5 — bad coordinates are rejected before Redis is touched.
func TestServiceJoinRejectsBadCoords(t *testing.T) {
	svc, st, ctx := newTestService(t)

	cases := []struct {
		name     string
		lat, lng float64
	}{
		{"latitude too high", 91, 0},
		{"latitude too low", -91, 0},
		{"longitude too high", 0, 181},
		{"longitude too low", 0, -181},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			userID := uniqueUser(t, "badcoords")
			req := joinRequest()
			req.Latitude, req.Longitude = c.lat, c.lng

			_, err := svc.Join(ctx, userID, req)
			if !errors.Is(err, ErrBadCoords) {
				t.Fatalf("got %v, want ErrBadCoords", err)
			}

			// Validation happens before the lock, so nothing should exist.
			n, err := st.Raw().Exists(ctx, store.SearchingKey(userID)).Result()
			if err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Error("a rejected join must not leave a join lock behind")
			}
		})
	}
}

// TestServiceStatus covers the polling fallback, including the gap it cannot
// currently express.
func TestServiceStatus(t *testing.T) {
	svc, _, ctx := newTestService(t)
	userID := uniqueUser(t, "status")
	t.Cleanup(func() { _ = svc.Leave(context.Background(), userID) })

	// Unknown user.
	st0, err := svc.Status(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if st0.State != StateNotFound {
		t.Errorf("state = %q before joining, want %q", st0.State, StateNotFound)
	}

	res, err := svc.Join(ctx, userID, joinRequest())
	if err != nil {
		t.Fatal(err)
	}

	st1, err := svc.Status(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if st1.State != StateSearching {
		t.Errorf("state = %q after joining, want %q", st1.State, StateSearching)
	}
	if st1.Hex != res.Hex || st1.JoinedAt != res.JoinedAt {
		t.Errorf("status = %+v, does not match join result %+v", st1, res)
	}
	if st1.Attempt < 1 {
		t.Errorf("attempt = %d, must be >= 1", st1.Attempt)
	}
	if st1.Prompted {
		t.Error("prompted should be false on a fresh join")
	}
}

// TestServiceAttemptDerivation pins invariant 9's arithmetic. The ladder in
// 04 §7 depends on this mapping exactly.
func TestServiceAttemptDerivation(t *testing.T) {
	svc := &Service{cfg: testConfig()} // no Redis needed

	cases := []struct {
		elapsed time.Duration
		want    int
	}{
		{0, 1},
		{14 * time.Second, 1},
		{15 * time.Second, 2},
		{29 * time.Second, 2},
		{30 * time.Second, 3},
		{45 * time.Second, 4},
		{60 * time.Second, 5},
		{75 * time.Second, 6},
		{90 * time.Second, 7}, // past the ladder; the engine gates on maxk_seen
	}

	const joinedAt = 1_700_000_000
	for _, c := range cases {
		got := svc.attempt(joinedAt+int64(c.elapsed.Seconds()), joinedAt)
		if got != c.want {
			t.Errorf("after %v: attempt = %d, want %d", c.elapsed, got, c.want)
		}
	}

	// Defensive: a clock going backwards must not produce attempt 0 or lower.
	if got := svc.attempt(joinedAt-100, joinedAt); got != 1 {
		t.Errorf("negative elapsed gave attempt %d, want 1", got)
	}

	// BatchTick is not validated as > 0 by config; division by zero panics.
	zero := &Service{cfg: &config.Config{BatchTick: 0}}
	if got := zero.attempt(joinedAt+100, joinedAt); got != 1 {
		t.Errorf("zero BatchTick gave attempt %d, want a safe 1", got)
	}
}
