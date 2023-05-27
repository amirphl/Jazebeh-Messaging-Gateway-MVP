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

	"github.com/jackc/pgx/v5/pgconn"
)

func (s *Store) mutation(ctx context.Context, op, id, sql string, args ...any) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	tag, e := tx.Exec(ctx, sql, args...)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("operation affected no rows")
	}
	if _, e = tx.Exec(ctx, `INSERT INTO admin_audit(operation,object_id) VALUES($1,$2)`, op, id); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (s *Store) statusRecheck(ctx context.Context, id string) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	var eligible bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id=$1 AND submitted_at IS NOT NULL AND status NOT IN ('accepted','queued','submitting'))`, id).Scan(&eligible); e != nil {
		return e
	}
	if !eligible {
		return problem(409, "STATUS_RECHECK_UNAVAILABLE", "Message is missing, unsubmitted, or currently submitting.")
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
	cmd := args[0]
	f := flag.NewFlagSet(cmd, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	customer := f.String("customer", "", "")
	name := f.String("name", "", "")
	sender := f.String("sender", "", "")
	number := f.String("number", "", "")
	label := f.String("label", "", "")
	keyID := f.String("key", "", "")
	scopeList := f.String("scopes", "messages:send,messages:read,senders:read,reports:read,inbound:read,account:read", "")
	expiry := f.String("expires", "", "")
	inbound := f.Bool("inbound", false, "")
	inboundSince := f.String("inbound-since", "", "")
	message := f.String("message", "", "")
	if e := f.Parse(args[1:]); e != nil || f.NArg() != 0 {
		return errors.New("invalid admin arguments")
	}
	needCustomer := func() error {
		if !uuidRE.MatchString(*customer) {
			return errors.New("--customer UUID required")
		}
		return nil
	}
	switch cmd {
	case "customer-create":
		if !bounded(*name, 1, 128) {
			return errors.New("--name required")
		}
		id := uuid()
		if e := s.mutation(ctx, cmd, id, `INSERT INTO customers(id,name) VALUES($1,$2)`, id, *name); e != nil {
			return e
		}
		fmt.Println(id)
		return nil
	case "customer-disable", "customer-enable":
		if e := needCustomer(); e != nil {
			return e
		}
		return s.mutation(ctx, cmd, *customer, `UPDATE customers SET active=$2 WHERE id=$1`, *customer, cmd == "customer-enable")
	case "customer-list":
		return s.list(ctx, `SELECT id::text,name,active,created_at FROM customers ORDER BY created_at`)
	case "key-issue":
		if e := needCustomer(); e != nil {
			return e
		}
		ss := strings.Split(*scopeList, ",")
		seen := map[string]bool{}
		for _, v := range ss {
			if !scopes[v] || seen[v] {
				return errors.New("invalid or duplicate scope")
			}
			seen[v] = true
		}
		var exp *time.Time
		if *expiry != "" {
			v, e := time.Parse(time.RFC3339, *expiry)
			if e != nil || !v.After(time.Now()) {
				return errors.New("--expires must be a future RFC3339 timestamp")
			}
			exp = &v
		}
		p, k := newKey()
		id := uuid()
		if e := s.mutation(ctx, cmd, id, `INSERT INTO api_keys(id,customer_id,prefix,digest,scopes,expires_at) VALUES($1,$2,$3,$4,$5,$6)`, id, *customer, p, digest(c.Pepper, k), ss, exp); e != nil {
			return e
		}
		fmt.Fprintf(os.Stdout, "key_id=%s\napi_key=%s\n", id, k)
		return nil
	case "key-revoke":
		if !uuidRE.MatchString(*keyID) {
			return errors.New("--key UUID required")
		}
		return s.mutation(ctx, cmd, *keyID, `UPDATE api_keys SET active=false WHERE id=$1`, *keyID)
	case "key-list":
		if e := needCustomer(); e != nil {
			return e
		}
		return s.list(ctx, `SELECT id::text,prefix,scopes,active,expires_at,created_at FROM api_keys WHERE customer_id=$1 ORDER BY created_at`, *customer)
	case "sender-create":
		if !sourceRE.MatchString(*number) || !bounded(*label, 1, 128) {
			return errors.New("--number (98 format) and --label required")
		}
		id := "snd_" + randomHex(12)
		if *sender != "" {
			id = *sender
		}
		if !bounded(id, 1, 64) {
			return errors.New("invalid sender ID")
		}
		if e := s.mutation(ctx, cmd, id, `INSERT INTO senders(id,service_number,label) VALUES($1,$2,$3)`, id, *number, *label); e != nil {
			return e
		}
		fmt.Println(id)
		return nil
	case "sender-assign":
		if e := needCustomer(); e != nil {
			return e
		}
		if !bounded(*sender, 1, 64) {
			return errors.New("--sender required")
		}
		since := time.Now().UTC()
		if *inboundSince != "" {
			v, e := time.Parse(time.RFC3339, *inboundSince)
			if e != nil || v.After(since) || !*inbound {
				return errors.New("--inbound-since requires --inbound and a past RFC3339 timestamp")
			}
			since = v
		}
		err := s.mutation(ctx, cmd, *sender, `INSERT INTO customer_senders(customer_id,sender_id,inbound_enabled,valid_from) VALUES($1,$2,$3,$4) ON CONFLICT(customer_id,sender_id) DO UPDATE SET enabled=true,inbound_enabled=customer_senders.inbound_enabled OR EXCLUDED.inbound_enabled,valid_from=CASE WHEN NOT customer_senders.inbound_enabled AND EXCLUDED.inbound_enabled THEN EXCLUDED.valid_from ELSE customer_senders.valid_from END`, *customer, *sender, *inbound, since)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "one_sender_owner" {
			return problem(409, "SENDER_ALREADY_ASSIGNED", "Another customer owns this sender.")
		}
		return err
	case "sender-unassign":
		if e := needCustomer(); e != nil {
			return e
		}
		return s.mutation(ctx, cmd, *sender, `UPDATE customer_senders SET enabled=false WHERE customer_id=$1 AND sender_id=$2`, *customer, *sender)
	case "sender-disable", "sender-enable":
		return s.mutation(ctx, cmd, *sender, `UPDATE senders SET active=$2 WHERE id=$1`, *sender, cmd == "sender-enable")
	case "sender-list":
		return s.list(ctx, `SELECT id,service_number,label,active FROM senders ORDER BY id`)
	case "sender-assignments":
		if e := needCustomer(); e != nil {
			return e
		}
		return s.list(ctx, `SELECT sender_id,enabled,inbound_enabled,valid_from FROM customer_senders WHERE customer_id=$1 ORDER BY sender_id`, *customer)
	case "status-recheck":
		if !uuidRE.MatchString(*message) {
			return errors.New("--message UUID required")
		}
		return s.statusRecheck(ctx, *message)
	case "unknown-list":
		return s.list(ctx, `SELECT id::text,customer_id::text,provider_customer_id,status,created_at,submitted_at FROM messages WHERE status IN ('submission_unknown','manual_review') OR verification_state='manual_review' ORDER BY created_at LIMIT 1000`)
	case "provider-balance":
		if c.ProviderKey == "" {
			return errors.New("CANDOO_API_KEY missing")
		}
		v, e := newCandoo(c).balance(ctx)
		if e != nil {
			return e
		}
		fmt.Println(v)
		return nil
	default:
		return errors.New("unknown admin command")
	}
}
