package services

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"go.uber.org/zap"

	db "github.com/rachfinance/digitalfx/internal/db/sqlc"
	"github.com/rachfinance/digitalfx/internal/pkg/email"
	"github.com/rachfinance/digitalfx/internal/pkg/redact"
	"github.com/rachfinance/digitalfx/internal/pkg/token"
)

// ─── Sign-up code by e-mail (SMS fallback) ────────────────────────────────────
//
// Some routes never deliver our SMS (e.g. Nigeria: the message stays "accepted"
// at the provider). The customer can then ask for the sign-up code by e-mail:
//   - only after an SMS was requested for that number (fallback, not a bypass);
//   - the code is bound to BOTH the phone and the e-mail address, so it cannot
//     be reused with another address;
//   - registration must use that same e-mail, which is then marked verified.

const (
	scopeEmailFallback   = "phone_otp_email"
	purposeEmailFallback = "phone_email" // otpDigest purpose: identity = phone|email
)

var (
	// ErrSMSNotRequested: the e-mail fallback is offered only after an SMS code
	// was requested for this number.
	ErrSMSNotRequested = errors.New("request a code by SMS first: the e-mail option is a fallback when the SMS does not arrive")
	// ErrInvalidEmail: the address is not a valid e-mail.
	ErrInvalidEmail = errors.New("invalid e-mail address")
	// ErrEmailInUse: another account already uses this e-mail address.
	ErrEmailInUse = errors.New("this e-mail address is already used by another account")
	// ErrEmailUnavailable: the e-mail service is not configured.
	ErrEmailUnavailable = errors.New("e-mail delivery unavailable")
)

// normalizeEmail trims and lower-cases an address and checks its syntax.
func normalizeEmail(raw string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(raw))
	if e == "" || len(e) > 254 {
		return "", ErrInvalidEmail
	}
	addr, err := mail.ParseAddress(e)
	if err != nil || addr.Address != e || !strings.Contains(e[strings.LastIndex(e, "@")+1:], ".") {
		return "", ErrInvalidEmail
	}
	return e, nil
}

func emailFallbackIdentity(phone, emailAddr string) string { return phone + "|" + emailAddr }

// smsRequested reports whether an SMS code was requested for this number in the
// current send window. Without Redis (dev) the check is skipped.
func (s *AuthService) smsRequested(ctx context.Context, phone string) bool {
	if s.rdb == nil {
		return true
	}
	n, err := s.rdb.Exists(ctx, sendKey(scopePhoneOTP, phone)).Result()
	if err != nil {
		s.logger.Warn("sms-requested check failed (fail-open)", zap.Error(err))
		return true
	}
	return n > 0
}

// SendOTPByEmail sends the sign-up code for `phone` to `emailAddr`.
func (s *AuthService) SendOTPByEmail(ctx context.Context, phone, emailAddr string) error {
	phone = canonicalPhone(phone)
	emailAddr, err := normalizeEmail(emailAddr)
	if err != nil {
		return err
	}
	send := s.sendMail
	if send == nil {
		if s.emailClient == nil {
			s.logger.Error("e-mail fallback requested but e-mail client not configured")
			return ErrEmailUnavailable
		}
		send = s.emailClient.Send
	}
	if !s.smsRequested(ctx, phone) {
		return ErrSMSNotRequested
	}
	if err := s.allowSend(ctx, scopeEmailFallback, phone); err != nil {
		return err
	}
	if err := s.allowSend(ctx, scopeEmailFallback, emailAddr); err != nil {
		return err
	}

	q := db.New(s.pool)
	if _, err := q.GetUserByEmail(ctx, &emailAddr); err == nil {
		return ErrEmailInUse
	}

	code, err := secureOTP()
	if err != nil {
		return err
	}
	if _, err := q.CreateOTP(ctx, db.CreateOTPParams{
		PhoneNumber: phone,
		Code:        s.otpDigest(purposeEmailFallback, emailFallbackIdentity(phone, emailAddr), code),
		ExpiresAt:   time.Now().Add(10 * time.Minute),
	}); err != nil {
		return fmt.Errorf("create e-mail fallback otp: %w", err)
	}

	subj, html := email.PhoneCodeByEmail(emailAddr, s.cfg.App.Name, phone, code)
	if err := send(emailAddr, subj, html); err != nil {
		s.logger.Error("send sign-up code by e-mail failed",
			zap.String("phone", redact.Phone(phone)), zap.Error(err))
		return ErrEmailUnavailable
	}
	s.logger.Info("OTP sent by e-mail (SMS fallback)", zap.String("phone", redact.Phone(phone)))
	return nil
}

// VerifyOTPByEmail checks a code received by e-mail and returns a proof bound
// to the phone AND the e-mail address.
func (s *AuthService) VerifyOTPByEmail(ctx context.Context, phone, emailAddr, code string) (string, error) {
	phone = canonicalPhone(phone)
	emailAddr, err := normalizeEmail(emailAddr)
	if err != nil {
		return "", ErrInvalidOTP
	}
	if err := s.checkLocked(ctx, scopePhoneOTP, phone); err != nil {
		return "", err
	}

	q := db.New(s.pool)
	otp, err := q.GetValidOTP(ctx, db.GetValidOTPParams{
		PhoneNumber: phone,
		Code:        s.otpDigest(purposeEmailFallback, emailFallbackIdentity(phone, emailAddr), code),
	})
	if err != nil {
		if lockErr := s.recordFailure(ctx, scopePhoneOTP, phone); lockErr != nil {
			return "", lockErr
		}
		return "", ErrInvalidOTP
	}
	s.clearFailures(ctx, scopePhoneOTP, phone)

	if err := q.MarkOTPUsed(ctx, otp.ID); err != nil {
		return "", fmt.Errorf("mark otp used: %w", err)
	}
	return token.SignPhoneEmailVerified(phone, emailAddr, s.cfg.JWT.Secret, PhoneVerificationTTL)
}

// verifiedSignup resolves the proof sent to POST /auth/register. It returns the
// verified phone, and the verified e-mail when the code came by e-mail (empty
// for an SMS proof).
func (s *AuthService) verifiedSignup(proof string) (phone, verifiedEmail string, err error) {
	if p, perr := token.ParsePhoneVerified(proof, s.cfg.JWT.Secret); perr == nil {
		return p, "", nil
	}
	p, e, perr := token.ParsePhoneEmailVerified(proof, s.cfg.JWT.Secret)
	if perr != nil {
		return "", "", ErrPhoneNotVerified
	}
	return p, e, nil
}
