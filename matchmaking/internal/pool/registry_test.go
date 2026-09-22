package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// deliveryWait bounds how long a test will wait for a Pub/Sub message. Pub/Sub
// is in-memory and local, so anything approaching this means a real failure.
const deliveryWait = 2 * time.Second

func testLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

// testRedis returns a client, or skips the test when REDIS_ADDR is unset.
//
// Skipping rather than failing keeps `go test ./...` green on a machine with no
// Redis, while still running for real in CI and locally when it matters.
func testRedis(t *testing.T) *redis.Client {
	t.Helper()

	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping live-Redis test")
	}

	rdb := redis.NewClient(&redis.Options{Addr: addr})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("redis at %s is unreachable: %v", addr, err)
	}

	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// startRegistry builds a Registry with its fan-out loop running, and tears both
// down when the test ends.
func startRegistry(t *testing.T, rdb *redis.Client) (*Registry, context.Context) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	r := NewRegistry(ctx, rdb, testLogger())

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		_ = r.Close()
		select {
		case <-done:
		case <-time.After(deliveryWait):
			t.Error("fan-out loop did not stop after context cancellation")
		}
	})

	return r, ctx
}

func publish(t *testing.T, rdb *redis.Client, userID string, n models.Notification) {
	t.Helper()
	blob, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	if err := rdb.Publish(context.Background(), store.NotifyChannel(userID), blob).Err(); err != nil {
		t.Fatal(err)
	}
}

// Scenario 1 — a subscribed user receives what is published to their channel.
func TestRegistryDelivers(t *testing.T) {
	rdb := testRedis(t)
	r, ctx := startRegistry(t, rdb)

	userID := "user-deliver-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	ch, err := r.Add(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}

	// Redis processes SUBSCRIBE asynchronously; publishing before it lands
	// would deliver to nobody and make this test flaky.
	waitForSubscriber(t, rdb, store.NotifyChannel(userID))

	publish(t, rdb, userID, models.Notification{
		Type:      models.EventMatch,
		SessionID: "session-1",
	})

	select {
	case got := <-ch:
		if got.Type != models.EventMatch || got.SessionID != "session-1" {
			t.Errorf("got %+v, want a MATCH for session-1", got)
		}
	case <-time.After(deliveryWait):
		t.Fatal("no notification delivered")
	}
}

// Scenario 2 — after Remove, publishing must not reach the old channel.
func TestRegistryStopsDeliveringAfterRemove(t *testing.T) {
	rdb := testRedis(t)
	r, ctx := startRegistry(t, rdb)

	userID := "user-remove-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	ch, err := r.Add(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	waitForSubscriber(t, rdb, store.NotifyChannel(userID))

	r.Remove(ctx, userID)

	// Remove closes the channel, so a receive returns immediately with ok=false.
	// A delivered value here would mean the unsubscribe did not take effect.
	select {
	case got, ok := <-ch:
		if ok {
			t.Fatalf("channel should be closed, but delivered %+v", got)
		}
	case <-time.After(deliveryWait):
		t.Fatal("Remove must close the channel")
	}

	publish(t, rdb, userID, models.Notification{Type: models.EventMatch})

	if n := r.Count(); n != 0 {
		t.Errorf("Count() = %d after Remove, want 0", n)
	}
}

// Scenario 3 — THE POINT OF THIS PACKAGE (invariant 5).
//
// 100 concurrent users must not add 100 Redis connections. One Subscribe() per
// user would; a single shared PubSub with channels added to it does not. At
// 10,000 searchers the per-user approach exhausts the default maxclients of
// 10,000 — the service failing exactly when it starts succeeding.
func TestRegistryUsesOneConnectionForManyUsers(t *testing.T) {
	rdb := testRedis(t)

	before := connectedClients(t, rdb)

	r, ctx := startRegistry(t, rdb)

	const users = 100
	for i := 0; i < users; i++ {
		if _, err := r.Add(ctx, fmt.Sprintf("user-conn-%d-%d", time.Now().UnixNano(), i)); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	if n := r.Count(); n != users {
		t.Fatalf("Count() = %d, want %d", n, users)
	}

	after := connectedClients(t, rdb)
	growth := after - before

	// Expected growth is small and fixed: the PubSub connection, plus whatever
	// the test's own client needs. It must NOT scale with the user count.
	const tolerance = 10
	if growth > tolerance {
		t.Errorf("connections grew by %d for %d users (before=%d after=%d); "+
			"invariant 5 requires one shared PubSub, not one per user",
			growth, users, before, after)
	}
	t.Logf("%d users added %d Redis connections", users, growth)
}

// TestRegistryAddIsIdempotent — a re-attach (invariant 8) must not orphan the
// stream the previous connection is still reading.
func TestRegistryAddIsIdempotent(t *testing.T) {
	rdb := testRedis(t)
	r, ctx := startRegistry(t, rdb)

	userID := "user-readd-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	first, err := r.Add(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Add(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}

	if first != second {
		t.Error("re-adding a user must return the same channel, not a replacement")
	}
	if n := r.Count(); n != 1 {
		t.Errorf("Count() = %d after a duplicate Add, want 1", n)
	}
}

// TestRegistryRemoveIsIdempotent — leave-then-disconnect is the NORMAL
// sequence, so Remove is routinely called twice. A second close would panic.
func TestRegistryRemoveIsIdempotent(t *testing.T) {
	rdb := testRedis(t)
	r, ctx := startRegistry(t, rdb)

	userID := "user-double-remove-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := r.Add(ctx, userID); err != nil {
		t.Fatal(err)
	}

	r.Remove(ctx, userID)
	r.Remove(ctx, userID) // must not panic
	r.Remove(ctx, "never-added-at-all")

	if n := r.Count(); n != 0 {
		t.Errorf("Count() = %d, want 0", n)
	}
}

// TestRegistryConcurrentRemoveDuringDelivery hunts the specific race the locking
// in Remove exists to prevent: sending on a channel another goroutine is
// closing, which PANICS rather than returning an error.
//
// Run with -race for full value.
func TestRegistryConcurrentRemoveDuringDelivery(t *testing.T) {
	rdb := testRedis(t)
	r, ctx := startRegistry(t, rdb)

	const users = 40
	stamp := time.Now().UnixNano()

	var wg sync.WaitGroup
	for i := 0; i < users; i++ {
		userID := fmt.Sprintf("user-race-%d-%d", stamp, i)
		if _, err := r.Add(ctx, userID); err != nil {
			t.Fatal(err)
		}

		wg.Add(2)
		// One goroutine hammers the channel with publishes...
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				blob, _ := json.Marshal(models.Notification{Type: models.EventMatch})
				rdb.Publish(ctx, store.NotifyChannel(userID), blob)
			}
		}()
		// ...while another removes it underneath them.
		go func() {
			defer wg.Done()
			r.Remove(ctx, userID)
		}()
	}

	wg.Wait()

	// Give the fan-out loop a moment to drain anything still in flight, which
	// is when a send-after-close would fire.
	time.Sleep(200 * time.Millisecond)

	if n := r.Count(); n != 0 {
		t.Errorf("Count() = %d after removing everyone, want 0", n)
	}
}

// --- helpers ---

// waitForSubscriber blocks until Redis reports a subscriber on the channel.
// SUBSCRIBE is processed asynchronously, so publishing immediately after Add
// would otherwise race and deliver to nobody.
func waitForSubscriber(t *testing.T, rdb *redis.Client, channel string) {
	t.Helper()

	deadline := time.Now().Add(deliveryWait)
	for time.Now().Before(deadline) {
		counts, err := rdb.PubSubNumSub(context.Background(), channel).Result()
		if err != nil {
			t.Fatal(err)
		}
		if counts[channel] > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no subscriber appeared on %s within %v", channel, deliveryWait)
}

// connectedClients reads connected_clients out of INFO clients.
func connectedClients(t *testing.T, rdb *redis.Client) int {
	t.Helper()

	info, err := rdb.Info(context.Background(), "clients").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(info, "\n") {
		value, found := strings.CutPrefix(strings.TrimSpace(line), "connected_clients:")
		if !found {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			t.Fatalf("parsing connected_clients %q: %v", value, err)
		}
		return n
	}
	t.Fatal("connected_clients not present in INFO clients")
	return 0
}
