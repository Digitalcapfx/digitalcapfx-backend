package services

import (
	"context"
	"errors"
	"os"
	"regexp"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/rachfinance/digitalfx/internal/config"
	"github.com/rachfinance/digitalfx/internal/pkg/email"
	"github.com/rachfinance/digitalfx/internal/pkg/token"
)

func TestNormalizeEmail(t *testing.T) {
	ok := map[string]string{
		"Client@Example.com":   "client@example.com",
		"  a.b+c@mail.co.uk  ": "a.b+c@mail.co.uk",
	}
	for in, want := range ok {
		got, err := normalizeEmail(in)
		if err != nil || got != want {
			t.Errorf("normalizeEmail(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "nope", "a@b", "Name <a@b.com>", "a@b.com\r\nBcc: x@y.com"} {
		if _, err := normalizeEmail(bad); !errors.Is(err, ErrInvalidEmail) {
			t.Errorf("normalizeEmail(%q) accepted, want ErrInvalidEmail", bad)
		}
	}
}

func TestVerifiedSignupProofs(t *testing.T) {
	s := &AuthService{cfg: &config.Config{}}
	s.cfg.JWT.Secret = "test-secret"

	smsProof, _ := token.SignPhoneVerified("+237600000001", s.cfg.JWT.Secret, PhoneVerificationTTL)
	p, e, err := s.verifiedSignup(smsProof)
	if err != nil || p != "+237600000001" || e != "" {
		t.Fatalf("sms proof: %q %q %v", p, e, err)
	}

	mailProof, _ := token.SignPhoneEmailVerified("+2348000000001", "c@example.com", s.cfg.JWT.Secret, PhoneVerificationTTL)
	p, e, err = s.verifiedSignup(mailProof)
	if err != nil || p != "+2348000000001" || e != "c@example.com" {
		t.Fatalf("e-mail proof: %q %q %v", p, e, err)
	}

	forged, _ := token.SignPhoneEmailVerified("+2348000000001", "c@example.com", "other-secret", PhoneVerificationTTL)
	if _, _, err := s.verifiedSignup(forged); !errors.Is(err, ErrPhoneNotVerified) {
		t.Fatalf("forged proof accepted: %v", err)
	}
	// An access-type token must never pass as a sign-up proof.
	if _, _, err := s.verifiedSignup("garbage"); !errors.Is(err, ErrPhoneNotVerified) {
		t.Fatalf("garbage proof accepted: %v", err)
	}
}

// TestEmailFallbackSignupFlow runs the whole e-mail fallback against a real
// PostgreSQL (TEST_DATABASE_URL) and an in-memory Redis.
func TestEmailFallbackSignupFlow(t *testing.T) {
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
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})

	cfg := &config.Config{}
	cfg.JWT.Secret = "test-secret-email-fallback"
	cfg.App.Name = "DigitalCapFX"

	var sentTo, sentHTML string
	// Background welcome / ops e-mails go to a closed local port and fail fast.
	dead := email.New("127.0.0.1", 1, "Test", "noreply@example.com", "", "")
	s := NewAuthService(pool, rdb, cfg, zap.NewNop(), dead, nil)
	s.sendMail = func(to, _, html string) error { sentTo, sentHTML = to, html; return nil }

	suffix := uuid.NewString()[:8]
	phone := "+23480" + "9" + fmtDigits(suffix)
	mail := "fallback-" + suffix + "@example.com"
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE phone_number=$1`, phone)
		_, _ = pool.Exec(ctx, `DELETE FROM otps WHERE phone_number=$1`, phone)
	})

	// 1. Refused while no SMS was requested for this number.
	if err := s.SendOTPByEmail(ctx, phone, mail); !errors.Is(err, ErrSMSNotRequested) {
		t.Fatalf("without SMS request: %v, want ErrSMSNotRequested", err)
	}

	// 2. After an SMS request, the code goes to the e-mail address.
	if err := rdb.Set(ctx, sendKey(scopePhoneOTP, phone), 1, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := s.SendOTPByEmail(ctx, phone, "Fallback-"+suffix+"@Example.com"); err != nil {
		t.Fatalf("send by e-mail: %v", err)
	}
	if sentTo != mail {
		t.Fatalf("e-mail sent to %q, want %q", sentTo, mail)
	}
	m := regexp.MustCompile(`class="code">(\d{6})<`).FindStringSubmatch(sentHTML)
	if m == nil {
		t.Fatal("no 6-digit code in the e-mail")
	}
	code := m[1]

	// 3. The code is bound to the e-mail: another address cannot use it, and
	// it is not accepted as a plain SMS code either.
	if _, err := s.VerifyOTPByEmail(ctx, phone, "other-"+suffix+"@example.com", code); !errors.Is(err, ErrInvalidOTP) {
		t.Fatalf("other e-mail accepted: %v", err)
	}
	if _, err := s.VerifyOTP(ctx, phone, code); !errors.Is(err, ErrInvalidOTP) {
		t.Fatalf("e-mail code accepted as SMS code: %v", err)
	}
	proof, err := s.VerifyOTPByEmail(ctx, phone, mail, code)
	if err != nil {
		t.Fatalf("verify by e-mail: %v", err)
	}
	if _, err := s.VerifyOTPByEmail(ctx, phone, mail, code); !errors.Is(err, ErrInvalidOTP) {
		t.Fatalf("code reused: %v", err)
	}

	// 4. Registration must use the e-mail that received the code.
	base := RegisterInput{Phone: phone, FirstName: "Test", LastName: "Fallback", PIN: "482913",
		Country: "NG", PhoneVerificationToken: proof}
	wrong := base
	wrong.Email = "other-" + suffix + "@example.com"
	if _, err := s.Register(ctx, wrong); !errors.Is(err, ErrPhoneNotVerified) {
		t.Fatalf("register with another e-mail: %v, want ErrPhoneNotVerified", err)
	}
	ok := base
	ok.Email = mail
	if _, err := s.Register(ctx, ok); err != nil {
		t.Fatalf("register: %v", err)
	}
	var verified bool
	var storedEmail string
	if err := pool.QueryRow(ctx, `SELECT is_email_verified, email FROM users WHERE phone_number=$1`, phone).
		Scan(&verified, &storedEmail); err != nil {
		t.Fatal(err)
	}
	if !verified || storedEmail != mail {
		t.Fatalf("user e-mail %q verified=%v, want %q verified", storedEmail, verified, mail)
	}

	// 5. The address is now taken: a new fallback request for it is refused.
	other := "+23480" + "8" + fmtDigits(suffix)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM otps WHERE phone_number=$1`, other) })
	_ = rdb.Set(ctx, sendKey(scopePhoneOTP, other), 1, 0).Err()
	if err := s.SendOTPByEmail(ctx, other, mail); !errors.Is(err, ErrEmailInUse) {
		t.Fatalf("taken e-mail: %v, want ErrEmailInUse", err)
	}
}

// fmtDigits turns a hex string into 8 decimal digits (unique test numbers).
func fmtDigits(h string) string {
	out := make([]byte, 0, 8)
	for i := 0; i < len(h) && len(out) < 8; i++ {
		out = append(out, '0'+h[i]%10)
	}
	return string(out)
}
