package services

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/rachfinance/digitalfx/internal/db/sqlc"
)

func TestAccountIsActive(t *testing.T) {
	if !accountIsActive("active") {
		t.Error("'active' must allow money movement")
	}
	for _, s := range []string{"inactive", "frozen", "closed", "", "ACTIVE"} {
		if accountIsActive(s) {
			t.Errorf("%q must block money movement", s)
		}
	}
}

// TestDebitAccount_DisabledAccountIsNeverDebited runs against a real
// PostgreSQL when TEST_DATABASE_URL is set (skipped otherwise). Everything
// happens inside a transaction that is rolled back.
func TestDebitAccount_DisabledAccountIsNeverDebited(t *testing.T) {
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
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	userID := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO users (id, phone_number, first_name, last_name, kyc_status, is_active)
		VALUES ($1, $2, 'Test', 'Status', 'approved', true)`, userID, "+225099"+userID.String()[:7]); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	var accID uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO accounts (user_id, currency, balance, available_balance, account_number, status)
		VALUES ($1, 'XOF', 1000, 1000, $2, 'inactive') RETURNING id`, userID, "T"+userID.String()[:12]).Scan(&accID); err != nil {
		t.Fatalf("insert account: %v", err)
	}

	q := db.New(tx)
	amt, _ := numericFromFloat(100)

	_, err = q.DebitAccount(ctx, db.DebitAccountParams{ID: accID, Balance: amt})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("debit of a disabled account must match no row, got %v", err)
	}
	if got := debitRefusal(ctx, q, accID, ErrInsufficientFunds); !errors.Is(got, ErrAccountDisabled) {
		t.Fatalf("refusal reason = %v, want ErrAccountDisabled", got)
	}

	if _, err := tx.Exec(ctx, `UPDATE accounts SET status = 'active' WHERE id = $1`, accID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DebitAccount(ctx, db.DebitAccountParams{ID: accID, Balance: amt}); err != nil {
		t.Fatalf("debit of an active account must succeed: %v", err)
	}
	big, _ := numericFromFloat(1e9)
	_, err = q.DebitAccount(ctx, db.DebitAccountParams{ID: accID, Balance: big})
	if got := debitRefusal(ctx, q, accID, ErrInsufficientFunds); !errors.Is(err, pgx.ErrNoRows) || !errors.Is(got, ErrInsufficientFunds) {
		t.Fatalf("overdraft on an active account must be reported as insufficient funds, got %v / %v", err, got)
	}
}
