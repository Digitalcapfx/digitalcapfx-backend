package hub2

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func sign(body []byte, key string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"reference":"r1","status":"SUCCESSFUL"}`)
	if !VerifySignature(body, sign(body, "s3cret"), "s3cret") {
		t.Error("a correct signature must verify")
	}
	if VerifySignature(body, sign(body, "other"), "s3cret") {
		t.Error("a signature made with another key must fail")
	}
	if VerifySignature(body, "", "s3cret") || VerifySignature(body, "deadbeef", "s3cret") {
		t.Error("missing or malformed header must fail")
	}
	// SECURITY: with an unset secret, a signature computed with the empty key
	// must NOT verify — otherwise anyone could forge deliveries.
	if VerifySignature(body, sign(body, ""), "") {
		t.Error("empty secret must never verify")
	}
}
