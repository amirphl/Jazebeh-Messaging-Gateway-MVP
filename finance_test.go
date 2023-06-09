package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPriceAndVerification(t *testing.T) {
	if _, e := fixedPrice(math.MaxInt64).calculate(2); e == nil {
		t.Fatal("overflow")
	}
	now := time.Now()
	for _, code := range []int{1, 3, 4, 7} {
		j := Job{Created: now.Add(-18 * time.Hour), Status: "provider_accepted"}
		_, v, _, done := statusTransition(j, Observation{Code: code, Valid: true}, now, 18*time.Hour, 24*time.Hour)
		if !done || v != "verified" {
			t.Fatal(code)
		}
	}
}

func testBilling(t *testing.T, ctx context.Context, s *Store, session *gatewaySession, a Auth, other string) {
	t.Helper()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	exec := func(sql string, args ...any) { t.Helper(); _, e := s.pool.Exec(ctx, sql, args...); must(e) }
	exec(`INSERT INTO senders(id,service_number,label) VALUES('finance','982142750099','billing')`)
	exec(`INSERT INTO customer_senders(customer_id,sender_id) VALUES($1,'finance')`, a.Customer)
	send := func(i int) error {
		id := fmt.Sprintf("billing-%016d", i)
		_, e := s.accept(ctx, a, "createMessage", id, id, []SendMessage{{ClientID: id, SenderID: "finance", Recipient: "989121234567", Body: "test", Type: "standard"}}, true)
		return e
	}
	check := func(e error, code string) {
		t.Helper()
		var p *AppError
		if !errors.As(e, &p) || p.Code != code {
			t.Fatalf("expected %s, got %v", code, e)
		}
	}
	key := uuid()
	exec(`INSERT INTO provider_credentials(id,label) VALUES($1,'dedicated')`, key)
	save := func(secret string) {
		must(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.saveVersion(ctx, tx, key, secret) }))
	}
	save("dedicated-secret")
	wrong := *s
	wrong.cfg.MasterKey = []byte("01234567890123456789012345678901")
	wrong.cfg.ProviderKey = ""
	check(wrong.migrate(ctx), "PROVIDER_MASTER_KEY_MISMATCH")
	check(admin(ctx, &wrong, wrong.cfg, []string{"provider-key-list"}), "PROVIDER_MASTER_KEY_MISMATCH")
	wrong.cfg.MasterKey = nil
	check(wrong.migrate(ctx), "PROVIDER_MASTER_KEY_MISMATCH")
	wrong.cfg.MasterKey = []byte("01234567890123456789012345678901")
	if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return wrong.saveVersion(ctx, tx, key, "bad-rotation") }); err == nil {
		t.Fatal("wrong key rotated private credential")
	}
	manage := func(op, customer, previous string) error {
		return s.manageCredential(ctx, "provider-key-"+op, key, "", customer, previous, "tester")
	}
	must(manage("assign", a.Customer, ""))
	exec(`UPDATE customer_message_prices SET effective_until=now() WHERE customer_id=$1`, a.Customer)
	check(send(0), "PRICING_NOT_CONFIGURED")
	must(s.financialCommand(ctx, "customer-price-set", a.Customer, "tester", "", "", "", 300))
	must(s.financialCommand(ctx, "wallet-topup", a.Customer, "test", "seed", "initial", "", 30000))
	check(s.financialCommand(ctx, "wallet-topup", a.Customer, "test", "seed", "initial", "", 30001), "IDEMPOTENCY_CONFLICT")
	results := make(chan error, 200)
	for i := range 200 {
		go func() { results <- send(i) }()
	}
	ok := 0
	for range 200 {
		if e := <-results; e == nil {
			ok++
		} else {
			check(e, "INSUFFICIENT_BALANCE")
		}
	}
	if ok != 100 {
		t.Fatalf("accepted %d", ok)
	}
	balance := func(want int64) {
		t.Helper()
		v, e := s.account(ctx, a.Customer, true, nil)
		must(e)
		if v.(WalletBalance).AvailableAmountToman != want {
			t.Fatalf("wallet %+v expected %d", v, want)
		}
	}
	balance(0)
	check(send(201), "INSUFFICIENT_BALANCE")
	v, e := s.account(ctx, a.Customer, false, url.Values{"limit": {"1"}})
	must(e)
	cursor := *v.(LedgerPage).NextCursor
	_, e = s.account(ctx, other, false, url.Values{"cursor": {cursor}})
	check(e, "INVALID_FILTER")
	v, e = s.account(ctx, a.Customer, false, url.Values{"cursor": {cursor}})
	must(e)
	if len(v.(LedgerPage).Items) != 100 {
		t.Fatal("ledger page size")
	}
	if manage("assign", other, "") == nil {
		t.Fatal("double assignment")
	}
	must(manage("disable", "", ""))
	check(send(201), "SENDING_UNAVAILABLE")
	jobs, e := s.claim(ctx, true, 1)
	must(e)
	if len(jobs) != 0 {
		t.Fatal("disabled route claimed")
	}
	must(manage("enable", "", ""))
	jobs, e = s.claim(ctx, true, 3)
	must(e)
	if len(jobs) != 3 {
		t.Fatal("missing jobs")
	}
	worker := newWorkers(s, nil, s.cfg)
	worker.cooldown(jobs[0].Version, SubmitResult{ErrorCode: "HTTP_401"})
	blocked, e := session.markSubmitting(ctx, jobs, 5*time.Second)
	must(e)
	if len(blocked) != 0 {
		t.Fatal("dispatch ignored cooldown after claim")
	}
	more, e := s.claim(ctx, true, 1)
	must(e)
	if len(more) != 0 {
		t.Fatal("claimed blocked credential")
	}
	exec(`DELETE FROM provider_cooldowns WHERE version_id=$1`, jobs[0].Version)
	att, e := session.markSubmitting(ctx, jobs, 5*time.Second)
	must(e)
	items := map[int64]Observation{}
	for i, j := range jobs {
		items[j.Correlation] = Observation{MessageID: int64(500 + i), Status: "ACCEPTED", Valid: true}
	}
	must(s.finishSubmissions(ctx, jobs, att, SubmitResult{Items: items}))
	var scheduled bool
	must(s.pool.QueryRow(ctx, `SELECT due_at=submitted_at+interval '1 hour' FROM messages m JOIN message_jobs j ON j.message_id=m.id WHERE m.id=$1`, jobs[0].ID).Scan(&scheduled))
	if !scheduled {
		t.Fatal("wrong due time")
	}
	stale, e := s.claim(ctx, true, 1)
	must(e)
	if len(stale) != 1 {
		t.Fatal("expected queued job")
	}
	must(manage("reassign", other, a.Customer))
	var contiguous bool
	must(s.pool.QueryRow(ctx, `SELECT old.unassigned_at=cur.assigned_at FROM provider_credential_assignments old JOIN provider_credential_assignments cur USING(credential_id) WHERE old.credential_id=$1 AND old.customer_id=$2 AND cur.unassigned_at IS NULL`, key, a.Customer).Scan(&contiguous))
	if !contiguous {
		t.Fatal("assignment handoff periods overlap or have a gap")
	}
	marked, e := session.markSubmitting(ctx, stale, 5*time.Second)
	must(e)
	if len(marked) != 0 {
		t.Fatal("stale assignment allowed dispatch")
	}
	must(s.release(ctx, stale[0], 0, ""))
	paused, e := s.claim(ctx, true, 1)
	must(e)
	if len(paused) != 0 {
		t.Fatal("unassigned customer dispatched")
	}
	check(send(201), "SENDING_UNAVAILABLE")
	save("rotated-secret")
	must(manage("disable", "", ""))
	mock := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "dedicated-secret" {
			t.Error("wrong credential used")
		}
		fmt.Fprint(rw, `[{"customerId":1,"status":"DELIVERED","statusCode":1}]`)
	}))
	defer mock.Close()
	cfg := s.cfg
	cfg.BaseURL = mock.URL
	w := newWorkers(s, newCandoo(cfg), cfg)
	must(s.financialCommand(ctx, "customer-price-set", a.Customer, "tester", "", "", "", 400))
	for i, j := range jobs {
		exec(`UPDATE messages SET submitted_at=now()-interval '2 hours' WHERE id=$1`, j.ID)
		exec(`UPDATE message_jobs SET due_at=now()-interval '1 day' WHERE message_id=$1`, j.ID)
		var picked Job
		// Isolate this job from unrelated reconciliation work.
		exec(`UPDATE messages SET status_deadline_at=now()+interval '1 minute' WHERE id=$1`, j.ID)
		claimed, err := s.claim(ctx, false, 1)
		must(err)
		if len(claimed) != 1 || claimed[0].ID != j.ID {
			t.Fatal("wrong job")
		}
		picked = claimed[0]
		provider, err := w.routed(ctx, picked.Version)
		must(err)
		if provider.(*Candoo).cfg.ProviderKey != "dedicated-secret" {
			t.Fatal("historical version lost")
		}
		_, err = provider.Lookup(ctx, StatusQuery{IDs: []int64{1}})
		must(err)
		observation := Observation{Valid: true, Code: []int{3, 4, 7}[i]}
		must(s.finishStatus(ctx, picked, observation))
		must(s.finishStatus(ctx, picked, observation))
	}
	balance(900)
	disputed := jobs[0].ID
	worker.cooldown(jobs[0].Version, SubmitResult{ErrorCode: "HTTP_403"})
	var envKey string
	must(s.pool.QueryRow(ctx, `SELECT id::text FROM provider_credentials WHERE is_global`).Scan(&envKey))
	must(s.manageCredential(ctx, "provider-key-assign", envKey, "", a.Customer, "", "tester"))
	must(send(201))
	must(send(201))
	balance(500)
	// A valid item settles immediately even if the rest of the response is missing.
	jobs, e = s.claim(ctx, true, 2)
	must(e)
	if len(jobs) != 2 {
		t.Fatal("missing explicitly assigned jobs")
	}
	att, e = session.markSubmitting(ctx, jobs, 5*time.Second)
	must(e)
	for i, j := range jobs {
		items[j.Correlation] = Observation{MessageID: int64(500 + i), Status: "ACCEPTED", Valid: true}
	}
	must(s.finishSubmissions(ctx, jobs, att, SubmitResult{Items: items}))
	for _, j := range jobs {
		exec(`UPDATE messages SET submitted_at=now()-interval '2 hours',status_deadline_at=now()+interval '10 minutes' WHERE id=$1`, j.ID)
		exec(`UPDATE message_jobs SET due_at=now()-interval '1 day' WHERE message_id=$1`, j.ID)
	}
	claimed, e := s.claim(ctx, false, 2)
	must(e)
	if len(claimed) != 2 {
		t.Fatal("missing status jobs")
	}
	s.settleBatch(ctx, claimed, map[int64]Observation{claimed[0].Correlation: {Valid: true, Code: 1}})
	var pending bool
	must(s.pool.QueryRow(ctx, `SELECT due_at>now() AND status_attempts=1 FROM message_jobs WHERE message_id=$1`, claimed[1].ID).Scan(&pending))
	if !pending {
		t.Fatal("missing item was not deferred")
	}
	exec(`UPDATE messages SET submitted_at=now()-interval '25 hours',status_deadline_at=now()-interval '1 hour' WHERE id=$1`, claimed[1].ID)
	exec(`UPDATE message_jobs SET due_at=now()-interval '1 hour' WHERE message_id=$1`, claimed[1].ID)
	// A provider cooldown must never postpone local expiry and financial review.
	worker.blockVersion(claimed[1].Version, "status", time.Hour)
	expired, e := s.claim(ctx, false, 1)
	must(e)
	if len(expired) != 1 || expired[0].ID != claimed[1].ID {
		t.Fatal("wrong expired job")
	}
	must(s.finishStatus(ctx, expired[0], Observation{}))
	detail, e := s.detail(ctx, a.Customer, expired[0].ID)
	must(e)
	if detail.Status != "manual_review" || detail.Financial != "review" || detail.ChargeEntryID == nil {
		t.Fatalf("unexpected expired outcome %+v", detail)
	}
	balance(500)
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	summary, e := s.summary(ctx, a.Customer, Filter{From: &from, To: &to, Granularity: "total"})
	must(e)
	b := summary.Buckets[0]
	if b.Total != 101 || *b.ChargedAmountToman != 30400 || *b.RefundedAmountToman != 900 || *b.NetAmountToman != 29500 || *b.DeliveryPercentage != 25 || *b.ManualReview != 1 {
		t.Fatalf("wrong summary %+v", b)
	}
	for _, code := range []int{1, 3, 2} {
		must(s.statusRecheck(ctx, disputed))
		picked, err := s.claim(ctx, false, 1)
		must(err)
		if len(picked) != 1 || picked[0].ID != disputed {
			t.Fatal("missing recheck")
		}
		must(s.finishStatus(ctx, picked[0], Observation{Valid: true, Code: code}))
		var stable bool
		must(s.pool.QueryRow(ctx, `SELECT verification_state='manual_review' AND status='failed' AND financial_state='refunded' AND finalization_reason='conflicting_evidence' FROM messages WHERE id=$1`, disputed).Scan(&stable))
		if !stable {
			t.Fatalf("recheck %d cleared dispute", code)
		}
	}
	balance(500)
	exec(`UPDATE messages SET financial_state='charged' WHERE id=$1`, expired[0].ID)
	var detected bool
	must(s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM (`+reconciliationSQL+`) AS discrepancies(kind,id) WHERE kind='message' AND id=$1)`, expired[0].ID).Scan(&detected))
	if !detected {
		t.Fatal("missing financial review not detected")
	}
	exec(`UPDATE messages SET financial_state='review' WHERE id=$1`, expired[0].ID)
	for _, table := range []string{"wallet_ledger", "message_charges", "customer_wallets"} {
		if _, e = s.pool.Exec(ctx, "DELETE FROM "+table+" WHERE customer_id=$1", a.Customer); e == nil {
			t.Fatal("unprotected", table)
		}
	}
}

// Exercise the actual upgrade with a nonempty queue in a separate schema.
func testPrepaidUpgrade(t *testing.T, ctx context.Context, store *Store) {
	t.Helper()
	schema := "legacy_" + randomHex(8)
	if _, e := store.pool.Exec(ctx, "CREATE SCHEMA "+schema); e != nil {
		t.Fatal(e)
	}
	defer store.pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	cfg := store.cfg
	u, e := url.Parse(cfg.DBURL)
	if e != nil {
		t.Fatal(e)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	cfg.DBURL = u.String()
	s, e := openStore(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer s.pool.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, e := s.pool.Exec(ctx, sql, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`CREATE TABLE schema_migrations(version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`)
	for _, file := range []string{"001_init.sql", "002_exclusive_sender_owner.sql", "003_sender_assignment_periods.sql"} {
		b, e := migrationFS.ReadFile("migrations/" + file)
		if e != nil {
			t.Fatal(e)
		}
		exec(string(b))
		exec(`INSERT INTO schema_migrations(version)VALUES($1)`, file)
	}
	customer, id := uuid(), uuid()
	exec(`INSERT INTO customers(id,name) VALUES($1,'legacy')`, customer)
	exec(`INSERT INTO senders(id,service_number,label) VALUES('legacy','982142750099','legacy')`)
	exec(`INSERT INTO send_requests(customer_id,idempotency_key,operation,canonical_hash,request_id,accepted_at,response)
 VALUES($1,'legacy','createMessage',$2,'old',now(),'{"preserved":true}')`, customer, canonical("createMessage", nil))
	exec(`INSERT INTO messages(id,customer_id,client_message_id,idempotency_key,sender_id,source_number,recipient,body,message_type,retry_count,validity_seconds,created_at,status,submitted_at)
 VALUES($1,$2,'old','legacy','legacy','982142750099','989121234567','test','standard',0,0,now(),'provider_accepted',now()-interval '2 hours')`, id, customer)
	exec(`INSERT INTO message_jobs(message_id,kind) VALUES($1,'status')`, id)
	if e = s.migrate(ctx); e != nil {
		t.Fatal(e)
	}
	// Exercise adoption of a populated pre-verifier database.
	exec(`DELETE FROM provider_master_check`)
	wrong := *s
	wrong.cfg.MasterKey = []byte("01234567890123456789012345678901")
	wrong.cfg.ProviderKey = ""
	if wrong.migrate(ctx) == nil {
		t.Fatal("wrong master adopted existing vault")
	}
	if e = s.migrate(ctx); e != nil {
		t.Fatal(e)
	}
	result, e := s.accept(ctx, Auth{Customer: customer}, "createMessage", "legacy", "new", nil, false)
	if e != nil || string(result) != `{"preserved": true}` {
		t.Fatalf("legacy replay %s %v", result, e)
	}
	jobs, e := s.claim(ctx, false, 1)
	if e != nil || len(jobs) != 1 || jobs[0].Version == "" {
		t.Fatalf("legacy queue %+v %v", jobs, e)
	}
	if e = s.finishStatus(ctx, jobs[0], Observation{Valid: true, Code: 3}); e != nil {
		t.Fatal(e)
	}
	var ok bool
	e = s.pool.QueryRow(ctx, `SELECT financial_state='unbilled' AND status='failed' AND balance_toman=0 AND NOT EXISTS(SELECT FROM wallet_ledger) FROM messages JOIN customer_wallets USING(customer_id) WHERE id=$1`, id).Scan(&ok)
	if e != nil || !ok {
		t.Fatalf("legacy settlement %v", e)
	}
	t.Run("independent provider workers", func(t *testing.T) { testIndependentWorkers(t, ctx, s) })
}

func TestPersistedDeadlineOverridesRuntimeRetention(t *testing.T) {
	now := time.Now()
	deadline := now.Add(time.Hour)
	j := Job{Created: now.Add(-13 * time.Hour), Deadline: &deadline, Verification: "provisional"}
	state, v, _, done := statusTransition(j, Observation{Valid: true, Code: 1}, now, time.Hour, 12*time.Hour)
	if !done || state != "delivered" || v != "verified" {
		t.Fatal("shortened existing deadline")
	}
	deadline = now.Add(-time.Minute)
	state, v, _, done = statusTransition(j, Observation{Valid: true, Code: 1}, now, time.Hour, 24*time.Hour)
	if !done || state != "manual_review" || v != "manual_review" {
		t.Fatal("extended existing deadline")
	}
}
