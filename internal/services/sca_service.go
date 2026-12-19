package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	db "github.com/rachfinance/digitalfx/internal/db/sqlc"
	"github.com/rachfinance/digitalfx/internal/pkg/hash"
	"github.com/rachfinance/digitalfx/internal/pkg/redact"
)

// ─── Strong customer authentication with dynamic linking (Instruction BCEAO
// n°001-01-2024, art. 85) ───────────────────────────────────────────────────
//
// Every operation that moves money out of a customer's account (or adds a
// payout beneficiary) requires two independent factors:
//
//   - knowledge: the account PIN;
//   - possession: a one-time code sent by SMS to the account's phone number.
//
// The code is dynamically linked to the operation: the challenge stores a
// SHA-256 digest of (user, operation, amount, currency, beneficiary), and the
// SMS shows the amount and beneficiary to the payer. On execution the digest is
// recomputed from the request actually received; if the amount or beneficiary
// changed, the challenge is rejected and destroyed. A challenge is valid for
// 5 minutes and can be used once. Successful authentications are recorded in
// sca_proofs for non-repudiation.

var (
	ErrSCAChallengeExpired = errors.New("authentication request expired or already used")
	ErrSCAMismatch         = errors.New("operation details differ from the authenticated ones")
	ErrSCAPINNotSet        = errors.New("a PIN is required to confirm payments")
	ErrSCAInvalidPayload   = errors.New("invalid or incomplete operation details")
	ErrSCAUnknownOperation = errors.New("unknown operation")
)

const (
	scaChallengeTTL   = 5 * time.Minute
	scaMaxFailures    = 5
	scaFailureWindow  = 15 * time.Minute
	scaMaxSendsPerHr  = 20
	scaKeyPrefix      = "sca:"
	scaMaxDisplayChar = 40
)

// scaOperation describes how to read the amount, currency and beneficiary of
// one endpoint's JSON body. The first non-empty field of each list is used for
// amount and currency; every non-empty beneficiary field is bound.
type scaOperation struct {
	Label             string // shown in the SMS (ASCII to stay in one GSM-7 segment)
	AmountFields      []string
	CurrencyFields    []string
	BeneficiaryFields []string
	NoAmount          bool
	// NoBeneficiary marks a security action on the customer's own account
	// (key export, PIN change…): the operation itself is bound, plus any
	// BeneficiaryFields present (e.g. the key index), never secret values.
	NoBeneficiary bool
}

var scaOperations = map[string]scaOperation{
	"transfer.internal": {Label: "virement", AmountFields: []string{"amount"}, CurrencyFields: []string{"currency"},
		BeneficiaryFields: []string{"receiver_phone"}},
	"wallet.withdraw": {Label: "retrait mobile money", AmountFields: []string{"amount"}, CurrencyFields: []string{"currency"},
		BeneficiaryFields: []string{"phone", "operator"}},
	"momo.withdrawal": {Label: "retrait mobile money", AmountFields: []string{"amount"}, CurrencyFields: []string{"currency"},
		BeneficiaryFields: []string{"recipient_phone", "provider"}},
	"withdrawal": {Label: "retrait", AmountFields: []string{"source_amount"}, CurrencyFields: []string{"source_currency"},
		BeneficiaryFields: []string{"beneficiary_id", "phone_number", "account_number", "iban", "operator", "bank_name", "bank_code", "destination_currency"}},
	"crypto.send": {Label: "envoi", AmountFields: []string{"amount"}, CurrencyFields: []string{"token"},
		BeneficiaryFields: []string{"receiver_phone", "recipient_address"}},
	"crypto.withdraw": {Label: "retrait", AmountFields: []string{"amount"}, CurrencyFields: []string{"token"},
		BeneficiaryFields: []string{"payout_mobile", "payout_network"}},
	"wallet.crypto_transfer": {Label: "envoi", AmountFields: []string{"amount"}, CurrencyFields: []string{"currency"},
		BeneficiaryFields: []string{"to_address", "network"}},
	"beneficiary.save": {Label: "ajout du beneficiaire", NoAmount: true,
		BeneficiaryFields: []string{"label", "phone_number", "account_number", "iban", "operator", "bank_name"}},

	// Actions à risque sur le compte du client (art. 85, « toute action
	// susceptible de comporter un risque de fraude »). Les valeurs secrètes du
	// corps (PIN, code TOTP) ne sont jamais liées ni affichées.
	"keys.export_seed":       {Label: "l'export de votre phrase secrete", NoAmount: true, NoBeneficiary: true},
	"keys.export_key":        {Label: "l'export d'une cle privee", NoAmount: true, NoBeneficiary: true, BeneficiaryFields: []string{"index"}},
	"security.pin_change":    {Label: "le changement de votre code PIN", NoAmount: true, NoBeneficiary: true},
	"security.2fa_disable":   {Label: "la desactivation de la double authentification", NoAmount: true, NoBeneficiary: true},
	"security.biometrics_on": {Label: "l'activation de la connexion biometrique", NoAmount: true, NoBeneficiary: true},
}

// SCASubject is the canonical, bound view of one operation.
type SCASubject struct {
	Operation   string `json:"operation"`
	Amount      string `json:"amount,omitempty"`      // canonical (exact rational) form, used for hashing
	AmountText  string `json:"amount_text,omitempty"` // as sent, for display
	Currency    string `json:"currency,omitempty"`
	Beneficiary string `json:"beneficiary"` // canonical "field=value;…", used for hashing
	Display     string `json:"display"`     // human summary of the beneficiary
}

// SCAChallenge is returned to the client (never contains the code).
type SCAChallenge struct {
	ChallengeID string    `json:"challenge_id"`
	ExpiresAt   time.Time `json:"expires_at"`
	Operation   string    `json:"operation"`
	Label       string    `json:"label"`
	Amount      string    `json:"amount,omitempty"`
	Currency    string    `json:"currency,omitempty"`
	Beneficiary string    `json:"beneficiary"`
	Channel     string    `json:"channel"`
	MaskedPhone string    `json:"masked_phone"`
}

// SCAProof is the non-repudiation record of a successful authentication.
type SCAProof struct {
	ChallengeID  uuid.UUID
	UserID       uuid.UUID
	Operation    string
	Amount       string
	Currency     string
	Beneficiary  string
	PayloadHash  string
	Factors      []string
	SessionID    string
	IP           string
	UserAgent    string
	ChallengedAt time.Time
	VerifiedAt   time.Time
}

// SCARequestMeta describes the HTTP request for logging and proofs.
type SCARequestMeta struct {
	SessionID string
	IP        string
	UserAgent string
}

type storedChallenge struct {
	UserID      string    `json:"u"`
	Operation   string    `json:"o"`
	PayloadHash string    `json:"h"`
	CodeMAC     string    `json:"c"`
	CreatedAt   time.Time `json:"t"`
}

// ─── Dependencies (interfaces so the flow is unit-testable) ──────────────────

type scaStore interface {
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
	Get(ctx context.Context, key string) ([]byte, error) // errSCAStoreMiss when absent
	Del(ctx context.Context, key string) (int64, error)
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
	Count(ctx context.Context, key string) (int64, error)
}

var errSCAStoreMiss = errors.New("sca: key not found")

type scaUserLookup interface {
	SCAUser(ctx context.Context, userID uuid.UUID) (phone string, pinHash *string, err error)
}

type scaSMSSender interface {
	Send(ctx context.Context, recipient, message, tag string) error
}

type scaProofRecorder interface {
	RecordSCAProof(ctx context.Context, p SCAProof, resultStatus int) error
}

// SCAService implements the challenge / verification flow.
type SCAService struct {
	store   scaStore
	users   scaUserLookup
	sms     scaSMSSender
	proofs  scaProofRecorder
	macKey  []byte
	appName string
	logger  *zap.Logger
	now     func() time.Time
	newCode func() (string, error)
}

// NewSCAService wires the production dependencies (Redis, PostgreSQL, SMS).
// Pass a nil interface (not a typed nil pointer) when SMS is not configured.
func NewSCAService(pool *pgxpool.Pool, rdb *redis.Client, smsSender scaSMSSender, macKey, appName string, logger *zap.Logger) *SCAService {
	pg := &pgSCA{pool: pool}
	return &SCAService{
		store: &redisSCAStore{rdb: rdb}, users: pg, sms: smsSender, proofs: pg,
		macKey: []byte(macKey), appName: appName, logger: logger,
		now: time.Now, newCode: secureOTP,
	}
}

// Describe extracts the bound subject of an operation from its JSON body.
func (s *SCAService) Describe(operation string, body []byte) (SCASubject, error) {
	spec, ok := scaOperations[operation]
	if !ok {
		return SCASubject{}, ErrSCAUnknownOperation
	}
	var fields map[string]any
	if spec.NoBeneficiary && len(bytes.TrimSpace(body)) == 0 {
		fields = map[string]any{} // e.g. activation of biometrics: no body
	} else {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&fields); err != nil || fields == nil {
			return SCASubject{}, ErrSCAInvalidPayload
		}
	}

	subj := SCASubject{Operation: operation}
	if !spec.NoAmount {
		raw := firstField(fields, spec.AmountFields)
		amount, ok := canonicalAmount(raw)
		if !ok {
			return SCASubject{}, ErrSCAInvalidPayload
		}
		subj.Amount = amount
		subj.AmountText = strings.TrimSpace(raw)
		subj.Currency = strings.ToUpper(strings.TrimSpace(firstField(fields, spec.CurrencyFields)))
	}

	var parts, display []string
	for _, f := range spec.BeneficiaryFields {
		v := normalizeBeneficiaryValue(scalarString(fields[f]))
		if v == "" {
			continue
		}
		parts = append(parts, f+"="+v)
		display = append(display, v)
	}
	if len(parts) == 0 {
		if !spec.NoBeneficiary {
			return SCASubject{}, ErrSCAInvalidPayload
		}
		parts = []string{"account=self"} // the action targets the customer's own account
	}
	sort.Strings(parts) // field order in the JSON body must not matter
	subj.Beneficiary = strings.Join(parts, ";")
	subj.Display = truncate(strings.Join(display, " / "), scaMaxDisplayChar)
	if spec.NoBeneficiary {
		subj.Display = "" // action on the customer's own account: no beneficiary to show
	}
	return subj, nil
}

// PayloadHash is the dynamic-linking digest of a subject for one user.
func PayloadHash(userID uuid.UUID, s SCASubject) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		userID.String(), s.Operation, s.Amount, s.Currency, s.Beneficiary,
	}, "\n")))
	return hex.EncodeToString(sum[:])
}

// Begin creates a challenge and sends the linked one-time code by SMS.
func (s *SCAService) Begin(ctx context.Context, userID uuid.UUID, subj SCASubject) (*SCAChallenge, error) {
	if n, err := s.store.Count(ctx, failKey(userID)); err == nil && n >= scaMaxFailures {
		return nil, ErrTooManyAttempts
	}
	phone, pinHash, err := s.users.SCAUser(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	if pinHash == nil || *pinHash == "" {
		return nil, ErrSCAPINNotSet
	}
	if s.sms == nil {
		s.logger.Error("SCA: SMS client not configured — payments cannot be confirmed")
		return nil, ErrSMSDelivery
	}
	if n, err := s.store.Incr(ctx, scaKeyPrefix+"send:"+userID.String(), time.Hour); err != nil {
		return nil, fmt.Errorf("sca store: %w", err)
	} else if n > scaMaxSendsPerHr {
		return nil, ErrTooManyAttempts
	}

	code, err := s.newCode()
	if err != nil {
		return nil, err
	}
	id := uuid.New()
	now := s.now()
	st := storedChallenge{
		UserID: userID.String(), Operation: subj.Operation,
		PayloadHash: PayloadHash(userID, subj), CodeMAC: s.codeMAC(id, code), CreatedAt: now,
	}
	raw, _ := json.Marshal(st)
	if err := s.store.Set(ctx, challengeKey(id), raw, scaChallengeTTL); err != nil {
		return nil, fmt.Errorf("sca store: %w", err)
	}

	spec := scaOperations[subj.Operation]
	if err := s.sms.Send(ctx, phone, s.smsText(spec, subj, code), "sca"); err != nil {
		_, _ = s.store.Del(ctx, challengeKey(id))
		s.logger.Error("SCA: SMS send failed", zap.String("phone", redact.Phone(phone)), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", ErrSMSDelivery, err)
	}

	return &SCAChallenge{
		ChallengeID: id.String(), ExpiresAt: now.Add(scaChallengeTTL),
		Operation: subj.Operation, Label: spec.Label,
		Amount: subj.AmountText, Currency: subj.Currency, Beneficiary: subj.Display,
		Channel: "sms", MaskedPhone: redact.Phone(phone),
	}, nil
}

// Verify checks the PIN, the code and the dynamic link, and consumes the challenge.
func (s *SCAService) Verify(ctx context.Context, userID uuid.UUID, subj SCASubject, challengeID, pin, code string, meta SCARequestMeta) (*SCAProof, error) {
	if n, err := s.store.Count(ctx, failKey(userID)); err == nil && n >= scaMaxFailures {
		return nil, ErrTooManyAttempts
	}
	id, err := uuid.Parse(strings.TrimSpace(challengeID))
	if err != nil {
		return nil, ErrSCAChallengeExpired
	}
	raw, err := s.store.Get(ctx, challengeKey(id))
	if err != nil {
		return nil, ErrSCAChallengeExpired
	}
	var st storedChallenge
	if json.Unmarshal(raw, &st) != nil || st.UserID != userID.String() {
		return nil, ErrSCAChallengeExpired
	}

	// Dynamic linking: the request must match what the payer approved.
	if st.Operation != subj.Operation ||
		subtle.ConstantTimeCompare([]byte(st.PayloadHash), []byte(PayloadHash(userID, subj))) != 1 {
		_, _ = s.store.Del(ctx, challengeKey(id))
		s.logger.Warn("SCA: operation altered after authentication request",
			zap.String("user_id", userID.String()), zap.String("operation", subj.Operation))
		return nil, ErrSCAMismatch
	}

	_, pinHash, err := s.users.SCAUser(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	if pinHash == nil || *pinHash == "" {
		return nil, ErrSCAPINNotSet
	}
	pinOK := pin != "" && hash.CheckPIN(*pinHash, pin)
	codeOK := hmac.Equal([]byte(st.CodeMAC), []byte(s.codeMAC(id, strings.TrimSpace(code))))
	if !pinOK || !codeOK {
		if n, ferr := s.store.Incr(ctx, failKey(userID), scaFailureWindow); ferr == nil && n >= scaMaxFailures {
			_, _ = s.store.Del(ctx, challengeKey(id))
			return nil, ErrTooManyAttempts
		}
		if !pinOK {
			return nil, ErrInvalidPIN
		}
		return nil, ErrInvalidOTP
	}

	// Single use: only the request that actually deletes the key proceeds.
	if n, err := s.store.Del(ctx, challengeKey(id)); err != nil || n != 1 {
		return nil, ErrSCAChallengeExpired
	}
	_, _ = s.store.Del(ctx, failKey(userID))

	return &SCAProof{
		ChallengeID: id, UserID: userID, Operation: subj.Operation,
		Amount: subj.AmountText, Currency: subj.Currency, Beneficiary: subj.Beneficiary,
		PayloadHash: st.PayloadHash, Factors: []string{"pin", "sms_otp"},
		SessionID: meta.SessionID, IP: meta.IP, UserAgent: truncate(meta.UserAgent, 255),
		ChallengedAt: st.CreatedAt, VerifiedAt: s.now(),
	}, nil
}

// Record stores the proof with the HTTP status of the executed operation.
func (s *SCAService) Record(ctx context.Context, p *SCAProof, resultStatus int) {
	if p == nil || s.proofs == nil {
		return
	}
	if err := s.proofs.RecordSCAProof(ctx, *p, resultStatus); err != nil {
		s.logger.Error("SCA: proof not recorded", zap.String("challenge_id", p.ChallengeID.String()), zap.Error(err))
	}
}

func (s *SCAService) codeMAC(id uuid.UUID, code string) string {
	m := hmac.New(sha256.New, s.macKey)
	m.Write([]byte(id.String() + ":" + code))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *SCAService) smsText(spec scaOperation, subj SCASubject, code string) string {
	app := s.appName
	if app == "" {
		app = "DigitalCapFX"
	}
	what := spec.Label
	if !spec.NoAmount {
		what = fmt.Sprintf("%s de %s %s", spec.Label, formatAmount(subj.AmountText), subj.Currency)
	}
	if spec.NoBeneficiary {
		return fmt.Sprintf("%s: code %s pour confirmer %s. Si ce n'est pas vous, ne le saisissez pas. Valable 5 min.",
			app, code, what)
	}
	return fmt.Sprintf("%s: code %s pour confirmer %s vers %s. Valable 5 min. Ne le communiquez a personne.",
		app, code, what, subj.Display)
}

func challengeKey(id uuid.UUID) string { return scaKeyPrefix + "ch:" + id.String() }
func failKey(u uuid.UUID) string       { return scaKeyPrefix + "fail:" + u.String() }

// ─── Helpers ──────────────────────────────────────────────────────────────────

func firstField(fields map[string]any, names []string) string {
	for _, n := range names {
		if v := scalarString(fields[n]); strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func scalarString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

// canonicalAmount returns an exact, notation-independent form of a positive
// amount ("50", "50.0" and "5e1" are the same amount).
func canonicalAmount(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok || r.Sign() <= 0 {
		return "", false
	}
	return r.RatString(), true
}

func normalizeBeneficiaryValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	// Phone numbers and account identifiers are often typed with spaces.
	compact := strings.Join(strings.Fields(v), "")
	if strings.Trim(compact, "+0123456789") == "" {
		return compact
	}
	return strings.Join(strings.Fields(v), " ")
}

// formatAmount groups the integer part by thousands: "25000" -> "25 000".
func formatAmount(a string) string {
	intPart, frac, hasFrac := strings.Cut(a, ".")
	neg := strings.HasPrefix(intPart, "-")
	intPart = strings.TrimPrefix(intPart, "-")
	if strings.Trim(intPart, "0123456789") != "" {
		return a
	}
	var b strings.Builder
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(c)
	}
	out := b.String()
	if neg {
		out = "-" + out
	}
	if hasFrac {
		out += "," + frac
	}
	return out
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// ─── Production implementations ───────────────────────────────────────────────

type redisSCAStore struct{ rdb *redis.Client }

func (r *redisSCAStore) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return r.rdb.Set(ctx, key, val, ttl).Err()
}

func (r *redisSCAStore) Get(ctx context.Context, key string) ([]byte, error) {
	b, err := r.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, errSCAStoreMiss
	}
	return b, err
}

func (r *redisSCAStore) Del(ctx context.Context, key string) (int64, error) {
	return r.rdb.Del(ctx, key).Result()
}

func (r *redisSCAStore) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	n, err := r.rdb.Incr(ctx, key).Result()
	if err == nil && n == 1 {
		_ = r.rdb.Expire(ctx, key, ttl).Err()
	}
	return n, err
}

func (r *redisSCAStore) Count(ctx context.Context, key string) (int64, error) {
	n, err := r.rdb.Get(ctx, key).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return n, err
}

type pgSCA struct{ pool *pgxpool.Pool }

func (p *pgSCA) SCAUser(ctx context.Context, userID uuid.UUID) (string, *string, error) {
	u, err := db.New(p.pool).GetUserByID(ctx, userID)
	if err != nil {
		return "", nil, err
	}
	return u.PhoneNumber, u.PinHash, nil
}

func (p *pgSCA) RecordSCAProof(ctx context.Context, pr SCAProof, resultStatus int) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO sca_proofs (challenge_id, user_id, operation, amount, currency, beneficiary,
			payload_hash, factors, session_id, ip_address, user_agent, challenged_at, verified_at, result_status)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		ON CONFLICT (challenge_id) DO NOTHING`,
		pr.ChallengeID, pr.UserID, pr.Operation, pr.Amount, pr.Currency, pr.Beneficiary,
		pr.PayloadHash, pr.Factors, nullable(pr.SessionID), nullable(pr.IP), nullable(pr.UserAgent),
		pr.ChallengedAt, pr.VerifiedAt, resultStatus)
	return err
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
