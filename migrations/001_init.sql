CREATE TABLE customers (
 id uuid PRIMARY KEY, name text NOT NULL, active boolean NOT NULL DEFAULT true,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE api_keys (
 id uuid PRIMARY KEY, customer_id uuid NOT NULL REFERENCES customers(id),
 prefix text NOT NULL UNIQUE, digest bytea NOT NULL, scopes text[] NOT NULL,
 active boolean NOT NULL DEFAULT true, expires_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE senders (
 id text PRIMARY KEY, service_number text NOT NULL UNIQUE, label text NOT NULL,
 active boolean NOT NULL DEFAULT true
);
CREATE TABLE customer_senders (
 customer_id uuid NOT NULL REFERENCES customers(id), sender_id text NOT NULL REFERENCES senders(id),
 enabled boolean NOT NULL DEFAULT true, inbound_enabled boolean NOT NULL DEFAULT false,
 valid_from timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(customer_id,sender_id)
);
CREATE UNIQUE INDEX one_inbound_owner ON customer_senders(sender_id) WHERE inbound_enabled;
CREATE TABLE send_requests (
 customer_id uuid NOT NULL REFERENCES customers(id), idempotency_key text NOT NULL,
 operation text NOT NULL, canonical_hash bytea NOT NULL, request_id text NOT NULL,
 accepted_at timestamptz NOT NULL, response jsonb,
 PRIMARY KEY(customer_id,idempotency_key)
);
CREATE SEQUENCE provider_correlation AS bigint;
CREATE TABLE messages (
 id uuid PRIMARY KEY, customer_id uuid NOT NULL REFERENCES customers(id),
 client_message_id text NOT NULL, idempotency_key text NOT NULL,
 sender_id text NOT NULL REFERENCES senders(id), source_number text NOT NULL,
 recipient text NOT NULL, body text NOT NULL, message_type text NOT NULL,
 client_reference text, retry_count int NOT NULL, validity_seconds int NOT NULL,
 provider_id text NOT NULL DEFAULT 'candoo',
 provider_customer_id bigint NOT NULL UNIQUE DEFAULT nextval('provider_correlation'),
 provider_message_id bigint, status text NOT NULL DEFAULT 'accepted',
 verification_state text NOT NULL DEFAULT 'provisional',
 created_at timestamptz NOT NULL, submitted_at timestamptz, provider_accepted_at timestamptz,
 last_status_at timestamptz, delivered_at timestamptz,
 UNIQUE(customer_id,client_message_id),
 FOREIGN KEY(customer_id,idempotency_key) REFERENCES send_requests(customer_id,idempotency_key),
 CHECK (status IN ('accepted','queued','submitting','submission_unknown','provider_accepted','provider_rejected','delivery_pending','delivered','failed','blacklisted','manual_review')),
 CHECK (verification_state IN ('provisional','verified','manual_review'))
);
CREATE INDEX messages_report ON messages(customer_id,created_at DESC,id DESC);
CREATE INDEX messages_reference ON messages(customer_id,client_reference,created_at DESC);
CREATE UNIQUE INDEX messages_provider_id ON messages(provider_message_id) WHERE provider_message_id IS NOT NULL;
CREATE TABLE message_jobs (
 message_id uuid PRIMARY KEY REFERENCES messages(id), kind text NOT NULL CHECK(kind IN ('submit','reconcile','status')),
 due_at timestamptz NOT NULL DEFAULT now(), lease_until timestamptz, claim_token uuid,
 attempts int NOT NULL DEFAULT 0, last_error_code text
);
CREATE INDEX jobs_due ON message_jobs(kind,due_at,message_id);
CREATE INDEX jobs_lease ON message_jobs(lease_until) WHERE lease_until IS NOT NULL;
CREATE TABLE submission_attempts (
 id uuid PRIMARY KEY, message_id uuid NOT NULL REFERENCES messages(id), batch_id uuid NOT NULL,
 started_at timestamptz NOT NULL DEFAULT now(), completed_at timestamptz, outcome text, provider_code int
);
CREATE INDEX attempts_message ON submission_attempts(message_id,started_at);
CREATE TABLE status_history (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, message_id uuid NOT NULL REFERENCES messages(id),
 observed_at timestamptz NOT NULL DEFAULT now(), provider_code int, provider_status text,
 normalized_state text NOT NULL, verification_state text NOT NULL
);
CREATE INDEX history_message ON status_history(message_id,observed_at);
CREATE TABLE inbound_messages (
 id uuid PRIMARY KEY, provider_message_id bigint NOT NULL UNIQUE,
 customer_id uuid REFERENCES customers(id), sender_id text REFERENCES senders(id),
 service_number text NOT NULL, from_number text NOT NULL, message text NOT NULL,
 received_at timestamptz NOT NULL, imported_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX inbound_report ON inbound_messages(customer_id,received_at DESC,id DESC);
CREATE TABLE inbound_sync_state (
 id integer PRIMARY KEY CHECK(id=1), window_start timestamptz NOT NULL,
 window_end timestamptz, page int NOT NULL DEFAULT 0
);
CREATE TABLE admin_audit (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, operation text NOT NULL,
 object_id text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);
