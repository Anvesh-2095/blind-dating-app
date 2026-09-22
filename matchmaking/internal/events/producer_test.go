package events

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"testing"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func TestNoopPublishSucceeds(t *testing.T) {
	p := NewNoop(discardLogger())
	t.Cleanup(func() { _ = p.Close() })

	err := p.Publish(context.Background(), TopicSessionCreated, "session-1", SessionCreated{
		SessionID: "9c8b7a6d",
		UserA:     "user-a",
		UserB:     "user-b",
	})
	if err != nil {
		t.Fatalf("no-op publish should never fail on a marshalable value: %v", err)
	}
}

// TestNoopPublishRejectsUnmarshalable guards the one case the no-op should NOT
// swallow. A value that cannot be marshalled here would not reach a real broker
// either, so failing now beats discovering it when Kafka is swapped in.
func TestNoopPublishRejectsUnmarshalable(t *testing.T) {
	p := NewNoop(discardLogger())
	t.Cleanup(func() { _ = p.Close() })

	// Channels have no JSON representation.
	err := p.Publish(context.Background(), TopicSessionCreated, "k", make(chan int))
	if err == nil {
		t.Fatal("expected an error for an unmarshalable value")
	}

	// NaN and Inf are the realistic version of this: a scoring bug producing
	// NaN would otherwise be published as a malformed event.
	if err := p.Publish(context.Background(), TopicSessionCreated, "k", SessionCreated{
		RawScore: math.NaN(),
	}); err == nil {
		t.Error("expected an error for NaN in a float field")
	}
}

// TestSessionCreatedJSONContract pins the wire format against 04 §5 step 8.
// Consumers in other services and other languages parse these exact names, so a
// rename here is a cross-service breaking change, not a local refactor.
func TestSessionCreatedJSONContract(t *testing.T) {
	blob, err := json.Marshal(SessionCreated{
		SessionID:      "9c8b7a6d",
		UserA:          "uuid-a",
		UserB:          "uuid-b",
		HexA:           "871f0d48affffff",
		HexB:           "871f0d48bffffff",
		Ring:           1,
		RawScore:       0.70,
		EffectiveScore: 0.65,
		Attempt:        3,
		CreatedAt:      1735689645,
		RequestIDA:     "req-a",
		RequestIDB:     "req-b",
	})
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(blob, &got); err != nil {
		t.Fatal(err)
	}

	for _, field := range []string{
		"session_id", "user_a", "user_b",
		"hex_a", "hex_b", // 04 §5 step 8; omitted from TASKS.md's struct
		"ring", "raw_score", "effective_score",
		"attempt", "created_at", "request_id_a", "request_id_b",
	} {
		if _, ok := got[field]; !ok {
			t.Errorf("field %q missing from the session-created payload", field)
		}
	}

	// Both scores must survive. Tuning the distance penalty later is impossible
	// without the unpenalised value (04 §12).
	if got["raw_score"] == got["effective_score"] {
		t.Error("raw and effective score must be distinct fields, not aliases")
	}
}

func TestOvernightEnrolledJSONContract(t *testing.T) {
	blob, err := json.Marshal(OvernightEnrolled{
		UserID: "uuid",
		// res 7, not res 5 — see the field comment. Changed 2026-09-22.
		H3Res7:     "873ce1571ffffff",
		EnrolledAt: 1735689645,
	})
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(blob, &got); err != nil {
		t.Fatal(err)
	}
	if _, stale := got["h3_res5"]; stale {
		t.Error("h3_res5 is the old interface; the payload must carry h3_res7")
	}
	for _, field := range []string{"user_id", "h3_res7", "enrolled_at"} {
		if _, ok := got[field]; !ok {
			t.Errorf("field %q missing from the overnight-enrolled payload", field)
		}
	}
}

func TestTopicNames(t *testing.T) {
	// Topic names are a cross-service contract; Kafka silently creates a new
	// topic on a typo rather than erroring, so nothing else would catch this.
	if TopicSessionCreated != "session-created" {
		t.Errorf("topic is %q, want session-created", TopicSessionCreated)
	}
	if TopicOvernightEnrolled != "overnight-enrolled" {
		t.Errorf("topic is %q, want overnight-enrolled", TopicOvernightEnrolled)
	}
}
