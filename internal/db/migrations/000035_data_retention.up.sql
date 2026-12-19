-- Conservation des données (BCEAO, Loi uniforme LBC/FT/FP, OHADA art. 24).
--
-- 1. OTP : la colonne "code" stocke désormais une empreinte HMAC-SHA256
--    ("h1:" + 64 caractères hexadécimaux) et non plus le code en clair.
--    Les codes en clair existants (durée de vie de 10 minutes) sont supprimés.
ALTER TABLE otps       ALTER COLUMN code TYPE VARCHAR(80);
ALTER TABLE email_otps ALTER COLUMN code TYPE VARCHAR(80);
DELETE FROM otps       WHERE code NOT LIKE 'h1:%';
DELETE FROM email_otps WHERE code NOT LIKE 'h1:%';

-- 2. Point de départ légal de la conservation des données d'identification :
--    10 ans à compter de la clôture du compte ou de la cessation de la relation.
--    Renseigné par la Conformité lors de la fin de relation (une désactivation
--    temporaire ne la renseigne pas).
ALTER TABLE users ADD COLUMN IF NOT EXISTS relation_closed_at TIMESTAMPTZ;
COMMENT ON COLUMN users.relation_closed_at IS
  'Date de cloture du compte / fin de relation : point de depart des 10 ans de conservation (LBC/FT).';

-- 3. Données arrivées à échéance (lecture seule). Aucune suppression automatique :
--    la Conformité valide chaque purge, qui fait l'objet d'un PV.
CREATE OR REPLACE VIEW v_retention_due AS
SELECT 'identification_client'::text AS categorie,
       u.id::text                      AS reference,
       u.relation_closed_at             AS point_de_depart,
       u.relation_closed_at + INTERVAL '10 years' AS echeance
FROM users u
WHERE u.relation_closed_at IS NOT NULL
  AND u.relation_closed_at + INTERVAL '10 years' <= now()
UNION ALL
SELECT 'operation', t.id::text, t.created_at, t.created_at + INTERVAL '10 years'
FROM transactions t
WHERE t.created_at + INTERVAL '10 years' <= now()
UNION ALL
SELECT 'operation_crypto', c.id::text, c.created_at, c.created_at + INTERVAL '10 years'
FROM crypto_transactions c
WHERE c.created_at + INTERVAL '10 years' <= now()
UNION ALL
SELECT 'retrait', w.id::text, w.created_at, w.created_at + INTERVAL '10 years'
FROM fiat_withdrawals w
WHERE w.created_at + INTERVAL '10 years' <= now()
UNION ALL
SELECT 'preuve_authentification', p.challenge_id::text, p.verified_at, p.verified_at + INTERVAL '10 years'
FROM sca_proofs p
WHERE p.verified_at + INTERVAL '10 years' <= now();

COMMENT ON VIEW v_retention_due IS
  'Donnees dont le delai legal de conservation (10 ans) est echu. Purge uniquement apres validation de la Conformite (PV).';
