package main

import (
	"context"
	"time"
)

// Every HTTP replica checks the same elected worker, including the lock's
// database and backend PID. A recent heartbeat from a former leader is stale.
const processingReady = `observed_at > now()-interval '30 seconds'
 AND EXISTS (SELECT FROM pg_catalog.pg_locks l
   WHERE l.locktype='advisory' AND l.granted AND l.mode='ExclusiveLock'
     AND l.database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database())
     AND l.classid=0 AND l.objid=861927122 AND l.objsubid=1 AND l.pid=leader_pid)
 AND (submit_waiting_since IS NULL OR submit_waiting_since > now()-stall_after)
 AND (status_waiting_since IS NULL OR status_waiting_since > now()-stall_after)`

const gatewayReady = `SELECT EXISTS(SELECT FROM gateway_activity WHERE singleton
 AND sending_enabled=$1 AND status_enabled=$2 AND inbound_enabled=$3 AND ` + processingReady + `)`

func (w *Workers) ready(ctx context.Context) bool {
	if !w.healthy.Load() || !w.checkRecent() {
		return false
	}
	var ok bool
	err := w.store.pool.QueryRow(ctx, gatewayReady, w.cfg.SendEnabled, w.cfg.StatusEnabled, w.cfg.InboundEnabled).Scan(&ok)
	return err == nil && ok
}

func (w *Workers) checkRecent() bool {
	return time.Since(time.Unix(0, w.lastCheck.Load())) < 15*time.Second
}

func (w *Workers) admissionOpen() bool {
	return w.admission.Load() && w.checkRecent()
}

// Watch each enabled queue separately. Only committed work resets its timer.
// Include leased jobs, since a stalled worker may still hold the lease. Ignore
// intentionally unassigned or disabled routes and future status checks.
func (w *Workers) publishActivity(ctx context.Context, pid uint32) error {
	submit, status := w.submitProgress.Swap(false), w.statusProgress.Swap(false)
	stall := max(2*time.Minute, w.cfg.Lease+w.cfg.QueuePoll+w.cfg.HTTPTimeout+15*time.Second)
	_, err := w.store.pool.Exec(ctx, `
 INSERT INTO gateway_activity AS a(singleton,leader_pid,sending_enabled,status_enabled,inbound_enabled,
   admission_open,stall_after,submit_waiting_since,status_waiting_since)
 VALUES(true,$1,$2,$3,$4,$5,$6::bigint*interval '1 millisecond',
   CASE WHEN $2 AND NOT $7 AND EXISTS (
     SELECT FROM message_jobs j JOIN messages m ON m.id=j.message_id
     JOIN customer_routes r ON r.customer_id=m.customer_id
     WHERE j.kind='submit' AND j.due_at<=now() AND r.enabled
   ) THEN now() END,
   CASE WHEN $3 AND NOT $8 AND EXISTS (
     SELECT FROM message_jobs WHERE kind IN ('status','reconcile') AND due_at<=now()
   ) THEN now() END)
 ON CONFLICT(singleton) DO UPDATE SET observed_at=now(),leader_pid=excluded.leader_pid,
   sending_enabled=excluded.sending_enabled,status_enabled=excluded.status_enabled,
   inbound_enabled=excluded.inbound_enabled,admission_open=excluded.admission_open,
   stall_after=excluded.stall_after,
   submit_waiting_since=CASE WHEN excluded.submit_waiting_since IS NOT NULL
     THEN coalesce(a.submit_waiting_since,now()) END,
   status_waiting_since=CASE WHEN excluded.status_waiting_since IS NOT NULL
     THEN coalesce(a.status_waiting_since,now()) END`,
		pid, w.cfg.SendEnabled, w.cfg.StatusEnabled, w.cfg.InboundEnabled, w.admissionOpen(),
		stall.Milliseconds(), submit, status)
	if err != nil {
		if submit {
			w.submitProgress.Store(true)
		}
		if status {
			w.statusProgress.Store(true)
		}
	}
	return err
}

func (w *Workers) refreshAdmission(ctx context.Context) error {
	// Bound the count and use jobs_due for each kind. Future verification work
	// uses disk capacity but does not compete with the dispatch backlog.
	c, cancel := shortCtx(ctx)
	defer cancel()
	var capacity, ready bool
	err := w.store.pool.QueryRow(c, `SELECT NOT admission AND
 (SELECT count(*) FROM (
   SELECT 1 FROM message_jobs WHERE kind='submit'
   UNION ALL SELECT 1 FROM message_jobs WHERE kind='status' AND due_at<=now()
   UNION ALL SELECT 1 FROM message_jobs WHERE kind='reconcile' AND due_at<=now()
   LIMIT $4
 ) pending) < $4
 AND ($5::bigint=0 OR pg_database_size(current_database())<$5),
 (`+gatewayReady+`) FROM operational_pauses WHERE singleton`,
		w.cfg.SendEnabled, w.cfg.StatusEnabled, w.cfg.InboundEnabled, w.cfg.MaxPending, w.cfg.MaxDatabaseBytes).Scan(&capacity, &ready)
	w.admission.Store(err == nil && ready && capacity && !w.cfg.AdmissionClosed)
	w.healthy.Store(err == nil)
	if err == nil {
		w.lastCheck.Store(time.Now().UnixNano())
	}
	return err
}
