package handlers

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestHUB2Webhook_FailsClosed(t *testing.T) {
	body := `{"reference":"r1","status":"SUCCESSFUL","type":"COLLECTION"}`
	sig := func(key string) string {
		m := hmac.New(sha256.New, []byte(key))
		m.Write([]byte(body))
		return "sha256=" + hex.EncodeToString(m.Sum(nil))
	}
	cases := []struct {
		name, secret, header string
		want                 int
	}{
		{"secret unset, empty-key signature", "", sig(""), http.StatusServiceUnavailable},
		{"secret unset, no signature", "", "", http.StatusServiceUnavailable},
		{"secret set, wrong key", "s3cret", sig("other"), http.StatusForbidden},
		{"secret set, no signature", "s3cret", "", http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := NewWebhookHandler(nil, c.secret, zap.NewNop())
			req := httptest.NewRequest(http.MethodPost, "/webhooks/hub2", strings.NewReader(body))
			if c.header != "" {
				req.Header.Set("X-Hub2-Signature", c.header)
			}
			rec := httptest.NewRecorder()
			h.HUB2(rec, req)
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}
