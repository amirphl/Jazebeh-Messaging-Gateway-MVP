CREATE TABLE provider_credentials (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), provider text NOT NULL DEFAULT 'candoo',
 label text NOT NULL UNIQUE, enabled boolean NOT NULL DEFAULT true,
 is_global boolean NOT NULL DEFAULT false, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX one_global ON provider_credentials(provider) WHERE is_global;
INSERT INTO provider_credentials(label,is_global) VALUES('global',true);
CREATE TABLE provider_versions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), credential_id uuid NOT NULL REFERENCES provider_credentials,
 encrypted_secret bytea NOT NULL, fingerprint bytea NOT NULL UNIQUE,
 encryption_key_version int NOT NULL DEFAULT 1, created_at timestamptz NOT NULL DEFAULT now(), retired_at timestamptz
);
CREATE UNIQUE INDEX current_version ON provider_versions(credential_id) WHERE retired_at IS NULL;
CREATE TABLE provider_credential_assignments (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), credential_id uuid NOT NULL REFERENCES provider_credentials,
 customer_id uuid NOT NULL REFERENCES customers, assigned_at timestamptz NOT NULL DEFAULT now(),
 unassigned_at timestamptz, actor text NOT NULL
);
CREATE UNIQUE INDEX active_credential ON provider_credential_assignments(credential_id) WHERE unassigned_at IS NULL;
CREATE UNIQUE INDEX active_customer ON provider_credential_assignments(customer_id) WHERE unassigned_at IS NULL;
CREATE VIEW customer_routes AS
 SELECT c.id customer_id,k.id credential_id,k.enabled,v.id version_id
 FROM customers c LEFT JOIN provider_credential_assignments a ON a.customer_id=c.id AND a.unassigned_at IS NULL
 JOIN provider_credentials k ON k.id=coalesce(a.credential_id,(SELECT id FROM provider_credentials WHERE is_global))
 LEFT JOIN provider_versions v ON v.credential_id=k.id AND v.retired_at IS NULL;

CREATE TABLE customer_wallets (
 customer_id uuid PRIMARY KEY REFERENCES customers, balance_toman bigint NOT NULL DEFAULT 0 CHECK(balance_toman>=0),
 last_entry_sequence bigint NOT NULL DEFAULT 0, updated_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO customer_wallets(customer_id) SELECT id FROM customers;
CREATE FUNCTION create_wallet() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO customer_wallets(customer_id) VALUES(NEW.id); RETURN NEW; END $$;
CREATE TRIGGER init_wallet AFTER INSERT ON customers FOR EACH ROW EXECUTE FUNCTION create_wallet();
CREATE TABLE customer_message_prices (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), customer_id uuid NOT NULL REFERENCES customers,
 unit_price_toman bigint NOT NULL CHECK(unit_price_toman>0), effective_from timestamptz NOT NULL DEFAULT now(),
 effective_until timestamptz,actor text NOT NULL, UNIQUE(customer_id,id,unit_price_toman)
);
CREATE UNIQUE INDEX active_price ON customer_message_prices(customer_id) WHERE effective_until IS NULL;
ALTER TABLE send_requests ADD COLUMN id uuid NOT NULL DEFAULT gen_random_uuid(), ADD UNIQUE(id), ADD UNIQUE(customer_id,id);
ALTER TABLE messages ADD COLUMN version_id uuid REFERENCES provider_versions,
 ADD COLUMN credential_id uuid REFERENCES provider_credentials,
 ADD COLUMN status_attempts int NOT NULL DEFAULT 0, ADD COLUMN last_sync_at timestamptz, ADD COLUMN last_sync_error text,
 ADD COLUMN status_deadline_at timestamptz, ADD COLUMN status_finalized_at timestamptz,
 ADD COLUMN finalization_reason text, ADD COLUMN charge_toman bigint CHECK(charge_toman>0),
 ADD COLUMN financial_state text NOT NULL DEFAULT 'unbilled' CHECK(financial_state IN ('unbilled','charged','review','refunded')),
 ADD UNIQUE(customer_id,id);
ALTER TABLE submission_attempts ADD COLUMN version_id uuid REFERENCES provider_versions;
ALTER TABLE message_jobs ADD COLUMN status_attempts int NOT NULL DEFAULT 0;
UPDATE messages SET credential_id=(SELECT id FROM provider_credentials WHERE is_global),
 status_finalized_at=CASE WHEN verification_state='verified' THEN last_status_at END WHERE submitted_at IS NOT NULL OR provider_message_id IS NOT NULL;
DROP INDEX messages_provider_id;
CREATE UNIQUE INDEX messages_provider_id ON messages(credential_id,provider_message_id) WHERE provider_message_id IS NOT NULL;
CREATE INDEX outstanding_status ON messages(status_deadline_at) WHERE status_finalized_at IS NULL AND submitted_at IS NOT NULL;
CREATE INDEX reviews ON messages(customer_id,id) WHERE financial_state='review';

CREATE TABLE wallet_ledger (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),journal_id uuid NOT NULL DEFAULT gen_random_uuid(),
 customer_id uuid NOT NULL REFERENCES customer_wallets, sequence bigint NOT NULL,
 operation text NOT NULL CHECK(operation IN ('top_up','message_charge','refund','adjustment')),
 amount_toman bigint NOT NULL CHECK(amount_toman<>0), balance_before_toman bigint NOT NULL CHECK(balance_before_toman>=0),
 balance_after_toman bigint NOT NULL CHECK(balance_after_toman>=0),
 send_request_id uuid, message_id uuid, original_entry_id uuid, operation_key text NOT NULL,
 status text NOT NULL DEFAULT 'posted' CHECK(status='posted'), description text NOT NULL,
 metadata jsonb NOT NULL DEFAULT '{}',actor text NOT NULL,created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 UNIQUE(customer_id,sequence), UNIQUE(customer_id,operation_key), UNIQUE(customer_id,id),
 FOREIGN KEY(customer_id,send_request_id) REFERENCES send_requests(customer_id,id),
 FOREIGN KEY(customer_id,message_id) REFERENCES messages(customer_id,id),
 FOREIGN KEY(customer_id,original_entry_id) REFERENCES wallet_ledger(customer_id,id),
 CHECK(balance_after_toman=balance_before_toman+amount_toman),
 CHECK(CASE operation WHEN 'message_charge' THEN amount_toman<0 AND send_request_id IS NOT NULL
 WHEN 'refund' THEN amount_toman>0 AND message_id IS NOT NULL AND original_entry_id IS NOT NULL
 WHEN 'top_up' THEN amount_toman>0 ELSE true END)
);
CREATE UNIQUE INDEX one_debit ON wallet_ledger(send_request_id) WHERE operation='message_charge';
CREATE INDEX refund_activity ON wallet_ledger(created_at) WHERE operation='refund';
CREATE UNIQUE INDEX one_refund ON wallet_ledger(message_id) WHERE operation='refund';
CREATE INDEX messages_request ON messages(customer_id,idempotency_key);
CREATE TABLE message_charges (
 message_id uuid PRIMARY KEY, customer_id uuid NOT NULL, charge_entry_id uuid NOT NULL,
 price_id uuid NOT NULL, amount_toman bigint NOT NULL,created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(customer_id,message_id) REFERENCES messages(customer_id,id),
 FOREIGN KEY(customer_id,charge_entry_id) REFERENCES wallet_ledger(customer_id,id),
 FOREIGN KEY(customer_id,price_id,amount_toman) REFERENCES customer_message_prices(customer_id,id,unit_price_toman)
);
CREATE INDEX allocations_by_charge ON message_charges(charge_entry_id);
CREATE FUNCTION protect_finance() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='customer_wallets' AND TG_OP='UPDATE' THEN
   IF NEW.customer_id=OLD.customer_id AND NEW.last_entry_sequence=OLD.last_entry_sequence+1
     AND EXISTS(SELECT FROM wallet_ledger WHERE customer_id=OLD.customer_id AND sequence=NEW.last_entry_sequence
           AND balance_before_toman=OLD.balance_toman AND balance_after_toman=NEW.balance_toman)
   THEN RETURN NEW; END IF;
 END IF;
 RAISE EXCEPTION 'immutable financial record';
END $$;
CREATE TRIGGER protect_wallet BEFORE UPDATE OR DELETE ON customer_wallets FOR EACH ROW EXECUTE FUNCTION protect_finance();
CREATE TRIGGER immutable_ledger BEFORE UPDATE OR DELETE ON wallet_ledger FOR EACH ROW EXECUTE FUNCTION protect_finance();
CREATE TRIGGER immutable_allocations BEFORE UPDATE OR DELETE ON message_charges FOR EACH ROW EXECUTE FUNCTION protect_finance();

-- All balance movements pass through this trigger. A failed insert rolls back its wallet update.
CREATE FUNCTION post_movement() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.operation='refund' AND NOT EXISTS(SELECT FROM message_charges WHERE message_id=NEW.message_id
 AND charge_entry_id=NEW.original_entry_id AND amount_toman=NEW.amount_toman AND customer_id=NEW.customer_id)
 THEN RAISE EXCEPTION 'invalid refund'; END IF;
 SELECT balance_toman,last_entry_sequence+1 INTO STRICT NEW.balance_before_toman,NEW.sequence
 FROM customer_wallets WHERE customer_id=NEW.customer_id FOR UPDATE;
 NEW.balance_after_toman=NEW.balance_before_toman+NEW.amount_toman;
 IF NEW.balance_after_toman<0 THEN RAISE EXCEPTION 'insufficient funds' USING ERRCODE='P0402'; END IF;
 NEW.created_at=clock_timestamp();
 RETURN NEW;
END $$;
CREATE TRIGGER post_entry BEFORE INSERT ON wallet_ledger FOR EACH ROW EXECUTE FUNCTION post_movement();
CREATE FUNCTION apply_movement() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE customer_wallets SET balance_toman=balance_toman+NEW.amount_toman,
 last_entry_sequence=last_entry_sequence+1,updated_at=NEW.created_at
 WHERE customer_id=NEW.customer_id AND last_entry_sequence=NEW.sequence-1 AND balance_toman=NEW.balance_before_toman;
 IF NOT FOUND THEN RAISE EXCEPTION 'wallet sequence mismatch'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER apply_entry AFTER INSERT ON wallet_ledger FOR EACH ROW EXECUTE FUNCTION apply_movement();

-- Settlement runs in the same transaction as the worker's fenced state change.
CREATE FUNCTION settle_message() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.status_finalized_at IS NOT NULL THEN
   IF NEW.status<>OLD.status OR NEW.verification_state='manual_review' THEN
     NEW.status=OLD.status;
     NEW.verification_state='manual_review';
     NEW.finalization_reason='conflicting_evidence';
   END IF;
   RETURN NEW;
 END IF;
 IF NEW.verification_state='manual_review' THEN
   IF NEW.charge_toman IS NOT NULL THEN NEW.financial_state='review'; END IF;
   RETURN NEW;
 END IF;
 IF NEW.verification_state<>'verified' THEN RETURN NEW; END IF;
 NEW.status_finalized_at=clock_timestamp();
 NEW.finalization_reason=coalesce(NEW.finalization_reason,NEW.status);
 IF NEW.charge_toman IS NULL THEN RETURN NEW; END IF;
 IF NEW.status IN ('failed','blacklisted','provider_rejected') THEN
   INSERT INTO wallet_ledger(customer_id,operation,amount_toman,message_id,original_entry_id,operation_key,description,actor)
   SELECT customer_id,'refund',amount_toman,message_id,charge_entry_id,'refund:'||message_id,NEW.finalization_reason,'scheduler'
   FROM message_charges WHERE message_id=NEW.id;
   IF NOT FOUND THEN RAISE EXCEPTION 'missing allocation'; END IF;
   NEW.financial_state='refunded';
 ELSE NEW.financial_state='charged';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER settle BEFORE UPDATE OF verification_state ON messages FOR EACH ROW EXECUTE FUNCTION settle_message();

CREATE TRIGGER preserve_ledger BEFORE TRUNCATE ON wallet_ledger FOR EACH STATEMENT EXECUTE FUNCTION protect_finance();
CREATE TRIGGER preserve_wallets BEFORE TRUNCATE ON customer_wallets FOR EACH STATEMENT EXECUTE FUNCTION protect_finance();
CREATE TRIGGER preserve_charges BEFORE TRUNCATE ON message_charges FOR EACH STATEMENT EXECUTE FUNCTION protect_finance();
