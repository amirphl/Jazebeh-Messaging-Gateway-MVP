package main

import (
	"context"
	"crypto/hmac"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

type AppError struct {
	Status       int
	Code, Detail string
}

func (e *AppError) Error() string                   { return e.Code }
func problem(status int, code, detail string) error { return &AppError{status, code, detail} }
func dbError(err error) error {
	var p *pgconn.PgError
	if errors.As(err, &p) {
		if p.Code == "P0402" {
			slog.Info("wallet debit declined", "reason", "insufficient_balance")
			return problem(402, "INSUFFICIENT_BALANCE", "Wallet cannot cover the full request.")
		}
		if p.Code == "22003" {
			return problem(422, "AMOUNT_OVERFLOW", "Amount exceeds supported range.")
		}
		if p.Code == "23505" && p.ConstraintName == "messages_customer_id_client_message_id_key" {
			return problem(409, "DUPLICATE_CLIENT_MESSAGE_ID", "A client message ID is already in use.")
		}
		slog.Warn("database operation failed", "sqlstate", p.Code)
		if p.Code == "57014" || p.Code == "55P03" {
			return problem(503, "DATABASE_BUSY", "Retry using the same idempotency key.")
		}
	}
	return problem(503, "DATABASE_UNAVAILABLE", "Database operation could not be completed. Retry safely.")
}

type Store struct {
	pool    *pgxpool.Pool
	adminTx pgx.Tx
	result  *operationResult
	cfg     Config
}

func openStore(ctx context.Context, c Config) (*Store, error) {
	pc, e := pgxpool.ParseConfig(c.DBURL)
	if e != nil {
		return nil, errors.New("invalid database configuration")
	}
	pc.MaxConns = int32(c.PoolMax)
	pc.MinConns = int32(c.PoolMin)
	pc.MaxConnLifetime = time.Hour
	pc.MaxConnIdleTime = 5 * time.Minute
	pc.ConnConfig.ConnectTimeout = 5 * time.Second
	if pc.ConnConfig.RuntimeParams == nil {
		pc.ConnConfig.RuntimeParams = map[string]string{}
	}
	pc.ConnConfig.RuntimeParams["timezone"] = "UTC"
	pc.ConnConfig.RuntimeParams["application_name"] = "jazebeh"
	p, e := pgxpool.NewWithConfig(ctx, pc)
	if e != nil {
		return nil, errors.New("database pool initialization failed")
	}
	if e = p.Ping(ctx); e != nil {
		p.Close()
		return nil, errors.New("database unavailable")
	}
	return &Store{pool: p, cfg: c}, nil
}
func rollback(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}
func (s *Store) migrate(ctx context.Context) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(861927121)`); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations(version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); e != nil {
		return e
	}
	files, e := migrationFS.ReadDir("migrations")
	if e != nil {
		return e
	}
	for _, f := range files {
		var exists bool
		if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=$1)`, f.Name()).Scan(&exists); e != nil {
			return e
		}
		if exists {
			continue
		}
		b, e := migrationFS.ReadFile("migrations/" + f.Name())
		if e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, string(b)); e != nil {
			return fmt.Errorf("migration %s: %w", f.Name(), e)
		}
		if f.Name() == "004_prepaid.sql" {
			if _, e = tx.Exec(ctx, `UPDATE messages SET status_deadline_at=submitted_at+$1::bigint*interval '1 millisecond' WHERE submitted_at IS NOT NULL`, s.cfg.UnknownAfter.Milliseconds()); e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, `UPDATE message_jobs j SET due_at=least(m.status_deadline_at,CASE WHEN kind='reconcile' THEN now() ELSE m.submitted_at+$1::bigint*interval '1 millisecond' END) FROM messages m WHERE m.id=j.message_id AND j.kind<>'submit'`, s.cfg.VerifyAfter.Milliseconds()); e != nil {
				return e
			}
		}
		if f.Name() == "001_init.sql" {
			start := s.cfg.CorrelationStart
			if start == 0 {
				v, e := strconv.ParseUint(randomHex(8), 16, 64)
				if e != nil {
					return e
				}
				start = int64(v%7000000000000000) + 1000000000000000
			}
			if _, e = tx.Exec(ctx, `SELECT setval('provider_correlation',$1::bigint,false)`, start); e != nil {
				return e
			}
		}
		if _, e = tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES($1)`, f.Name()); e != nil {
			return e
		}
	}
	if e = s.checkMaster(ctx, tx, true); e != nil {
		return e
	}
	if e = s.checkPepper(ctx, tx); e != nil {
		return e
	}
	if e = s.syncGlobal(ctx, tx); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

type Auth struct {
	Customer, Key string
	Scopes        []string
}

func (a Auth) has(scope string) bool {
	for _, v := range a.Scopes {
		if v == scope {
			return true
		}
	}
	return false
}
func (s *Store) authenticate(ctx context.Context, key string) (Auth, error) {
	var a Auth
	p := keyPrefix(key)
	if p == "" {
		return a, problem(401, "UNAUTHORIZED", "Invalid API key.")
	}
	var hash []byte
	e := s.pool.QueryRow(ctx, `SELECT k.customer_id::text,k.id::text,k.scopes,k.digest FROM api_keys k JOIN customers c ON c.id=k.customer_id WHERE k.prefix=$1 AND k.active AND c.active AND (k.expires_at IS NULL OR k.expires_at>now())`, p).Scan(&a.Customer, &a.Key, &a.Scopes, &hash)
	if errors.Is(e, pgx.ErrNoRows) {
		return a, problem(401, "UNAUTHORIZED", "Invalid API key.")
	}
	if e != nil {
		return a, dbError(e)
	}
	if !hmac.Equal(hash, digest(s.cfg.Pepper, key)) {
		return Auth{}, problem(401, "UNAUTHORIZED", "Invalid API key.")
	}
	return a, nil
}
func transientConflict(err error) bool {
	var p *pgconn.PgError
	return errors.As(err, &p) && (p.Code == "40P01" || p.Code == "40001")
}

// Only retry transactions PostgreSQL explicitly aborted. A lost commit response
// must go through the normal idempotent replay path.
func retryTransaction(ctx context.Context, run func() error) error {
	for attempt := 0; ; attempt++ {
		err := run()
		if !transientConflict(err) || attempt >= 2 {
			return err
		}
		if !sleep(ctx, time.Duration(10<<attempt)*time.Millisecond) {
			return ctx.Err()
		}
	}
}

func (s *Store) accept(ctx context.Context, a Auth, op, key, requestID string, items []SendMessage, admit bool) ([]byte, error) {
	var response []byte
	err := retryTransaction(ctx, func() error {
		var e error
		response, e = s.acceptOnce(ctx, a, op, key, requestID, items, admit)
		return e
	})
	var p *AppError
	if err != nil && !errors.As(err, &p) {
		return nil, dbError(err)
	}
	return response, err
}

func (s *Store) acceptOnce(ctx context.Context, a Auth, op, key, requestID string, items []SendMessage, admit bool) ([]byte, error) {
	hash := canonical(op, items)
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return nil, e
	}
	defer rollback(tx)
	if _, e = tx.Exec(ctx, `SET LOCAL synchronous_commit=on`); e != nil {
		return nil, e
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	tag, e := tx.Exec(ctx, `INSERT INTO send_requests(customer_id,idempotency_key,operation,canonical_hash,request_id,accepted_at) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, a.Customer, key, op, hash, requestID, now)
	if e != nil {
		return nil, e
	}
	if tag.RowsAffected() == 0 {
		var old []byte
		var result []byte
		var oldOp string
		e = tx.QueryRow(ctx, `SELECT canonical_hash,response,operation FROM send_requests WHERE customer_id=$1 AND idempotency_key=$2`, a.Customer, key).Scan(&old, &result, &oldOp)
		if e != nil {
			return nil, e
		}
		if !hmac.Equal(old, hash) || oldOp != op {
			return nil, problem(409, "IDEMPOTENCY_CONFLICT", "Idempotency key was already used with a different payload.")
		}
		if len(result) == 0 {
			return nil, problem(503, "ACCEPTANCE_UNCERTAIN", "Retry the same idempotency key.")
		}
		return result, nil
	}
	if !admit {
		return nil, problem(503, "ADMISSION_CLOSED", "New acceptance is temporarily disabled.")
	}
	// Lock only the relevant authorization records. Sorted sender IDs avoid lock-order deadlocks.
	var active bool
	e = tx.QueryRow(ctx, `SELECT active FROM customers WHERE id=$1 FOR SHARE`, a.Customer).Scan(&active)
	if e != nil {
		if errors.Is(e, pgx.ErrNoRows) {
			return nil, problem(403, "CUSTOMER_DISABLED", "Customer is disabled.")
		}
		return nil, e
	}
	if !active {
		return nil, problem(403, "CUSTOMER_DISABLED", "Customer is disabled.")
	}
	var keyOK bool
	e = tx.QueryRow(ctx, `SELECT active AND (expires_at IS NULL OR expires_at>now()) AND 'messages:send'=ANY(scopes) FROM api_keys WHERE id=$1 AND customer_id=$2 FOR SHARE`, a.Key, a.Customer).Scan(&keyOK)
	if e != nil {
		if errors.Is(e, pgx.ErrNoRows) {
			return nil, problem(403, "FORBIDDEN", "API key is not authorized.")
		}
		return nil, e
	}
	if !keyOK {
		return nil, problem(403, "FORBIDDEN", "API key is not authorized.")
	}
	ids := []string{}
	wanted := map[string]bool{}
	for _, m := range items {
		if !wanted[m.SenderID] {
			ids = append(ids, m.SenderID)
			wanted[m.SenderID] = true
		}
	}
	sort.Strings(ids)
	rows, e := tx.Query(ctx, `SELECT s.id,s.service_number FROM senders s JOIN customer_senders cs ON cs.sender_id=s.id WHERE cs.customer_id=$1 AND cs.enabled AND s.active AND s.id=ANY($2::text[]) ORDER BY s.id FOR SHARE OF s,cs`, a.Customer, ids)
	if e != nil {
		return nil, e
	}
	sources := map[string]string{}
	for rows.Next() {
		var id, num string
		if e = rows.Scan(&id, &num); e != nil {
			rows.Close()
			return nil, e
		}
		sources[id] = num
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	if len(sources) != len(ids) {
		return nil, problem(403, "SENDER_NOT_ASSIGNED", "One or more senders are not assigned or active.")
	}
	var enabled bool
	if e = tx.QueryRow(ctx, `SELECT k.enabled FROM customer_routes r JOIN provider_credentials k ON k.id=r.credential_id WHERE r.customer_id=$1 FOR SHARE OF k`, a.Customer).Scan(&enabled); e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return nil, e
	}
	if !enabled {
		return nil, problem(503, "SENDING_UNAVAILABLE", "Sending is temporarily unavailable.")
	}
	price, e := currentPrice(ctx, tx, a.Customer, len(items))
	if e != nil {
		return nil, e
	}
	accepted := make([]Accepted, 0, len(items))
	data := make([][]any, 0, len(items))
	jobs := make([][]any, 0, len(items))
	for _, m := range items {
		id := uuid()
		data = append(data, []any{id, a.Customer, m.ClientID, key, m.SenderID, sources[m.SenderID], m.Recipient, m.Body, m.Type, m.Reference, m.Options.Retry, m.Options.Validity, now, price.Unit, "charged"})
		jobs = append(jobs, []any{id, "submit", now})
		accepted = append(accepted, Accepted{id, m.ClientID, "accepted", "/v1/messages/" + id})
	}
	// UUID text values use explicit pgtype.UUID for binary COPY (pgx binary UUID codec).
	for _, r := range data {
		r[0] = uuidValue(r[0].(string))
		r[1] = uuidValue(r[1].(string))
	}
	for _, r := range jobs {
		r[0] = uuidValue(r[0].(string))
	}
	_, e = tx.CopyFrom(ctx, pgx.Identifier{"messages"}, []string{"id", "customer_id", "client_message_id", "idempotency_key", "sender_id", "source_number", "recipient", "body", "message_type", "client_reference", "retry_count", "validity_seconds", "created_at", "charge_toman", "financial_state"}, pgx.CopyFromRows(data))
	if e != nil {
		return nil, e
	}
	_, e = tx.CopyFrom(ctx, pgx.Identifier{"message_jobs"}, []string{"message_id", "kind", "due_at"}, pgx.CopyFromRows(jobs))
	if e != nil {
		return nil, e
	}
	postingStarted := time.Now()
	if _, e = tx.Exec(ctx, `WITH debit AS (
 INSERT INTO wallet_ledger(customer_id,operation,amount_toman,send_request_id,operation_key,description,actor,metadata)
 SELECT customer_id,'message_charge',$3,id,'charge:'||id,'Message acceptance',$4,jsonb_build_object('count',$5::int)
 FROM send_requests WHERE customer_id=$1 AND idempotency_key=$2 RETURNING id)
 INSERT INTO message_charges(message_id,customer_id,charge_entry_id,price_id,amount_toman)
 SELECT m.id,m.customer_id,d.id,$6,m.charge_toman FROM messages m CROSS JOIN debit d
 WHERE m.customer_id=$1 AND m.idempotency_key=$2`, a.Customer, key, -price.Total, a.Key, len(items), price.ID); e != nil {
		return nil, e
	}
	if elapsed := time.Since(postingStarted); elapsed > 250*time.Millisecond {
		slog.Warn("slow wallet posting", "duration_ms", elapsed.Milliseconds(), "count", len(items))
	}
	var out []byte
	if op == "createMessage" {
		out, e = json.Marshal(SingleResponse{requestID, now, accepted[0]})
	} else {
		out, e = json.Marshal(BatchResponse{requestID, now, len(accepted), accepted})
	}
	if e != nil {
		return nil, e
	}
	if _, e = tx.Exec(ctx, `UPDATE send_requests SET response=$3::jsonb WHERE customer_id=$1 AND idempotency_key=$2`, a.Customer, key, string(out)); e != nil {
		return nil, e
	}
	if e = tx.Commit(ctx); e != nil {
		return nil, e
	}
	return out, nil
}

// Only the gateway migration transaction may establish the expected pepper.
func (s *Store) checkPepper(ctx context.Context, bootstrap pgx.Tx) error {
	expected := digest(s.cfg.Pepper, "jazebeh/api-key-pepper/v1")
	var db interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	} = s.pool
	if bootstrap != nil {
		if _, e := bootstrap.Exec(ctx, "INSERT INTO gateway_pepper_check(verifier) VALUES($1) ON CONFLICT DO NOTHING", expected); e != nil {
			return e
		}
		db = bootstrap
	}
	var stored []byte
	if e := db.QueryRow(ctx, "SELECT verifier FROM gateway_pepper_check WHERE singleton").Scan(&stored); e != nil {
		return e
	}
	if !hmac.Equal(stored, expected) {
		return problem(500, "API_KEY_PEPPER_MISMATCH", "API key configuration mismatch.")
	}
	return nil
}
