package token

import (
	"testing"
	"time"
)

func TestPhoneEmailProofIsDistinctFromPhoneProof(t *testing.T) {
	const secret = "s"
	mailProof, err := SignPhoneEmailVerified("+2348000000001", "c@example.com", secret, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	phone, mail, err := ParsePhoneEmailVerified(mailProof, secret)
	if err != nil || phone != "+2348000000001" || mail != "c@example.com" {
		t.Fatalf("round trip: %q %q %v", phone, mail, err)
	}
	// Neither proof passes for the other kind, nor as an access token.
	if _, err := ParsePhoneVerified(mailProof, secret); err == nil {
		t.Fatal("e-mail proof accepted as SMS proof")
	}
	if _, err := ParseAccess(mailProof, secret); err == nil {
		t.Fatal("e-mail proof accepted as access token")
	}
	smsProof, _ := SignPhoneVerified("+2348000000001", secret, time.Minute)
	if _, _, err := ParsePhoneEmailVerified(smsProof, secret); err == nil {
		t.Fatal("SMS proof accepted as e-mail proof")
	}
	expired, _ := SignPhoneEmailVerified("+2348000000001", "c@example.com", secret, -time.Minute)
	if _, _, err := ParsePhoneEmailVerified(expired, secret); err == nil {
		t.Fatal("expired proof accepted")
	}
}
