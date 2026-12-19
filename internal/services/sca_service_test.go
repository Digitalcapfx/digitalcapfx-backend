package services

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/rachfinance/digitalfx/internal/pkg/hash"
)

// ─── Fakes ────────────────────────────────────────────────────────────────────

type memStore struct {
	mu   sync.Mutex
	data map[string][]byte
	cnt  map[string]int64
}

func newMemStore() *memStore { return &memStore{data: map[string][]byte{}, cnt: map[string]int64{}} }

func (m *memStore) Set(_ context.Context, k string, v []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[k] = v
	return nil
}
func (m *memStore) Get(_ context.Context, k string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[k]
	if !ok {
		return nil, errSCAStoreMiss
	}
	return v, nil
}
func (m *memStore) Del(_ context.Context, k string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	if _, ok := m.data[k]; ok {
		delete(m.data, k)
		n++
	}
	if _, ok := m.cnt[k]; ok {
		delete(m.cnt, k)
		n++
	}
	return n, nil
}
func (m *memStore) Incr(_ context.Context, k string, _ time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cnt[k]++
	return m.cnt[k], nil
}
func (m *memStore) Count(_ context.Context, k string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cnt[k], nil
}

type fakeUsers struct {
	phone string
	pin   *string
}

func (f fakeUsers) SCAUser(context.Context, uuid.UUID) (string, *string, error) {
	return f.phone, f.pin, nil
}

type fakeSMS struct{ msgs []string }

func (f *fakeSMS) Send(_ context.Context, _, msg, _ string) error {
	f.msgs = append(f.msgs, msg)
	return nil
}

var codeRe = regexp.MustCompile(`code (\d{6})`)

func (f *fakeSMS) lastCode(t *testing.T) string {
	t.Helper()
	m := codeRe.FindStringSubmatch(f.msgs[len(f.msgs)-1])
	if m == nil {
		t.Fatalf("no code in SMS %q", f.msgs[len(f.msgs)-1])
	}
	return m[1]
}

func newTestSCA(t *testing.T) (*SCAService, *fakeSMS) {
	t.Helper()
	h, err := hash.PIN("123456")
	if err != nil {
		t.Fatal(err)
	}
	sms := &fakeSMS{}
	return &SCAService{
		store: newMemStore(), users: fakeUsers{phone: "+2250700000001", pin: &h}, sms: sms,
		macKey: []byte("test-key"), appName: "DigitalCapFX", logger: zap.NewNop(),
		now: time.Now, newCode: secureOTP,
	}, sms
}

func describe(t *testing.T, s *SCAService, op, body string) SCASubject {
	t.Helper()
	subj, err := s.Describe(op, []byte(body))
	if err != nil {
		t.Fatalf("Describe(%s): %v", body, err)
	}
	return subj
}

// ─── Tests ────────────────────────────────────────────────────────────────────

func TestSCA_DescribeCanonicalisesAmountAndBeneficiary(t *testing.T) {
	s, _ := newTestSCA(t)
	a := describe(t, s, "transfer.internal", `{"amount": 25000, "currency": "xof", "receiver_phone": "+225 07 00 00 00 99"}`)
	b := describe(t, s, "transfer.internal", `{"receiver_phone": "+2250700000099", "currency": "XOF", "amount": "25000.00"}`)
	u := uuid.New()
	if PayloadHash(u, a) != PayloadHash(u, b) {
		t.Fatalf("same operation must give the same digest: %+v vs %+v", a, b)
	}
	c := describe(t, s, "transfer.internal", `{"amount": 25001, "currency": "XOF", "receiver_phone": "+2250700000099"}`)
	if PayloadHash(u, a) == PayloadHash(u, c) {
		t.Fatal("a different amount must change the digest")
	}
	if PayloadHash(u, a) == PayloadHash(uuid.New(), a) {
		t.Fatal("the digest must be bound to the user")
	}
}

func TestSCA_DescribeRejectsIncompletePayload(t *testing.T) {
	s, _ := newTestSCA(t)
	for _, body := range []string{
		`{"currency":"XOF","receiver_phone":"+2250700000099"}`,             // no amount
		`{"amount":-5,"currency":"XOF","receiver_phone":"+2250700000099"}`, // negative
		`{"amount":5,"currency":"XOF"}`,                                    // no beneficiary
		`not json`,
	} {
		if _, err := s.Describe("transfer.internal", []byte(body)); !errors.Is(err, ErrSCAInvalidPayload) {
			t.Errorf("Describe(%s) = %v, want ErrSCAInvalidPayload", body, err)
		}
	}
	if _, err := s.Describe("nope", []byte(`{}`)); !errors.Is(err, ErrSCAUnknownOperation) {
		t.Errorf("unknown operation: got %v", err)
	}
}

func TestSCA_SMSShowsAmountAndBeneficiary(t *testing.T) {
	s, sms := newTestSCA(t)
	subj := describe(t, s, "transfer.internal", `{"amount":25000,"currency":"XOF","receiver_phone":"+2250700000099"}`)
	ch, err := s.Begin(context.Background(), uuid.New(), subj)
	if err != nil {
		t.Fatal(err)
	}
	msg := sms.msgs[0]
	for _, want := range []string{"25 000 XOF", "+2250700000099", "virement", "5 min"} {
		if !strings.Contains(msg, want) {
			t.Errorf("SMS %q must contain %q", msg, want)
		}
	}
	if strings.Contains(ch.ChallengeID, sms.lastCode(t)) || ch.MaskedPhone == "+2250700000001" {
		t.Fatal("challenge returned to the client must not leak the code or the full phone")
	}
}

func TestSCA_FullFlowAndSingleUse(t *testing.T) {
	s, sms := newTestSCA(t)
	ctx, user := context.Background(), uuid.New()
	subj := describe(t, s, "transfer.internal", `{"amount":25000,"currency":"XOF","receiver_phone":"+2250700000099"}`)
	ch, err := s.Begin(ctx, user, subj)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := s.Verify(ctx, user, subj, ch.ChallengeID, "123456", sms.lastCode(t), SCARequestMeta{IP: "1.2.3.4"})
	if err != nil {
		t.Fatalf("valid PIN + code rejected: %v", err)
	}
	if proof.PayloadHash != PayloadHash(user, subj) || len(proof.Factors) != 2 || proof.IP != "1.2.3.4" {
		t.Fatalf("incomplete proof: %+v", proof)
	}
	if _, err := s.Verify(ctx, user, subj, ch.ChallengeID, "123456", sms.lastCode(t), SCARequestMeta{}); !errors.Is(err, ErrSCAChallengeExpired) {
		t.Fatalf("replay must be refused, got %v", err)
	}
}

func TestSCA_DynamicLinkRejectsChangedAmountOrBeneficiary(t *testing.T) {
	for name, altered := range map[string]string{
		"amount":      `{"amount":250000,"currency":"XOF","receiver_phone":"+2250700000099"}`,
		"beneficiary": `{"amount":25000,"currency":"XOF","receiver_phone":"+2250700000666"}`,
		"currency":    `{"amount":25000,"currency":"EUR","receiver_phone":"+2250700000099"}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, sms := newTestSCA(t)
			ctx, user := context.Background(), uuid.New()
			approved := describe(t, s, "transfer.internal", `{"amount":25000,"currency":"XOF","receiver_phone":"+2250700000099"}`)
			ch, err := s.Begin(ctx, user, approved)
			if err != nil {
				t.Fatal(err)
			}
			code := sms.lastCode(t)
			changed := describe(t, s, "transfer.internal", altered)
			if _, err := s.Verify(ctx, user, changed, ch.ChallengeID, "123456", code, SCARequestMeta{}); !errors.Is(err, ErrSCAMismatch) {
				t.Fatalf("altered %s must be refused, got %v", name, err)
			}
			// The challenge is destroyed: even the original request can no longer use it.
			if _, err := s.Verify(ctx, user, approved, ch.ChallengeID, "123456", code, SCARequestMeta{}); !errors.Is(err, ErrSCAChallengeExpired) {
				t.Fatalf("challenge must be destroyed after a mismatch, got %v", err)
			}
		})
	}
}

func TestSCA_OtherUserAndOtherOperationRefused(t *testing.T) {
	s, sms := newTestSCA(t)
	ctx, user := context.Background(), uuid.New()
	subj := describe(t, s, "momo.withdrawal", `{"amount":5000,"currency":"XOF","recipient_phone":"+2250700000099","provider":"wave"}`)
	ch, _ := s.Begin(ctx, user, subj)
	code := sms.lastCode(t)
	if _, err := s.Verify(ctx, uuid.New(), subj, ch.ChallengeID, "123456", code, SCARequestMeta{}); !errors.Is(err, ErrSCAChallengeExpired) {
		t.Fatalf("another user's challenge must be unusable, got %v", err)
	}
	other := describe(t, s, "wallet.withdraw", `{"amount":5000,"currency":"XOF","phone":"+2250700000099","operator":"wave"}`)
	if _, err := s.Verify(ctx, user, other, ch.ChallengeID, "123456", code, SCARequestMeta{}); !errors.Is(err, ErrSCAMismatch) {
		t.Fatalf("a challenge for another operation must be refused, got %v", err)
	}
}

func TestSCA_WrongFactorsAndLockout(t *testing.T) {
	s, sms := newTestSCA(t)
	ctx, user := context.Background(), uuid.New()
	subj := describe(t, s, "transfer.internal", `{"amount":1000,"currency":"XOF","receiver_phone":"+2250700000099"}`)
	ch, _ := s.Begin(ctx, user, subj)
	code := sms.lastCode(t)

	if _, err := s.Verify(ctx, user, subj, ch.ChallengeID, "000000", code, SCARequestMeta{}); !errors.Is(err, ErrInvalidPIN) {
		t.Fatalf("wrong PIN: got %v", err)
	}
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	if _, err := s.Verify(ctx, user, subj, ch.ChallengeID, "123456", wrong, SCARequestMeta{}); !errors.Is(err, ErrInvalidOTP) {
		t.Fatalf("wrong code: got %v", err)
	}
	// Still usable after a typo...
	if _, err := s.Verify(ctx, user, subj, ch.ChallengeID, "123456", code, SCARequestMeta{}); err != nil {
		t.Fatalf("challenge must survive a typo: %v", err)
	}

	// ...but 5 failures lock the account for SCA.
	ch2, _ := s.Begin(ctx, user, subj)
	var err error
	for i := 0; i < scaMaxFailures; i++ {
		_, err = s.Verify(ctx, user, subj, ch2.ChallengeID, "999999", "000000", SCARequestMeta{})
	}
	if !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("5th failure must lock, got %v", err)
	}
	if _, err := s.Begin(ctx, user, subj); !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("locked user must not get new codes, got %v", err)
	}
}

func TestSCA_PINRequired(t *testing.T) {
	s, _ := newTestSCA(t)
	s.users = fakeUsers{phone: "+2250700000001", pin: nil}
	subj := describe(t, s, "beneficiary.save", `{"label":"Maman","phone_number":"+2250700000099"}`)
	if _, err := s.Begin(context.Background(), uuid.New(), subj); !errors.Is(err, ErrSCAPINNotSet) {
		t.Fatalf("got %v, want ErrSCAPINNotSet", err)
	}
}

func TestFormatAmount(t *testing.T) {
	for in, want := range map[string]string{"25000": "25 000", "1000000": "1 000 000", "999": "999", "1500.5": "1 500,5"} {
		if got := formatAmount(in); got != want {
			t.Errorf("formatAmount(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSCA_SecurityActions(t *testing.T) {
	s, sms := newTestSCA(t)
	ctx, user := context.Background(), uuid.New()

	// Biometrics activation has no body at all.
	if _, err := s.Describe("security.biometrics_on", nil); err != nil {
		t.Fatalf("empty body must be accepted for an account action: %v", err)
	}

	// Secret values in the body are never bound nor shown.
	a := describe(t, s, "security.pin_change", `{"current_pin":"111111","new_pin":"222222"}`)
	b := describe(t, s, "security.pin_change", `{"current_pin":"333333","new_pin":"444444"}`)
	if PayloadHash(user, a) != PayloadHash(user, b) || strings.Contains(a.Beneficiary+a.Display, "1111") {
		t.Fatalf("PIN values must not be bound or displayed: %+v", a)
	}

	// The SMS names the action, without a beneficiary.
	ch, err := s.Begin(ctx, user, a)
	if err != nil {
		t.Fatal(err)
	}
	msg := sms.msgs[len(sms.msgs)-1]
	if !strings.Contains(msg, "changement de votre code PIN") || strings.Contains(msg, " vers ") {
		t.Fatalf("unexpected SMS %q", msg)
	}
	if ch.Beneficiary != "" {
		t.Fatalf("no beneficiary must be shown, got %q", ch.Beneficiary)
	}

	// A code for one action cannot confirm another one.
	other := describe(t, s, "keys.export_seed", `{"pin":"123456"}`)
	if _, err := s.Verify(ctx, user, other, ch.ChallengeID, "123456", sms.lastCode(t), SCARequestMeta{}); !errors.Is(err, ErrSCAMismatch) {
		t.Fatalf("a PIN-change code must not export the seed, got %v", err)
	}

	// The key index is bound for a private key export.
	k0 := describe(t, s, "keys.export_key", `{"pin":"1","index":0}`)
	k1 := describe(t, s, "keys.export_key", `{"pin":"1","index":1}`)
	if PayloadHash(user, k0) == PayloadHash(user, k1) {
		t.Fatal("the exported key index must be bound")
	}
}
