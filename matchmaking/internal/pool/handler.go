package pool

import (
	"context"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/auth"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
)

// Readiness carries the drain flag between main's signal handler and /readyz.
//
// The ordering it enables is what makes a rolling deploy safe (04 §2.2):
// readiness must fail FIRST so the load balancer stops routing new joins, and
// only then does the drain window begin for the streams already held. Failing
// readiness after the sleep would let new searchers onto an instance that is
// about to close their connection.
type Readiness struct {
	draining atomic.Bool
}

// StartDraining makes /readyz report 503. Called by main on SIGTERM, before
// the drain sleep.
func (r *Readiness) StartDraining() { r.draining.Store(true) }

// IsDraining reports whether shutdown has begun.
func (r *Readiness) IsDraining() bool { return r.draining.Load() }

// RegisterRoutes binds the HTTP surface (04 §4.1).
//
// The handler layer translates and nothing more: it maps errors to status
// codes and wires a stream to a service call. It holds no Redis dependency and
// makes no decisions the service has not already made.
func RegisterRoutes(r *gin.Engine, svc *Service, pub *rsa.PublicKey, cfg *config.Config, ready *Readiness) {
	// Probes and metrics are deliberately unauthenticated — kubelet and
	// Prometheus do not carry user tokens.
	r.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/readyz", func(c *gin.Context) {
		if ready.IsDraining() {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Status(http.StatusOK)
	})
	r.GET("/metrics", gin.WrapH(obs.Handler()))

	api := r.Group("/api/v1/pool", auth.Middleware(pub))
	{
		api.POST("/join", joinHandler(svc, cfg))
		api.POST("/heartbeat", simpleHandler(svc.Heartbeat))
		api.POST("/overnight", simpleHandler(svc.Overnight))
		api.DELETE("/leave", simpleHandler(svc.Leave))
		api.GET("/status", statusHandler(svc))
	}
}

// joinHandler enqueues the user and holds the SSE stream open (04 §4.4).
//
// Enqueue and stream are ONE request on purpose. Splitting them into POST-then-
// GET leaves a window where the user is queued but nothing is subscribed to
// notify:{user_id}; a match landing in that gap publishes to zero subscribers
// and is lost. One request also makes connection lifetime exactly equal queue
// lifetime, which is what makes disconnect a trustworthy liveness signal.
func joinHandler(svc *Service, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req models.JoinRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			// A malformed body is a client bug; out-of-range coordinates are a
			// data bug and get 422 instead. The logs should tell them apart
			// (04 §4.5).
			c.Status(http.StatusBadRequest)
			return
		}

		// INVARIANT 2: identity comes from the verified token, never the body.
		// models.JoinRequest has no user_id field — keep it that way.
		userID, ok := auth.UserID(c)
		if !ok {
			c.Status(http.StatusUnauthorized)
			return
		}

		// Correlate every line from here on, across pooling -> engine ->
		// session. The gateway supplies request_id.
		ctx := obs.WithRequestID(c.Request.Context(), req.RequestID)
		c.Request = c.Request.WithContext(ctx)
		log := obs.FromContext(ctx)

		result, err := svc.Join(ctx, userID, &req)
		if err != nil {
			writeError(c, err)
			return
		}

		// EVERY ERROR PATH MUST COME BEFORE THIS LINE. NewStream writes the
		// 200 and the headers; after that the status code is already on the
		// wire and cannot be changed.
		stream := NewStream(c, cfg.SSEPing)

		if err := stream.Send(models.EventQueued, models.QueuedEvent{
			Hex:      result.Hex,
			JoinedAt: result.JoinedAt,
		}); err != nil {
			// The client vanished between Join and the first write. Not a
			// leave — let hb lapse (invariant 7).
			svc.Detach(ctx, userID)
			return
		}

		runErr := stream.Run(ctx, result.Notifications, func(n models.Notification) bool {
			switch n.Type {
			case models.EventMatch:
				if err := stream.Send(models.EventMatch, models.MatchEvent{
					SessionID: n.SessionID,
					RequestID: n.RequestID,
				}); err != nil {
					return true
				}
				// Suppress the redundant push now that SSE delivered it.
				// Best-effort: a failure here costs a duplicate notification.
				if err := svc.MarkDelivered(ctx, n.SessionID); err != nil {
					log.Warn("delivery marker failed", "session_id", n.SessionID, "err", err)
				}
				// A match genuinely ends the search, so this IS a leave.
				if err := svc.Leave(ctx, userID); err != nil {
					log.Error("leave after match failed", "user_id", userID, "err", err)
				}
				return true

			case models.EventExhausted:
				// The connection STAYS OPEN. The user remains queued while
				// deciding and the engine keeps evaluating them at k=max on the
				// lowest floor, so a match arriving mid-dialog is free upside
				// (04 §7). The prompt is idempotent for the same reason.
				if err := stream.Send(models.EventExhausted, models.ExhaustedEvent{
					Options: []string{"overnight", "exit"},
				}); err != nil {
					return true
				}
				// NOT counted here. mm_prompt_reached_total is incremented by
				// the ENGINE, which is what decides exhaustion; counting the
				// relay too would double it, since both processes are scraped.
				return false

			default:
				log.Warn("unknown notification type", "type", n.Type)
				return false
			}
		})

		// DO NOT DEQUEUE HERE. Run returns on disconnect and on server
		// shutdown as well as on a match, and invariant 7 requires letting
		// hb:{user_id} lapse so a reconnect can resume. Detach closes the
		// stream and nothing else; the ghost reaper collects anyone who does
		// not come back.
		svc.Detach(ctx, userID)

		if runErr != nil && !errors.Is(runErr, ErrClientGone) {
			log.Warn("stream ended with an error", "user_id", userID, "err", runErr)
		}
	}
}

// simpleHandler adapts the service calls that take only a user ID and return
// 204 on success.
func simpleHandler(fn func(context.Context, string) error) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := auth.UserID(c)
		if !ok {
			c.Status(http.StatusUnauthorized)
			return
		}
		if err := fn(c.Request.Context(), userID); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

// statusHandler backs the polling fallback (04 §4.7).
func statusHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := auth.UserID(c)
		if !ok {
			c.Status(http.StatusUnauthorized)
			return
		}
		res, err := svc.Status(c.Request.Context(), userID)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, res)
	}
}

// writeError maps a service error to a status code (04 §4.5).
//
// The service never names a status code and this never makes a decision the
// service has not already made — the mapping lives in exactly one place.
func writeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ErrBadCoords):
		// Deliberately distinct from 400: a malformed body is a client bug,
		// out-of-range coordinates are a data bug.
		c.Status(http.StatusUnprocessableEntity)

	case errors.Is(err, ErrInconsistentState), errors.Is(err, ErrNotPrompted):
		c.Status(http.StatusConflict)

	case errors.Is(err, ErrNotQueued):
		c.Status(http.StatusNotFound)

	case isUnavailable(err):
		c.Status(http.StatusServiceUnavailable)

	default:
		obs.FromContext(c.Request.Context()).Error("unhandled service error", "err", err)
		c.Status(http.StatusInternalServerError)
	}
}

// isUnavailable reports whether an error means Redis is unreachable rather
// than the request being wrong.
//
// The distinction matters operationally: 503 says retry, 500 says a human
// should look. Note redis.Nil is NOT here — a missing key is a normal answer,
// and the store already converts it to a sentinel.
func isUnavailable(err error) bool {
	if errors.Is(err, redis.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}
