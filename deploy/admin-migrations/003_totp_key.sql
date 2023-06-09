-- Apply after 002_access.sql. The first enrollment or verified legacy upgrade
-- inserts one verifier. Neither application role can change or remove it.
BEGIN;
SELECT pg_advisory_xact_lock(861927123);
SET LOCAL search_path=pg_catalog,administration;
DO $migration$
BEGIN
 IF EXISTS(SELECT FROM administration.schema_migrations WHERE version=3) THEN RETURN; END IF;
 IF NOT EXISTS(SELECT FROM administration.schema_migrations WHERE version=2) THEN
  RAISE EXCEPTION 'apply administration migration 002 first';
 END IF;
 CREATE TABLE administration.totp_key_check (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  verifier bytea NOT NULL CHECK (octet_length(verifier)=32)
 );
 GRANT SELECT,INSERT(verifier) ON administration.totp_key_check TO jazebeh_operator,jazebeh_console;
 INSERT INTO administration.schema_migrations(version) VALUES(3);
END
$migration$;
COMMIT;
