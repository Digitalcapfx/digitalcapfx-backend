DROP VIEW IF EXISTS v_retention_due;
ALTER TABLE users DROP COLUMN IF EXISTS relation_closed_at;
-- Les empreintes ne peuvent pas redevenir des codes : on vide les OTP en cours.
DELETE FROM otps;
DELETE FROM email_otps;
ALTER TABLE otps       ALTER COLUMN code TYPE VARCHAR(10);
ALTER TABLE email_otps ALTER COLUMN code TYPE VARCHAR(10);
