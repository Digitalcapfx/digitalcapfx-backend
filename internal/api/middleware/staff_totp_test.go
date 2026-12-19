package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Needs TEST_DATABASE_URL (local DB). A throwaway user is created and removed.
func TestRequireStaffTOTP(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	id := uuid.New()
	phone := "+22599" + strings.ReplaceAll(id.String(), "-", "")[:8]
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone_number, first_name, last_name, pin_hash) VALUES ($1,$2,'T','T','x')`, id, phone); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	defer pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, id)

	h := RequireStaffTOTP(pool, true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	do := func(path string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(context.WithValue(req.Context(), ContextKeyUserID, id))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code, rr.Body.String()
	}

	if code, body := do("/api/v1/admin/dashboard"); code != http.StatusForbidden || !strings.Contains(body, "TOTP_REQUIRED") {
		t.Fatalf("without TOTP: got %d %s, want 403 TOTP_REQUIRED", code, body)
	}
	if code, _ := do("/api/v1/admin/staff/invite/accept"); code != http.StatusOK {
		t.Fatalf("invite accept must stay reachable before enrolment: got %d", code)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET totp_enabled = true, totp_secret = 'JBSWY3DPEHPK3PXP' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if code, _ := do("/api/v1/admin/dashboard"); code != http.StatusOK {
		t.Fatalf("with TOTP: got %d, want 200", code)
	}
	off := RequireStaffTOTP(pool, false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	if off == nil {
		t.Fatal("disabled middleware returned nil")
	}
}
