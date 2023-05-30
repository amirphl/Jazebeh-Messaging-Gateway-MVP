-- The verifier is populated by migrate after authenticating existing versions.
CREATE TABLE provider_master_check (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 verifier bytea NOT NULL CHECK (octet_length(verifier)=32)
);

-- A provider response applies to the secret used for that request. Retired
-- versions may still have outstanding status work after a rotation.
CREATE TABLE provider_cooldowns (
 version_id uuid NOT NULL REFERENCES provider_versions,
 operation text NOT NULL CHECK (operation IN ('submit','status')),
 blocked_until timestamptz NOT NULL,
 PRIMARY KEY (version_id,operation)
);

-- Restore review markers which a subsequent recheck could previously clear.
UPDATE messages SET verification_state='manual_review'
 WHERE finalization_reason='conflicting_evidence' AND verification_state<>'manual_review';

-- Runs after the settle trigger. Rechecks may add evidence, never resolve disputes.
CREATE FUNCTION sticky_conflict_review() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.status_finalized_at IS NOT NULL AND OLD.verification_state='manual_review' THEN
   NEW.status=OLD.status;
   NEW.verification_state='manual_review';
   NEW.finalization_reason=OLD.finalization_reason;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER sticky_conflict BEFORE UPDATE OF verification_state ON messages
 FOR EACH ROW EXECUTE FUNCTION sticky_conflict_review();
