package services

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Real-PostgreSQL tests (TEST_DATABASE_URL); they reuse the customer fixture
// from admin_account_audit_test.go.

func TestConfirmDeposit_AuditsAgainstTheCustomer(t *testing.T) {
	ctx, pool, _, userID, accID := newAdminAccountTestFixture(t)
	svc := NewManualMomoService(pool, NewNotificationService(pool, nil, nil, "", zap.NewNop()), nil, "", "", zap.NewNop())

	var depID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO manual_deposits (user_id, account_id, provider, currency, claimed_amount)
		VALUES ($1, $2, 'wave', 'XOF', 1000) RETURNING id`, userID, accID).Scan(&depID); err != nil {
		t.Fatalf("insert deposit: %v", err)
	}

	owner := AuditActor{Set: StaffPermissionSet{StaffName: "Owner", StaffEmail: "owner@example.com"}, IP: "127.0.0.1"}
	if _, err := svc.ConfirmDeposit(ctx, depID, uuid.Nil, 950, "", owner); err != nil {
		t.Fatalf("confirm: %v", err)
	}

	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT details FROM admin_audit_logs
		WHERE resource = 'momo' AND action = 'momo.deposit_confirm' AND resource_id = $1`, userID.String()).Scan(&raw); err != nil {
		t.Fatalf("audit entry filed under the customer's id: %v", err)
	}
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	if d["deposit_id"] != depID.String() || d["user_id"] != userID.String() || d["credited"] != 950.0 || d["charge"] != 50.0 {
		t.Fatalf("unexpected audit details: %v", d)
	}
}

func TestMomoWithdrawalReview_NothingChangesWhenTheAuditCannotBeWritten(t *testing.T) {
	ctx, pool, _, userID, accID := newAdminAccountTestFixture(t)
	svc := NewManualMomoService(pool, NewNotificationService(pool, nil, nil, "", zap.NewNop()), nil, "", "", zap.NewNop())
	// A staff id with no admin_staff row breaks the audit insert's foreign key.
	ghost := AuditActor{Set: StaffPermissionSet{StaffID: uuid.NewString(), StaffName: "Ghost", StaffEmail: "ghost@example.com"}}

	var wdID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO manual_withdrawals (user_id, account_id, provider, currency, amount, recipient_phone)
		VALUES ($1, $2, 'wave', 'XOF', 300, '+2250700000000') RETURNING id`, userID, accID).Scan(&wdID); err != nil {
		t.Fatalf("insert withdrawal: %v", err)
	}

	if _, err := svc.RejectWithdrawal(ctx, wdID, uuid.Nil, "", ghost); err == nil {
		t.Fatal("reject: expected an error when the audit entry cannot be written")
	}
	if _, err := svc.CompleteWithdrawal(ctx, wdID, uuid.Nil, 10, "", ghost); err == nil {
		t.Fatal("complete: expected an error when the audit entry cannot be written")
	}

	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM manual_withdrawals WHERE id = $1`, wdID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	var balance float64
	if err := pool.QueryRow(ctx, `SELECT balance::float8 FROM accounts WHERE id = $1`, accID).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || balance != 1000 {
		t.Fatalf("status = %q, balance = %v; want pending and 1000 (no refund without an audit entry)", status, balance)
	}
}
