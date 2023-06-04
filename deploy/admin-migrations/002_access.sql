-- Run as the administration schema owner after gateway migration 008.
BEGIN;
SELECT pg_advisory_xact_lock(861927123);
SET LOCAL search_path=pg_catalog,administration;
CREATE TABLE IF NOT EXISTS administration.schema_migrations(
 version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
DO $migration$
BEGIN
 IF EXISTS(SELECT FROM administration.schema_migrations WHERE version=2) THEN RETURN; END IF;
 INSERT INTO administration.schema_migrations(version) VALUES(1) ON CONFLICT DO NOTHING;
 INSERT INTO administration.grants(role,permission)
 SELECT 'platform','keys.grant.'||scope FROM unnest(ARRAY['messages:send','messages:read','reports:read','inbound:read','account:read','senders:read']) AS scope
 ON CONFLICT DO NOTHING;
 INSERT INTO administration.grants VALUES('credentials','keys.grant.senders:read') ON CONFLICT DO NOTHING;
 -- In-flight challenges created by the previous service must not survive upgrade.
 DELETE FROM administration.challenges;
 ALTER TABLE administration.challenges ADD COLUMN delivered boolean NOT NULL DEFAULT false;
 CREATE TABLE administration.confirmations(
  session_token bytea PRIMARY KEY REFERENCES administration.sessions(token) ON DELETE CASCADE,
  proof bytea NOT NULL, expires timestamptz NOT NULL
 );
 GRANT SELECT,INSERT,DELETE ON administration.confirmations TO jazebeh_console;
 CREATE INDEX events_time ON administration.events(at DESC,id DESC);
 GRANT SELECT ON administration.schema_migrations,public.gateway_pepper_check TO jazebeh_console;
 REVOKE INSERT,DELETE ON administration.factors FROM jazebeh_console;
 REVOKE UPDATE ON administration.factors,administration.sessions,administration.challenges FROM jazebeh_console;
 GRANT UPDATE(last_step,failures,locked_until,last_sms) ON administration.factors TO jazebeh_console;
 GRANT UPDATE(seen) ON administration.sessions TO jazebeh_console;
 GRANT UPDATE(attempts,delivered) ON administration.challenges TO jazebeh_console;
 REVOKE SELECT ON public.messages,public.inbound_messages FROM jazebeh_console;
 GRANT SELECT(id,customer_id,provider_customer_id,status,verification_state,financial_state,finalization_reason,
  charge_toman,created_at,submitted_at,status_deadline_at,status_finalized_at,idempotency_key)
  ON public.messages TO jazebeh_console;
 CREATE VIEW administration.outbound_metadata AS
  SELECT id,customer_id,provider_customer_id,'***'||right(recipient,4) AS recipient,status,verification_state,
  financial_state,finalization_reason,charge_toman,created_at,submitted_at FROM public.messages;
 CREATE VIEW administration.inbound_metadata AS
  SELECT id,sender_id,customer_id,'***'||right(from_number,4) AS sender,received_at FROM public.inbound_messages;
 GRANT SELECT ON administration.outbound_metadata,administration.inbound_metadata TO jazebeh_console;
 -- Restrict raw body reads to a single ID and a fixed query with a trusted search path.
 CREATE FUNCTION administration.message_content(mid uuid, inbound boolean)
 RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog
 AS $body$
  SELECT CASE WHEN inbound THEN (SELECT message FROM public.inbound_messages WHERE id=mid)
              ELSE (SELECT body FROM public.messages WHERE id=mid) END
 $body$;
 REVOKE ALL ON FUNCTION administration.message_content(uuid,boolean) FROM PUBLIC;
 GRANT EXECUTE ON FUNCTION administration.message_content(uuid,boolean) TO jazebeh_console;
 INSERT INTO administration.schema_migrations(version) VALUES(2);
END
$migration$;
COMMIT;
