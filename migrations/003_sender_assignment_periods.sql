CREATE EXTENSION IF NOT EXISTS btree_gist;

ALTER TABLE customer_senders ADD COLUMN valid_until timestamptz;
-- Inactive legacy rows have no recorded end. An empty period grants no access.
UPDATE customer_senders SET valid_until = valid_from WHERE NOT enabled AND NOT inbound_enabled;

-- The old upsert reused valid_from after release and reacquisition. For
-- outbound-only lines with ambiguous history, begin inbound access at upgrade.
UPDATE customer_senders cs SET valid_from = statement_timestamp()
WHERE enabled AND NOT inbound_enabled AND (
    EXISTS (SELECT 1 FROM customer_senders other
            WHERE other.sender_id = cs.sender_id AND other.customer_id <> cs.customer_id)
    OR EXISTS (SELECT 1 FROM admin_audit a
               WHERE a.object_id = cs.sender_id AND a.operation = 'sender-unassign')
);

DROP INDEX one_sender_owner;
ALTER TABLE customer_senders DROP CONSTRAINT customer_senders_pkey,
    DROP COLUMN inbound_enabled,
    ADD COLUMN assignment_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ADD CHECK (valid_until IS NULL OR (NOT enabled AND valid_until >= valid_from));
ALTER TABLE customer_senders ADD COLUMN inbound_enabled boolean
    GENERATED ALWAYS AS (valid_until IS NULL) STORED;
ALTER TABLE customer_senders ADD CONSTRAINT sender_periods_disjoint EXCLUDE USING gist
    (sender_id WITH =, tstzrange(valid_from, valid_until, '[)') WITH &&);
CREATE INDEX customer_sender_history ON customer_senders(customer_id, sender_id, valid_from DESC);
CREATE UNIQUE INDEX one_sender_owner ON customer_senders(sender_id) WHERE valid_until IS NULL;

-- Release previously unmapped messages only where an ownership period is known.
UPDATE inbound_messages m SET customer_id = cs.customer_id, sender_id = s.id
FROM senders s JOIN customer_senders cs ON cs.sender_id = s.id
WHERE m.customer_id IS NULL AND s.service_number = m.service_number
  AND m.received_at <= statement_timestamp()
  AND tstzrange(cs.valid_from, cs.valid_until, '[)') @> m.received_at;
