package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/gofiber/fiber/v3"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Requires an explicitly disposable PostgreSQL database. The suite creates an isolated
// schema and removes only that schema; it never drops the caller's database.
func TestPostgresGateway(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("set TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := Config{DBURL: dbURL, PoolMax: 16, PoolMin: 1, BodyMax: 8 * 1024 * 1024, BatchMax: 1000, KeyRate: 10000, KeyBurst: 10000, IPRate: 10000, IPBurst: 10000, ReportConcurrency: 4, ReportTimeout: 10 * time.Second, AcceptTimeout: 5 * time.Second, HTTPTimeout: time.Second, Lease: 60 * time.Second, VerifyAfter: time.Hour, UnknownAfter: 24 * time.Hour, MaxAttempts: 5, Pepper: []byte(strings.Repeat("a", 32)), CursorKey: []byte(strings.Repeat("b", 32)), Location: time.UTC}
	bootstrap, e := openStore(ctx, c)
	if e != nil {
		t.Fatal(e)
	}
	defer bootstrap.pool.Close()
	schema := "test_" + randomHex(8)
	if _, e = bootstrap.pool.Exec(ctx, `CREATE SCHEMA `+schema); e != nil {
		t.Fatal(e)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = bootstrap.pool.Exec(c, `DROP SCHEMA `+schema+` CASCADE`)
	}()
	u, e := url.Parse(dbURL)
	if e != nil || u.Scheme == "" {
		t.Fatal("TEST_DATABASE_URL must be a PostgreSQL URL")
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	c.DBURL = u.String()
	s, e := openStore(ctx, c)
	if e != nil {
		t.Fatal(e)
	}
	defer s.pool.Close()
	if e = s.migrate(ctx); e != nil {
		t.Fatal(e)
	}
	if e = s.migrate(ctx); e != nil {
		t.Fatal("migration replay", e)
	}
	createTenant := func(name string, permissions []string) (string, string, string) {
		t.Helper()
		id, kid := uuid(), uuid()
		p, k := newKey()
		if _, e := s.pool.Exec(ctx, `INSERT INTO customers(id,name) VALUES($1,$2)`, id, name); e != nil {
			t.Fatal(e)
		}
		if _, e := s.pool.Exec(ctx, `INSERT INTO api_keys(id,customer_id,prefix,digest,scopes) VALUES($1,$2,$3,$4,$5)`, kid, id, p, digest(c.Pepper, k), permissions); e != nil {
			t.Fatal(e)
		}
		return id, kid, k
	}
	perms := []string{"messages:send", "messages:read", "reports:read", "senders:read", "inbound:read", "account:read"}
	a, akid, akey := createTenant("A", perms)
	b, _, bkey := createTenant("B", perms)
	_, _, readKey := createTenant("Read", []string{"messages:read"})
	if _, e = s.pool.Exec(ctx, `INSERT INTO senders(id,service_number,label) VALUES('snd_test','982142750000','A'),('snd_b','982142750001','B')`); e != nil {
		t.Fatal(e)
	}
	if _, e = s.pool.Exec(ctx, `INSERT INTO customer_senders(customer_id,sender_id,inbound_enabled,valid_from) VALUES($1,'snd_test',true,now()-interval '1 day'),($2,'snd_b',true,now()-interval '1 day')`, a, b); e != nil {
		t.Fatal(e)
	}
	t.Run("exclusive sender assignment", func(t *testing.T) {
		const sender = "snd_exclusive"
		if _, err := s.pool.Exec(ctx, `INSERT INTO senders(id,service_number,label) VALUES($1,'982142750002','Exclusive')`, sender); err != nil {
			t.Fatal(err)
		}
		command := func(op, customer string, flags ...string) error {
			args := []string{op, "--customer", customer, "--sender", sender}
			return admin(ctx, s, c, append(args, flags...))
		}
		customers := []string{a, b}
		var results [2]error
		var wg sync.WaitGroup
		for i, customer := range customers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = command("sender-assign", customer)
			}()
		}
		wg.Wait()
		winner, loser := 0, 1
		if results[0] != nil {
			winner, loser = 1, 0
		}
		if results[winner] != nil || safeError(results[loser]) != "SENDER_ALREADY_ASSIGNED" {
			t.Fatalf("concurrent claims: %v", results)
		}
		original, next := customers[winner], customers[loser]
		if err := command("sender-assign", original); err != nil {
			t.Fatal("repeat assignment", err)
		}
		if err := command("sender-unassign", original); err != nil {
			t.Fatal(err)
		}
		if err := command("sender-assign", next, "--inbound"); err != nil {
			t.Fatal("transfer after release", err)
		}
		if err := command("sender-unassign", next); err != nil {
			t.Fatal(err)
		}
		if err := command("sender-assign", original); safeError(err) != "SENDER_ALREADY_ASSIGNED" {
			t.Fatalf("inbound owner should prevent reactivation for another customer: %v", err)
		}
	})
	worker := newWorkers(s, nil, c)
	worker.healthy.Store(true)
	api, e := newAPI(ctx, s, worker, c)
	if e != nil {
		t.Fatal(e)
	}
	request := func(method, path, key, idem, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if key != "" {
			r.Header.Set("X-API-Key", key)
		}
		if idem != "" {
			r.Header.Set("Idempotency-Key", idem)
		}
		out := httptest.NewRecorder()
		api.ServeHTTP(out, r)
		return out
	}
	want := func(r *httptest.ResponseRecorder, code int) {
		t.Helper()
		if r.Code != code {
			t.Fatalf("want %d got %d: %s", code, r.Code, r.Body.String())
		}
		if r.Header().Get("X-Request-Id") == "" {
			t.Fatal("missing request ID")
		}
	}
	want(request("GET", "/v1/senders", "", "", ""), 401)
	want(request("POST", "/v1/messages", readKey, "idem_read_12345678", basicJSON), 403)
	want(request("POST", "/v1/messages", bkey, "idem_b_1234567890", basicJSON), 403)
	const idem = "idem_same_1234567890"
	// Concurrent acceptance and replay must yield exactly one message, one queue entry and one immutable response.
	var wg sync.WaitGroup
	responses := make(chan *httptest.ResponseRecorder, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); responses <- request("POST", "/v1/messages", akey, idem, basicJSON) }()
	}
	wg.Wait()
	close(responses)
	var first SingleResponse
	for r := range responses {
		want(r, 202)
		var got SingleResponse
		if e = json.Unmarshal(r.Body.Bytes(), &got); e != nil {
			t.Fatal(e)
		}
		if first.Message.ID == "" {
			first = got
		} else if first != got {
			t.Fatal("idempotent response differs")
		}
	}
	var n int
	if e = s.pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE customer_id=$1`, a).Scan(&n); e != nil || n != 1 {
		t.Fatalf("duplicate acceptance %d %v", n, e)
	}
	want(request("POST", "/v1/messages", akey, idem, strings.Replace(basicJSON, "سلام", "changed", 1)), 409)
	want(request("POST", "/v1/messages", akey, "idem_new_1234567890", basicJSON), 409)
	good := strings.Replace(basicJSON, "order-1", "order-2", 1)
	badBatch := `{"messages":[` + good + `,` + basicJSON + `]}`
	want(request("POST", "/v1/messages/batch", akey, "idem_batch_dup_123456", badBatch), 409)
	if e = s.pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE customer_id=$1`, a).Scan(&n); e != nil || n != 1 {
		t.Fatal("atomic batch rollback failed", n, e)
	}
	batch := `{"messages":[` + good + `,` + strings.Replace(basicJSON, "order-1", "order-3", 1) + `]}`
	rr := request("POST", "/v1/messages/batch", akey, "idem_batch_ok_1234567", batch)
	want(rr, 202)
	var accepted BatchResponse
	if e = json.Unmarshal(rr.Body.Bytes(), &accepted); e != nil || accepted.Count != 2 {
		t.Fatal("batch response", e)
	}
	want(request("GET", "/v1/messages/"+first.Message.ID, bkey, "", ""), 404)
	rr = request("GET", "/v1/messages/"+first.Message.ID, akey, "", "")
	want(rr, 200)
	var detail Detail
	if e = json.Unmarshal(rr.Body.Bytes(), &detail); e != nil || detail.Financial != "review" || detail.ReservedAmountToman != nil {
		t.Fatal("finance compatibility", e)
	}
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q],"client_message_ids":["order-1","missing"]}`, first.Message.ID))
	want(rr, 200)
	var lookup MessageLookupResponse
	if e = json.Unmarshal(rr.Body.Bytes(), &lookup); e != nil || len(lookup.Items) != 1 {
		t.Fatal("lookup duplicates", e)
	}
	rr = request("GET", "/v1/senders", bkey, "", "")
	want(rr, 200)
	if strings.Contains(rr.Body.String(), "snd_test") {
		t.Fatal("cross-tenant sender leak")
	}
	want(request("GET", "/v1/account/balance", akey, "", ""), 501)
	want(request("GET", "/v1/account/ledger", akey, "", ""), 501)
	from := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	to := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	filter := "from=" + url.QueryEscape(from) + "&to=" + url.QueryEscape(to)
	rr = request("GET", "/v1/reports/messages?"+filter+"&limit=1", akey, "", "")
	want(rr, 200)
	var page Page[ReportItem]
	if e = json.Unmarshal(rr.Body.Bytes(), &page); e != nil || len(page.Items) != 1 || page.Next == nil || page.Items[0].Body != nil {
		t.Fatal("report page", e)
	}
	want(request("GET", "/v1/reports/messages?"+filter+"&cursor="+url.QueryEscape(*page.Next), bkey, "", ""), 400)
	rr = request("GET", "/v1/reports/messages?"+filter+"&cursor="+url.QueryEscape(*page.Next), akey, "", "")
	want(rr, 200)
	if e = json.Unmarshal(rr.Body.Bytes(), &page); e != nil || len(page.Items) != 2 {
		t.Fatal("keyset pagination", e)
	}
	rr = request("GET", "/v1/reports/messages?"+filter+"&include_body=true", akey, "", "")
	want(rr, 200)
	if !strings.Contains(rr.Body.String(), "سلام") {
		t.Fatal("body opt-in not honored")
	}
	rr = request("GET", "/v1/reports/summary?"+filter+"&granularity=total", akey, "", "")
	want(rr, 200)
	var summary Summary
	if e = json.Unmarshal(rr.Body.Bytes(), &summary); e != nil || len(summary.Buckets) != 1 || summary.Buckets[0].Total != 3 || summary.Buckets[0].Pending != 3 {
		t.Fatal("summary counts", e)
	}
	expiredBody := strings.Replace(basicJSON, "order-1", "order-expired", 1)
	expiredBody = strings.Replace(expiredBody, `"body":"سلام"`, `"body":"سلام","delivery_options":{"validity_period_seconds":1}`, 1)
	want(request("POST", "/v1/messages", akey, "idem_expired_12345678", expiredBody), 202)
	if _, e = s.pool.Exec(ctx, `UPDATE messages SET created_at=now()-interval '2 seconds' WHERE customer_id=$1 AND client_message_id='order-expired'`, a); e != nil {
		t.Fatal(e)
	}
	unexpiredJobs, e := s.claim(ctx, true, 10)
	if e != nil || len(unexpiredJobs) != 3 {
		t.Fatalf("expired message was claimable: %d %v", len(unexpiredJobs), e)
	}
	for _, j := range unexpiredJobs {
		if e = s.release(ctx, j, 0, ""); e != nil {
			t.Fatal(e)
		}
	}
	if e = s.expireSubmissions(ctx); e != nil {
		t.Fatal(e)
	}
	var expiredState, expiredVerification string
	if e = s.pool.QueryRow(ctx, `SELECT status,verification_state FROM messages WHERE customer_id=$1 AND client_message_id='order-expired'`, a).Scan(&expiredState, &expiredVerification); e != nil || expiredState != "failed" || expiredVerification != "manual_review" {
		t.Fatalf("business validity not enforced: %s %s %v", expiredState, expiredVerification, e)
	}
	if e = s.pool.QueryRow(ctx, `SELECT count(*) FROM message_jobs j JOIN messages m ON m.id=j.message_id WHERE m.customer_id=$1 AND m.client_message_id='order-expired'`, a).Scan(&n); e != nil || n != 0 {
		t.Fatalf("expired message remained queued: %d %v", n, e)
	}
	// Inbound insertion + durable checkpoint + deduplication and ownership.
	if _, e = s.pool.Exec(ctx, `INSERT INTO inbound_sync_state(id,window_start) VALUES(1,now()-interval '1 day')`); e != nil {
		t.Fatal(e)
	}
	end := time.Now().UTC()
	rec := InboundRecord{ProviderID: 123, ServiceNumber: "982142750000", MobileNumber: "989121234567", Message: "incoming", ReceivedDate: end.Add(-time.Minute).Format(time.RFC3339)}
	in := InboundPage{Items: []InboundRecord{rec, {ProviderID: 124, ServiceNumber: "9899999", MobileNumber: "989121234567", Message: "quarantine", ReceivedDate: rec.ReceivedDate}}, CurrentPage: 0, TotalPages: 1, TotalItems: 2}
	if e = s.persistInbound(ctx, in, end, 0, time.UTC); e != nil {
		t.Fatal(e)
	}
	if e = s.persistInbound(ctx, in, end, 0, time.UTC); e != nil {
		t.Fatal(e)
	}
	rr = request("GET", "/v1/inbound-messages", akey, "", "")
	want(rr, 200)
	if strings.Contains(rr.Body.String(), "quarantine") || strings.Count(rr.Body.String(), "incoming") != 1 {
		t.Fatal("inbound isolation/deduplication")
	}
	rr = request("GET", "/v1/inbound-messages", bkey, "", "")
	want(rr, 200)
	if strings.Contains(rr.Body.String(), "incoming") {
		t.Fatal("inbound cross-tenant leak")
	}
	// Persisted claim and submission attempt; simulate provider accepted but response lost, then recovery.
	jobs, e := s.claim(ctx, true, 3)
	if e != nil || len(jobs) != 3 {
		t.Fatal("claim", len(jobs), e)
	}
	attempts, e := s.markSubmitting(ctx, jobs)
	if e != nil || len(attempts) != 3 {
		t.Fatal("attempt persistence", len(attempts), e)
	}
	if e = s.finishSubmissions(ctx, jobs[:1], attempts, SubmitResult{ErrorCode: "LOST_RESPONSE"}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.pool.Exec(ctx, `UPDATE message_jobs SET lease_until=now()-interval '1 second' WHERE kind='submit'`); e != nil {
		t.Fatal(e)
	}
	if e = s.recoverSubmissions(ctx); e != nil {
		t.Fatal(e)
	}
	j2, e := s.claim(ctx, true, 10)
	if e != nil || len(j2) != 0 {
		t.Fatal("ambiguous submission requeued for send", len(j2), e)
	}
	if _, e = s.pool.Exec(ctx, `UPDATE message_jobs SET due_at=now()`); e != nil {
		t.Fatal(e)
	}
	statusJobs, e := s.claim(ctx, false, 10)
	if e != nil || len(statusJobs) != 3 {
		t.Fatal("reconciliation claims", len(statusJobs), e)
	}
	claimToken := statusJobs[0].Token
	for i := 0; i < 2; i++ {
		if e = s.statusRecheck(ctx, statusJobs[0].ID); e != nil {
			t.Fatal("idempotent status recheck", e)
		}
	}
	var recheckToken string
	if e = s.pool.QueryRow(ctx, `SELECT claim_token::text FROM message_jobs WHERE message_id=$1`, statusJobs[0].ID).Scan(&recheckToken); e != nil || recheckToken != claimToken {
		t.Fatalf("active status lease was disrupted: %s %s %v", claimToken, recheckToken, e)
	}
	if e = s.finishStatus(ctx, statusJobs[0], Observation{Correlation: statusJobs[0].Correlation, MessageID: 987654, Code: 1, Status: "DELIVERED", Valid: true}); e != nil {
		t.Fatal(e)
	}
	var firstDelivered, correctedDelivered time.Time
	if e = s.pool.QueryRow(ctx, `SELECT delivered_at FROM messages WHERE id=$1`, statusJobs[0].ID).Scan(&firstDelivered); e != nil {
		t.Fatal(e)
	}
	if e = s.statusRecheck(ctx, statusJobs[0].ID); e != nil {
		t.Fatal("idle status recheck", e)
	}
	if _, e = s.pool.Exec(ctx, `UPDATE message_jobs SET due_at=now() WHERE message_id=$1`, statusJobs[0].ID); e != nil {
		t.Fatal(e)
	}
	corrections, e := s.claim(ctx, false, 1)
	if e != nil || len(corrections) != 1 || corrections[0].ID != statusJobs[0].ID {
		t.Fatalf("claim correction: %+v %v", corrections, e)
	}
	if e = s.finishStatus(ctx, corrections[0], Observation{Correlation: corrections[0].Correlation, MessageID: 987654, Code: 3, Status: "FAILED", Valid: true}); e != nil {
		t.Fatal(e)
	}
	if e = s.pool.QueryRow(ctx, `SELECT delivered_at FROM messages WHERE id=$1 AND status='failed'`, statusJobs[0].ID).Scan(&correctedDelivered); e != nil || !correctedDelivered.Equal(firstDelivered) {
		t.Fatalf("first delivery observation was erased: %v %v", firstDelivered, correctedDelivered)
	}
	// Actual Fiber adaptor smoke (not just httptest on the underlying handlers).
	f := newFiberApp(api, c)
	req := httptest.NewRequest(http.MethodGet, "/v1/messages/"+first.Message.ID, nil)
	req.Header.Set("X-API-Key", akey)
	res, e := f.Test(req)
	if e != nil {
		t.Fatal(e)
	}
	rb, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !bytes.Contains(rb, []byte(first.Message.ID)) {
		t.Fatalf("Fiber route failed: %d %s", res.StatusCode, rb)
	}
	errorApp := fiber.New(fiber.Config{ErrorHandler: fiberErrorHandler})
	errorApp.Get("/test-error", func(fiber.Ctx) error { return fiber.ErrRequestEntityTooLarge })
	req = httptest.NewRequest(http.MethodGet, "/test-error", nil)
	res, e = errorApp.Test(req)
	if e != nil {
		t.Fatal(e)
	}
	var oversizedProblem Problem
	if e = json.NewDecoder(res.Body).Decode(&oversizedProblem); e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusRequestEntityTooLarge || oversizedProblem.Code != "PAYLOAD_TOO_LARGE" || res.Header.Get("Content-Type") != "application/problem+json" || res.Header.Get("X-Request-Id") == "" {
		t.Fatalf("Fiber error contract failed: %d %+v", res.StatusCode, oversizedProblem)
	}
	if _, e = s.pool.Exec(ctx, `UPDATE api_keys SET active=false WHERE id=$1`, akid); e != nil {
		t.Fatal(e)
	}
	want(request("GET", "/v1/senders", akey, "", ""), 401)
}
