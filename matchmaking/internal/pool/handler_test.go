package pool

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

type rig struct {
	server *httptest.Server
	svc    *Service
	store  *store.Store
	ready  *Readiness
	key    *rsa.PrivateKey
}

// token mints a valid RS256 token for a user, the way the Auth Service will.
func (r *rig) token(t *testing.T, userID string) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"sub": userID,
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(r.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (r *rig) do(t *testing.T, method, path, token, body string) *http.Response {
	t.Helper()
	var rdr *strings.Reader
	if body == "" {
		rdr = strings.NewReader("")
	} else {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, r.server.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := r.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func newRig(t *testing.T) *rig {
	t.Helper()

	svc, st, _ := newTestService(t) // skips when REDIS_ADDR is unset

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	ready := &Readiness{}
	engine := gin.New()
	RegisterRoutes(engine, svc, &key.PublicKey, svc.cfg, ready)

	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)

	return &rig{server: server, svc: svc, store: st, ready: ready, key: key}
}

// TestHandlerProbesAreUnauthenticated — kubelet and Prometheus carry no user
// token, so these must not sit behind the auth middleware.
func TestHandlerProbesAreUnauthenticated(t *testing.T) {
	r := newRig(t)

	if resp := r.do(t, http.MethodGet, "/healthz", "", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz = %d, want 200", resp.StatusCode)
	}
	if resp := r.do(t, http.MethodGet, "/readyz", "", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("/readyz = %d before draining, want 200", resp.StatusCode)
	}

	resp := r.do(t, http.MethodGet, "/metrics", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/metrics = %d, want 200", resp.StatusCode)
	}
}

// TestHandlerReadinessFailsWhileDraining — readiness must fail FIRST on
// SIGTERM so the load balancer stops sending new joins, before the drain
// window begins (04 §2.2). Held streams keep running meanwhile.
func TestHandlerReadinessFailsWhileDraining(t *testing.T) {
	r := newRig(t)

	r.ready.StartDraining()

	if resp := r.do(t, http.MethodGet, "/readyz", "", ""); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d while draining, want 503", resp.StatusCode)
	}
	// Liveness must still pass — the process is healthy, just not accepting.
	if resp := r.do(t, http.MethodGet, "/healthz", "", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz = %d while draining, want 200 (the process is alive)", resp.StatusCode)
	}
}

// TestHandlerRequiresAuth — invariant 2 at the routing layer.
func TestHandlerRequiresAuth(t *testing.T) {
	r := newRig(t)

	routes := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/pool/join"},
		{http.MethodPost, "/api/v1/pool/heartbeat"},
		{http.MethodPost, "/api/v1/pool/overnight"},
		{http.MethodDelete, "/api/v1/pool/leave"},
		{http.MethodGet, "/api/v1/pool/status"},
	}

	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			resp := r.do(t, rt.method, rt.path, "", "{}")
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("got %d without a token, want 401", resp.StatusCode)
			}
		})
	}
}

// TestHandlerStatusCodeMapping pins 04 §4.5's table.
func TestHandlerStatusCodeMapping(t *testing.T) {
	r := newRig(t)

	validBody := func(lat, lng float64) string {
		return fmt.Sprintf(`{"request_id":"req-1","gender":"M","target":"F",
			"age":24,"age_min":21,"age_max":30,"latitude":%g,"longitude":%g,
			"vectors":{"music":[0.1,0.4]}}`, lat, lng)
	}

	t.Run("malformed JSON is 400", func(t *testing.T) {
		userID := uniqueUser(t, "h-badjson")
		resp := r.do(t, http.MethodPost, "/api/v1/pool/join", r.token(t, userID), `{not json`)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("got %d, want 400", resp.StatusCode)
		}
	})

	t.Run("missing required field is 400", func(t *testing.T) {
		userID := uniqueUser(t, "h-missing")
		resp := r.do(t, http.MethodPost, "/api/v1/pool/join", r.token(t, userID),
			`{"gender":"M","target":"F","age":24,"age_min":21,"age_max":30}`)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("got %d, want 400", resp.StatusCode)
		}
	})

	// 422 is deliberately distinct from 400: a malformed body is a client bug,
	// out-of-range coordinates are a data bug.
	t.Run("out of range coordinates is 422", func(t *testing.T) {
		userID := uniqueUser(t, "h-badcoords")
		resp := r.do(t, http.MethodPost, "/api/v1/pool/join", r.token(t, userID), validBody(91, 0))
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("got %d, want 422", resp.StatusCode)
		}
	})

	t.Run("overnight before the prompt is 409", func(t *testing.T) {
		userID := uniqueUser(t, "h-overnight")
		resp := r.do(t, http.MethodPost, "/api/v1/pool/overnight", r.token(t, userID), "")
		if resp.StatusCode != http.StatusConflict {
			t.Errorf("got %d, want 409", resp.StatusCode)
		}
	})

	t.Run("heartbeat and leave return 204", func(t *testing.T) {
		userID := uniqueUser(t, "h-204")
		tok := r.token(t, userID)

		if resp := r.do(t, http.MethodPost, "/api/v1/pool/heartbeat", tok, ""); resp.StatusCode != http.StatusNoContent {
			t.Errorf("heartbeat = %d, want 204", resp.StatusCode)
		}
		// Leave is idempotent, so it succeeds even having never joined.
		if resp := r.do(t, http.MethodDelete, "/api/v1/pool/leave", tok, ""); resp.StatusCode != http.StatusNoContent {
			t.Errorf("leave = %d, want 204", resp.StatusCode)
		}
	})

	t.Run("status returns JSON", func(t *testing.T) {
		userID := uniqueUser(t, "h-status")
		resp := r.do(t, http.MethodGet, "/api/v1/pool/status", r.token(t, userID), "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
		var got models.StatusResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.State != StateNotFound {
			t.Errorf("state = %q for a user who never joined, want %q", got.State, StateNotFound)
		}
	})
}

// TestHandlerJoinStreamsMatch is the end-to-end path: join, receive queued over
// SSE, have the engine publish a MATCH, receive it, and watch the stream close.
func TestHandlerJoinStreamsMatch(t *testing.T) {
	r := newRig(t)
	userID := uniqueUser(t, "h-stream")
	t.Cleanup(func() { _ = r.svc.Leave(context.Background(), userID) })

	body := fmt.Sprintf(`{"request_id":"req-stream","gender":"M","target":"F",
		"age":24,"age_min":21,"age_max":30,"latitude":%g,"longitude":%g,
		"vectors":{"music":[0.1,0.4]}}`, testLat, testLng)

	req, err := http.NewRequest(http.MethodPost, r.server.URL+"/api/v1/pool/join", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.token(t, userID))
	req.Header.Set("Content-Type", "application/json")

	resp, err := r.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("join = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	events := make(chan string, 8)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if line := scanner.Text(); strings.HasPrefix(line, "event: ") {
				events <- strings.TrimPrefix(line, "event: ")
			}
		}
	}()

	// The stream opens with queued so the client knows it is in.
	select {
	case ev := <-events:
		if ev != models.EventQueued {
			t.Fatalf("first event = %q, want %q", ev, models.EventQueued)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no queued event")
	}

	// Simulate the engine committing a pair: record the session, then nudge.
	const sessionID = "9c8b7a6d-5e4f-3a2b-1c0d-9e8f7a6b5c4d"
	ctx := context.Background()
	if err := r.store.MarkMatched(ctx, userID, sessionID, r.svc.cfg.MatchedTTL); err != nil {
		t.Fatal(err)
	}
	blob, _ := json.Marshal(models.Notification{Type: models.EventMatch, SessionID: sessionID})
	if err := r.store.Raw().Publish(ctx, store.NotifyChannel(userID), blob).Err(); err != nil {
		t.Fatal(err)
	}

	// The match arrives (pings may interleave).
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("stream closed before delivering the match")
			}
			if ev == models.EventPing {
				continue
			}
			if ev != models.EventMatch {
				t.Fatalf("got event %q, want %q", ev, models.EventMatch)
			}
			// delivered:{session_id} suppresses the redundant push (04 §5.3).
			n, err := r.store.Raw().Exists(ctx, store.DeliveredKey(sessionID)).Result()
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				t.Error("delivered marker was not set, so the user will get a duplicate push")
			}
			// A match ends the search, so the user must be dequeued.
			if st, err := r.svc.Status(ctx, userID); err != nil {
				t.Fatal(err)
			} else if st.State != StateMatched {
				t.Errorf("state after match = %q, want %q", st.State, StateMatched)
			}
			return
		case <-deadline:
			t.Fatal("no match event within 5s")
		}
	}
}

// TestHandlerDisconnectDoesNotDequeue — INVARIANT 7.
//
// Closing the connection must leave the user queued, with hb intact, so a
// reconnect resumes the same position. If this regresses, a rolling deploy
// silently drops every searcher mid-search.
func TestHandlerDisconnectDoesNotDequeue(t *testing.T) {
	r := newRig(t)
	userID := uniqueUser(t, "h-disconnect")
	t.Cleanup(func() { _ = r.svc.Leave(context.Background(), userID) })

	body := fmt.Sprintf(`{"request_id":"req-disc","gender":"M","target":"F",
		"age":24,"age_min":21,"age_max":30,"latitude":%g,"longitude":%g,
		"vectors":{"music":[0.1,0.4]}}`, testLat, testLng)

	reqCtx, disconnect := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		r.server.URL+"/api/v1/pool/join", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.token(t, userID))
	req.Header.Set("Content-Type", "application/json")

	resp, err := r.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	// Read the queued event so we know the join completed.
	buf := make([]byte, 256)
	if _, err := resp.Body.Read(buf); err != nil {
		t.Fatal(err)
	}

	disconnect()
	resp.Body.Close()

	// Give the handler a moment to unwind.
	time.Sleep(300 * time.Millisecond)

	ctx := context.Background()
	st, err := r.svc.Status(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateSearching {
		t.Errorf("state after disconnect = %q, want %q — a dropped connection is NOT a leave",
			st.State, StateSearching)
	}

	alive, err := r.store.IsAlive(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if !alive {
		t.Error("hb was deleted on disconnect; it must be left to lapse on its own TTL")
	}
}
