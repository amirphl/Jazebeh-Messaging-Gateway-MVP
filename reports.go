package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const moneyCols = `financial_state,charge_toman,CASE WHEN financial_state='refunded' THEN charge_toman WHEN charge_toman IS NOT NULL THEN 0 END,status_finalized_at,(SELECT charge_entry_id::text FROM message_charges WHERE message_id=messages.id)`
const detailCols = `id::text,client_message_id,client_reference,sender_id,recipient,message_type,status,verification_state,created_at,submitted_at,provider_accepted_at,last_status_at,delivered_at,` + moneyCols

type scanner interface{ Scan(...any) error }

func scanDetail(r scanner) (Detail, error) {
	d := Detail{}
	e := r.Scan(&d.ID, &d.ClientID, &d.Reference, &d.Sender, &d.Recipient, &d.Type, &d.Status, &d.Verification, &d.Created, &d.Submitted, &d.ProviderAccepted, &d.LastStatus, &d.Delivered, &d.Financial, &d.ChargedAmountToman, &d.RefundedAmountToman, &d.StatusFinalizedAt, &d.ChargeEntryID)
	return d, e
}
func (s *Store) detail(ctx context.Context, tenant, id string) (Detail, error) {
	d, e := scanDetail(s.pool.QueryRow(ctx, `SELECT `+detailCols+` FROM messages WHERE customer_id=$1 AND id=$2`, tenant, id))
	if errors.Is(e, pgx.ErrNoRows) {
		return d, problem(404, "NOT_FOUND", "Message not found.")
	}
	if e != nil {
		return d, dbError(e)
	}
	return d, nil
}

type statusTarget struct {
	Deadline    *time.Time
	Version     string
	Detail      Detail
	Correlation int64
	ProviderID  *int64
}

func (s *Store) lookupStatusTargets(ctx context.Context, tenant string, l Lookup) ([]statusTarget, error) {
	if l.IDs == nil {
		l.IDs = []string{}
	}
	if l.ClientIDs == nil {
		l.ClientIDs = []string{}
	}
	pgIDs := make([]pgtype.UUID, 0, len(l.IDs))
	for _, id := range l.IDs {
		pgIDs = append(pgIDs, uuidValue(id))
	}
	rows, e := s.pool.Query(ctx, `SELECT `+detailCols+`,status_deadline_at,coalesce(version_id::text,''),provider_customer_id,provider_message_id FROM messages WHERE customer_id=$1 AND (id=ANY($2::uuid[]) OR client_message_id=ANY($3::text[])) ORDER BY created_at DESC,id DESC`, tenant, pgIDs, l.ClientIDs)
	if e != nil {
		return nil, dbError(e)
	}
	defer rows.Close()
	out := []statusTarget{}
	for rows.Next() {
		t := statusTarget{Detail: Detail{}}
		d := &t.Detail
		e = rows.Scan(&d.ID, &d.ClientID, &d.Reference, &d.Sender, &d.Recipient, &d.Type, &d.Status, &d.Verification, &d.Created, &d.Submitted, &d.ProviderAccepted, &d.LastStatus, &d.Delivered, &d.Financial, &d.ChargedAmountToman, &d.RefundedAmountToman, &d.StatusFinalizedAt, &d.ChargeEntryID, &t.Deadline, &t.Version, &t.Correlation, &t.ProviderID)
		if e != nil {
			return nil, dbError(e)
		}
		out = append(out, t)
	}
	if e = rows.Err(); e != nil {
		return nil, dbError(e)
	}
	return out, nil
}

func (s *Store) senders(ctx context.Context, tenant string) ([]Sender, error) {
	rows, e := s.pool.Query(ctx, `SELECT s.id,s.label,CASE WHEN s.active AND bool_or(cs.enabled) THEN 'active' ELSE 'disabled' END FROM customer_senders cs JOIN senders s ON s.id=cs.sender_id WHERE cs.customer_id=$1 GROUP BY s.id ORDER BY s.id`, tenant)
	if e != nil {
		return nil, dbError(e)
	}
	defer rows.Close()
	out := []Sender{}
	for rows.Next() {
		d := Sender{Channel: "sms"}
		if e = rows.Scan(&d.ID, &d.Label, &d.Status); e != nil {
			return nil, dbError(e)
		}
		out = append(out, d)
	}
	if e = rows.Err(); e != nil {
		return nil, dbError(e)
	}
	return out, nil
}

type Filter struct {
	From, To                                                 *time.Time
	Provider, Type, Sender, Status, Ref, Number, Granularity string
	IncludeBody                                              bool
	Limit                                                    int
	Cursor                                                   string
}

func parseFilter(q url.Values, route string) (Filter, error) {
	f := Filter{Limit: 100}
	allowed := map[string]bool{"from": true, "to": true, "sender_id": true}
	if route == "inbound" {
		allowed["from_number"] = true
	} else {
		for _, v := range []string{"provider_id", "message_type", "status", "client_reference"} {
			allowed[v] = true
		}
	}
	if route == "summary" {
		allowed["granularity"] = true
	} else {
		allowed["cursor"] = true
		allowed["limit"] = true
		if route == "reports" {
			allowed["include_body"] = true
		}
	}
	bad := func() (Filter, error) {
		return f, problem(400, "INVALID_FILTER", "Invalid report or pagination parameter.")
	}
	for k, v := range q {
		if !allowed[k] || len(v) != 1 || v[0] == "" {
			return bad()
		}
	}
	for _, k := range []string{"from", "to"} {
		v := q.Get(k)
		if v == "" {
			if route != "inbound" {
				return bad()
			}
			continue
		}
		t, e := time.Parse(time.RFC3339Nano, v)
		if e != nil {
			return bad()
		}
		t = t.UTC()
		if k == "from" {
			f.From = &t
		} else {
			f.To = &t
		}
	}
	if f.From != nil && f.To != nil && !f.From.Before(*f.To) {
		return bad()
	}
	f.Provider = q.Get("provider_id")
	f.Type = q.Get("message_type")
	f.Sender = q.Get("sender_id")
	f.Status = q.Get("status")
	f.Ref = q.Get("client_reference")
	f.Number = q.Get("from_number")
	f.Granularity = q.Get("granularity")
	f.Cursor = q.Get("cursor")
	if f.Type != "" {
		if _, ok := types[f.Type]; !ok {
			return bad()
		}
	}
	if f.Status != "" && !states[f.Status] {
		return bad()
	}
	if f.Ref != "" && !bounded(f.Ref, 1, 128) || len(f.Provider) > 128 || len(f.Sender) > 256 || len(f.Number) > 128 {
		return bad()
	}
	if route == "summary" && f.Granularity != "day" && f.Granularity != "week" && f.Granularity != "month" && f.Granularity != "total" {
		return bad()
	}
	if v := q.Get("limit"); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil || n < 1 || n > 1000 {
			return bad()
		}
		f.Limit = n
	}
	if v := q.Get("include_body"); v != "" {
		if v != "true" && v != "false" {
			return bad()
		}
		f.IncludeBody = v == "true"
	}
	return f, nil
}
func (f Filter) hash() string {
	f.Cursor = ""
	f.Limit = 0
	b, _ := json.Marshal(f)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type where struct {
	clauses []string
	args    []any
}

func (w *where) add(clause string, value any) {
	w.args = append(w.args, value)
	w.clauses = append(w.clauses, fmt.Sprintf(clause, len(w.args)))
}
func (w *where) text() string { return strings.Join(w.clauses, " AND ") }
func (f Filter) where(tenant, route string) where {
	w := where{}
	w.add("customer_id=$%d", tenant)
	col := "created_at"
	if route == "inbound" {
		col = "received_at"
	}
	if f.From != nil {
		w.add(col+">=$%d", *f.From)
	}
	if f.To != nil {
		w.add(col+"<$%d", *f.To)
	}
	for _, p := range []struct{ col, v string }{{"provider_id", f.Provider}, {"message_type", f.Type}, {"sender_id", f.Sender}, {"status", f.Status}, {"client_reference", f.Ref}, {"from_number", f.Number}} {
		if p.v != "" {
			w.add(p.col+"=$%d", p.v)
		}
	}
	return w
}
func (s *Store) pageWhere(tenant, route string, f Filter) (where, error) {
	w := f.where(tenant, route)
	col := "created_at"
	if route == "inbound" {
		col = "received_at"
	}
	if f.Cursor != "" {
		c, e := decodeCursor(s.cfg.CursorKey, f.Cursor, tenant, route, f.hash())
		if e != nil {
			return w, problem(400, "INVALID_CURSOR", "Cursor is invalid for this query.")
		}
		w.args = append(w.args, c.Time, c.ID)
		w.clauses = append(w.clauses, fmt.Sprintf("(%s,id)<($%d,$%d::uuid)", col, len(w.args)-1, len(w.args)))
	}
	return w, nil
}

type Page[T any] struct {
	Items []T     `json:"items"`
	Next  *string `json:"next_cursor"`
}

func (s *Store) report(ctx context.Context, tenant string, f Filter) (Page[ReportItem], error) {
	out := Page[ReportItem]{Items: []ReportItem{}}
	w, e := s.pageWhere(tenant, "reports", f)
	if e != nil {
		return out, e
	}
	body := "NULL::text"
	if f.IncludeBody {
		body = "body"
	}
	w.args = append(w.args, f.Limit+1)
	sql := fmt.Sprintf(`SELECT id::text,client_message_id,client_reference,created_at,sender_id,recipient,%s,message_type,status,provider_id,`+moneyCols+` FROM messages WHERE %s ORDER BY created_at DESC,id DESC LIMIT $%d`, body, w.text(), len(w.args))
	rows, e := s.pool.Query(ctx, sql, w.args...)
	if e != nil {
		return out, dbError(e)
	}
	defer rows.Close()
	for rows.Next() {
		d := ReportItem{}
		if e = rows.Scan(&d.ID, &d.ClientID, &d.Reference, &d.Created, &d.Sender, &d.Recipient, &d.Body, &d.Type, &d.Status, &d.Provider, &d.Financial, &d.ChargedAmountToman, &d.RefundedAmountToman, &d.StatusFinalizedAt, &d.ChargeEntryID); e != nil {
			return out, dbError(e)
		}
		out.Items = append(out.Items, d)
	}
	if e = rows.Err(); e != nil {
		return out, dbError(e)
	}
	if len(out.Items) > f.Limit {
		out.Items = out.Items[:f.Limit]
		d := out.Items[len(out.Items)-1]
		v := encodeCursor(s.cfg.CursorKey, Cursor{tenant, "reports", f.hash(), d.Created, d.ID})
		out.Next = &v
	}
	return out, nil
}

func (s *Store) inbound(ctx context.Context, tenant string, f Filter) (Page[InboundItem], error) {
	out := Page[InboundItem]{Items: []InboundItem{}}
	w, e := s.pageWhere(tenant, "inbound", f)
	if e != nil {
		return out, e
	}
	w.args = append(w.args, f.Limit+1)
	rows, e := s.pool.Query(ctx, fmt.Sprintf(`SELECT id::text,sender_id,from_number,message,received_at FROM inbound_messages WHERE %s ORDER BY received_at DESC,id DESC LIMIT $%d`, w.text(), len(w.args)), w.args...)
	if e != nil {
		return out, dbError(e)
	}
	defer rows.Close()
	for rows.Next() {
		var d InboundItem
		if e = rows.Scan(&d.ID, &d.Sender, &d.From, &d.Message, &d.Received); e != nil {
			return out, dbError(e)
		}
		out.Items = append(out.Items, d)
	}
	if e = rows.Err(); e != nil {
		return out, dbError(e)
	}
	if len(out.Items) > f.Limit {
		out.Items = out.Items[:f.Limit]
		d := out.Items[len(out.Items)-1]
		v := encodeCursor(s.cfg.CursorKey, Cursor{tenant, "inbound", f.hash(), d.Received, d.ID})
		out.Next = &v
	}
	return out, nil
}

func (s *Store) summary(ctx context.Context, tenant string, f Filter) (Summary, error) {
	out := Summary{f.Granularity, "TOMAN", []SummaryBucket{}}
	w := f.where(tenant, "summary")
	bucket := ""
	group := " GROUP BY 1 ORDER BY 1"
	if f.Granularity == "total" {
		w.args = append(w.args, *f.From)
		bucket = fmt.Sprintf("$%d::timestamptz", len(w.args))
		group = ""
	} else {
		bucket = "date_trunc('" + f.Granularity + "',created_at,'UTC')"
	}
	sql := `SELECT ` + bucket + `,count(*),count(*) FILTER(WHERE status='delivered'),count(*) FILTER(WHERE status='failed'),count(*) FILTER(WHERE status='blacklisted'),count(*) FILTER(WHERE status='provider_rejected'),count(*) FILTER(WHERE status NOT IN('delivered','failed','blacklisted','provider_rejected')),
 count(submitted_at),count(provider_accepted_at),count(*) FILTER(WHERE verification_state='manual_review'),
 count(status_finalized_at),count(*) FILTER(WHERE status_finalized_at IS NULL AND verification_state<>'manual_review'),
 coalesce(sum(charge_toman),0),coalesce(sum(charge_toman) FILTER(WHERE financial_state='refunded'),0),
 count(*) FILTER(WHERE status_finalized_at IS NOT NULL AND submitted_at IS NOT NULL),
 count(*) FILTER(WHERE status_finalized_at IS NOT NULL AND status='delivered' AND submitted_at IS NOT NULL)
 FROM messages WHERE ` + w.text() + group
	rows, e := s.pool.Query(ctx, sql, w.args...)
	if e != nil {
		return out, dbError(e)
	}
	defer rows.Close()
	for rows.Next() {
		var b SummaryBucket
		var settled, delivered int64
		if e = rows.Scan(&b.Period, &b.Total, &b.Delivered, &b.Failed, &b.Blacklisted, &b.Rejected, &b.Pending, &b.ProviderSubmitted, &b.ProviderAccepted, &b.ManualReview, &b.Finalized, &b.Outstanding, &b.ChargedAmountToman, &b.RefundedAmountToman, &settled, &delivered); e != nil {
			return out, dbError(e)
		}
		net := *b.ChargedAmountToman - *b.RefundedAmountToman
		b.NetAmountToman = &net
		if settled > 0 {
			success := 100 * float64(delivered) / float64(settled)
			failure := 100 - success
			b.DeliveryPercentage = &success
			b.FailurePercentage = &failure
		}
		out.Buckets = append(out.Buckets, b)
	}
	if e = rows.Err(); e != nil {
		return out, dbError(e)
	}
	return out, nil
}
