package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/rachfinance/digitalfx/internal/api/middleware"
	"github.com/rachfinance/digitalfx/internal/services"
)

type fakeSCA struct {
	verifyErr error
	recorded  []int
	began     int
}

func (f *fakeSCA) Describe(op string, body []byte) (services.SCASubject, error) {
	return (&services.SCAService{}).Describe(op, body)
}
func (f *fakeSCA) Begin(context.Context, uuid.UUID, services.SCASubject) (*services.SCAChallenge, error) {
	f.began++
	return &services.SCAChallenge{ChallengeID: "ch-1", Amount: "25000", Currency: "XOF"}, nil
}
func (f *fakeSCA) Verify(_ context.Context, _ uuid.UUID, _ services.SCASubject, id, pin, code string, _ services.SCARequestMeta) (*services.SCAProof, error) {
	if f.verifyErr != nil {
		return nil, f.verifyErr
	}
	if id != "ch-1" || pin == "" || code == "" {
		return nil, services.ErrInvalidOTP
	}
	return &services.SCAProof{}, nil
}
func (f *fakeSCA) Record(_ context.Context, _ *services.SCAProof, status int) {
	f.recorded = append(f.recorded, status)
}

func scaRequest(headers map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/transfers/internal",
		strings.NewReader(`{"amount":25000,"currency":"XOF","receiver_phone":"+2250700000099"}`))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r.WithContext(context.WithValue(r.Context(), middleware.ContextKeyUserID, uuid.New()))
}

func TestRequireSCA(t *testing.T) {
	executed := 0
	var seenBody string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		executed++
		b, _ := io.ReadAll(r.Body)
		seenBody = string(b)
		w.WriteHeader(http.StatusCreated)
	})

	t.Run("first call returns 428 and executes nothing", func(t *testing.T) {
		f := &fakeSCA{}
		rec := httptest.NewRecorder()
		requireSCAWith(f, true, zap.NewNop(), "transfer.internal")(next).ServeHTTP(rec, scaRequest(nil))
		if rec.Code != http.StatusPreconditionRequired || executed != 0 || f.began != 1 {
			t.Fatalf("code=%d executed=%d began=%d", rec.Code, executed, f.began)
		}
		var env struct {
			Error struct{ Code string }
			Data  struct {
				ChallengeID string `json:"challenge_id"`
			}
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if env.Error.Code != "SCA_REQUIRED" || env.Data.ChallengeID != "ch-1" {
			t.Fatalf("unexpected body %s", rec.Body.String())
		}
	})

	t.Run("confirmed call executes once with the original body and records the proof", func(t *testing.T) {
		f := &fakeSCA{}
		rec := httptest.NewRecorder()
		requireSCAWith(f, true, zap.NewNop(), "transfer.internal")(next).ServeHTTP(rec, scaRequest(map[string]string{
			headerSCAChallenge: "ch-1", headerSCAPIN: "123456", headerSCAOTP: "654321"}))
		if rec.Code != http.StatusCreated || executed != 1 || !strings.Contains(seenBody, "25000") {
			t.Fatalf("code=%d executed=%d body=%q", rec.Code, executed, seenBody)
		}
		if len(f.recorded) != 1 || f.recorded[0] != http.StatusCreated {
			t.Fatalf("proof not recorded with outcome: %v", f.recorded)
		}
	})

	for name, tc := range map[string]struct {
		err  error
		code int
		api  string
	}{
		"mismatch":    {services.ErrSCAMismatch, http.StatusForbidden, "SCA_MISMATCH"},
		"bad pin":     {services.ErrInvalidPIN, http.StatusForbidden, "SCA_INVALID_PIN"},
		"bad code":    {services.ErrInvalidOTP, http.StatusForbidden, "SCA_INVALID_CODE"},
		"locked":      {services.ErrTooManyAttempts, http.StatusTooManyRequests, "TOO_MANY_ATTEMPTS"},
		"expired":     {services.ErrSCAChallengeExpired, http.StatusPreconditionRequired, "SCA_EXPIRED"},
		"pin not set": {services.ErrSCAPINNotSet, http.StatusForbidden, "SCA_PIN_REQUIRED"},
	} {
		t.Run(name, func(t *testing.T) {
			before := executed
			f := &fakeSCA{verifyErr: tc.err}
			rec := httptest.NewRecorder()
			requireSCAWith(f, true, zap.NewNop(), "transfer.internal")(next).ServeHTTP(rec, scaRequest(map[string]string{
				headerSCAChallenge: "ch-1", headerSCAPIN: "1", headerSCAOTP: "1"}))
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.api) {
				t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body.String(), tc.code, tc.api)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Fatal("SCA failures must never answer 401 (the web proxy would log the user out)")
			}
			if executed != before {
				t.Fatal("operation executed despite failed authentication")
			}
		})
	}

	t.Run("incomplete body is refused before any SMS", func(t *testing.T) {
		f := &fakeSCA{}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"currency":"XOF"}`))
		r = r.WithContext(context.WithValue(r.Context(), middleware.ContextKeyUserID, uuid.New()))
		rec := httptest.NewRecorder()
		requireSCAWith(f, true, zap.NewNop(), "transfer.internal")(next).ServeHTTP(rec, r)
		if rec.Code != http.StatusBadRequest || f.began != 0 {
			t.Fatalf("code=%d began=%d", rec.Code, f.began)
		}
	})

	t.Run("disabled switch passes through", func(t *testing.T) {
		before := executed
		rec := httptest.NewRecorder()
		requireSCAWith(&fakeSCA{verifyErr: errors.New("x")}, false, zap.NewNop(), "transfer.internal")(next).ServeHTTP(rec, scaRequest(nil))
		if executed != before+1 {
			t.Fatal("SCA_ENFORCED=false must not block")
		}
	})
}
