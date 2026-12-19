package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// pinger is satisfied by *pgxpool.Pool and by a small adapter around the Redis client.
type pinger interface {
	Ping(ctx context.Context) error
}

type pingFunc func(ctx context.Context) error

func (f pingFunc) Ping(ctx context.Context) error { return f(ctx) }

// readinessHandler answers GET /health/ready. Unlike /health (process liveness
// only), it checks that PostgreSQL and Redis actually answer, so an operator can
// confirm a network or connection-string change. It never returns error details:
// only "ok" or "unavailable" per dependency.
func readinessHandler(deps map[string]pinger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		status := http.StatusOK
		checks := make(map[string]string, len(deps))
		for name, dep := range deps {
			if err := dep.Ping(ctx); err != nil {
				checks[name] = "unavailable"
				status = http.StatusServiceUnavailable
				continue
			}
			checks[name] = "ok"
		}

		overall := "ok"
		if status != http.StatusOK {
			overall = "degraded"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": overall, "checks": checks})
	}
}

// withReadiness serves /health/ready itself and delegates everything else.
func withReadiness(next http.Handler, ready http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health/ready" && r.Method == http.MethodGet {
			ready(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
