package main

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"log/slog"
	"math/rand"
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
	rows, e := s.pool.Query(ctx, `WITH picked AS (SELECT j.message_id FROM message_jobs j JOIN messages m ON m.id=j.message_id WHERE j.kind=ANY($1::text[]) AND j.due_at<=now() AND (j.lease_until IS NULL OR j.lease_until<=now()) AND (j.kind<>'submit' OR (m.status IN ('accepted','queued') AND (m.validity_seconds=0 OR m.created_at+m.validity_seconds*interval '1 second'>now()))) ORDER BY j.due_at,j.message_id LIMIT $2 FOR UPDATE OF j SKIP LOCKED), claimed AS (UPDATE message_jobs j SET lease_until=now()+$3::bigint*interval '1 millisecond',claim_token=$4 FROM picked p WHERE j.message_id=p.message_id RETURNING j.*) SELECT m.id::text,c.kind,m.source_number,m.recipient,m.body,m.message_type,m.provider_customer_id,m.provider_message_id,m.retry_count,m.validity_seconds,c.attempts,m.status,m.verification_state,m.submitted_at,m.created_at FROM claimed c JOIN messages m ON m.id=c.message_id`, kinds, n, s.cfg.Lease.Milliseconds(), token)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j := Job{Token: token}
		if e = rows.Scan(&j.ID, &j.Kind, &j.Source, &j.Recipient, &j.Body, &j.Type, &j.Correlation, &j.ProviderID, &j.Retry, &j.Validity, &j.Attempts, &j.Status, &j.Verification, &j.Submitted, &j.Created); e != nil {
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
	_, e := s.pool.Exec(ctx, `WITH expired AS (
	  UPDATE messages m SET status='failed',verification_state='manual_review',last_status_at=now()
	  FROM message_jobs j
	  WHERE j.message_id=m.id AND j.kind='submit' AND m.status IN ('accepted','queued')
	    AND m.validity_seconds>0 AND m.created_at+m.validity_seconds*interval '1 second'<=now()
	  RETURNING m.id
	 ), removed AS (
	  DELETE FROM message_jobs j USING expired e WHERE j.message_id=e.id RETURNING j.message_id
	 )
	 INSERT INTO status_history(message_id,normalized_state,verification_state)
	 SELECT message_id,'failed','manual_review' FROM removed`)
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
	// One SQL statement, one durable commit before any provider I/O.
	session.mu.Lock()
	defer session.mu.Unlock()
	rows, e := session.conn.Query(ctx, `WITH claimed AS (
  UPDATE message_jobs SET attempts=attempts+1 WHERE message_id=ANY($1::uuid[]) AND claim_token=$2 AND kind='submit' AND lease_until>now()+$3::bigint*interval '1 millisecond' RETURNING message_id
 ), marked AS (
  UPDATE messages m SET status='submitting',submitted_at=now() FROM claimed c WHERE m.id=c.message_id AND m.status IN ('accepted','queued') AND (m.validity_seconds=0 OR m.created_at+m.validity_seconds*interval '1 second'>now()) RETURNING m.id
 ) INSERT INTO submission_attempts(id,message_id,batch_id) SELECT gen_random_uuid(),id,$4 FROM marked RETURNING message_id::text,id::text`, ids, jobs[0].Token, leaseMargin.Milliseconds(), uuid())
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
	return out, nil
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
func (s *Store) finishSubmitTx(ctx context.Context, tx pgx.Tx, j Job, attempt string, r SubmitResult) error {
	var e error
	var ok bool
	e = tx.QueryRow(ctx, `SELECT true FROM message_jobs WHERE message_id=$1 AND claim_token=$2 AND kind='submit' FOR UPDATE`, j.ID, j.Token).Scan(&ok)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil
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
		case "REJECTED":
			status, kind, outcome = "provider_rejected", "status", "rejected"
		}
	} else if r.SafeRetry {
		outcome = "not_transmitted"
		if j.Attempts+1 < s.cfg.MaxAttempts {
			status, kind = "queued", "submit"
			delay = backoff(j.Attempts + 1)
		} else {
			status, kind, verify = "manual_review", "", "manual_review"
			reason = "SAFE_RETRY_EXHAUSTED"
		}
	}
	if reason == "" && outcome == "ambiguous" {
		reason = "MISSING_OR_AMBIGUOUS_RESULT"
	}
	if _, e = tx.Exec(ctx, `UPDATE messages SET status=$2,verification_state=$3,provider_message_id=COALESCE($4::bigint,provider_message_id),provider_accepted_at=CASE WHEN $2='provider_accepted' THEN now() ELSE provider_accepted_at END,last_status_at=CASE WHEN $5 THEN now() ELSE last_status_at END WHERE id=$1`, j.ID, status, verify, mid, found && o.Valid); e != nil {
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
		_, e = tx.Exec(ctx, `UPDATE message_jobs SET kind=$2,due_at=now()+$3::bigint*interval '1 millisecond',lease_until=NULL,claim_token=NULL,last_error_code=$4 WHERE message_id=$1`, j.ID, kind, delay.Milliseconds(), reason)
	}
	if e != nil {
		return e
	}
	return nil
}
func (s *Store) finishSubmissions(ctx context.Context, jobs []Job, attempts map[string]string, r SubmitResult) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	for _, j := range jobs {
		if a, ok := attempts[j.ID]; ok {
			// A provider ID collision must roll back only this result.
			e = pgx.BeginFunc(ctx, tx, func(item pgx.Tx) error {
				return s.finishSubmitTx(ctx, item, j, a, r)
			})
			if providerIDConflict(e) {
				e = s.finishSubmitTx(ctx, tx, j, a, SubmitResult{ErrorCode: "PROVIDER_ID_CONFLICT"})
			}
			if e != nil {
				return e
			}
		}
	}
	return tx.Commit(ctx)
}
func providerIDConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "messages_provider_id"
}

func (s *Store) finishStatus(ctx context.Context, j Job, o Observation) error {
	err := s.persistStatus(ctx, j, o)
	if providerIDConflict(err) {
		// Treat a repeated conflicting ID as unresolved and use normal polling backoff.
		return s.persistStatus(ctx, j, Observation{})
	}
	return err
}

func (s *Store) persistStatus(ctx context.Context, j Job, o Observation) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	var ok bool
	e = tx.QueryRow(ctx, `SELECT true FROM message_jobs WHERE message_id=$1 AND claim_token=$2 AND kind IN ('status','reconcile') FOR UPDATE`, j.ID, j.Token).Scan(&ok)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	state, verification, delay, done := statusTransition(j, o, time.Now(), s.cfg.VerifyAfter, s.cfg.UnknownAfter)
	var mid, code any
	if o.Valid {
		code = o.Code
		if o.MessageID > 0 {
			mid = o.MessageID
		}
	}
	if _, e = tx.Exec(ctx, `UPDATE messages SET status=$2,verification_state=$3,provider_message_id=COALESCE($4::bigint,provider_message_id),last_status_at=CASE WHEN $5 THEN now() ELSE last_status_at END,provider_accepted_at=CASE WHEN $6 THEN COALESCE(provider_accepted_at,now()) ELSE provider_accepted_at END,delivered_at=CASE WHEN $2='delivered' THEN COALESCE(delivered_at,now()) ELSE delivered_at END WHERE id=$1`, j.ID, state, verification, mid, o.Valid, o.Valid && (o.Code == 0 || o.Code == 1 || o.Code == 2) && state != "manual_review"); e != nil {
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
		_, e = tx.Exec(ctx, `UPDATE message_jobs SET kind=$2,due_at=now()+$3::bigint*interval '1 millisecond',claim_token=NULL,lease_until=NULL,last_error_code=$4 WHERE message_id=$1`, j.ID, kind, delay.Milliseconds(), map[bool]string{true: "", false: "STATUS_UNRESOLVED"}[o.Valid])
	}
	if e != nil {
		return e
	}
	return tx.Commit(ctx)
}

type Workers struct {
	cooldownUntil         atomic.Int64
	statusCooldownUntil   atomic.Int64
	store                 *Store
	provider              Provider
	cfg                   Config
	send, status, inbound *Pacer
	healthy               atomic.Bool
	admission             atomic.Bool
	wg                    sync.WaitGroup
}

func newWorkers(s *Store, p Provider, c Config) *Workers {
	w := &Workers{store: s, provider: p, cfg: c, send: newPacer(c.SendRate, c.RequestRate), status: newPacer(c.StatusRate, c.StatusRate), inbound: newPacer(c.InboundRate, c.InboundRate)}
	w.admission.Store(!c.AdmissionClosed)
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
	w.healthy.Store(true)
	w.launch(ctx, w.maintenance)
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
func (w *Workers) maintenance(ctx context.Context) {
	defer w.healthy.Store(false)
	for ctx.Err() == nil {
		c, cancel := shortCtx(ctx)
		e := w.store.recoverSubmissions(c)
		if e == nil {
			e = w.store.expireSubmissions(c)
		}
		var count int
		if e == nil {
			e = w.store.pool.QueryRow(c, `SELECT count(*) FROM (SELECT 1 FROM message_jobs LIMIT $1) q`, w.cfg.MaxPending+1).Scan(&count)
		}
		cancel()
		var bytes int64
		if e == nil && w.cfg.MaxDatabaseBytes > 0 {
			c, cancel := shortCtx(ctx)
			e = w.store.pool.QueryRow(c, `SELECT pg_database_size(current_database())`).Scan(&bytes)
			cancel()
		}
		w.admission.Store(e == nil && count < w.cfg.MaxPending && !w.cfg.AdmissionClosed && (w.cfg.MaxDatabaseBytes == 0 || bytes < w.cfg.MaxDatabaseBytes))
		if e != nil {
			slog.Warn("queue maintenance failed")
		}
		if !sleep(ctx, 2*time.Second) {
			return
		}
	}
}

func extendCooldown(target *atomic.Int64, delay time.Duration) {
	if delay <= 0 {
		return
	}
	until := time.Now().Add(delay).UnixNano()
	for {
		old := target.Load()
		if old >= until || target.CompareAndSwap(old, until) {
			return
		}
	}
}

// Shared cooldown prevents hammering the provider during a systemic outage; it
// does not convert an ambiguous POST into a retryable submission.
func (w *Workers) cooldown(r SubmitResult) {
	if r.ErrorCode == "" {
		return
	}
	delay := 5 * time.Second
	if r.ErrorCode == "HTTP_401" || r.ErrorCode == "HTTP_400" {
		delay = time.Minute
	} else if r.ErrorCode == "HTTP_429" {
		delay = 15 * time.Second
	} else if r.SafeRetry {
		delay = time.Second
	}
	if r.RetryAfter > delay {
		delay = r.RetryAfter
	}
	extendCooldown(&w.cooldownUntil, delay)
	slog.Warn("provider submit cooldown", "code", r.ErrorCode, "seconds", int(delay.Seconds()))
}
func (w *Workers) submitLoop(ctx context.Context, session *gatewaySession) {
	n := min(w.cfg.ProviderBatch, w.cfg.SendRate)
	for ctx.Err() == nil {
		if wait := time.Until(time.Unix(0, w.cooldownUntil.Load())); wait > 0 {
			if !sleep(ctx, wait) {
				return
			}
			continue
		}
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
		permitCtx, cancelPermit := context.WithTimeout(ctx, w.cfg.Lease/3)
		e = w.send.wait(permitCtx, len(jobs))
		cancelPermit()
		if e != nil || time.Now().UnixNano() < w.cooldownUntil.Load() {
			// No submission was attempted. Leave the claim to expire without
			// consuming an attempt or scheduling reconciliation.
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
		r := w.provider.Submit(ctx, items)
		w.cooldown(r)
		c, cancel = persistCtx()
		if e = w.store.finishSubmissions(c, jobs, attempts, r); e != nil {
			slog.Warn("submit batch result persistence failed", "batch_size", len(items))
		}
		cancel()
	}
}
func (w *Workers) statusLoop(ctx context.Context) {
	for ctx.Err() == nil {
		if wait := time.Until(time.Unix(0, w.statusCooldownUntil.Load())); wait > 0 {
			if !sleep(ctx, wait) {
				return
			}
			continue
		}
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
		type group struct {
			q    StatusQuery
			jobs []Job
		}
		groups := map[string]*group{}
		for _, j := range jobs {
			t := j.Created
			if j.Submitted != nil {
				t = *j.Submitted
			}
			date := ""
			by := false
			if time.Since(t) >= 48*time.Hour {
				date = t.In(w.cfg.Location).Format("2006-01-02")
				by = j.ProviderID != nil
				if !by && w.cfg.ArchiveCustomerPath == "" {
					c, cancel := persistCtx()
					_ = w.store.finishStatus(c, j, Observation{})
					cancel()
					continue
				}
			}
			key := date
			if by {
				key += "/id"
			}
			g := groups[key]
			if g == nil {
				g = &group{q: StatusQuery{ByMessageID: by, ArchiveDate: date}}
				groups[key] = g
			}
			id := j.Correlation
			if by {
				id = *j.ProviderID
			}
			g.q.IDs = append(g.q.IDs, id)
			g.jobs = append(g.jobs, j)
		}
		for _, g := range groups {
			pctx, cancel := context.WithTimeout(ctx, w.cfg.Lease/3)
			e := w.status.wait(pctx, 1)
			cancel()
			if e != nil {
				c, cancel := persistCtx()
				delay := max(time.Second, time.Until(time.Unix(0, w.statusCooldownUntil.Load())))
				for _, j := range g.jobs {
					if err := w.store.release(c, j, delay, "STATUS_DEFERRED"); err != nil {
						slog.Warn("status claim release failed", "message_id", j.ID)
					}
				}
				cancel()
				continue
			}
			var observations map[int64]Observation
			observations, e = w.lookupStatus(ctx, g.q)
			if e != nil {
				slog.Warn("provider status lookup failed")
			}
			c, cancel := persistCtx()
			for _, j := range g.jobs {
				id := j.Correlation
				if g.q.ByMessageID {
					id = *j.ProviderID
				}
				o := observations[id]
				if o.Valid && (o.Correlation != 0 && o.Correlation != j.Correlation || j.ProviderID != nil && o.MessageID > 0 && o.MessageID != *j.ProviderID) {
					o = Observation{}
				}
				if e = w.store.finishStatus(c, j, o); e != nil {
					slog.Warn("status persistence failed", "message_id", j.ID)
				}
			}
			cancel()
		}
	}
}

func (w *Workers) lookupStatus(ctx context.Context, q StatusQuery) (map[int64]Observation, error) {
	observations, err := w.provider.Lookup(ctx, q)
	if delay := retryAfter(err); delay > 0 {
		w.status.cooldown(delay)
		extendCooldown(&w.statusCooldownUntil, delay)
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
		if tg.Detail.Submitted != nil && time.Since(*tg.Detail.Submitted) >= 48*time.Hour {
			date = tg.Detail.Submitted.In(w.cfg.Location).Format("2006-01-02")
			by = tg.ProviderID != nil
			if !by && w.cfg.ArchiveCustomerPath == "" {
				return problem(503, "STATUS_UNAVAILABLE", "Archive status lookup is not configured for this message.")
			}
		}
		key := date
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
			observations, e := w.lookupStatus(ctx, StatusQuery{ByMessageID: g.q.ByMessageID, ArchiveDate: g.q.ArchiveDate, IDs: ids})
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
		if e := w.syncInbound(ctx); e != nil {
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
