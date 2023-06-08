-- Publish progress independently for dispatch and settlement. A new leader
-- must publish its own snapshot before replicas can report readiness.
ALTER TABLE gateway_activity
 ADD COLUMN leader_pid integer,
 ADD COLUMN status_enabled boolean NOT NULL DEFAULT false,
 ADD COLUMN submit_waiting_since timestamptz,
 ADD COLUMN status_waiting_since timestamptz,
 ADD COLUMN stall_after interval NOT NULL DEFAULT interval '2 minutes';
