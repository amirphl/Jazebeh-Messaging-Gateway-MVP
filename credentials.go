package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (c Config) vault() (cipher.AEAD, error) {
	block, e := aes.NewCipher(c.MasterKey)
	if e != nil {
		return nil, errors.New("missing provider master key")
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Only migrate may establish the verifier, under the migration advisory lock.
// Check every historical secret on upgrade so a mixed-key vault fails closed.
func (s *Store) checkMaster(ctx context.Context, tx pgx.Tx, bootstrap bool) error {
	var db interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	} = s.pool
	if tx != nil {
		db = tx
	}
	var verifier []byte
	err := db.QueryRow(ctx, `SELECT verifier FROM provider_master_check WHERE singleton`).Scan(&verifier)
	expected := digest(s.cfg.MasterKey, "jazebeh/master-check/v1")
	if err == nil {
		if len(s.cfg.MasterKey) != 32 || !hmac.Equal(verifier, expected) {
			return problem(500, "PROVIDER_MASTER_KEY_MISMATCH", "PROVIDER_MASTER_KEY does not match this database")
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if len(s.cfg.MasterKey) == 0 {
		var exists bool
		if err = db.QueryRow(ctx, `SELECT EXISTS(SELECT FROM provider_versions)`).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return nil
		}
		return problem(500, "PROVIDER_MASTER_KEY_REQUIRED", "PROVIDER_MASTER_KEY required for existing credentials")
	}
	if !bootstrap || tx == nil {
		return problem(500, "PROVIDER_MASTER_CHECK_MISSING", "run migrate with PROVIDER_MASTER_KEY before administering this database")
	}
	vault, err := s.cfg.vault()
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT credential_id::text,id::text,encrypted_secret FROM provider_versions`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, id string
		var data []byte
		if err = rows.Scan(&key, &id, &data); err != nil {
			return err
		}
		if _, err = vault.Open(nil, nil, data, []byte(key+id)); err != nil {
			return problem(500, "PROVIDER_VAULT_UNREADABLE", "PROVIDER_MASTER_KEY cannot decrypt all existing credential versions")
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO provider_master_check(verifier) VALUES($1)`, expected)
	return err
}

func (s *Store) saveVersion(ctx context.Context, tx pgx.Tx, key, secret string) error {
	return s.setVersion(ctx, tx, key, secret, false)
}

// The caller holds the credential row lock. Startup can import a new secret
// but must never reverse a rotation because a replica still has an old env file.
func (s *Store) setVersion(ctx context.Context, tx pgx.Tx, key, secret string, reactivate bool) error {
	if e := s.checkMaster(ctx, tx, false); e != nil {
		return e
	}
	vault, e := s.cfg.vault()
	if e != nil {
		return e
	}
	fp := digest(s.cfg.MasterKey, "provider:"+secret)
	var previous, data []byte
	var previousID string
	e = tx.QueryRow(ctx, `SELECT id::text,fingerprint,encrypted_secret FROM provider_versions WHERE credential_id=$1 AND retired_at IS NULL`, key).Scan(&previousID, &previous, &data)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	if previous != nil {
		if _, e = vault.Open(nil, nil, data, []byte(key+previousID)); e != nil {
			return problem(500, "PROVIDER_VAULT_UNREADABLE", "Cannot decrypt current provider version.")
		}
		if hmac.Equal(previous, fp) {
			return nil
		}
	}
	var id, owner string
	var sealed []byte
	e = tx.QueryRow(ctx, `SELECT id::text,credential_id::text,encrypted_secret
 FROM provider_versions WHERE fingerprint=$1`, fp).Scan(&id, &owner, &sealed)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	if e == nil {
		if owner != key {
			return problem(409, "PROVIDER_SECRET_IN_USE", "")
		}
		if !reactivate {
			return problem(409, "PROVIDER_REACTIVATION_REQUIRED", "")
		}
		plain, err := vault.Open(nil, nil, sealed, []byte(key+id))
		if err != nil || !hmac.Equal(plain, []byte(secret)) {
			return problem(500, "PROVIDER_VAULT_UNREADABLE", "")
		}
	} else if reactivate {
		return problem(409, "PROVIDER_VERSION_NOT_FOUND", "")
	}
	if _, e = tx.Exec(ctx, `UPDATE provider_versions SET retired_at=clock_timestamp() WHERE credential_id=$1 AND retired_at IS NULL`, key); e != nil {
		return e
	}
	if reactivate {
		tag, err := tx.Exec(ctx, `UPDATE provider_versions SET retired_at=NULL
 WHERE credential_id=$1 AND id=$2 AND retired_at IS NOT NULL`, key, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return problem(409, "PROVIDER_VERSION_NOT_FOUND", "")
		}
		s.recordChange("version", previousID, id)
		return nil
	}
	id = uuid()
	s.recordChange("version", previousID, id)
	_, e = tx.Exec(ctx, `INSERT INTO provider_versions(id,credential_id,encrypted_secret,fingerprint) VALUES($1,$2,$3,$4)`, id, key, vault.Seal(nil, nil, []byte(secret), []byte(key+id)), fp)
	return e
}

func (s *Store) syncGlobal(ctx context.Context, tx pgx.Tx) error {
	if s.cfg.ProviderKey == "" {
		return nil
	}
	var key string
	var initialized bool
	if e := tx.QueryRow(ctx, `SELECT id::text,EXISTS(SELECT FROM provider_versions WHERE credential_id=k.id) FROM provider_credentials k WHERE is_global FOR UPDATE`).Scan(&key, &initialized); e != nil {
		return e
	}
	if e := s.saveVersion(ctx, tx, key, s.cfg.ProviderKey); e != nil {
		return e
	}
	if initialized {
		return nil
	}
	if _, e := tx.Exec(ctx, `UPDATE messages SET version_id=(SELECT id FROM provider_versions WHERE credential_id=$1 AND retired_at IS NULL) WHERE credential_id=$1 AND version_id IS NULL`, key); e != nil {
		return e
	}
	_, e := tx.Exec(ctx, `UPDATE submission_attempts a SET version_id=m.version_id FROM messages m WHERE m.id=a.message_id AND a.version_id IS NULL AND m.credential_id=$1`, key)
	return e
}

// Share the transport while keeping each request's authorization immutable.
func (w *Workers) routed(ctx context.Context, version string) (Provider, error) {
	client, ok := w.provider.(*Candoo)
	if !ok {
		return w.provider, nil
	}
	return w.store.providerVersion(ctx, client, version)
}

func (s *Store) providerVersion(ctx context.Context, client *Candoo, version string) (*Candoo, error) {
	if version == "" {
		return nil, errors.New("missing provider version")
	}
	var key string
	var data []byte
	if e := s.businessReader().QueryRow(ctx, `SELECT credential_id::text,encrypted_secret FROM provider_versions WHERE id=$1`, version).Scan(&key, &data); e != nil {
		return nil, e
	}
	vault, e := s.cfg.vault()
	if e != nil {
		return nil, e
	}
	secret, e := vault.Open(nil, nil, data, []byte(key+version))
	if e != nil {
		return nil, e
	}
	p := *client
	p.cfg.ProviderKey = string(secret)
	return &p, nil
}

func (s *Store) manageCredential(ctx context.Context, op, key, label, customer, previous, actor string) error {
	return s.credentialOperation(ctx, op, key, label, customer, previous, actor, "")
}
func (s *Store) credentialOperation(ctx context.Context, op, key, label, customer, previous, actor, secret string) error {
	if op == "provider-key-list" {
		return s.list(ctx, `SELECT k.id::text,k.label,k.enabled,a.customer_id::text FROM provider_credentials k JOIN provider_versions v ON v.credential_id=k.id AND v.retired_at IS NULL LEFT JOIN provider_credential_assignments a ON a.credential_id=k.id AND a.unassigned_at IS NULL ORDER BY k.label`)
	}
	if actor == "" {
		return errors.New("actor required")
	}
	key = strings.ToLower(key)

	if op == "provider-key-create" || op == "provider-key-rotate" || op == "provider-key-reactivate" {
		secret = strings.TrimSpace(secret)
		if len(secret) > 4096 || secret == "" || strings.ContainsAny(secret, "\r\n") {
			return errors.New("invalid secret")
		}
	}
	tx, e := s.beginOperation(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	if op == "provider-key-create" {
		if !bounded(label, 1, 128) {
			return errors.New("invalid label")
		}
		key = uuid()
		_, e = tx.Exec(ctx, `INSERT INTO provider_credentials(id,label) VALUES($1,$2)`, key, label)
	} else {
		if !uuidRE.MatchString(key) {
			return errors.New("invalid key")
		}
		if strings.HasSuffix(op, "assign") {
			if !uuidRE.MatchString(customer) {
				return errors.New("invalid customer")
			}
			if op == "provider-key-reassign" && (!uuidRE.MatchString(previous) || strings.EqualFold(previous, customer)) {
				return errors.New("invalid previous customer")
			}
			_, e = tx.Exec(ctx, `SELECT id FROM customers WHERE id=$1 OR id=nullif($2,'')::uuid ORDER BY id FOR UPDATE`, customer, previous)
			if e != nil {
				return e
			}
		}
		var envManaged bool
		e = tx.QueryRow(ctx, `SELECT k.id::text,k.is_global FROM provider_credentials k
 WHERE k.id=$1 AND EXISTS(SELECT FROM provider_versions v WHERE v.credential_id=k.id AND v.retired_at IS NULL)
 FOR UPDATE OF k`, key).Scan(&key, &envManaged)
		if e == nil && envManaged && (op == "provider-key-rotate" || op == "provider-key-reactivate" && (s.adminTx != nil || secret != s.cfg.ProviderKey)) {
			return problem(409, "ENV_MANAGED_CREDENTIAL", "Rotate CANDOO_API_KEY through the environment.")
		}
	}
	if e != nil {
		return e
	}
	switch op {
	case "provider-key-create", "provider-key-rotate":
		e = s.saveVersion(ctx, tx, key, secret)
	case "provider-key-reactivate":
		e = s.setVersion(ctx, tx, key, secret, true)
	case "provider-key-enable", "provider-key-disable":
		var old, newState bool
		e = tx.QueryRow(ctx, `UPDATE provider_credentials SET enabled=$2 WHERE id=$1 RETURNING old.enabled,new.enabled`, key, op == "provider-key-enable").Scan(&old, &newState)
		s.recordChange("enabled", old, newState)
	case "provider-key-unassign", "provider-key-reassign", "provider-key-assign":
		previousOwner, nextOwner := "", customer
		if op == "provider-key-unassign" {
			previousOwner, nextOwner = customer, ""
		} else if op == "provider-key-reassign" {
			previousOwner = previous
		}
		s.recordChange("customer", previousOwner, nextOwner)
		var handoff *time.Time
		if op != "provider-key-assign" {
			if op == "provider-key-unassign" {
				previous = customer
			}
			err := tx.QueryRow(ctx, `UPDATE provider_credential_assignments SET unassigned_at=clock_timestamp()
 WHERE credential_id=$1 AND customer_id=$2 AND unassigned_at IS NULL RETURNING unassigned_at`, key, previous).Scan(&handoff)
			if errors.Is(err, pgx.ErrNoRows) {
				return problem(409, "PROVIDER_OWNER_MISMATCH", "Unexpected provider owner.")
			}
			if err != nil {
				return err
			}
		}
		if op != "provider-key-unassign" {
			_, e = tx.Exec(ctx, `INSERT INTO provider_credential_assignments(credential_id,customer_id,actor,assigned_at) VALUES($1,$2,$3,coalesce($4::timestamptz,clock_timestamp()))`, key, customer, actor, handoff)
		}
	default:
		return errors.New("unknown command")
	}
	if e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO admin_audit(operation,object_id) VALUES($1,$2)`, op, key+" "+actor); e != nil {
		return e
	}
	if e = tx.Commit(ctx); e == nil {
		if s.result != nil {
			s.result.ID = key
		}
	}
	return e
}
