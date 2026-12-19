package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadiness(t *testing.T) {
	ok := pingFunc(func(context.Context) error { return nil })
	down := pingFunc(func(context.Context) error { return errors.New("dial tcp 10.0.0.1:5432: secret detail") })
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })

	cases := []struct {
		name      string
		deps      map[string]pinger
		wantCode  int
		wantRedis string
	}{
		{"all up", map[string]pinger{"postgres": ok, "redis": ok}, http.StatusOK, "ok"},
		{"redis down", map[string]pinger{"postgres": ok, "redis": down}, http.StatusServiceUnavailable, "unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := withReadiness(next, readinessHandler(tc.deps))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
			if rec.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d", rec.Code, tc.wantCode)
			}
			var body struct {
				Checks map[string]string `json:"checks"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Checks["redis"] != tc.wantRedis {
				t.Fatalf("redis = %q, want %q", body.Checks["redis"], tc.wantRedis)
			}
			if got := rec.Body.String(); contains(got, "secret detail") {
				t.Fatalf("error details leaked: %s", got)
			}
		})
	}

	t.Run("other paths delegated", func(t *testing.T) {
		h := withReadiness(next, readinessHandler(map[string]pinger{"postgres": ok}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusTeapot {
			t.Fatalf("code = %d, want delegated %d", rec.Code, http.StatusTeapot)
		}
	})
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
