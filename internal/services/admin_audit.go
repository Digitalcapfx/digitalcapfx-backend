package services

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	db "github.com/rachfinance/digitalfx/internal/db/sqlc"
)

// AuditActor identifies who performed an admin action and from where. Services
// that audit inside their own transaction take one from the handler.
type AuditActor struct {
	Set StaffPermissionSet
	IP  string
}

// writeAdminAudit writes an admin audit-log entry with q, which is normally
// bound to the caller's transaction: the change and its audit entry are then
// committed together or not at all. Unlike StaffService.LogAction it returns
// the error, so the caller can roll back.
//
// The owner has no admin_staff row, so staff_id is stored NULL while
// staff_name/staff_email still identify the actor.
func writeAdminAudit(ctx context.Context, q *db.Queries, actor AuditActor, action, resource, resourceID string, details map[string]any) error {
	raw, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("encode audit details: %w", err)
	}
	var staffID *uuid.UUID
	if id, perr := uuid.Parse(actor.Set.StaffID); perr == nil && id != uuid.Nil {
		staffID = &id
	}
	if _, err := q.CreateAdminAuditLog(ctx, db.CreateAdminAuditLogParams{
		StaffID:    staffID,
		StaffName:  actor.Set.StaffName,
		StaffEmail: actor.Set.StaffEmail,
		Action:     action,
		Resource:   resource,
		ResourceID: ptrString(resourceID),
		Details:    raw,
		IPAddress:  ptrString(actor.IP),
	}); err != nil {
		return fmt.Errorf("write audit log %s: %w", action, err)
	}
	return nil
}
