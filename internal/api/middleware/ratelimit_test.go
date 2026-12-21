package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func newLimited(t *testing.T, status int) (http.Handler, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	h := AuthIPLimiter(rdb, zap.NewNop())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	return h, mr
}

func call(h http.Handler, path, ip string) int {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.RemoteAddr = ip
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr.Code
}

// PIN spraying: one IP, wrong PIN on many accounts -> blocked at the 10th
// failure, and stays blocked for every /auth route. Another IP is unaffected.
func TestAuthIPLimiter_BlocksSprayingAfterFailures(t *testing.T) {
	h, _ := newLimited(t, http.StatusUnauthorized)
	for i := 1; i <= AuthIPMaxFailures; i++ {
		if got := call(h, "/api/v1/auth/login", "203.0.113.7"); got != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i, got)
		}
	}
	if got := call(h, "/api/v1/auth/login", "203.0.113.7"); got != http.StatusTooManyRequests {
		t.Fatalf("after %d failures: got %d, want 429", AuthIPMaxFailures, got)
	}
	if got := call(h, "/api/v1/auth/otp/send", "203.0.113.7"); got != http.StatusTooManyRequests {
		t.Fatalf("blocked IP on another auth route: got %d, want 429", got)
	}
	if got := call(h, "/api/v1/auth/login", "198.51.100.9"); got != http.StatusUnauthorized {
		t.Fatalf("other IP: got %d, want 401 (not blocked)", got)
	}
}

// Successful logins never count as failures.
func TestAuthIPLimiter_SuccessesAreNotFailures(t *testing.T) {
	h, mr := newLimited(t, http.StatusOK)
	for i := 0; i < AuthIPMaxRequests; i++ {
		if got := call(h, "/api/v1/auth/login", "203.0.113.8"); got != http.StatusOK {
			t.Fatalf("request %d: got %d", i, got)
		}
	}
	if mr.Exists(authIPKeyPrefix + "block:203.0.113.8") {
		t.Fatal("IP blocked although every login succeeded")
	}
}

// Request rate: more than AuthIPMaxRequests per minute -> 429.
func TestAuthIPLimiter_RequestRate(t *testing.T) {
	h, _ := newLimited(t, http.StatusOK)
	for i := 0; i < AuthIPMaxRequests; i++ {
		call(h, "/api/v1/auth/token/refresh", "203.0.113.9")
	}
	if got := call(h, "/api/v1/auth/token/refresh", "203.0.113.9"); got != http.StatusTooManyRequests {
		t.Fatalf("got %d, want 429", got)
	}
}

// SMS bombing: more than AuthIPMaxSends code sends per hour -> 429.
func TestAuthIPLimiter_CodeSends(t *testing.T) {
	h, mr := newLimited(t, http.StatusOK)
	for i := 0; i < AuthIPMaxSends; i++ {
		if got := call(h, "/api/v1/auth/otp/send", "203.0.113.10"); got != http.StatusOK {
			t.Fatalf("send %d: got %d", i, got)
		}
		mr.Del(authIPKeyPrefix + "req:203.0.113.10") // isolate the send limit
	}
	if got := call(h, "/api/v1/auth/otp/send", "203.0.113.10"); got != http.StatusTooManyRequests {
		t.Fatalf("got %d, want 429", got)
	}
}

// Redis down -> fail open (the per-identity lockout still applies).
func TestAuthIPLimiter_FailOpen(t *testing.T) {
	h, mr := newLimited(t, http.StatusOK)
	mr.Close()
	if got := call(h, "/api/v1/auth/login", "203.0.113.11"); got != http.StatusOK {
		t.Fatalf("got %d, want 200 (fail open)", got)
	}
}

func TestGlobalIPLimiter(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	h := GlobalIPLimiter(rdb, zap.NewNop(), 5)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	get := func(path, ip string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = ip
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	for i := 0; i < 5; i++ {
		if got := get("/api/v1/profile", "203.0.113.20"); got != http.StatusOK {
			t.Fatalf("request %d: got %d", i, got)
		}
	}
	if got := get("/api/v1/profile", "203.0.113.20"); got != http.StatusTooManyRequests {
		t.Fatalf("over the limit: got %d, want 429", got)
	}
	if got := get("/api/v1/profile", "203.0.113.21"); got != http.StatusOK {
		t.Fatalf("other IP: got %d, want 200", got)
	}
	for _, p := range []string{"/webhooks/didit", "/health", "/health/ready"} {
		if got := get(p, "203.0.113.20"); got != http.StatusOK {
			t.Fatalf("%s must be exempt: got %d", p, got)
		}
	}
	mr.FastForward(61 * 1e9)
	if got := get("/api/v1/profile", "203.0.113.20"); got != http.StatusOK {
		t.Fatalf("after the window: got %d, want 200", got)
	}
}
