package services

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// These tests run against a real PostgreSQL when TEST_DATABASE_URL is set
// (skipped otherwise). The service commits its own transaction, so each test
// creates its own customer and deletes it afterwards.

func newAdminAccountTestFixture(t *testing.T) (context.Context, *pgxpool.Pool, *AdminAccountService, uuid.UUID, uuid.UUID) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone_number, first_name, last_name, kyc_status, is_active)
		VALUES ($1, $2, 'Test', 'Audit', 'approved', true)`, userID, "+225098"+userID.String()[:7]); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	var accID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (user_id, currency, balance, available_balance, account_number, status)
		VALUES ($1, 'XOF', 1000, 1000, $2, 'active') RETURNING id`, userID, "A"+userID.String()[:12]).Scan(&accID); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM admin_audit_logs WHERE resource_id = $1`, userID.String())
		_, _ = pool.Exec(ctx, `DELETE FROM notifications WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM manual_deposits WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM manual_withdrawals WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM transactions WHERE account_id = $1`, accID)
		_, _ = pool.Exec(ctx, `DELETE FROM accounts WHERE id = $1`, accID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})

	notif := NewNotificationService(pool, nil, nil, "", zap.NewNop())
	return ctx, pool, NewAdminAccountService(pool, notif, zap.NewNop()), userID, accID
}

func TestSetOrAdjustBalance_AuditsAgainstTheCustomer(t *testing.T) {
	ctx, pool, svc, userID, accID := newAdminAccountTestFixture(t)
	owner := StaffPermissionSet{StaffName: "Owner", StaffEmail: "owner@example.com"}

	res, err := svc.SetOrAdjustBalance(ctx, owner, userID, "xof", BalanceChangeInput{Mode: "adjust", Amount: 500, Reason: "goodwill"}, "127.0.0.1")
	if err != nil {
		t.Fatalf("adjust: %v", err)
	}
	if res.PreviousBalance != 1000 || res.NewBalance != 1500 {
		t.Fatalf("balances = %v -> %v, want 1000 -> 1500", res.PreviousBalance, res.NewBalance)
	}

	var (
		action string
		raw    []byte
	)
	err = pool.QueryRow(ctx, `SELECT action, details FROM admin_audit_logs
		WHERE resource = 'accounts' AND resource_id = $1`, userID.String()).Scan(&action, &raw)
	if err != nil {
		t.Fatalf("audit entry filed under the customer's id: %v", err)
	}
	var details map[string]any
	if err := json.Unmarshal(raw, &details); err != nil {
		t.Fatal(err)
	}
	if action != "account.balance" || details["account_id"] != accID.String() || details["user_id"] != userID.String() ||
		details["delta"] != 500.0 || details["reason"] != "goodwill" || details["reference"] != res.Reference {
		t.Fatalf("unexpected audit entry: %s %v", action, details)
	}

	var ledger int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transactions WHERE account_id = $1 AND reference = $2`, accID, res.Reference).Scan(&ledger); err != nil || ledger != 1 {
		t.Fatalf("ledger entries = %d (%v), want 1", ledger, err)
	}
}

func TestSetOrAdjustBalance_NothingChangesWhenTheAuditCannotBeWritten(t *testing.T) {
	ctx, pool, svc, userID, accID := newAdminAccountTestFixture(t)
	// A staff id with no admin_staff row breaks the audit insert's foreign key.
	ghost := StaffPermissionSet{StaffID: uuid.NewString(), StaffName: "Ghost", StaffEmail: "ghost@example.com"}

	if _, err := svc.SetOrAdjustBalance(ctx, ghost, userID, "XOF", BalanceChangeInput{Mode: "set", Amount: 9999, Reason: "test"}, "127.0.0.1"); err == nil {
		t.Fatal("expected an error when the audit entry cannot be written")
	}

	var balance float64
	if err := pool.QueryRow(ctx, `SELECT balance::float8 FROM accounts WHERE id = $1`, accID).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if balance != 1000 {
		t.Fatalf("balance = %v, want 1000 (the change must roll back)", balance)
	}
	var ledger int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transactions WHERE account_id = $1`, accID).Scan(&ledger); err != nil || ledger != 0 {
		t.Fatalf("ledger entries = %d (%v), want 0", ledger, err)
	}
}
