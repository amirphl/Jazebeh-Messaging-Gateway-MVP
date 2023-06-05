package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type quote struct {
	ID          string
	Unit, Total int64
}
type pricingRule interface{ calculate(int) (int64, error) }
type fixedPrice int64

func (p fixedPrice) calculate(n int) (int64, error) {
	if n <= 0 || p <= 0 || int64(p) > math.MaxInt64/int64(n) {
		return 0, problem(422, "AMOUNT_OVERFLOW", "Invalid total price.")
	}
	return int64(p) * int64(n), nil
}
func currentPrice(ctx context.Context, tx pgx.Tx, customer string, n int) (quote, error) {
	var q quote
	e := tx.QueryRow(ctx, `SELECT id::text,unit_price_toman FROM customer_message_prices WHERE customer_id=$1 AND effective_until IS NULL FOR SHARE`, customer).Scan(&q.ID, &q.Unit)
	if errors.Is(e, pgx.ErrNoRows) {
		return q, problem(409, "PRICING_NOT_CONFIGURED", "Contact support to configure pricing.")
	}
	if e != nil {
		return q, e
	}
	var rule pricingRule = fixedPrice(q.Unit)
	q.Total, e = rule.calculate(n)
	return q, e
}

func (s *Store) financialCommand(ctx context.Context, cmd, customer, actor, reason, key, original string, amount int64) error {
	if !uuidRE.MatchString(customer) || actor == "" || amount == 0 {
		return errors.New("customer, actor and nonzero amount required")
	}
	tx, e := s.beginOperation(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	var ref string
	if cmd == "customer-price-set" {
		if amount < 0 {
			return errors.New("negative price")
		}
		if e = tx.QueryRow(ctx, `SELECT id::text FROM customers WHERE id=$1 FOR UPDATE`, customer).Scan(&ref); e != nil {
			return e
		}
		var previous *int64
		if e = tx.QueryRow(ctx, `UPDATE customer_message_prices SET effective_until=clock_timestamp() WHERE customer_id=$1 AND effective_until IS NULL RETURNING unit_price_toman`, customer).Scan(&previous); e != nil && !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		s.recordChange("unit_price_toman", previous, amount)
		e = tx.QueryRow(ctx, `INSERT INTO customer_message_prices(customer_id,unit_price_toman,actor,effective_from) VALUES($1,$2,$3,clock_timestamp()) RETURNING id::text`, customer, amount, actor).Scan(&ref)
	} else {
		if !bounded(reason, 1, 512) || !bounded(key, 1, 128) {
			return errors.New("reason and idempotency key required")
		}
		operation := "adjustment"
		if cmd == "wallet-topup" {
			if amount < 0 || original != "" {
				return errors.New("invalid top-up")
			}
			operation = "top_up"
		}
		key = "admin:" + key
		if e = tx.QueryRow(ctx, `SELECT customer_id::text FROM customer_wallets WHERE customer_id=$1 FOR UPDATE`, customer).Scan(&ref); e != nil {
			return e
		}
		var same bool
		e = tx.QueryRow(ctx, `SELECT id::text,operation=$3 AND amount_toman=$4 AND description=$5 AND actor=$6 AND original_entry_id IS NOT DISTINCT FROM nullif($7,'')::uuid FROM wallet_ledger WHERE customer_id=$1 AND operation_key=$2`, customer, key, operation, amount, reason, actor, original).Scan(&ref, &same)
		if e == nil {
			if !same {
				return problem(409, "IDEMPOTENCY_CONFLICT", "Different operation")
			}
			if s.result != nil {
				s.result.ID = ref
				s.result.Replayed = true
			}
			return nil
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		var before, after int64
		e = tx.QueryRow(ctx, `INSERT INTO wallet_ledger(customer_id,operation_key,operation,amount_toman,description,actor,original_entry_id) VALUES($1,$2,$3,$4,$5,$6,nullif($7,'')::uuid) RETURNING id::text,balance_before_toman,balance_after_toman`, customer, key, operation, amount, reason, actor, original).Scan(&ref, &before, &after)
		s.recordChange("balance_toman", before, after)
	}
	if e != nil {
		return dbError(e)
	}
	if _, e = tx.Exec(ctx, `INSERT INTO admin_audit(operation,object_id) VALUES($1,$2)`, cmd, ref); e != nil {
		return e
	}
	if e = tx.Commit(ctx); e == nil {
		if s.result != nil {
			s.result.ID = ref
		}
	}
	return e
}

func (s *Store) account(ctx context.Context, customer string, balance bool, q url.Values) (any, error) {
	invalid := problem(400, "INVALID_FILTER", "Invalid account query.")
	for k, v := range q {
		if balance || len(v) != 1 || k != "limit" && k != "cursor" {
			return nil, invalid
		}
	}
	if balance {
		b := WalletBalance{Currency: "TOMAN"}
		if e := s.pool.QueryRow(ctx, `SELECT balance_toman,now() FROM customer_wallets WHERE customer_id=$1`, customer).Scan(&b.TotalAmountToman, &b.AsOf); e != nil {
			return nil, dbError(e)
		}
		b.AvailableAmountToman = b.TotalAmountToman
		return b, nil
	}
	limit := 100
	if q.Has("limit") {
		n, e := strconv.Atoi(q.Get("limit"))
		if e != nil || n < 1 || n > 1000 {
			return nil, invalid
		}
		limit = n
	}
	var cursor any
	if q.Has("cursor") {
		c, e := decodeCursor(s.cfg.CursorKey, q.Get("cursor"), customer, "ledger", "")
		if e != nil {
			return nil, invalid
		}
		cursor = c.ID
	}
	rows, e := s.pool.Query(ctx, `SELECT id::text,journal_id::text,operation,amount_toman,created_at,coalesce(message_id,send_request_id)::text,balance_before_toman,balance_after_toman,status,original_entry_id::text
 FROM wallet_ledger WHERE customer_id=$1 AND sequence<=coalesce((SELECT sequence-1 FROM wallet_ledger WHERE customer_id=$1 AND id=$2),9223372036854775807) ORDER BY sequence DESC LIMIT $3`, customer, cursor, limit+1)
	if e != nil {
		return nil, dbError(e)
	}
	defer rows.Close()
	page := LedgerPage{Items: []LedgerEntry{}}
	for rows.Next() {
		var d LedgerEntry
		d.Currency = "TOMAN"
		if e = rows.Scan(&d.EntryID, &d.JournalID, &d.Operation, &d.AmountToman, &d.CreatedAt, &d.Reference, &d.BalanceBeforeToman, &d.BalanceAfterToman, &d.Status, &d.OriginalEntryID); e != nil {
			return nil, dbError(e)
		}
		page.Items = append(page.Items, d)
	}
	if e = rows.Err(); e != nil {
		return nil, dbError(e)
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		d := page.Items[limit-1]
		v := encodeCursor(s.cfg.CursorKey, Cursor{customer, "ledger", "", d.CreatedAt, d.EntryID})
		page.NextCursor = &v
	}
	return page, nil
}

const reconciliationSQL = `WITH movements AS (
 SELECT *,row_number() OVER(PARTITION BY customer_id ORDER BY sequence) expected_sequence,lag(balance_after_toman,1,0::bigint) OVER(PARTITION BY customer_id ORDER BY sequence) previous FROM wallet_ledger
), allocations AS (SELECT charge_entry_id,sum(amount_toman) total FROM message_charges GROUP BY charge_entry_id)
SELECT 'wallet',w.customer_id::text FROM customer_wallets w LEFT JOIN wallet_ledger l USING(customer_id)
GROUP BY w.customer_id HAVING w.balance_toman<>coalesce(sum(amount_toman),0) OR w.last_entry_sequence<>count(l.id)
UNION ALL SELECT 'entry',id::text FROM movements LEFT JOIN allocations ON charge_entry_id=id
 WHERE sequence<>expected_sequence OR previous<>balance_before_toman OR operation='message_charge' AND total IS DISTINCT FROM -amount_toman
UNION ALL SELECT 'message',m.id::text FROM messages m LEFT JOIN message_charges a ON a.message_id=m.id
 LEFT JOIN wallet_ledger l ON l.message_id=m.id AND l.operation='refund'
 LEFT JOIN wallet_ledger debit ON debit.id=a.charge_entry_id
 LEFT JOIN send_requests request ON request.id=debit.send_request_id
 WHERE m.charge_toman IS DISTINCT FROM a.amount_toman OR (m.financial_state='refunded')<>(l.id IS NOT NULL)
 OR (a.message_id IS NOT NULL AND (debit.operation IS DISTINCT FROM 'message_charge'
     OR request.idempotency_key IS DISTINCT FROM m.idempotency_key OR request.customer_id IS DISTINCT FROM m.customer_id))
 OR (m.charge_toman IS NULL)<>(m.financial_state='unbilled')
 OR (m.charge_toman IS NOT NULL AND (m.financial_state='review')<>(m.verification_state='manual_review' AND m.status_finalized_at IS NULL))
 OR (l.id IS NOT NULL AND (l.amount_toman IS DISTINCT FROM m.charge_toman OR m.status_finalized_at IS NULL
     OR m.status NOT IN ('failed','blacklisted','provider_rejected') OR l.original_entry_id IS DISTINCT FROM a.charge_entry_id))
 OR (m.charge_toman IS NOT NULL AND m.status_finalized_at IS NOT NULL AND m.status IN ('failed','blacklisted','provider_rejected') AND l.id IS NULL)`

func (s *Store) reconcile(ctx context.Context) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	rows, e := s.pool.Query(c, reconciliationSQL)
	if e != nil {
		return e
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var kind, id string
		if e = rows.Scan(&kind, &id); e != nil {
			return e
		}
		n++
		if n <= 100 {
			fmt.Println("reconciliation discrepancy", kind, id)
		}
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if n > 0 {
		return fmt.Errorf("%d discrepancies", n)
	}
	return nil
}
