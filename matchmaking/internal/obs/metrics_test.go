package obs

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// TestCollectorsAreRegistered exercises every collector once, then reads the
// default registry back and asserts each metric name appears.
//
// Why exercise them first: a labelled collector (CounterVec, HistogramVec)
// produces no series at all until some label combination is used, so gathering
// without touching them would report nothing and the test would pass vacuously.
//
// This catches the two mistakes that are otherwise invisible until a dashboard
// is silently empty: a typo in a metric name, and a collector that was declared
// but never registered.
func TestCollectorsAreRegistered(t *testing.T) {
	QueueDepth.Observe(42)
	WaitToMatch.Observe(31.5)
	MatchesTotal.WithLabelValues("1", "3").Inc()
	ScoreRaw.WithLabelValues("1").Observe(0.70)
	ScoreEffective.WithLabelValues("1").Observe(0.65)
	PromptReachedTotal.Inc()
	PromptChoiceTotal.WithLabelValues("overnight").Inc()
	SSEConnections.Set(17)
	ReattachTotal.Inc()
	ClaimContentionTotal.Inc()
	LeaseExpiredTotal.Inc()
	RedisCommandSeconds.WithLabelValues("ZADD").Observe(0.0004)

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	found := make(map[string]bool, len(families))
	for _, f := range families {
		found[f.GetName()] = true
	}

	want := []string{
		"mm_queue_depth",
		"mm_wait_to_match_seconds",
		"mm_matches_total",
		"mm_score_raw",
		"mm_score_effective",
		"mm_prompt_reached_total",
		"mm_prompt_choice_total",
		"mm_sse_connections",
		"mm_reattach_total",
		"mm_claim_contention_total",
		"mm_lease_expired_total",
		"mm_redis_command_seconds",
	}

	for _, name := range want {
		if !found[name] {
			t.Errorf("metric %q was not registered", name)
		}
	}
}

// TestScoreBucketsStraddleFloors is the one assertion that would be easy to
// lose and expensive to discover late.
//
// Buckets are fixed at registration and cannot be changed retroactively. If a
// score floor does not land exactly on a bucket edge, the histogram can never
// answer "how many pairs fell just under this floor" — which is the whole
// reason the metric exists. Re-bucketing later means discarding history.
func TestScoreBucketsStraddleFloors(t *testing.T) {
	buckets := scoreBuckets()

	edges := make(map[float64]bool, len(buckets))
	for _, b := range buckets {
		// Bucket boundaries are computed by repeated addition, so compare on a
		// rounded key rather than with ==.
		edges[round2(b)] = true
	}

	// Every floor in 04 §7.
	for _, floor := range []float64{0.75, 0.65, 0.60, 0.50, 0.45, 0.35} {
		if !edges[round2(floor)] {
			t.Errorf("score floor %.2f does not fall on a bucket edge", floor)
		}
	}
}

// TestScoreBucketsCoverNegatives guards the effective-score range. Effective
// score is raw minus a distance penalty, so a weak raw score at k=2 can land
// below zero; buckets starting at 0 would silently collapse those into -Inf.
func TestScoreBucketsCoverNegatives(t *testing.T) {
	buckets := scoreBuckets()
	if buckets[0] >= 0 {
		t.Errorf("lowest bucket is %.2f, must be negative to hold penalised scores",
			buckets[0])
	}
	if last := buckets[len(buckets)-1]; last < 1.0 {
		t.Errorf("highest bucket is %.2f, must reach 1.0 (perfect cosine)", last)
	}
}

func round2(f float64) float64 {
	return float64(int(f*100+0.5*sign(f))) / 100
}

func sign(f float64) float64 {
	if f < 0 {
		return -1
	}
	return 1
}
