package main

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type panelView struct{ permission, query, sort string }

// Only these projections may leave PostgreSQL. All views have a unique id.
var panelViews = map[string]panelView{
	"customers":            {"customers.read", "SELECT id,name,active,created_at FROM customers", "name"},
	"keys":                 {"keys.read", "SELECT id,customer_id,prefix,scopes,active,expires_at,created_at FROM api_keys", "created_at"},
	"senders":              {"senders.read", "SELECT id,service_number,label,active FROM senders", "label"},
	"senders/history":      {"senders.read", "SELECT assignment_id AS id,sender_id,customer_id,enabled,valid_from,valid_until FROM customer_senders", "valid_from"},
	"providers":            {"providers.read", `SELECT k.id,k.label,k.enabled,k.is_global,a.customer_id,v.created_at FROM provider_credentials k JOIN provider_versions v ON v.credential_id=k.id AND retired_at IS NULL LEFT JOIN provider_credential_assignments a ON a.credential_id=k.id AND a.unassigned_at IS NULL`, "label"},
	"pricing":              {"pricing.read", "SELECT id,customer_id,unit_price_toman::text,effective_from,effective_until,actor FROM customer_message_prices", "effective_from"},
	"wallets":              {"wallets.read", "SELECT customer_id AS id,balance_toman::text,updated_at FROM customer_wallets", "updated_at"},
	"wallets/summary":      {"wallets.read", `SELECT 'TOMAN' AS id,count(*) AS wallets,coalesce(sum(balance_toman),0)::text AS balance_toman FROM customer_wallets`, "id"},
	"wallets/ledger":       {"wallets.read", "SELECT id,customer_id,sequence,amount_toman::text,balance_before_toman::text,balance_after_toman::text,operation,original_entry_id,actor,created_at FROM wallet_ledger", "created_at"},
	"wallets/reconcile":    {"wallets.reconcile", "SELECT kind||'/'||ref AS id,kind,ref FROM (" + reconciliationSQL + ") d(kind,ref)", "kind"},
	"messages":             {"messages.read", `SELECT id,customer_id,provider_customer_id::text,recipient,status,verification_state,financial_state,finalization_reason,charge_toman::text,(SELECT charge_entry_id FROM message_charges WHERE message_id=m.id) AS charge_entry_id,created_at,submitted_at FROM administration.outbound_metadata m`, "created_at"},
	"messages/review":      {"messages.read", `SELECT id,customer_id,provider_customer_id::text,status,verification_state,created_at,submitted_at FROM messages WHERE status IN ('submission_unknown','manual_review') OR verification_state='manual_review'`, "created_at"},
	"messages/history":     {"messages.read", "SELECT id,message_id,observed_at,provider_code,normalized_state,verification_state FROM status_history", "observed_at"},
	"inbound":              {"inbound.read", "SELECT id,sender_id,customer_id,sender,received_at FROM administration.inbound_metadata", "received_at"},
	"operations":           {"operations.read", `SELECT 'gateway' AS id,coalesce(observed_at>now()-interval '30 seconds',false) AS worker_recent,coalesce((` + processingReady + `),false) AS processing_ready,submit_waiting_since,status_waiting_since,sending_enabled,status_enabled,inbound_enabled,admission_open,admission AS admission_paused,inbound AS inbound_paused,(SELECT count(*) FROM message_jobs) AS jobs,(SELECT count(*) FROM provider_cooldowns WHERE blocked_until>now()) AS cooldowns,(SELECT max(window_start) FROM inbound_sync_state) AS inbound_checkpoint,(SELECT count(*) FROM customers) AS customers,(SELECT count(*) FROM messages WHERE verification_state='manual_review') AS reviews FROM operational_pauses LEFT JOIN gateway_activity USING(singleton)`, "id"},
	"operations/jobs":      {"operations.read", "SELECT message_id AS id,kind,due_at,lease_until,attempts,last_error_code FROM message_jobs", "due_at"},
	"operations/cooldowns": {"operations.read", "SELECT version_id::text||'/'||operation AS id,operation,blocked_until FROM provider_cooldowns WHERE blocked_until>now()", "blocked_until"},
	"audit":                {"audit.read", "SELECT id,at,actor,action,target,request_id,ip,method,agent,outcome,details FROM administration.events", "at"},
	"audit/legacy":         {"audit.read", "SELECT id,created_at,operation,object_id FROM admin_audit", "created_at"},
	"sessions":             {"self", "SELECT created AS id,seen,ip FROM administration.sessions WHERE account=$5::uuid AND seen>now()-make_interval(secs=>$6) AND created>now()-make_interval(secs=>$7)", "seen"},
}
var panelActions = map[string]string{
	"customer-create": "customers.create", "customer-rename": "customers.update", "customer-enable": "customers.manage", "customer-disable": "customers.manage",
	"key-issue": "keys.issue", "key-revoke": "keys.revoke",
	"sender-create": "senders.create", "sender-enable": "senders.manage", "sender-disable": "senders.manage", "sender-assign": "senders.assign", "sender-unassign": "senders.assign", "sender-reassign": "senders.reassign",
	"provider-key-create": "providers.create", "provider-key-rotate": "providers.rotate", "provider-key-reactivate": "providers.rotate", "provider-key-enable": "providers.manage", "provider-key-disable": "providers.manage", "provider-key-assign": "providers.assign", "provider-key-unassign": "providers.assign", "provider-key-reassign": "providers.reassign",
	"customer-price-set": "pricing.update", "wallet-adjust": "wallets.adjust", "wallet-topup": "wallets.topup", "status-recheck": "messages.recheck",
	"pause-admission": "configuration.update", "resume-admission": "configuration.update", "pause-inbound": "configuration.update", "resume-inbound": "configuration.update",
	"message-content": "messages.content", "inbound-content": "inbound.content",
}

func (a *panelRequest) business() (any, int) {
	if v, ok := panelViews[a.action]; ok {
		if v.permission != "self" && !a.can(v.permission) {
			return nil, 403
		}
		if a.reports != nil && v.permission != "self" {
			select {
			case a.reports <- struct{}{}:
				defer func() { <-a.reports }()
			default:
				return "REPORT_BUSY", 429
			}
		}
		return a.listView(v)
	}
	if a.action == "providers/balance" {
		if !a.can("providers.read") {
			return nil, 403
		}
		if !uuidRE.MatchString(a.input.Data.Key) {
			return nil, 400
		}
		a.target = a.input.Data.Key
		if !a.limit("balance:"+a.account, 5, 60) {
			return nil, 429
		}
		if a.checkpoint("balance_reserved") != nil {
			return nil, 503
		}
		out, e := a.store.operate(a.ctx, nil, "provider-balance", a.actor, a.input.Data)
		if a.resume() != nil {
			return nil, 503
		}
		if !a.session(false) || !a.can("providers.read") {
			return nil, 403
		}
		if e != nil {
			return nil, 503
		}
		return map[string]string{"balance": out.ID}, 200
	}
	op, ok := strings.CutPrefix(a.action, "actions/")
	perm, known := panelActions[op]
	if !ok || !known {
		return nil, 404
	}
	in := a.input.Data
	target := operationTarget(op, in)
	if uuidRE.MatchString(target) || strings.HasPrefix(op, "sender-") && safeSenderID(target) {
		a.target = target
	}
	if !a.writes || !a.can(perm) {
		return nil, 403
	}
	ids := a.input.IDs
	if len(ids) > 0 {
		if len(ids) > 25 || (perm != "customers.manage" && perm != "senders.manage") {
			return nil, 400
		}
		seen := map[string]bool{}
		for i, id := range ids {
			if perm == "customers.manage" {
				id = strings.ToLower(id)
				ids[i] = id
			}
			if seen[id] || !safeSenderID(id) || perm == "customers.manage" && !uuidRE.MatchString(id) {
				return nil, 400
			}
			seen[id] = true
		}
		a.details["ids"] = ids
	}
	if target != "" && a.target == "" {
		return nil, 400
	}
	if op == "key-issue" {
		seen := map[string]bool{}
		for _, scope := range strings.Split(in.Scopes, ",") {
			if !scopes[scope] || seen[scope] {
				return "INVALID_SCOPE", 400
			}
			if !a.can("keys.grant." + scope) {
				return "SCOPE_DENIED", 403
			}
			seen[scope] = true
		}
		if in.Expires != "" {
			if exp, e := time.Parse(time.RFC3339, in.Expires); e != nil || !exp.After(time.Now()) {
				return "INVALID_EXPIRY", 400
			}
		}
	}
	if in.Secret != "" {
		secret := strings.TrimSpace(in.Secret)
		if (op != "provider-key-create" && op != "provider-key-rotate" && op != "provider-key-reactivate") || secret == "" || strings.Contains(in.Reason, secret) || strings.Contains(in.Label, secret) {
			return nil, 400
		}
	}
	if !bounded(strings.TrimSpace(in.Reason), 3, 512) || !bounded(in.Reason, 3, 512) || strings.ContainsAny(in.Reason, "\r\n") {
		return nil, 400
	}
	if a.input.Prepare {
		a.details["stage"] = "review"
		return a.prepare()
	}
	if !a.confirmed() {
		return "CONFIRMATION_REQUIRED", 403
	}
	if !a.limit("step:"+a.account, 15, 300) {
		return nil, 429
	}
	if ok, err := a.totp(); err != nil {
		return nil, 503
	} else if !ok {
		_, status := a.failFactor()
		if status == 503 {
			return nil, 503
		}
		return "FRESH_TOTP_REQUIRED", 403
	}
	a.details["verification"] = "totp"
	// Do not replicate free text into the audit stream. A stable reference
	// allows an operator to match a known reason without disclosing its contents.
	a.details["reason_ref"] = a.mac("reason:" + in.Reason)
	if op == "key-issue" {
		a.details["scopes"] = in.Scopes
		a.details["expires"] = in.Expires
	}
	if in.Amount != 0 {
		a.details["amount_toman"] = in.Amount
	}
	if uuidRE.MatchString(in.Previous) {
		a.details["previous"] = in.Previous
	}
	if uuidRE.MatchString(in.Customer) {
		a.details["customer"] = in.Customer
	}
	if len(ids) > 0 {
		results := map[string]string{}
		changes := map[string]any{}
		succeeded := 0
		for _, id := range ids {
			if perm == "customers.manage" {
				in.Customer = id
			} else {
				in.Sender = id
			}
			out, err := a.store.operate(a.ctx, a.tx, op, a.actor, in)
			if err == nil {
				changes[id] = out.change
				results[id] = "ok"
				succeeded++
				continue
			}
			code, status := businessError(err)
			if status >= 500 {
				return nil, 503
			}
			results[id] = code
		}
		a.details["changes"] = changes
		a.details["batch"] = results
		status := 200
		if succeeded == 0 {
			status = 422
		} else if succeeded < len(ids) {
			status = 207
		}
		return map[string]any{"results": results, "succeeded": succeeded, "failed": len(ids) - succeeded}, status
	}
	if perm == "configuration.update" {
		col := "admission"
		if strings.HasSuffix(op, "inbound") {
			col = "inbound"
		}
		var old bool
		if e := a.tx.QueryRow(a.ctx, "SELECT "+col+" FROM operational_pauses FOR UPDATE").Scan(&old); e != nil {
			return nil, 503
		}
		paused := strings.HasPrefix(op, "pause-")
		if _, e := a.tx.Exec(a.ctx, "UPDATE operational_pauses SET "+col+"=$1", paused); e != nil {
			return nil, 503
		}
		a.target = col
		a.details["before"] = old
		a.details["after"] = paused
		return map[string]bool{"paused": paused}, 200
	}
	if strings.HasSuffix(op, "-content") {
		if !uuidRE.MatchString(in.Message) {
			return nil, 400
		}
		var body *string
		if e := a.tx.QueryRow(a.ctx, "SELECT administration.message_content($1,$2)", in.Message, op == "inbound-content").Scan(&body); e != nil {
			return nil, 503
		}
		if body == nil {
			return nil, 404
		}
		return map[string]string{"content": *body}, 200
	}
	out, e := a.store.operate(a.ctx, a.tx, op, a.actor, in)
	if e != nil {
		code, status := businessError(e)
		return code, status
	}
	if out.change != nil {
		a.details["change"] = out.change
	}
	if out.Replayed {
		a.details["idempotent_replay"] = true
	}
	if out.ID != "" {
		a.target = out.ID
	}
	return out, 200
}
func operationTarget(op string, in operationInput) string {
	switch {
	case strings.HasPrefix(op, "sender-"):
		return in.Sender
	case strings.HasPrefix(op, "provider-") || op == "key-revoke":
		return in.Key
	case strings.HasSuffix(op, "-content") || op == "status-recheck":
		return in.Message
	default:
		return in.Customer
	}
}
func (a *panelRequest) listView(v panelView) (any, int) {
	in := a.input
	if len(in.Query) > 128 || len(in.Filter) > 64 || len(in.Cursor) > 2048 {
		return nil, 400
	}
	pageSize := 50
	if in.PageSize != nil {
		pageSize = *in.PageSize
		if pageSize < 1 || pageSize > 100 {
			return nil, 400
		}
	}
	binding, _ := json.Marshal([]any{a.account, a.action, in.Sort, in.Desc, in.Query, in.Filter})
	sign := func(payload string) string { return a.mac("cursor:" + string(binding) + payload) }
	var cursor [2]string
	if in.Cursor != "" {
		payload, tag, ok := strings.Cut(in.Cursor, ".")
		if !ok || !hmac.Equal([]byte(tag), []byte(sign(payload))) {
			return nil, 400
		}
		b, e := base64.RawURLEncoding.DecodeString(payload)
		if e != nil || json.Unmarshal(b, &cursor) != nil {
			return nil, 400
		}
	}
	sort := v.sort
	if in.Sort == "id" {
		sort = "id"
	} else if in.Sort != "" && in.Sort != sort {
		return nil, 400
	}
	idType := "uuid"
	switch a.action {
	case "wallets/summary", "senders", "operations", "operations/cooldowns", "wallets/reconcile":
		idType = "text"
	case "messages/history", "senders/history", "audit", "audit/legacy":
		idType = "bigint"
	case "sessions":
		idType = "timestamptz"
	}
	sortType := "timestamptz"
	switch sort {
	case "name", "label", "kind":
		sortType = "text"
	case "id":
		sortType = idType
	}
	order, cmp := "ASC", ">"
	if in.Desc {
		order, cmp = "DESC", "<"
	}
	// Give PostgreSQL typed predicates for the common high-volume UUID lookups.
	filter := "($2='' OR EXISTS (SELECT FROM jsonb_each_text(to_jsonb(v)) f WHERE f.value=$2))"
	if uuidRE.MatchString(in.Filter) {
		switch a.action {
		case "messages/history":
			filter = "v.message_id=$2::uuid"
		case "messages/review", "keys":
			filter = "(v.id=$2::uuid OR v.customer_id=$2::uuid)"
		case "wallets/ledger":
			filter = "(v.id=$2::uuid OR v.customer_id=$2::uuid OR v.original_entry_id=$2::uuid)"
		case "wallets", "operations/jobs":
			filter = "v.id=$2::uuid"
		case "messages":
			filter = "(v.id=$2::uuid OR v.customer_id=$2::uuid OR v.charge_entry_id=$2::uuid)"
		case "inbound":
			filter = "(v.id=$2::uuid OR v.customer_id=$2::uuid OR v.sender_id=($2::uuid)::text)"
		}
	}
	// Values stay bound parameters. Identifiers come exclusively from panelViews.
	q := fmt.Sprintf(`SELECT row_to_json(v),v.%[1]s::text,v.id::text FROM (%[2]s) v
 WHERE ($1='' OR strpos(lower(row_to_json(v)::text),lower($1))>0)
 AND %[7]s
 AND ($4='' OR (v.%[1]s,v.id) %[3]s ((CASE WHEN $4='' THEN NULL ELSE $3::text END)::%[5]s,nullif($4,'')::%[6]s))
 ORDER BY v.%[1]s %[4]s,v.id %[4]s`, sort, v.query, cmp, order, sortType, idType, filter)
	args := []any{in.Query, in.Filter, cursor[0], cursor[1]}
	if v.permission == "self" {
		args = append(args, a.account, a.idle.Seconds(), a.lifetime.Seconds())
	}
	args = append(args, pageSize+1)
	q += fmt.Sprintf(" LIMIT $%d", len(args))
	rows, e := a.tx.Query(a.ctx, q, args...)
	if e != nil {
		return nil, 503
	}
	defer rows.Close()
	items := []json.RawMessage{}
	next := ""
	for rows.Next() {
		if len(items) == pageSize {
			b, _ := json.Marshal(cursor)
			next = base64.RawURLEncoding.EncodeToString(b)
			next += "." + sign(next)
			break
		}
		var b []byte
		if e = rows.Scan(&b, &cursor[0], &cursor[1]); e != nil {
			return nil, 503
		}
		items = append(items, b)
	}
	if rows.Err() != nil {
		return nil, 503
	}
	a.details["count"] = len(items)
	return map[string]any{"items": items, "next": next, "sort": sort, "page_size": pageSize}, 200
}

func safeSenderID(id string) bool { return bounded(id, 1, 64) && !strings.ContainsAny(id, "\n\r") }

func businessError(err error) (string, int) {
	var app *AppError
	var pg *pgconn.PgError
	switch {
	case errors.As(err, &app):
		if app.Status >= 500 {
			return "UNAVAILABLE", 503
		}
		return app.Code, app.Status
	case errors.Is(err, pgx.ErrNoRows):
		return "RESOURCE_NOT_FOUND", 404
	case errors.As(err, &pg):
		switch pg.Code {
		case "23505", "23P01", "23503":
			return "OPERATION_CONFLICT", 409
		case "23514", "22P02", "22003":
			return "INVALID_VALUE", 422
		}
		return "UNAVAILABLE", 503
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, pgx.ErrTxClosed):
		return "UNAVAILABLE", 503
	}
	return "INVALID_REQUEST", 400
}

// Only the keyed digest is persisted, including for write-only provider secrets.
func (a *panelRequest) intentProof(nonce string) []byte {
	payload, _ := json.Marshal([]any{"action-v1", a.account, a.token, a.action, a.input.Data, a.input.IDs, nonce})
	return digest(a.key, string(payload))
}
func (a *panelRequest) prepare() (any, int) {
	nonce := randomHex(32)
	token := digest(a.key, a.token)
	if _, e := a.tx.Exec(a.ctx, "DELETE FROM administration.confirmations WHERE session_token=$1", token); e != nil {
		return nil, 503
	}
	if _, e := a.tx.Exec(a.ctx, `INSERT INTO administration.confirmations VALUES($1,$2,clock_timestamp()+interval '2 minutes')`, token, a.intentProof(nonce)); e != nil {
		return nil, 503
	}
	return map[string]string{"intent": nonce}, 200
}
func (a *panelRequest) confirmed() bool {
	if len(a.input.Intent) != 64 {
		return false
	}
	tag, e := a.tx.Exec(a.ctx, `DELETE FROM administration.confirmations WHERE session_token=$1 AND proof=$2 AND expires>clock_timestamp()`, digest(a.key, a.token), a.intentProof(a.input.Intent))
	return e == nil && tag.RowsAffected() == 1
}
