-- Run once as database administrator after gateway migrations, never as the web role.
BEGIN;
CREATE ROLE jazebeh_console LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION CONNECTION LIMIT 6;
CREATE ROLE jazebeh_operator LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION;
ALTER ROLE jazebeh_console SET statement_timeout='15s';
ALTER ROLE jazebeh_console SET lock_timeout='3s';
ALTER ROLE jazebeh_console SET idle_in_transaction_session_timeout='25s';
ALTER ROLE jazebeh_console SET log_parameter_max_length_on_error=0;
CREATE SCHEMA administration;
REVOKE ALL ON SCHEMA administration FROM PUBLIC;
SET LOCAL search_path=administration,pg_catalog;
CREATE TABLE accounts(
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), username text UNIQUE NOT NULL,
 phone text UNIQUE NOT NULL, salt bytea NOT NULL, password_hash bytea NOT NULL,
 seed bytea NOT NULL, active boolean NOT NULL DEFAULT false, removed boolean NOT NULL DEFAULT false,
 CHECK(NOT (removed AND active))
);
CREATE TABLE roles(name text PRIMARY KEY);
CREATE TABLE grants(role text REFERENCES roles, permission text, PRIMARY KEY(role,permission));
CREATE TABLE membership(account uuid REFERENCES accounts, role text REFERENCES roles,PRIMARY KEY(account,role));
INSERT INTO roles VALUES ('auditor'),('support'),('operations'),('finance'),('credentials'),('platform');
INSERT INTO grants SELECT role,unnest(string_to_array(perms,' ')) FROM (VALUES
 ('auditor','audit.read operations.read'),
 ('support','customers.read messages.read inbound.read'),
 ('operations','customers.read senders.read senders.create senders.manage senders.assign senders.reassign messages.read messages.recheck inbound.read operations.read providers.read'),
 ('finance','customers.read wallets.read wallets.topup wallets.adjust wallets.reconcile pricing.read pricing.update'),
 ('credentials','customers.read keys.read keys.issue keys.revoke providers.read providers.create providers.rotate providers.manage providers.assign providers.reassign'),
 ('platform','customers.create customers.manage customers.update configuration.update messages.content inbound.content')
) AS permissions(role,perms);
INSERT INTO grants SELECT DISTINCT 'platform',permission FROM grants ON CONFLICT DO NOTHING;
CREATE TABLE factors(account uuid PRIMARY KEY REFERENCES accounts, last_step bigint NOT NULL DEFAULT -1,
 failures int NOT NULL DEFAULT 0, locked_until timestamptz, last_sms timestamptz);
CREATE TABLE challenges(account uuid PRIMARY KEY REFERENCES accounts, token bytea UNIQUE NOT NULL, proof bytea NOT NULL,
 expires timestamptz NOT NULL, attempts int NOT NULL DEFAULT 0);
CREATE TABLE sessions(token bytea PRIMARY KEY,account uuid NOT NULL REFERENCES accounts,created timestamptz DEFAULT now(),
 seen timestamptz DEFAULT now(), agent bytea NOT NULL, ip inet NOT NULL);
CREATE INDEX ON sessions(account);
CREATE TABLE limits(bucket bytea PRIMARY KEY,until_at timestamptz NOT NULL,hits int NOT NULL);
CREATE INDEX ON limits(until_at);
CREATE TABLE events(id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,at timestamptz DEFAULT clock_timestamp(),
 actor text NOT NULL,action text NOT NULL,target text NOT NULL,request_id uuid NOT NULL,ip inet,
 method text NOT NULL,agent text NOT NULL,outcome text NOT NULL,details jsonb NOT NULL DEFAULT '{}');
CREATE INDEX ON events(actor,at DESC);
CREATE INDEX ON events(action,at DESC);
GRANT USAGE ON SCHEMA administration TO jazebeh_console,jazebeh_operator;
GRANT SELECT ON accounts,roles,grants,membership TO jazebeh_console,jazebeh_operator;
GRANT INSERT,UPDATE ON accounts TO jazebeh_operator;
GRANT INSERT,DELETE ON membership TO jazebeh_operator;
GRANT SELECT,INSERT,UPDATE,DELETE ON sessions,challenges,limits,factors TO jazebeh_console,jazebeh_operator;
GRANT SELECT,INSERT ON events TO jazebeh_console,jazebeh_operator;
SET LOCAL search_path=public,pg_catalog;
GRANT USAGE ON SCHEMA public TO jazebeh_console;
GRANT SELECT ON customers,senders,customer_senders,provider_credentials,provider_versions,provider_master_check,
 provider_credential_assignments,provider_cooldowns,customer_wallets,customer_message_prices,wallet_ledger,
 messages,message_jobs,message_charges,status_history,inbound_sync_state,inbound_messages,operational_pauses,gateway_activity,admin_audit TO jazebeh_console;
GRANT SELECT(id,customer_id,idempotency_key) ON send_requests TO jazebeh_console;
GRANT SELECT(id,customer_id,prefix,scopes,active,expires_at,created_at),INSERT,UPDATE(active) ON api_keys TO jazebeh_console;
GRANT INSERT ON customers,senders,customer_senders,provider_credentials,provider_versions,
 provider_credential_assignments,customer_wallets,customer_message_prices,wallet_ledger,message_jobs,admin_audit TO jazebeh_console;
GRANT UPDATE(name,active) ON customers TO jazebeh_console;
GRANT UPDATE(active) ON senders TO jazebeh_console;
GRANT UPDATE(enabled,valid_until) ON customer_senders TO jazebeh_console;
GRANT UPDATE(enabled) ON provider_credentials TO jazebeh_console;
GRANT UPDATE(retired_at) ON provider_versions TO jazebeh_console;
GRANT UPDATE(unassigned_at) ON provider_credential_assignments TO jazebeh_console;
GRANT UPDATE(balance_toman,last_entry_sequence,updated_at) ON customer_wallets TO jazebeh_console;
GRANT UPDATE(effective_until) ON customer_message_prices TO jazebeh_console;
GRANT UPDATE(due_at,lease_until,claim_token) ON message_jobs TO jazebeh_console;
GRANT UPDATE(admission,inbound) ON operational_pauses TO jazebeh_console;
COMMIT;
