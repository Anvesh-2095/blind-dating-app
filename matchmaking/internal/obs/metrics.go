package obs

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Collectors for 04 §12. Defined here and nowhere else; other packages import
// and call them.
//
// These exist on day one because every number in 04 §7 and §6.3 — the ladder
// timings, the score floors, the distance penalties — is an unvalidated guess
// (04 §15.3). Without these there is no way to ever correct them.
//
// ON BUCKET CHOICE: a histogram's buckets are fixed when it is registered and
// cannot be changed retroactively — re-bucketing means throwing away history.
// So the boundaries below deliberately straddle the design's own decision
// points (the score floors, the 15s ladder ticks) rather than being round
// numbers. A bucket edge that does not line up with a threshold cannot answer
// whether that threshold is set correctly.
//
// promauto registers into the default registry at package init. Package-level
// vars initialise exactly once per process, so double-registration (which
// panics) cannot happen here.
var (
	// QueueDepth sizes the batch cap. 04 §15.3 flags hex density as a risk: a
	// hex consistently above batch_cap_per_side (500) means its newest users
	// never reach the front. Buckets cluster around that cap.
	QueueDepth = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "mm_queue_depth",
		Help:    "Users waiting in a single hex queue at the start of a pass.",
		Buckets: []float64{1, 2, 5, 10, 25, 50, 100, 250, 500, 750, 1000, 2000},
	})

	// WaitToMatch is the most direct measure of whether the 04 §7 ladder is
	// calibrated. Bucket edges sit ON the tick boundaries (15/30/45/60/75/90)
	// so each bucket is exactly one attempt — making "which attempt do matches
	// actually form on" readable straight off the histogram.
	WaitToMatch = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "mm_wait_to_match_seconds",
		Help:    "Seconds between joining a queue and being matched.",
		Buckets: []float64{5, 15, 30, 45, 60, 75, 90, 120, 180, 300, 600},
	})

	// MatchesTotal answers two tuning questions at once: do the rings widen
	// fast enough (by k), and are the floors right (by attempt).
	MatchesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_matches_total",
		Help: "Matches formed, by k-ring level and attempt number.",
	}, []string{"k", "attempt"})

	// ScoreRaw and ScoreEffective are split by ring on purpose, and BOTH are
	// recorded. This pair is what tunes the distance penalty (04 §12): if k=1
	// and k=2 matches almost never form, the penalty is too steep; if they form
	// at the same rate as k=0, it is too shallow. You cannot tell which without
	// seeing the unpenalised value alongside the penalised one.
	//
	// Buckets step by 0.05 so every score floor (0.35, 0.45, 0.50, 0.60, 0.65,
	// 0.75) lands exactly on an edge. Effective score can go negative once a
	// penalty is applied to a weak raw score, hence the sub-zero edges.
	ScoreRaw = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mm_score_raw",
		Help:    "Similarity score before the distance penalty, by ring.",
		Buckets: scoreBuckets(),
	}, []string{"ring"})

	ScoreEffective = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mm_score_effective",
		Help:    "Similarity score after the distance penalty, by ring.",
		Buckets: scoreBuckets(),
	}, []string{"ring"})

	// PromptReachedTotal over total searches gives the prompt reach rate —
	// whether the ladder is long enough.
	//
	// INCREMENTED BY THE ENGINE ONLY. The engine decides exhaustion; pooling
	// merely relays the event to a held stream. Counting in both would double
	// the figure, since both processes are scraped into the same series.
	PromptReachedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mm_prompt_reached_total",
		Help: "Searches that exhausted all attempts and triggered the prompt.",
	})

	// PromptChoiceTotal decides whether the overnight batch earns its
	// complexity. Label: "overnight" | "exit" | "timeout".
	PromptChoiceTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_prompt_choice_total",
		Help: "How users answered the exhausted prompt.",
	}, []string{"choice"})

	// SSEConnections is the autoscaling signal for pooling, which scales on
	// held connections rather than CPU (04 §2.1). A Gauge, not a Counter: it
	// goes down as well as up.
	SSEConnections = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "mm_sse_connections",
		Help: "SSE streams currently held by this instance.",
	})

	// ReattachTotal: a spike means connection instability. Re-attach is normal
	// (invariant 8) — a rising RATE is what is worth alerting on.
	ReattachTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mm_reattach_total",
		Help: "Join requests that re-attached to an existing queue entry.",
	})

	// ClaimContentionTotal is the early warning for hexes too dense for the
	// current batch cap (04 §15.3).
	ClaimContentionTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mm_claim_contention_total",
		Help: "Pair claims lost to another worker.",
	})

	// LeaseExpiredTotal: workers dying or overloaded. Non-zero is expected and
	// designed for (04 §5) — a climbing rate is not.
	LeaseExpiredTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mm_lease_expired_total",
		Help: "Work leases that expired before the worker finished the hex.",
	})

	// RedisCommandSeconds. Buckets start at 100 microseconds: Redis on a local
	// network answers in well under a millisecond, and prometheus.DefBuckets
	// (which starts at 5ms) would drop every healthy call into the first bucket
	// and show nothing useful.
	RedisCommandSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mm_redis_command_seconds",
		Help:    "Latency of a Redis command, by command name.",
		Buckets: prometheus.ExponentialBuckets(0.0001, 3, 10), // 100µs → ~2s
	}, []string{"command"})
)

// scoreBuckets steps by 0.05 from -0.2 to 1.0 so that every score floor in
// 04 §7 falls exactly on a bucket edge.
//
// Built by a function rather than written out because ScoreRaw and
// ScoreEffective must use identical boundaries — comparing two histograms
// bucketed differently is meaningless, and that is the entire purpose of
// recording both.
func scoreBuckets() []float64 {
	return prometheus.LinearBuckets(-0.2, 0.05, 25)
}

// Handler serves the Prometheus scrape endpoint.
//
// Here rather than in the pool package so promhttp is imported in exactly one
// place, matching how the collectors themselves are centralised.
func Handler() http.Handler {
	return promhttp.Handler()
}
