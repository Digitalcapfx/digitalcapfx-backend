-- Les entrées d'audit des traitements MoMo (confirmation ou rejet d'un dépôt,
-- paiement ou rejet d'un retrait) avaient pour resource_id l'ID du dépôt ou du
-- retrait. On les rattache au client : resource_id devient l'ID utilisateur,
-- et l'ID du dépôt ou du retrait passe dans details (deposit_id, withdrawal_id).
-- Les entrées momo.account_* (comptes MoMo de la plateforme) ne changent pas.
UPDATE admin_audit_logs l
SET details = CASE WHEN jsonb_typeof(l.details) = 'object' THEN l.details ELSE '{}'::jsonb END
              || jsonb_build_object('deposit_id', l.resource_id, 'user_id', d.user_id::text),
    resource_id = d.user_id::text
FROM manual_deposits d
WHERE l.resource = 'momo'
  AND l.action IN ('momo.deposit_confirm', 'momo.deposit_reject')
  AND l.resource_id = d.id::text;

UPDATE admin_audit_logs l
SET details = CASE WHEN jsonb_typeof(l.details) = 'object' THEN l.details ELSE '{}'::jsonb END
              || jsonb_build_object('withdrawal_id', l.resource_id, 'user_id', w.user_id::text),
    resource_id = w.user_id::text
FROM manual_withdrawals w
WHERE l.resource = 'momo'
  AND l.action IN ('momo.withdrawal_complete', 'momo.withdrawal_reject')
  AND l.resource_id = w.id::text;
