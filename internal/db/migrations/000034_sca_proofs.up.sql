-- Non-repudiation record of strong customer authentication (BCEAO Instruction
-- n°001-01-2024, art. 83 and 85). One row per successfully authenticated
-- operation: what the payer approved (amount, currency, beneficiary, digest of
-- the dynamic link), the factors used, when and from where, and the HTTP status
-- of the operation that followed. Retention: 10 years from the operation date.

CREATE TABLE IF NOT EXISTS sca_proofs (
    challenge_id   UUID         PRIMARY KEY,
    user_id        UUID         NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    operation      VARCHAR(50)  NOT NULL,
    amount         VARCHAR(64),
    currency       VARCHAR(16),
    beneficiary    TEXT         NOT NULL,
    payload_hash   CHAR(64)     NOT NULL,
    factors        TEXT[]       NOT NULL,
    session_id     VARCHAR(100),
    ip_address     VARCHAR(45),
    user_agent     VARCHAR(255),
    challenged_at  TIMESTAMPTZ  NOT NULL,
    verified_at    TIMESTAMPTZ  NOT NULL,
    result_status  SMALLINT     NOT NULL,
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_sca_proofs_user_time ON sca_proofs (user_id, verified_at DESC);

-- Append-only: proofs can be read and inserted, never modified.
CREATE OR REPLACE FUNCTION sca_proofs_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'sca_proofs is append-only';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_sca_proofs_no_update ON sca_proofs;
CREATE TRIGGER trg_sca_proofs_no_update
    BEFORE UPDATE ON sca_proofs
    FOR EACH ROW EXECUTE FUNCTION sca_proofs_append_only();
