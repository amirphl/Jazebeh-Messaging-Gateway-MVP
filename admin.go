package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Store) mutation(ctx context.Context, op, id, sql string, args ...any) error {
	tx, e := s.beginOperation(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	// PG18 returns the locked row versions from the mutation itself. Expose
	// only state flags in audit data, never full key or customer records.
	if s.adminTx != nil && (strings.HasSuffix(op, "-enable") || strings.HasSuffix(op, "-disable") || op == "key-revoke") {
		var before, after bool
		if err := tx.QueryRow(ctx, sql+" RETURNING old.active,new.active", args...).Scan(&before, &after); err != nil {
			return err
		}
		s.recordChange("active", before, after)
	} else {
		tag, e := tx.Exec(ctx, sql, args...)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return problem(404, "RESOURCE_NOT_FOUND", "Record not found.")
		}
	}
	if _, e = tx.Exec(ctx, `INSERT INTO admin_audit(operation,object_id) VALUES($1,$2)`, op, id); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

// Serialize ownership changes with inbound imports on the same sender row.
func (s *Store) changeSenderOwner(ctx context.Context, op, sender, customer, previous string) error {
	tx, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	var locked string
	if err = tx.QueryRow(ctx, `SELECT id FROM senders WHERE id=$1 FOR UPDATE`, sender).Scan(&locked); err != nil {
		return err
	}
	var owner string
	err = tx.QueryRow(ctx, `SELECT customer_id::text FROM customer_senders WHERE sender_id=$1 AND valid_until IS NULL`, sender).Scan(&owner)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	nextOwner := customer
	if op == "sender-unassign" {
		nextOwner = ""
	}
	s.recordChange("customer", owner, nextOwner)
	var boundary time.Time
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&boundary); err != nil {
		return err
	}
	switch op {
	case "sender-assign":
		if owner != "" && owner != customer {
			return problem(409, "SENDER_ALREADY_ASSIGNED", "Another customer owns this sender.")
		}
	case "sender-reassign", "sender-unassign":
		if owner != previous {
			return problem(409, "SENDER_OWNER_MISMATCH", "The expected customer does not own this sender.")
		}
		if _, err = tx.Exec(ctx, `UPDATE customer_senders SET enabled=false,valid_until=$2 WHERE sender_id=$1 AND valid_until IS NULL`, sender, boundary); err != nil {
			return err
		}
	}
	if op != "sender-unassign" {
		if owner == customer {
			// A migrated inbound-only owner may need outbound access restored.
			_, err = tx.Exec(ctx, `UPDATE customer_senders SET enabled=true WHERE sender_id=$1 AND valid_until IS NULL`, sender)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO customer_senders(customer_id,sender_id,valid_from) VALUES($1,$2,$3)`, customer, sender, boundary)
		}
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO admin_audit(operation,object_id) VALUES($1,$2)`, op, sender); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) statusRecheck(ctx context.Context, id string) error {
	tx, e := s.beginOperation(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	var eligible bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id=$1 AND submitted_at IS NOT NULL AND status_deadline_at>now() AND status NOT IN ('accepted','queued','submitting'))`, id).Scan(&eligible); e != nil {
		return e
	}
	if !eligible {
		return problem(409, "STATUS_RECHECK_UNAVAILABLE", "Message is outside the active lookup window or has not been submitted.")
	}
	if _, e = tx.Exec(ctx, `INSERT INTO message_jobs(message_id,kind,due_at) VALUES($1,'status',now()) ON CONFLICT(message_id) DO NOTHING`, id); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE message_jobs SET due_at=now(),lease_until=NULL,claim_token=NULL WHERE message_id=$1 AND kind IN ('status','reconcile') AND (lease_until IS NULL OR lease_until<now())`, id); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO admin_audit(operation,object_id) VALUES('status-recheck',$1)`, id); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func (s *Store) list(ctx context.Context, sql string, args ...any) error {
	rows, e := s.pool.Query(ctx, sql, args...)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		v, e := rows.Values()
		if e != nil {
			return e
		}
		for i, x := range v {
			if i > 0 {
				fmt.Print("\t")
			}
			fmt.Printf("%v", x)
		}
		fmt.Println()
	}
	return rows.Err()
}
func admin(ctx context.Context, s *Store, c Config, args []string) error {
	if len(args) == 0 {
		return errors.New("see README for admin commands")
	}
	if err := s.checkMaster(ctx, nil, false); err != nil {
		return err
	}
	cmd := args[0]
	f := flag.NewFlagSet(cmd, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	actor := f.String("actor", "", "")
	reason := f.String("reason", "", "")
	idem := f.String("idempotency-key", "", "")
	original := f.String("original-entry", "", "")
	amount := f.Int64("amount", 0, "TOMAN")
	customer := f.String("customer", "", "")
	name := f.String("name", "", "")
	sender := f.String("sender", "", "")
	number := f.String("number", "", "")
	label := f.String("label", "", "")
	keyID := f.String("key", "", "")
	scopeList := f.String("scopes", "messages:send,messages:read,senders:read,reports:read,inbound:read,account:read", "")
	expiry := f.String("expires", "", "")
	f.Bool("inbound", true, "accepted for compatibility; assignments include inbound")
	previous := f.String("from-customer", "", "expected current owner for sender-reassign")
	message := f.String("message", "", "")
	if e := f.Parse(args[1:]); e != nil || f.NArg() != 0 {
		return errors.New("invalid admin arguments")
	}
	in := operationInput{Customer: *customer, Name: *name, Sender: *sender, Number: *number, Label: *label, Key: *keyID, Scopes: *scopeList, Expires: *expiry, Previous: *previous, Message: *message, Amount: *amount, Reason: *reason, Idempotency: *idem, Original: *original}
	if cmd == "provider-key-create" || cmd == "provider-key-rotate" || cmd == "provider-key-reactivate" {
		b, e := io.ReadAll(io.LimitReader(os.Stdin, 4097))
		if e != nil || len(b) > 4096 {
			return errors.New("invalid secret")
		}
		in.Secret = string(b)
	}
	out, e := s.operate(ctx, nil, cmd, *actor, in)
	if e == nil && out.APIKey != "" {
		fmt.Fprintf(os.Stdout, "key_id=%s\napi_key=%s\n", out.ID, out.APIKey)
	} else if e == nil && out.ID != "" {
		fmt.Println(out.ID)
	}
	return e
}

type operationInput struct {
	Customer, Name, Sender, Number, Label, Key, Scopes, Expires, Previous, Message, Reason, Idempotency, Original, Secret string
	Amount                                                                                                                int64
}
type operationResult struct {
	change   map[string]any
	Replayed bool   `json:"replayed,omitempty"`
	ID       string `json:"id,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
}

func (s *Store) beginOperation(ctx context.Context) (pgx.Tx, error) {
	if s.adminTx != nil {
		return s.adminTx.Begin(ctx)
	}
	return s.pool.Begin(ctx)
}
func (s Store) operate(ctx context.Context, tx pgx.Tx, cmd, actor string, in operationInput) (operationResult, error) {
	var out operationResult
	s.adminTx = tx
	s.result = &out
	err := s.executeOperation(ctx, cmd, actor, in)
	return out, err
}
func (s *Store) executeOperation(ctx context.Context, cmd, actor string, in operationInput) error {
	customer, name, sender, number, label, keyID, scopeList, expiry, previous, message, amount, reason, idem, original := in.Customer, in.Name, in.Sender, in.Number, in.Label, in.Key, in.Scopes, in.Expires, in.Previous, in.Message, in.Amount, in.Reason, in.Idempotency, in.Original
	c := s.cfg
	needCustomer := func() error {
		if !uuidRE.MatchString(customer) {
			return errors.New("--customer UUID required")
		}
		return nil
	}
	if strings.HasPrefix(cmd, "provider-key-") {
		return s.credentialOperation(ctx, cmd, keyID, label, customer, previous, actor, in.Secret)
	}
	switch cmd {
	case "customer-price-set", "wallet-adjust", "wallet-topup":
		return s.financialCommand(ctx, cmd, customer, actor, reason, idem, original, amount)
	case "customer-price-show":
		return s.list(ctx, `SELECT unit_price_toman,effective_from FROM customer_message_prices WHERE customer_id=$1 AND effective_until IS NULL`, customer)
	case "wallet-balance":
		return s.list(ctx, `SELECT balance_toman,updated_at FROM customer_wallets WHERE customer_id=$1`, customer)
	case "wallet-ledger":
		return s.list(ctx, `SELECT * FROM wallet_ledger WHERE customer_id=$1 ORDER BY sequence DESC`, customer)
	case "wallet-reconcile":
		return s.reconcile(ctx)
	case "message-review":
		return s.list(ctx, `SELECT m.id,m.customer_id,m.status,m.verification_state,m.financial_state,m.finalization_reason,a.charge_entry_id,a.amount_toman,h.observed_at,h.provider_code,h.normalized_state FROM messages m LEFT JOIN message_charges a ON a.message_id=m.id LEFT JOIN status_history h ON h.message_id=m.id WHERE m.id=$1 ORDER BY h.id`, message)
	case "customer-rename":
		if !bounded(name, 1, 128) || !uuidRE.MatchString(customer) {
			return errors.New("invalid customer")
		}
		return s.mutation(ctx, cmd, customer, "UPDATE customers SET name=$2 WHERE id=$1", customer, name)
	case "customer-create":
		if !bounded(name, 1, 128) {
			return errors.New("--name required")
		}
		id := uuid()
		if e := s.mutation(ctx, cmd, id, `INSERT INTO customers(id,name) VALUES($1,$2)`, id, name); e != nil {
			return e
		}
		s.result.ID = id
		return nil
	case "customer-disable", "customer-enable":
		if e := needCustomer(); e != nil {
			return e
		}
		return s.mutation(ctx, cmd, customer, `UPDATE customers SET active=$2 WHERE id=$1`, customer, cmd == "customer-enable")
	case "customer-list":
		return s.list(ctx, `SELECT id::text,name,active,created_at FROM customers ORDER BY created_at`)
	case "key-issue":
		if s.adminTx == nil {
			if err := s.checkPepper(ctx, nil); err != nil {
				return err
			}
		}
		if e := needCustomer(); e != nil {
			return e
		}
		ss := strings.Split(scopeList, ",")
		seen := map[string]bool{}
		for _, v := range ss {
			if !scopes[v] || seen[v] {
				return errors.New("invalid or duplicate scope")
			}
			seen[v] = true
		}
		var exp *time.Time
		if expiry != "" {
			v, e := time.Parse(time.RFC3339, expiry)
			if e != nil || !v.After(time.Now()) {
				return errors.New("--expires must be a future RFC3339 timestamp")
			}
			exp = &v
		}
		p, k := newKey()
		id := uuid()
		if e := s.mutation(ctx, cmd, id, `INSERT INTO api_keys(id,customer_id,prefix,digest,scopes,expires_at) VALUES($1,$2,$3,$4,$5,$6)`, id, customer, p, digest(c.Pepper, k), ss, exp); e != nil {
			return e
		}
		s.result.ID = id
		s.result.APIKey = k
		return nil
	case "key-revoke":
		if !uuidRE.MatchString(keyID) {
			return errors.New("--key UUID required")
		}
		return s.mutation(ctx, cmd, keyID, `UPDATE api_keys SET active=false WHERE id=$1`, keyID)
	case "key-list":
		if e := needCustomer(); e != nil {
			return e
		}
		return s.list(ctx, `SELECT id::text,prefix,scopes,active,expires_at,created_at FROM api_keys WHERE customer_id=$1 ORDER BY created_at`, customer)
	case "sender-create":
		if !sourceRE.MatchString(number) || !bounded(label, 1, 128) {
			return errors.New("--number (98 format) and --label required")
		}
		id := "snd_" + randomHex(12)
		if sender != "" {
			id = sender
		}
		if !bounded(id, 1, 64) {
			return errors.New("invalid sender ID")
		}
		if e := s.mutation(ctx, cmd, id, `INSERT INTO senders(id,service_number,label) VALUES($1,$2,$3)`, id, number, label); e != nil {
			return e
		}
		s.result.ID = id
		return nil
	case "sender-assign", "sender-unassign", "sender-reassign":
		if e := needCustomer(); e != nil {
			return e
		}
		if !bounded(sender, 1, 64) {
			return errors.New("--sender required")
		}
		if cmd == "sender-unassign" {
			previous = customer
		}
		if cmd == "sender-reassign" && (!uuidRE.MatchString(previous) || strings.EqualFold(previous, customer)) {
			return errors.New("sender-reassign requires a distinct --from-customer UUID")
		}
		return s.changeSenderOwner(ctx, cmd, sender, strings.ToLower(customer), strings.ToLower(previous))
	case "sender-disable", "sender-enable":
		return s.mutation(ctx, cmd, sender, `UPDATE senders SET active=$2 WHERE id=$1`, sender, cmd == "sender-enable")
	case "sender-list":
		return s.list(ctx, `SELECT id,service_number,label,active FROM senders ORDER BY id`)
	case "sender-assignments":
		if e := needCustomer(); e != nil {
			return e
		}
		return s.list(ctx, `SELECT sender_id,enabled,inbound_enabled,valid_from,valid_until FROM customer_senders WHERE customer_id=$1 ORDER BY sender_id,valid_from,assignment_id`, customer)
	case "status-recheck":
		if !uuidRE.MatchString(message) {
			return errors.New("--message UUID required")
		}
		return s.statusRecheck(ctx, message)
	case "unknown-list":
		return s.list(ctx, `SELECT id::text,customer_id::text,provider_customer_id,status,created_at,submitted_at FROM messages WHERE status IN ('submission_unknown','manual_review') OR verification_state='manual_review' ORDER BY created_at LIMIT 1000`)
	case "provider-balance":
		client := newCandoo(c)
		defer client.client.CloseIdleConnections()
		if keyID != "" {
			var version string
			if err := s.businessReader().QueryRow(ctx, `SELECT id::text FROM provider_versions WHERE credential_id=$1 AND retired_at IS NULL`, keyID).Scan(&version); err != nil {
				return err
			}
			var err error
			client, err = s.providerVersion(ctx, client, version)
			if err != nil {
				return err
			}
		} else if c.ProviderKey == "" {
			return errors.New("CANDOO_API_KEY or --key required")
		}
		v, e := client.balance(ctx)
		if e != nil {
			return e
		}
		s.result.ID = v.String()
		return nil
	default:
		return errors.New("unknown admin command")
	}
}

func (s *Store) businessReader() interface {
	QueryRow(context.Context, string, ...any) pgx.Row
} {
	if s.adminTx != nil {
		return s.adminTx
	}
	return s.pool
}

func (s *Store) recordChange(field string, before, after any) {
	if s.result != nil {
		s.result.change = map[string]any{"field": field, "before": before, "after": after}
	}
}
