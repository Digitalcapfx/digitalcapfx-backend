package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCryptoGate(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	rec := httptest.NewRecorder()
	cryptoGate(false)(ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/crypto/balances", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "FEATURE_UNAVAILABLE") {
		t.Fatalf("disabled crypto must answer 404 FEATURE_UNAVAILABLE, got %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "crypto") {
		t.Fatal("the answer must not reveal the hidden service")
	}

	rec = httptest.NewRecorder()
	cryptoGate(true)(ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("enabled crypto must pass through, got %d", rec.Code)
	}
}
