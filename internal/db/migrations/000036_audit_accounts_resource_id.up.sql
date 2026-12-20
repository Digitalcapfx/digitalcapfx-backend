-- Les entrées d'audit "accounts" (solde, coordonnées bancaires, statut d'un
-- compte en devise) avaient pour resource_id l'ID du compte en devise. On les
-- rattache au client, comme les entrées "user" et "kyc" : resource_id devient
-- l'ID utilisateur, et l'ID du compte passe dans details.account_id.
UPDATE admin_audit_logs
SET details     = details || jsonb_build_object('account_id', resource_id),
    resource_id = details->>'user_id'
WHERE resource = 'accounts'
  AND details ? 'user_id'
  AND NOT details ? 'account_id';
