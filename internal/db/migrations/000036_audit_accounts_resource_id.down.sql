-- Remet l'ID du compte en devise dans resource_id.
UPDATE admin_audit_logs
SET resource_id = details->>'account_id',
    details     = details - 'account_id'
WHERE resource = 'accounts'
  AND details ? 'account_id';
