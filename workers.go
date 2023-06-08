package main

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"log/slog"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func (s *Store) claim(ctx context.Context, submit bool, n int) ([]Job, error) {
	kinds := []string{"status", "reconcile"}
	if submit {
		kinds = []string{"submit"}
	}
	token := uuid()
	// Only lease the leading version in the bounded candidate window. Other
	// versions are unlocked when the statement ends, before any provider I/O.
	rows, e := s.pool.Query(ctx, `WITH candidates AS MATERIALIZED (
 SELECT j.message_id,j.due_at,CASE WHEN j.kind<>'submit' THEN m.status_deadline_at END AS deadline,
 CASE WHEN j.kind='submit' THEN r.version_id ELSE m.version_id END AS version_id
 FROM message_jobs j JOIN messages m ON m.id=j.message_id
 LEFT JOIN customer_routes r ON j.kind='submit' AND r.customer_id=m.customer_id
 WHERE j.kind=ANY($1::text[]) AND j.due_at<=now() AND (j.lease_until IS NULL OR j.lease_until<=now())
 AND (j.kind<>'submit' OR (r.enabled AND m.status IN ('accepted','queued')
 AND (m.validity_seconds=0 OR m.created_at+m.validity_seconds*interval '1 second'>now())))
 AND (j.kind<>'submit' AND m.status_deadline_at<=now() OR NOT EXISTS (
   SELECT FROM provider_cooldowns b WHERE b.blocked_until>now()
   AND b.version_id=CASE WHEN j.kind='submit' THEN r.version_id ELSE m.version_id END
   AND b.operation=CASE WHEN j.kind='submit' THEN 'submit' ELSE 'status' END))
 ORDER BY CASE WHEN j.kind<>'submit' THEN m.status_deadline_at END,j.due_at,j.message_id
 LIMIT $2 FOR UPDATE OF j SKIP LOCKED
 ), picked AS (
 SELECT message_id FROM candidates WHERE version_id IS NOT DISTINCT FROM
 (SELECT version_id FROM candidates ORDER BY deadline,due_at,message_id LIMIT 1)
 ), claimed AS (
 UPDATE message_jobs j SET lease_until=statement_timestamp()+$3::bigint*interval '1 millisecond',claim_token=$4
 FROM picked p WHERE j.message_id=p.message_id RETURNING j.*
 )
 SELECT m.id::text,c.kind,m.source_number,m.recipient,m.body,m.message_type,m.provider_customer_id,
 m.provider_message_id,m.retry_count,m.validity_seconds,c.attempts,m.status,m.verification_state,
 m.submitted_at,m.created_at,m.customer_id::text,
 coalesce((CASE WHEN c.kind='submit' THEN r.version_id ELSE m.version_id END)::text,''),
 m.status_deadline_at,c.status_attempts,c.lease_until
 FROM claimed c JOIN messages m ON m.id=c.message_id
 LEFT JOIN customer_routes r ON c.kind='submit' AND r.customer_id=m.customer_id`, kinds, n, s.cfg.Lease.Milliseconds(), token)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j := Job{Token: token}
		if e = rows.Scan(&j.ID, &j.Kind, &j.Source, &j.Recipient, &j.Body, &j.Type, &j.Correlation, &j.ProviderID, &j.Retry, &j.Validity, &j.Attempts, &j.Status, &j.Verification, &j.Submitted, &j.Created, &j.Customer, &j.Version, &j.Deadline, &j.StatusAttempts, &j.LeaseUntil); e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
func (s *Store) release(ctx context.Context, j Job, delay time.Duration, reason string) error {
	_, e := s.pool.Exec(ctx, `UPDATE message_jobs SET lease_until=NULL,claim_token=NULL,due_at=now()+$3::bigint*interval '1 millisecond',last_error_code=$4 WHERE message_id=$1 AND claim_token=$2`, j.ID, j.Token, delay.Milliseconds(), reason)
	return e
}
func (s *Store) recoverSubmissions(ctx context.Context) error {
	_, e := s.pool.Exec(ctx, `WITH recovered AS (UPDATE message_jobs j SET kind='reconcile',claim_token=NULL,lease_until=NULL,due_at=now(),last_error_code='EXPIRED_SUBMISSION' FROM messages m WHERE j.message_id=m.id AND j.kind='submit' AND j.lease_until<=now() AND m.status='submitting' RETURNING j.message_id), updated AS (UPDATE messages m SET status='submission_unknown',verification_state='provisional' FROM recovered r WHERE m.id=r.message_id RETURNING m.id), attempts AS (UPDATE submission_attempts a SET completed_at=now(),outcome='unknown_after_restart' FROM updated u WHERE a.message_id=u.id AND a.completed_at IS NULL RETURNING a.id) INSERT INTO status_history(message_id,normalized_state,verification_state) SELECT id,'submission_unknown','provisional' FROM updated`)
	return e
}
func (s *Store) expireSubmissions(ctx context.Context) error {
	_, e := s.pool.Exec(ctx, `WITH picked AS (SELECT j.message_id FROM message_jobs j JOIN messages m ON m.id=j.message_id
 WHERE j.kind='submit' AND m.status IN ('accepted','queued') AND m.validity_seconds>0
 AND m.created_at+m.validity_seconds*interval '1 second'<=now() ORDER BY m.customer_id,m.id LIMIT 500 FOR UPDATE OF j SKIP LOCKED),expired AS (
	  UPDATE messages m SET status='failed',verification_state='verified',finalization_reason='expired_unsent',last_status_at=now()
	  FROM picked j
	  WHERE j.message_id=m.id AND m.status IN ('accepted','queued')
	    AND m.validity_seconds>0 AND m.created_at+m.validity_seconds*interval '1 second'<=now()
	  RETURNING m.id
	 ), removed AS (
	  DELETE FROM message_jobs j USING expired e WHERE j.message_id=e.id RETURNING j.message_id
	 )
	 INSERT INTO status_history(message_id,normalized_state,verification_state)
	 SELECT message_id,'failed','verified' FROM removed`)
	return e
}
func (session *gatewaySession) markSubmitting(ctx context.Context, jobs []Job, leaseMargin time.Duration) (map[string]string, error) {
	if len(jobs) == 0 {
		return map[string]string{}, nil
	}
	ids := make([]pgtype.UUID, 0, len(jobs))
	for _, j := range jobs {
		ids = append(ids, uuidValue(j.ID))
	}
	// Serialize the dispatch decision with customer assignment and credential changes.
	session.mu.Lock()
	defer session.mu.Unlock()
	tx, e := session.conn.Begin(ctx)
	if e != nil {
		return nil, e
	}
	defer rollback(tx)
	if _, e = tx.Exec(ctx, `SELECT c.id FROM customers c JOIN messages m ON m.customer_id=c.id WHERE m.id=ANY($1::uuid[]) ORDER BY c.id FOR SHARE OF c`, ids); e != nil {
		return nil, e
	}
	if _, e = tx.Exec(ctx, `SELECT k.id FROM provider_credentials k JOIN customer_routes r ON k.id=r.credential_id JOIN messages m ON m.customer_id=r.customer_id WHERE m.id=ANY($1::uuid[]) ORDER BY k.id FOR SHARE OF k`, ids); e != nil {
		return nil, e
	}
	rows, e := tx.Query(ctx, `WITH claimed AS (
  UPDATE message_jobs j SET attempts=attempts+1 FROM messages m JOIN customer_routes r ON r.customer_id=m.customer_id
 WHERE j.message_id=m.id AND j.message_id=ANY($1::uuid[]) AND j.claim_token=$2 AND j.kind='submit'
 AND j.lease_until>clock_timestamp()+$3::bigint*interval '1 millisecond' AND r.enabled AND r.version_id=nullif($5,'')::uuid
 AND NOT EXISTS (SELECT FROM provider_cooldowns WHERE version_id=r.version_id AND operation='submit' AND blocked_until>now())
 RETURNING j.message_id,r.version_id,r.credential_id
 ), marked AS (
  UPDATE messages m SET status='submitting',submitted_at=now(),version_id=c.version_id,credential_id=c.credential_id,
 status_deadline_at=now()+$6::bigint*interval '1 millisecond' FROM claimed c WHERE m.id=c.message_id AND m.status IN ('accepted','queued') AND (m.validity_seconds=0 OR m.created_at+m.validity_seconds*interval '1 second'>now()) RETURNING m.id,m.version_id
 ) INSERT INTO submission_attempts(id,message_id,batch_id,version_id) SELECT gen_random_uuid(),id,$4,version_id FROM marked RETURNING message_id::text,id::text`, ids, jobs[0].Token, leaseMargin.Milliseconds(), uuid(), jobs[0].Version, session.retention.Milliseconds())
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, attempt string
		if e = rows.Scan(&id, &attempt); e != nil {
			return nil, e
		}
		out[id] = attempt
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	return out, tx.Commit(ctx)
}
func backoff(attempt int) time.Duration {
	if attempt > 8 {
		attempt = 8
	}
	if attempt < 0 {
		attempt = 0
	}
	base := time.Second * time.Duration(1<<attempt)
	return base + time.Duration(rand.Int63n(int64(base/2)+1))
}

var errStaleClaim = errors.New("job no longer owned")

func (s *Store) finishSubmitTx(ctx context.Context, tx pgx.Tx, j Job, attempt string, r SubmitResult) error {
	var e error
	var ok bool
	e = tx.QueryRow(ctx, `SELECT true FROM message_jobs WHERE message_id=$1 AND claim_token=$2 AND kind='submit' FOR UPDATE`, j.ID, j.Token).Scan(&ok)
	if errors.Is(e, pgx.ErrNoRows) {
		return errStaleClaim
	}
	if e != nil {
		return e
	}
	o, found := r.Items[j.Correlation]
	status, kind, outcome := "submission_unknown", "reconcile", "ambiguous"
	verify := "provisional"
	delay := time.Minute
	var mid, code any
	reason := r.ErrorCode
	if found && o.Valid {
		code = o.Code
		if o.MessageID > 0 {
			mid = o.MessageID
		}
		switch o.Status {
		case "ACCEPTED":
			status, kind, outcome = "provider_accepted", "status", "accepted"
			delay = s.cfg.VerifyAfter
		case "REJECTED":
			status, kind, outcome, verify = "provider_rejected", "", "rejected", "verified"
		}
	} else if r.SafeRetry {
		outcome = "not_transmitted"
		if j.Attempts+1 < s.cfg.MaxAttempts {
			status, kind = "queued", "submit"
			delay = backoff(j.Attempts + 1)
		} else {
			status, kind, verify = "failed", "", "verified"
			reason = "SAFE_RETRY_EXHAUSTED"
		}
	}
	if reason == "" && outcome == "ambiguous" {
		reason = "MISSING_OR_AMBIGUOUS_RESULT"
	}
	if _, e = tx.Exec(ctx, `UPDATE messages SET status=$2,verification_state=$3,
 submitted_at=CASE WHEN $6 THEN NULL ELSE submitted_at END,status_deadline_at=CASE WHEN $6 THEN NULL ELSE status_deadline_at END,
 finalization_reason=CASE WHEN $6 AND $2='failed' THEN 'safe_retry_exhausted' END,provider_message_id=COALESCE($4::bigint,provider_message_id),provider_accepted_at=CASE WHEN $2='provider_accepted' THEN now() ELSE provider_accepted_at END,last_status_at=CASE WHEN $5 THEN now() ELSE last_status_at END WHERE id=$1`, j.ID, status, verify, mid, found && o.Valid, outcome == "not_transmitted"); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE submission_attempts SET completed_at=now(),outcome=$2,provider_code=$3 WHERE id=$1`, attempt, outcome, code); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO status_history(message_id,provider_code,provider_status,normalized_state,verification_state) VALUES($1,$2,$3,$4,$5)`, j.ID, code, o.Status, status, verify); e != nil {
		return e
	}
	if kind == "" {
		_, e = tx.Exec(ctx, `DELETE FROM message_jobs WHERE message_id=$1`, j.ID)
	} else {
		_, e = tx.Exec(ctx, `UPDATE message_jobs SET kind=$2,due_at=(CASE WHEN $2='status' THEN (SELECT submitted_at FROM messages WHERE id=$1) ELSE now() END)+$3::bigint*interval '1 millisecond',lease_until=NULL,claim_token=NULL,last_error_code=$4 WHERE message_id=$1`, j.ID, kind, delay.Milliseconds(), reason)
	}
	if e != nil {
		return e
	}
	return nil
}
func (s *Store) finishSubmissions(ctx context.Context, jobs []Job, attempts map[string]string, r SubmitResult) error {
	_, err := s.commitSubmissions(ctx, jobs, attempts, r)
	return err
}

func (s *Store) commitSubmissions(ctx context.Context, jobs []Job, attempts map[string]string, r SubmitResult) (bool, error) {
	var changed bool
	err := retryTransaction(ctx, func() error {
		changed = false
		return s.finishSubmissionBatch(ctx, jobs, attempts, r, &changed)
	})
	return changed && err == nil, err
}

func (s *Store) finishSubmissionBatch(ctx context.Context, jobs []Job, attempts map[string]string, r SubmitResult, changed *bool) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].Customer < jobs[k].Customer })
	for _, j := range jobs {
		if a, ok := attempts[j.ID]; ok {
			// A provider ID collision must roll back only this result.
			e = pgx.BeginFunc(ctx, tx, func(item pgx.Tx) error {
				return s.finishSubmitTx(ctx, item, j, a, r)
			})
			if providerIDConflict(e) {
				e = s.finishSubmitTx(ctx, tx, j, a, SubmitResult{ErrorCode: "PROVIDER_ID_CONFLICT"})
			}
			if errors.Is(e, errStaleClaim) {
				continue
			}
			if e != nil {
				return e
			}
			*changed = true
		}
	}
	return tx.Commit(ctx)
}
func providerIDConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "messages_provider_id"
}

func (s *Store) finishStatus(ctx context.Context, j Job, o Observation) error {
	err := s.commitStatus(ctx, j, o)
	if errors.Is(err, errStaleClaim) {
		return nil
	}
	return err
}

func (s *Store) commitStatus(ctx context.Context, j Job, o Observation) error {
	err := s.persistStatus(ctx, j, o)
	if providerIDConflict(err) {
		// Treat a repeated conflicting ID as unresolved and use normal polling backoff.
		return s.persistStatus(ctx, j, Observation{})
	}
	return err
}

func (s *Store) persistStatus(ctx context.Context, j Job, o Observation) error {
	return retryTransaction(ctx, func() error {
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.statusTx(ctx, tx, j, o) })
	})
}

// Bound the time a busy wallet is held. If one item fails, retry the group
// individually so a provider ID collision cannot discard unrelated observations.
func (s *Store) settleBatch(ctx context.Context, jobs []Job, results map[int64]Observation) bool {
	progress := false
	byCustomer := map[string][]Job{}
	for _, j := range jobs {
		o := results[j.Correlation]
		if o.Valid && (o.Correlation != 0 && o.Correlation != j.Correlation || j.ProviderID != nil && o.MessageID > 0 && o.MessageID != *j.ProviderID) {
			delete(results, j.Correlation)
		}
		byCustomer[j.Customer] = append(byCustomer[j.Customer], j)
	}
	for _, group := range byCustomer {
		for len(group) > 0 {
			n := min(20, len(group))
			chunk := group[:n]
			group = group[n:]
			changed := false
			err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
				for _, j := range chunk {
					if e := s.statusTx(ctx, tx, j, results[j.Correlation]); errors.Is(e, errStaleClaim) {
						continue
					} else if e != nil {
						return e
					}
					changed = true
				}
				return nil
			})
			if err != nil {
				for _, j := range chunk {
					if e := s.commitStatus(ctx, j, results[j.Correlation]); errors.Is(e, errStaleClaim) {
						continue
					} else if e != nil {
						slog.Warn("status persistence failed", "message_id", j.ID)
					} else {
						progress = true
					}
				}
			} else if changed {
				progress = true
			}
		}
	}
	return progress
}

func (s *Store) statusTx(ctx context.Context, tx pgx.Tx, j Job, o Observation) error {
	var ok bool
	e := tx.QueryRow(ctx, `SELECT true FROM message_jobs WHERE message_id=$1 AND claim_token=$2 AND kind IN ('status','reconcile') FOR UPDATE`, j.ID, j.Token).Scan(&ok)
	if errors.Is(e, pgx.ErrNoRows) {
		return errStaleClaim
	}
	if e != nil {
		return e
	}
	now := time.Now()
	state, verification, delay, done := statusTransition(j, o, now, s.cfg.VerifyAfter, s.cfg.UnknownAfter)
	if j.Deadline != nil && !done {
		remaining := j.Deadline.Sub(now)
		if remaining <= 0 {
			state, verification, done = "manual_review", "manual_review", true
		} else {
			if _, known := mapStatus(o.Code); !o.Valid || !known {
				base := min(s.cfg.RetryMax, s.cfg.RetryInitial<<min(j.StatusAttempts, 12))
				delay = max(time.Second, base*3/4+time.Duration(rand.Int63n(max(1, int64(base/4)))))
			} else if delay <= 0 {
				delay = s.cfg.PendingInterval
			}
			if remaining > s.cfg.FinalMargin {
				delay = min(delay, remaining-s.cfg.FinalMargin)
			} else {
				delay = min(delay, remaining)
			}
		}
	}
	reason := ""
	if verification == "manual_review" {
		reason = "retention_expired"
		if j.Verification == "verified" || j.Verification == "manual_review" && terminal(j.Status) {
			reason = "conflicting_evidence"
		}
	}
	_, known := mapStatus(o.Code)
	unresolved := !o.Valid || !known

	var mid, code any
	if o.Valid {
		code = o.Code
		if o.MessageID > 0 {
			mid = o.MessageID
		}
	}
	if _, e = tx.Exec(ctx, `UPDATE messages SET status=$2,verification_state=$3,
 status_attempts=status_attempts+1,last_sync_at=clock_timestamp(),last_sync_error=CASE WHEN $7 THEN 'STATUS_UNRESOLVED' END,
 finalization_reason=coalesce(nullif($8,''),finalization_reason),provider_message_id=COALESCE($4::bigint,provider_message_id),last_status_at=CASE WHEN $5 THEN now() ELSE last_status_at END,provider_accepted_at=CASE WHEN $6 THEN COALESCE(provider_accepted_at,now()) ELSE provider_accepted_at END,delivered_at=CASE WHEN $2='delivered' THEN COALESCE(delivered_at,now()) ELSE delivered_at END WHERE id=$1`, j.ID, state, verification, mid, o.Valid, o.Valid && (o.Code == 0 || o.Code == 1 || o.Code == 2) && state != "manual_review", unresolved, reason); e != nil {
		return e
	}
	if o.Valid {
		if _, e = tx.Exec(ctx, `INSERT INTO status_history(message_id,provider_code,provider_status,normalized_state,verification_state) SELECT $1,$2,$3,$4,$5 WHERE NOT EXISTS (SELECT 1 FROM (SELECT provider_code,provider_status,normalized_state,verification_state FROM status_history WHERE message_id=$1 ORDER BY observed_at DESC,id DESC LIMIT 1) h WHERE h.provider_code IS NOT DISTINCT FROM $2 AND h.provider_status=$3 AND h.normalized_state=$4 AND h.verification_state=$5)`, j.ID, code, o.Status, state, verification); e != nil {
			return e
		}
	} else if state != j.Status || verification != j.Verification {
		if _, e = tx.Exec(ctx, `INSERT INTO status_history(message_id,normalized_state,verification_state) VALUES($1,$2,$3)`, j.ID, state, verification); e != nil {
			return e
		}
	}
	if done {
		_, e = tx.Exec(ctx, `DELETE FROM message_jobs WHERE message_id=$1`, j.ID)
	} else {
		kind := "status"
		if state == "submission_unknown" || state == "manual_review" {
			kind = "reconcile"
		}
		_, e = tx.Exec(ctx, `UPDATE message_jobs SET status_attempts=status_attempts+1,kind=$2,due_at=now()+$3::bigint*interval '1 millisecond',claim_token=NULL,lease_until=NULL,last_error_code=$4 WHERE message_id=$1`, j.ID, kind, delay.Milliseconds(), map[bool]string{true: "STATUS_UNRESOLVED", false: ""}[unresolved])
	}
	if e != nil {
		return e
	}
	return nil
}

type Workers struct {
	store                          *Store
	provider                       Provider
	cfg                            Config
	send, status, inbound          *Pacer
	healthy                        atomic.Bool
	admission                      atomic.Bool
	lastCheck                      atomic.Int64
	submitProgress, statusProgress atomic.Bool
	wg                             sync.WaitGroup
}

func newWorkers(s *Store, p Provider, c Config) *Workers {
	w := &Workers{store: s, provider: p, cfg: c, send: newPacer(c.SendRate, c.RequestRate), status: newPacer(c.StatusRate, c.StatusRate), inbound: newPacer(c.InboundRate, c.InboundRate)}
	return w
}
func (w *Workers) launch(ctx context.Context, f func(context.Context)) {
	w.wg.Add(1)
	go func() { defer w.wg.Done(); f(ctx) }()
}
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
func shortCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 5*time.Second)
}
func persistCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 15*time.Second)
}
func (w *Workers) start(ctx context.Context, session *gatewaySession) {
	w.launch(ctx, w.auditLoop)
	pid := session.conn.PgConn().PID()
	w.launch(ctx, func(ctx context.Context) { w.queueMaintenance(ctx, pid) })
	if w.cfg.SendEnabled {
		for i := 0; i < w.cfg.SubmitWorkers; i++ {
			w.launch(ctx, func(ctx context.Context) { w.submitLoop(ctx, session) })
		}
	}
	if w.cfg.StatusEnabled {
		for i := 0; i < w.cfg.StatusWorkers; i++ {
			w.launch(ctx, w.statusLoop)
		}
	}
	if w.cfg.InboundEnabled {
		w.launch(ctx, w.inboundLoop)
	}
}
func (w *Workers) queueMaintenance(ctx context.Context, pid uint32) {
	var nextHeartbeat time.Time
	for ctx.Err() == nil {
		c, cancel := shortCtx(ctx)
		e := w.store.recoverSubmissions(c)
		if e == nil {
			e = w.store.expireSubmissions(c)
		}
		cancel()
		if e != nil {
			slog.Warn("queue maintenance failed")
		}
		if e == nil && time.Now().After(nextHeartbeat) {
			c, cancel := shortCtx(ctx)
			err := w.publishActivity(c, pid)
			cancel()
			if err != nil {
				slog.Warn("gateway heartbeat failed")
			}
			nextHeartbeat = time.Now().Add(5 * time.Second)
		}
		if !sleep(ctx, 2*time.Second) {
			return
		}
	}
}
func (w *Workers) maintenance(ctx context.Context) {
	defer w.healthy.Store(false)
	for ctx.Err() == nil {
		if err := w.refreshAdmission(ctx); err != nil {
			slog.Warn("admission check failed")
		}
		if !sleep(ctx, 2*time.Second) {
			return
		}
	}
}

// Keep cooldowns across leadership changes. A shorter concurrent error must
// never shorten an existing Retry-After window.
func (w *Workers) blockVersion(version, operation string, delay time.Duration) {
	ctx, cancel := persistCtx()
	defer cancel()
	_, err := w.store.pool.Exec(ctx, `INSERT INTO provider_cooldowns(version_id,operation,blocked_until)
 VALUES($1,$2,clock_timestamp()+$3::bigint*interval '1 millisecond')
 ON CONFLICT(version_id,operation) DO UPDATE SET blocked_until=greatest(provider_cooldowns.blocked_until,excluded.blocked_until)`, version, operation, delay.Milliseconds())
	if err != nil {
		slog.Error("failed to persist provider cooldown", "version_id", version, "operation", operation)
	}
}

func (w *Workers) cooldown(version string, r SubmitResult) {
	if r.ErrorCode == "" {
		return
	}
	delay := 5 * time.Second
	if r.ErrorCode == "HTTP_401" || r.ErrorCode == "HTTP_403" || r.ErrorCode == "HTTP_400" {
		delay = time.Minute
	} else if r.ErrorCode == "HTTP_429" {
		delay = 15 * time.Second
	} else if r.SafeRetry {
		delay = time.Second
	}
	if r.RetryAfter > delay {
		delay = r.RetryAfter
	}
	w.blockVersion(version, "submit", delay)
	slog.Warn("provider submit cooldown", "version_id", version, "code", r.ErrorCode, "seconds", int(delay.Seconds()))
}
func (w *Workers) submitLoop(ctx context.Context, session *gatewaySession) {
	n := min(w.cfg.ProviderBatch, w.cfg.SendRate)
	for ctx.Err() == nil {
		c, cancel := shortCtx(ctx)
		jobs, e := w.store.claim(c, true, n)
		cancel()
		if e != nil || len(jobs) == 0 {
			if e != nil {
				slog.Warn("submit claim failed")
			}
			if !sleep(ctx, w.cfg.QueuePoll) {
				return
			}
			continue
		}
		version := jobs[0].Version
		routeCtx, cancelRoute := shortCtx(ctx)
		client, err := w.routed(routeCtx, version)
		cancelRoute()
		if err != nil {
			slog.Warn("credential unavailable")
			continue
		}
		permitCtx, cancelPermit := context.WithTimeout(ctx, min(w.cfg.Lease/3, time.Until(jobs[0].LeaseUntil)-w.cfg.HTTPTimeout-5*time.Second))
		e = w.send.wait(permitCtx, len(jobs))
		cancelPermit()
		if e != nil {
			w.deferClaims(jobs, "SUBMIT_DEFERRED")
			continue
		}
		c, cancel = shortCtx(ctx)
		attempts, e := session.markSubmitting(c, jobs, w.cfg.HTTPTimeout+5*time.Second)
		cancel()
		if e != nil {
			slog.Warn("submission preparation failed")
			continue
		}
		items := []ProviderMessage{}
		for _, j := range jobs {
			if _, ok := attempts[j.ID]; ok {
				items = append(items, ProviderMessage{j.Source, j.Recipient, j.Body, j.Correlation, types[j.Type], j.Retry, j.Validity})
			}
		}
		if len(items) == 0 {
			continue
		}
		// Once marked, even an interrupted send must go through reconciliation.
		sendCtx, stopSend := context.WithDeadline(ctx, jobs[0].LeaseUntil)
		r := client.Submit(sendCtx, items)
		stopSend()
		w.cooldown(version, r)
		c, cancel = persistCtx()
		if changed, err := w.store.commitSubmissions(c, jobs, attempts, r); err != nil {
			slog.Warn("submit batch result persistence failed", "batch_size", len(items))
		} else if changed && !r.SafeRetry {
			w.submitProgress.Store(true)
		}
		cancel()
	}
}

func (w *Workers) deferClaims(jobs []Job, reason string) {
	c, cancel := persistCtx()
	defer cancel()
	for _, j := range jobs {
		if err := w.store.release(c, j, time.Second, reason); err != nil {
			slog.Warn("claim release failed", "message_id", j.ID)
		}
	}
}

func (w *Workers) statusLoop(ctx context.Context) {
	for ctx.Err() == nil {
		c, cancel := shortCtx(ctx)
		jobs, e := w.store.claim(c, false, w.cfg.StatusBatch)
		cancel()
		if e != nil || len(jobs) == 0 {
			if e != nil {
				slog.Warn("status claim failed")
			}
			if !sleep(ctx, max(w.cfg.QueuePoll, time.Second)) {
				return
			}
			continue
		}
		var q StatusQuery
		active := jobs[:0]
		var expired []Job
		for _, j := range jobs {
			if j.Deadline != nil && !time.Now().Before(*j.Deadline) {
				expired = append(expired, j)
				continue
			}
			q.IDs = append(q.IDs, j.Correlation)
			active = append(active, j)
		}
		if len(expired) != 0 {
			c, cancel = persistCtx()
			if w.store.settleBatch(c, expired, nil) {
				w.statusProgress.Store(true)
			}
			cancel()
		}
		if len(active) == 0 {
			continue
		}
		until := active[0].LeaseUntil
		pctx, cancel := context.WithTimeout(ctx, min(w.cfg.Lease/3, time.Until(until)-w.cfg.HTTPTimeout))
		e = w.status.wait(pctx, 1)
		cancel()
		if e != nil || time.Until(until) <= w.cfg.HTTPTimeout {
			w.deferClaims(active, "STATUS_DEFERRED")
			continue
		}
		lookup, stop := context.WithDeadline(ctx, until)
		observations, err := w.lookupStatus(lookup, active[0].Version, q)
		stop()
		if err != nil {
			slog.Warn("provider status lookup failed")
		}
		c, cancel = persistCtx()
		if w.store.settleBatch(c, active, observations) {
			w.statusProgress.Store(true)
		}
		slog.Debug("status batch processed", "requested", len(active), "observed", len(observations))
		cancel()
	}
}

func (w *Workers) checkStatusCooldown(ctx context.Context, version string) error {
	if version != "" {
		var blocked bool
		err := w.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM provider_cooldowns WHERE version_id=$1 AND operation='status' AND blocked_until>now())`, version).Scan(&blocked)
		if err != nil {
			return err
		}
		if blocked {
			return errors.New("provider status cooldown")
		}
	}
	return nil
}

func (w *Workers) lookupStatus(ctx context.Context, version string, q StatusQuery) (map[int64]Observation, error) {
	if err := w.checkStatusCooldown(ctx, version); err != nil {
		return nil, err
	}
	client, err := w.routed(ctx, version)
	if err != nil {
		return nil, err
	}
	observations, err := client.Lookup(ctx, q)
	var pe *ProviderError
	if errors.As(err, &pe) && (pe.HTTPStatus == 401 || pe.HTTPStatus == 403) {
		slog.Error("provider status authorization failed", "version_id", version)
	}

	delay := retryAfter(err)
	if pe != nil {
		switch pe.HTTPStatus {
		case 401, 403:
			delay = max(delay, time.Minute)
		case 429:
			delay = max(delay, 15*time.Second)
		}
	}
	if delay > 0 && version != "" {
		w.blockVersion(version, "status", delay)
	}
	return observations, err
}

func applyObservation(tg *statusTarget, o Observation, now time.Time) error {
	if !o.Valid {
		return errors.New("missing provider status")
	}
	if o.Code == -1 {
		return errors.New("provider does not recognize the message")
	}
	state, known := mapStatus(o.Code)
	if !known {
		return errors.New("unrecognized provider status")
	}
	if state == "delivered" && tg.Detail.Delivered == nil {
		tg.Detail.Delivered = &now
	}
	tg.Detail.Status = state
	tg.Detail.Verification = "provisional"
	tg.Detail.LastStatus = &now
	return nil
}

// freshStatus queries the provider for every matched submitted message and
// overwrites the stored status with the freshly observed state. It fails the
// complete lookup rather than returning stale or partial data.
func (w *Workers) freshStatus(ctx context.Context, targets []statusTarget) error {
	if !w.cfg.StatusEnabled {
		return problem(503, "STATUS_DISABLED", "Provider status checking is disabled.")
	}
	type group struct {
		q       StatusQuery
		targets []*statusTarget
	}
	groups := map[string]*group{}
	order := []string{}
	for i := range targets {
		tg := &targets[i]
		date := ""
		by := false
		if tg.Detail.Submitted != nil && outsideWindow(tg.Deadline, *tg.Detail.Submitted, time.Now(), w.cfg.UnknownAfter) {
			date = tg.Detail.Submitted.In(w.cfg.Location).Format("2006-01-02")
			by = tg.ProviderID != nil
			if !by && w.cfg.ArchiveCustomerPath == "" {
				return problem(503, "STATUS_UNAVAILABLE", "Archive status lookup is not configured for this message.")
			}
		}
		key := tg.Version + "/" + date
		if by {
			key += "/id"
		}
		g := groups[key]
		if g == nil {
			g = &group{q: StatusQuery{ByMessageID: by, ArchiveDate: date}}
			groups[key] = g
			order = append(order, key)
		}
		g.targets = append(g.targets, tg)
	}
	for _, key := range order {
		g := groups[key]
		// Reject blocked fresh reads before they can exhaust the shared request budget.
		if err := w.checkStatusCooldown(ctx, g.targets[0].Version); err != nil {
			return problem(503, "STATUS_UNAVAILABLE", "Provider status lookup unavailable.")
		}
		for start := 0; start < len(g.targets); start += w.cfg.StatusBatch {
			end := min(start+w.cfg.StatusBatch, len(g.targets))
			chunk := g.targets[start:end]
			ids := make([]int64, 0, len(chunk))
			for _, tg := range chunk {
				if g.q.ByMessageID {
					ids = append(ids, *tg.ProviderID)
				} else {
					ids = append(ids, tg.Correlation)
				}
			}
			pctx, cancel := context.WithTimeout(ctx, w.cfg.Lease/3)
			e := w.status.wait(pctx, 1)
			cancel()
			if e != nil {
				return problem(503, "STATUS_RATE_LIMITED", "Provider status capacity is temporarily unavailable.")
			}
			observations, e := w.lookupStatus(ctx, chunk[0].Version, StatusQuery{ByMessageID: g.q.ByMessageID, ArchiveDate: g.q.ArchiveDate, IDs: ids})
			if e != nil {
				return problem(503, "STATUS_UNAVAILABLE", "Provider status lookup failed.")
			}
			now := time.Now().UTC()
			for _, tg := range chunk {
				id := tg.Correlation
				if g.q.ByMessageID {
					id = *tg.ProviderID
				}
				o := observations[id]
				if o.Valid && (o.Correlation != 0 && o.Correlation != tg.Correlation || tg.ProviderID != nil && o.MessageID > 0 && o.MessageID != *tg.ProviderID) {
					o = Observation{}
				}
				if e = applyObservation(tg, o, now); e != nil {
					return problem(503, "STATUS_UNAVAILABLE", "Provider did not return a recognized status for every requested message.")
				}
			}
		}
	}
	return nil
}
func (w *Workers) inboundLoop(ctx context.Context) {
	for ctx.Err() == nil {
		delay := w.cfg.InboundPoll
		var paused bool
		c, cancel := shortCtx(ctx)
		e := w.store.pool.QueryRow(c, "SELECT inbound FROM operational_pauses").Scan(&paused)
		cancel()
		if e == nil && !paused {
			e = w.syncInbound(ctx)
		}
		if e != nil {
			if retry := retryAfter(e); retry > delay {
				delay = retry
			}
			slog.Warn("inbound synchronization failed")
		}
		if !sleep(ctx, delay) {
			return
		}
	}
}
func (w *Workers) syncInbound(ctx context.Context) error {
	c, cancel := shortCtx(ctx)
	_, e := w.store.pool.Exec(c, `INSERT INTO inbound_sync_state(id,window_start) VALUES(1,$1) ON CONFLICT DO NOTHING`, w.cfg.InboundStart)
	cancel()
	if e != nil {
		return e
	}
	for i := 0; i < w.cfg.InboundPages && ctx.Err() == nil; i++ {
		c, cancel := shortCtx(ctx)
		var watermark time.Time
		var end *time.Time
		var page int
		e = w.store.pool.QueryRow(c, `SELECT window_start,window_end,page FROM inbound_sync_state WHERE id=1`).Scan(&watermark, &end, &page)
		cancel()
		if e != nil {
			return e
		}
		if end == nil {
			now := time.Now().UTC().Truncate(time.Second)
			if !now.After(watermark) {
				return nil
			}
			v := watermark.Add(w.cfg.InboundWindow)
			if v.After(now) {
				v = now
			}
			end = &v
			c, cancel = shortCtx(ctx)
			_, e = w.store.pool.Exec(c, `UPDATE inbound_sync_state SET window_end=$1,page=0 WHERE id=1`, v)
			cancel()
			if e != nil {
				return e
			}
			page = 0
		}
		from := watermark.Add(-w.cfg.InboundOverlap)
		if from.Before(w.cfg.InboundStart) {
			from = w.cfg.InboundStart
		}
		if e = w.inbound.wait(ctx, 1); e != nil {
			return e
		}
		res, e := w.provider.FetchInbound(ctx, from, *end, page)
		if e != nil {
			return e
		}
		c, cancel = persistCtx()
		e = w.store.persistInbound(c, res, *end, page, w.cfg.Location)
		cancel()
		if e != nil {
			return e
		}
		if page+1 >= res.TotalPages && time.Since(*end) < w.cfg.InboundPoll {
			return nil
		}
	}
	return nil
}
func (s *Store) persistInbound(ctx context.Context, p InboundPage, end time.Time, page int, loc *time.Location) error {
	if !p.validCounts(page) {
		return errors.New("inconsistent inbound page counts")
	}
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	// Acquire shared locks before the lookup statement takes its snapshot. A
	// concurrent transfer then commits either before lookup or after import.
	services := make([]string, 0, len(p.Items))
	for _, m := range p.Items {
		services = append(services, strings.TrimPrefix(m.ServiceNumber, "+"))
	}
	if _, e = tx.Exec(ctx, `SELECT id FROM senders WHERE service_number=ANY($1::text[]) ORDER BY id FOR SHARE`, services); e != nil {
		return e
	}
	for _, m := range p.Items {
		t, e := providerTime(m.ReceivedDate, loc)
		if e != nil || m.ProviderID <= 0 || m.ServiceNumber == "" || m.MobileNumber == "" {
			return errors.New("malformed inbound record")
		}
		service := strings.TrimPrefix(m.ServiceNumber, "+")
		_, e = tx.Exec(ctx, `
			INSERT INTO inbound_messages(id,provider_message_id,customer_id,sender_id,service_number,from_number,message,received_at)
			SELECT $1,$2,owner.customer_id,owner.sender_id,$3,$4,$5,$6
			FROM (VALUES (1)) AS record(dummy)
			LEFT JOIN LATERAL (
				SELECT cs.customer_id,cs.sender_id
				FROM customer_senders cs JOIN senders s ON s.id=cs.sender_id
				WHERE s.service_number=$3
				  AND tstzrange(cs.valid_from,cs.valid_until,'[)') @> $6::timestamptz
				  AND $6 <= statement_timestamp()
			) owner ON true
			ON CONFLICT(provider_message_id) DO NOTHING`, uuid(), m.ProviderID, service, strings.TrimPrefix(m.MobileNumber, "+"), m.Message, t)
		if e != nil {
			return e
		}
	}
	if page+1 >= p.TotalPages {
		_, e = tx.Exec(ctx, `UPDATE inbound_sync_state SET window_start=$1,window_end=NULL,page=0 WHERE id=1`, end)
	} else {
		_, e = tx.Exec(ctx, `UPDATE inbound_sync_state SET page=$1 WHERE id=1`, page+1)
	}
	if e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func (w *Workers) auditLoop(ctx context.Context) {
	var next time.Time
	for ctx.Err() == nil {
		if time.Now().After(next) {
			if err := w.store.reconcile(ctx); err != nil {
				slog.Error("wallet reconciliation failed")
			}
			next = time.Now().Add(24 * time.Hour)
		}
		var due, urgent, reviews, refunds, refunded, overdue int64
		if err := w.store.pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM message_jobs WHERE due_at<=now()),
 (SELECT count(*) FROM messages WHERE status_deadline_at<now()+interval '1 hour' AND status_finalized_at IS NULL AND verification_state='provisional'),
 (SELECT count(*) FROM messages WHERE financial_state='review'),
 (SELECT count(*) FROM wallet_ledger WHERE operation='refund' AND created_at>=now()-interval '1 hour'),
 (SELECT coalesce(sum(amount_toman),0) FROM wallet_ledger WHERE operation='refund' AND created_at>=now()-interval '1 hour'),
 (SELECT coalesce(extract(epoch FROM now()-min(due_at)),0)::bigint FROM message_jobs WHERE kind IN ('status','reconcile') AND due_at<=now())`).Scan(&due, &urgent, &reviews, &refunds, &refunded, &overdue); err == nil {
			slog.Info("gateway backlog", "due", due, "near_deadline", urgent, "financial_reviews", reviews, "hourly_refunds", refunds, "hourly_refund_toman", refunded, "oldest_status_overdue_seconds", overdue)
		}
		if !sleep(ctx, 5*time.Minute) {
			return
		}
	}
}
