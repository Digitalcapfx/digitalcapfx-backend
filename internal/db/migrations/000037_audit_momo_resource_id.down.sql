-- Remet l'ID du dépôt ou du retrait dans resource_id.
UPDATE admin_audit_logs
SET resource_id = details->>'deposit_id',
    details     = details - 'deposit_id' - 'user_id'
WHERE resource = 'momo'
  AND action IN ('momo.deposit_confirm', 'momo.deposit_reject')
  AND details ? 'deposit_id';

UPDATE admin_audit_logs
SET resource_id = details->>'withdrawal_id',
    details     = details - 'withdrawal_id' - 'user_id'
WHERE resource = 'momo'
  AND action IN ('momo.withdrawal_complete', 'momo.withdrawal_reject')
  AND details ? 'withdrawal_id';
