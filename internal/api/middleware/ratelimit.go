package middleware

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/rachfinance/digitalfx/internal/pkg/response"
)

// ─── Per-IP brute-force protection for the public /auth routes ────────────────
//
// The per-identity lockout (services/auth_attempts.go) stops guessing the PIN
// of ONE account. It does not stop "spraying": trying a common PIN (1234,
// 0000…) against thousands of phone numbers, or requesting SMS codes for
// thousands of numbers. This limiter adds per-client-IP limits on top:
//
//   - requests:  AuthIPMaxRequests per minute on every /auth route;
//   - failures:  AuthIPMaxFailures failed secret checks (4xx answer on a route
//     that checks a PIN/OTP/TOTP) per AuthIPFailureWindow, after which the IP
//     is blocked from /auth for AuthIPBlockDuration;
//   - code sends: AuthIPMaxSends SMS/e-mail codes per hour.
//
// The client IP comes from ClientIP (trusted X-Forwarded-For hops). The API is
// only reachable through the load balancer or the VPC (Cloud Run ingress
// "internal-and-cloud-load-balancing"), so those hops are added by our own
// infrastructure. Redis errors fail open (logged): the per-identity lockout
// still applies.

const (
	AuthIPMaxRequests   = 30
	AuthIPMaxFailures   = 10
	AuthIPFailureWindow = 15 * time.Minute
	AuthIPBlockDuration = 30 * time.Minute
	AuthIPMaxSends      = 10
	authIPKeyPrefix     = "authip:"
)

// secretCheckRoutes are the /auth routes that verify a guessable secret.
var secretCheckRoutes = map[string]bool{
	"/api/v1/auth/login":      true,
	"/api/v1/auth/otp/verify": true,
	"/api/v1/auth/2fa/login":  true,
	"/api/v1/auth/reset-pin":  true,
}

// codeSendRoutes are the /auth routes that send an SMS or e-mail code.
var codeSendRoutes = map[string]bool{
	"/api/v1/auth/otp/send":       true,
	"/api/v1/auth/otp/send-email": true,
	"/api/v1/auth/forgot-pin":     true,
	"/api/v1/auth/email/resend":   true,
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// AuthIPLimiter applies the per-IP limits described above. rdb nil disables it.
func AuthIPLimiter(rdb *redis.Client, logger *zap.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if rdb == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := r.RemoteAddr
			if ip == "" {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
			defer cancel()

			blockKey := authIPKeyPrefix + "block:" + ip
			if n, err := rdb.Exists(ctx, blockKey).Result(); err != nil {
				logger.Warn("auth ip limiter unavailable (fail-open)", zap.Error(err))
				next.ServeHTTP(w, r)
				return
			} else if n > 0 {
				response.TooManyRequests(w, "too many attempts from this network — try again later")
				return
			}

			if over(ctx, rdb, logger, authIPKeyPrefix+"req:"+ip, AuthIPMaxRequests, time.Minute) {
				response.TooManyRequests(w, "too many requests — slow down")
				return
			}
			if codeSendRoutes[r.URL.Path] &&
				over(ctx, rdb, logger, authIPKeyPrefix+"send:"+ip, AuthIPMaxSends, time.Hour) {
				response.TooManyRequests(w, "too many codes requested from this network — try again later")
				return
			}

			rec := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(rec, r)

			if secretCheckRoutes[r.URL.Path] && rec.status >= 400 && rec.status < 500 && rec.status != http.StatusTooManyRequests {
				// Use a fresh context: the request context may be done.
				fctx, fcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer fcancel()
				if over(fctx, rdb, logger, authIPKeyPrefix+"fail:"+ip, AuthIPMaxFailures-1, AuthIPFailureWindow) {
					if err := rdb.Set(fctx, blockKey, 1, AuthIPBlockDuration).Err(); err == nil {
						logger.Warn("auth ip blocked after repeated failures",
							zap.String("ip", ip), zap.String("path", r.URL.Path))
					}
				}
			}
		})
	}
}

// over increments key (setting its TTL on first use) and reports whether the
// count now exceeds limit. Redis errors fail open.
func over(ctx context.Context, rdb *redis.Client, logger *zap.Logger, key string, limit int, window time.Duration) bool {
	n, err := rdb.Incr(ctx, key).Result()
	if err != nil {
		logger.Warn("auth ip limiter unavailable (fail-open)", zap.Error(err))
		return false
	}
	if n == 1 {
		rdb.Expire(ctx, key, window)
	}
	return n > int64(limit)
}

// ─── Global per-IP request limit ──────────────────────────────────────────────

// globalLimitExempt reports whether a path is outside the global per-IP limit:
// health probes (Google load balancer / Cloud Run) and provider webhooks
// (Didit, Nilos, HUB2… — authenticated by signature, and their bursts must
// never be dropped).
func globalLimitExempt(path string) bool {
	return path == "/health" || strings.HasPrefix(path, "/health/") || strings.HasPrefix(path, "/webhooks/")
}

// GlobalIPLimiter caps every client IP at perMinute requests per minute on the
// whole API (429 RATE_LIMITED above it). It bounds request floods such as the
// ~8,500 req/min seen on /api/v1/profile on 2026-12-21. perMinute <= 0 or rdb
// nil disables it; Redis errors fail open.
func GlobalIPLimiter(rdb *redis.Client, logger *zap.Logger, perMinute int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if rdb == nil || perMinute <= 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := r.RemoteAddr
			if ip == "" || globalLimitExempt(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 300*time.Millisecond)
			defer cancel()
			if over(ctx, rdb, logger, "ipglobal:"+ip, perMinute, time.Minute) {
				w.Header().Set("Retry-After", "60")
				response.JSON(w, http.StatusTooManyRequests, response.Envelope{
					Success: false,
					Error:   &response.Error{Code: "RATE_LIMITED", Message: "too many requests — slow down"},
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
