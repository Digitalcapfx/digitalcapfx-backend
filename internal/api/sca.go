package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/rachfinance/digitalfx/internal/api/middleware"
	"github.com/rachfinance/digitalfx/internal/pkg/response"
	"github.com/rachfinance/digitalfx/internal/services"
)

// Headers carrying the second step of strong customer authentication. The web
// proxy sets them from a whitelisted field of its request envelope.
const (
	headerSCAChallenge = "X-SCA-Challenge"
	headerSCAPIN       = "X-SCA-PIN"
	headerSCAOTP       = "X-SCA-OTP"
	maxSCABody         = 1 << 20
)

// scaAuthenticator is the part of services.SCAService the middleware needs.
type scaAuthenticator interface {
	Describe(operation string, body []byte) (services.SCASubject, error)
	Begin(ctx context.Context, userID uuid.UUID, subj services.SCASubject) (*services.SCAChallenge, error)
	Verify(ctx context.Context, userID uuid.UUID, subj services.SCASubject, challengeID, pin, code string, meta services.SCARequestMeta) (*services.SCAProof, error)
	Record(ctx context.Context, p *services.SCAProof, resultStatus int)
}

// requireSCA protects one payment operation (BCEAO art. 85):
//
//  1. First call (no challenge header): the body is bound to a new challenge,
//     a code mentioning amount and beneficiary is sent by SMS, and the API
//     answers 428 SCA_REQUIRED with the challenge — nothing is executed.
//  2. Second call: the same request with X-SCA-Challenge, X-SCA-PIN and
//     X-SCA-OTP. The body is re-bound and compared; only then does the
//     operation run, and the proof is recorded with its outcome.
//
// Failures never answer 401 (the web proxy would treat it as an expired session).
func requireSCA(sca *services.SCAService, enforced bool, logger *zap.Logger, operation string) func(http.Handler) http.Handler {
	return requireSCAWith(sca, enforced, logger, operation)
}

func requireSCAWith(sca scaAuthenticator, enforced bool, logger *zap.Logger, operation string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if !enforced {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userID, ok := middleware.UserIDFromContext(r.Context())
			if !ok {
				response.Unauthorized(w, "unauthorized")
				return
			}

			body, err := io.ReadAll(io.LimitReader(r.Body, maxSCABody))
			if err != nil {
				response.BadRequest(w, "VALIDATION_ERROR", "invalid request body")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))

			subj, err := sca.Describe(operation, body)
			if err != nil {
				response.BadRequest(w, "VALIDATION_ERROR", "amount, currency and beneficiary are required")
				return
			}

			challengeID := r.Header.Get(headerSCAChallenge)
			if challengeID == "" {
				beginChallenge(w, r, sca, logger, userID, subj, "SCA_REQUIRED",
					"confirm this operation with your PIN and the code sent by SMS")
				return
			}

			sessionID, _ := middleware.SessionIDFromContext(r.Context())
			proof, err := sca.Verify(r.Context(), userID, subj, challengeID,
				r.Header.Get(headerSCAPIN), r.Header.Get(headerSCAOTP),
				services.SCARequestMeta{SessionID: sessionID, IP: r.RemoteAddr, UserAgent: r.UserAgent()})
			if err != nil {
				switch {
				case errors.Is(err, services.ErrSCAChallengeExpired):
					beginChallenge(w, r, sca, logger, userID, subj, "SCA_EXPIRED",
						"the code expired: a new code has been sent by SMS")
				case errors.Is(err, services.ErrSCAMismatch):
					scaError(w, http.StatusForbidden, "SCA_MISMATCH",
						"the amount or beneficiary changed after confirmation was requested: start again")
				case errors.Is(err, services.ErrInvalidPIN):
					scaError(w, http.StatusForbidden, "SCA_INVALID_PIN", "incorrect PIN")
				case errors.Is(err, services.ErrInvalidOTP):
					scaError(w, http.StatusForbidden, "SCA_INVALID_CODE", "incorrect SMS code")
				case errors.Is(err, services.ErrSCAPINNotSet):
					scaError(w, http.StatusForbidden, "SCA_PIN_REQUIRED", "set a PIN in your security settings to confirm payments")
				case errors.Is(err, services.ErrTooManyAttempts):
					response.TooManyRequests(w, "too many failed confirmations — please wait 15 minutes")
				default:
					logger.Error("SCA verify failed", zap.Error(err))
					response.InternalError(w)
				}
				return
			}

			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			sca.Record(context.WithoutCancel(r.Context()), proof, rec.status)
		})
	}
}

func beginChallenge(w http.ResponseWriter, r *http.Request, sca scaAuthenticator, logger *zap.Logger,
	userID uuid.UUID, subj services.SCASubject, code, message string) {
	ch, err := sca.Begin(r.Context(), userID, subj)
	if err != nil {
		switch {
		case errors.Is(err, services.ErrTooManyAttempts):
			response.TooManyRequests(w, "too many confirmation codes requested — please wait before retrying")
		case errors.Is(err, services.ErrSCAPINNotSet):
			scaError(w, http.StatusForbidden, "SCA_PIN_REQUIRED", "set a PIN in your security settings to confirm payments")
		case errors.Is(err, services.ErrSMSDelivery):
			response.JSON(w, http.StatusBadGateway, response.Envelope{Success: false,
				Error: &response.Error{Code: "SCA_SMS_FAILED", Message: "the confirmation SMS could not be sent, please retry"}})
		default:
			logger.Error("SCA challenge failed", zap.Error(err))
			response.InternalError(w)
		}
		return
	}
	response.JSON(w, http.StatusPreconditionRequired, response.Envelope{
		Success: false,
		Error:   &response.Error{Code: code, Message: message},
		Data:    ch,
	})
}

func scaError(w http.ResponseWriter, status int, code, message string) {
	response.JSON(w, status, response.Envelope{Success: false, Error: &response.Error{Code: code, Message: message}})
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status, s.wroteHeader = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.wroteHeader = true
	return s.ResponseWriter.Write(b)
}
