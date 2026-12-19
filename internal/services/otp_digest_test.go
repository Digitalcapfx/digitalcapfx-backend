package services

import (
	"strings"
	"testing"

	"github.com/rachfinance/digitalfx/internal/config"
)

func TestOTPDigest(t *testing.T) {
	cfg := &config.Config{}
	cfg.JWT.Secret = "test-secret"
	s := &AuthService{cfg: cfg}

	d := s.otpDigest("phone", "+2250700000001", "123456")
	if !strings.HasPrefix(d, "h1:") || len(d) != 67 {
		t.Fatalf("unexpected digest format %q", d)
	}
	if strings.Contains(d, "123456") {
		t.Fatal("the code itself must never be stored")
	}
	if len(d) > 80 {
		t.Fatal("digest must fit the VARCHAR(80) column")
	}
	if d != s.otpDigest("phone", " +2250700000001 ", " 123456 ") {
		t.Fatal("digest must ignore surrounding spaces")
	}
	if s.otpDigest("verify_email", "Ana@Example.com", "1") != s.otpDigest("verify_email", "ana@example.com", "1") {
		t.Fatal("email identity must be case-insensitive")
	}
	for name, other := range map[string]string{
		"other code":    s.otpDigest("phone", "+2250700000001", "123457"),
		"other number":  s.otpDigest("phone", "+2250700000002", "123456"),
		"other purpose": s.otpDigest("pin_reset", "+2250700000001", "123456"),
	} {
		if other == d {
			t.Fatalf("%s must give a different digest", name)
		}
	}
	other := &AuthService{cfg: &config.Config{}}
	other.cfg.JWT.Secret = "another-secret"
	if other.otpDigest("phone", "+2250700000001", "123456") == d {
		t.Fatal("digest must depend on the server secret")
	}
}
