package services

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	db "github.com/rachfinance/digitalfx/internal/db/sqlc"
)

// While the crypto services are disabled (CRYPTO_ENABLED=false), notifications
// about them are hidden from customers: never deleted (they remain part of the
// history), only filtered out of the list and of the counters.
const cryptoNotificationFilter = `
  AND NOT (type IN ('crypto_sent', 'crypto_received', 'swap_submitted', 'swap_settled')
           OR title ILIKE ANY (ARRAY['%crypto%','%stablecoin%','%usdc%','%usdt%','%blockchain%'])
           OR body  ILIKE ANY (ARRAY['%crypto%','%stablecoin%','%usdc%','%usdt%','%blockchain%']))`

func (s *NotificationService) listVisible(ctx context.Context, userID uuid.UUID, unreadOnly bool, limit, offset int32) ([]db.Notification, int64, int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, type, title, body, is_read, metadata, created_at
		FROM notifications
		WHERE user_id = $1 AND ($2::boolean = false OR is_read = false)`+cryptoNotificationFilter+`
		ORDER BY created_at DESC
		LIMIT $3 OFFSET $4`, userID, unreadOnly, limit, offset)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("list notifications: %w", err)
	}
	defer rows.Close()
	items := []db.Notification{}
	for rows.Next() {
		var n db.Notification
		if err := rows.Scan(&n.ID, &n.UserID, &n.Type, &n.Title, &n.Body, &n.IsRead, &n.Metadata, &n.CreatedAt); err != nil {
			return nil, 0, 0, err
		}
		items = append(items, n)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	var total int64
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM notifications
		WHERE user_id = $1 AND ($2::boolean = false OR is_read = false)`+cryptoNotificationFilter, userID, unreadOnly).Scan(&total)
	unread, _ := s.unreadVisible(ctx, userID)
	return items, total, unread, nil
}

func (s *NotificationService) unreadVisible(ctx context.Context, userID uuid.UUID) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM notifications
		WHERE user_id = $1 AND is_read = false`+cryptoNotificationFilter, userID).Scan(&n)
	return n, err
}
