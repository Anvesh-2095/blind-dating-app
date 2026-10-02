package reaper

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

const testHexLat, testHexLng = 26.1445, 91.7362 // Guwahati

func testLogger() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

func testConfig() *config.Config {
	return &config.Config{
		RedisAddr:      os.Getenv("REDIS_ADDR"),
		H3Resolution:   7,
		HeartbeatTTL:   30 * time.Second,
		PayloadTTL:     900 * time.Second,
		JoinLockTTL:    900 * time.Second,
		ReaperInterval: 50 * time.Millisecond,
	}
}

func testStore(t *testing.T) (*store.Store, context.Context) {
	t.Helper()
	if os.Getenv("REDIS_ADDR") == "" {
		t.Skip("REDIS_ADDR not set; skipping live-Redis test")
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	st, err := store.New(ctx, testConfig())
	if err != nil {
		t.Fatalf("redis unreachable: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, ctx
}

// enqueue puts a user in a hex queue with a live heartbeat, the way a real
// join would.
func enqueue(t *testing.T, st *store.Store, ctx context.Context, hex, userID string, ttl time.Duration) {
	t.Helper()

	now, err := st.Now(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload := &models.QueuePayload{
		UserID: userID, Hex: hex, JoinedAt: now,
		Gender: "M", Target: "F", Age: 24, AgeMin: 21, AgeMax: 30,
		Vectors: models.Vectors{"music": {0.1, 0.4}},
	}
	if err := st.Enqueue(ctx, payload, 900*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := st.RegisterHex(ctx, hex, now); err != nil {
		t.Fatal(err)
	}
	if err := st.Heartbeat(ctx, userID, ttl); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_ = st.Dequeue(bg, userID, hex)
		_ = st.ClearUserState(bg, userID)
		// mm:work has NO TTL — entries are only removed by the engine's
		// FinishHex. Without this the fake hexes these tests invent accumulate
		// in the shared registry, and a real engine worker then leases one and
		// fails because it is not a valid H3 cell.
		_ = st.Raw().ZRem(bg, store.WorkKey, hex).Err()
	})
}

func queued(t *testing.T, st *store.Store, ctx context.Context, hex, userID string) bool {
	t.Helper()
	members, err := st.QueueMembers(ctx, hex)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if m == userID {
			return true
		}
	}
	return false
}

// TestReaperRemovesDeadKeepsAlive is the acceptance check from TASKS.md T8.
func TestReaperRemovesDeadKeepsAlive(t *testing.T) {
	st, ctx := testStore(t)

	hex := fmt.Sprintf("87%013x", time.Now().UnixNano()&0xFFFFFFFFFFFFF)
	alive := fmt.Sprintf("alive-%d", time.Now().UnixNano())
	dead := fmt.Sprintf("dead-%d", time.Now().UnixNano())

	enqueue(t, st, ctx, hex, alive, 30*time.Second)
	enqueue(t, st, ctx, hex, dead, 30*time.Second)

	// Simulate the dead user's heartbeat lapsing.
	if err := st.Raw().Del(ctx, store.HeartbeatKey(dead)).Err(); err != nil {
		t.Fatal(err)
	}

	r := New(st, testConfig(), testLogger())
	if n := r.sweep(ctx); n < 1 {
		t.Fatalf("sweep reaped %d, expected at least the dead user", n)
	}

	if queued(t, st, ctx, hex, dead) {
		t.Error("a user with an expired heartbeat should have been removed")
	}
	if !queued(t, st, ctx, hex, alive) {
		t.Error("a user with a LIVE heartbeat must never be removed")
	}

	// The dead user's other state should be gone too.
	n, err := st.Raw().Exists(ctx, store.PayloadKey(dead), store.SearchingKey(dead)).Result()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d leftover keys for the reaped user", n)
	}
}

// TestReaperLeavesReconnectWindowAlone — INVARIANT 7.
//
// A dropped connection is not a leave. The user keeps a live hb for up to
// heartbeat_ttl so a reconnect can resume the same queue position, and the
// reaper must not touch them during that window. Reaping on connection state
// rather than heartbeat expiry would make a rolling deploy drop every searcher.
func TestReaperLeavesReconnectWindowAlone(t *testing.T) {
	st, ctx := testStore(t)

	hex := fmt.Sprintf("87%013x", time.Now().UnixNano()&0xFFFFFFFFFFFFF)
	userID := fmt.Sprintf("reconnecting-%d", time.Now().UnixNano())

	// Connection dropped, but the heartbeat has not lapsed yet.
	enqueue(t, st, ctx, hex, userID, 30*time.Second)

	r := New(st, testConfig(), testLogger())
	for i := 0; i < 3; i++ {
		r.sweep(ctx)
	}

	if !queued(t, st, ctx, hex, userID) {
		t.Error("reaped a user still inside their reconnect window")
	}
}

// TestReaperDoesNotDeregisterEmptyHex guards the empty-queue race (04 §4.11).
//
// Deregistering a hex is the ENGINE's FinishHex, which does the emptiness check
// and the ZREM inside one Lua script. If the reaper did it in two commands, a
// join landing between them would orphan that user forever — no worker would
// ever look at their queue again.
func TestReaperDoesNotDeregisterEmptyHex(t *testing.T) {
	st, ctx := testStore(t)

	hex := fmt.Sprintf("87%013x", time.Now().UnixNano()&0xFFFFFFFFFFFFF)
	userID := fmt.Sprintf("solo-%d", time.Now().UnixNano())

	enqueue(t, st, ctx, hex, userID, 30*time.Second)
	t.Cleanup(func() { _ = st.Raw().ZRem(context.Background(), store.WorkKey, hex).Err() })

	// Empty the queue, leaving the hex registered.
	if err := st.Dequeue(ctx, userID, hex); err != nil {
		t.Fatal(err)
	}

	r := New(st, testConfig(), testLogger())
	r.sweep(ctx)

	if err := st.Raw().ZScore(ctx, store.WorkKey, hex).Err(); err != nil {
		t.Errorf("reaper removed %s from mm:work; that is FinishHex's job, "+
			"and doing it here reintroduces the empty-queue race: %v", hex, err)
	}
}

// TestReaperRunStopsOnCancel — shutdown must be clean, not a leaked goroutine.
func TestReaperRunStopsOnCancel(t *testing.T) {
	st, _ := testStore(t)

	ctx, cancel := context.WithCancel(context.Background())
	r := New(st, testConfig(), testLogger())

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()

	time.Sleep(120 * time.Millisecond) // let a couple of ticks fire
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run ignored context cancellation")
	}
}

// TestDeadUsersIsOneRoundTrip documents the efficiency requirement: a dense hex
// holds up to batch_cap_per_side (500) members, and one EXISTS per member would
// be 500 round trips per hex per sweep.
func TestDeadUsersBatchesCorrectly(t *testing.T) {
	st, ctx := testStore(t)

	stamp := time.Now().UnixNano()
	var ids []string
	var wantDead []string

	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("batch-%d-%d", stamp, i)
		ids = append(ids, id)
		if i%2 == 0 {
			// Even indices get a heartbeat; odd ones do not.
			if err := st.Heartbeat(ctx, id, 30*time.Second); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Raw().Del(context.Background(), store.HeartbeatKey(id)).Err() })
		} else {
			wantDead = append(wantDead, id)
		}
	}

	dead, err := st.DeadUsers(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(dead) != len(wantDead) {
		t.Fatalf("found %d dead, want %d", len(dead), len(wantDead))
	}
	for i := range dead {
		if dead[i] != wantDead[i] {
			t.Errorf("dead[%d] = %q, want %q — MGET index alignment is broken",
				i, dead[i], wantDead[i])
		}
	}

	// Empty input must not issue a command at all.
	if got, err := st.DeadUsers(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("DeadUsers(nil) = %v, %v; want empty, nil", got, err)
	}
}
