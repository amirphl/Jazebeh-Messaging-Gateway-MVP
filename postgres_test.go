package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gofiber/fiber/v3"
	"github.com/jackc/pgx/v5"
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

type testStatusProvider struct {
	mu       sync.Mutex
	queries  []StatusQuery
	lookupFn func(context.Context, StatusQuery) (map[int64]Observation, error)
}

func (p *testStatusProvider) Submit(context.Context, []ProviderMessage) SubmitResult {
	return SubmitResult{Items: map[int64]Observation{}}
}
func (p *testStatusProvider) Lookup(ctx context.Context, q StatusQuery) (map[int64]Observation, error) {
	p.mu.Lock()
	q.IDs = append([]int64(nil), q.IDs...)
	p.queries = append(p.queries, q)
	fn := p.lookupFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, q)
	}
	out := make(map[int64]Observation, len(q.IDs))
	for _, id := range q.IDs {
		o := Observation{Code: 1, Status: "DELIVERED", Valid: true}
		if q.ByMessageID {
			o.MessageID = id
		} else {
			o.Correlation = id
			o.MessageID = id + 1
		}
		out[id] = o
	}
	return out, nil
}
func (p *testStatusProvider) FetchInbound(context.Context, time.Time, time.Time, int) (InboundPage, error) {
	return InboundPage{}, nil
}
func (p *testStatusProvider) recordedQueries() []StatusQuery {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]StatusQuery(nil), p.queries...)
}
func (p *testStatusProvider) clearQueries() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries = nil
}

// Requires an explicitly disposable PostgreSQL database. The suite creates an isolated
// schema and removes only that schema; it never drops the caller's database.
func TestPostgresGateway(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("set TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := Config{ProviderKey: "mock-global", MasterKey: bytes.Repeat([]byte{1}, 32), RetryInitial: time.Minute, RetryMax: 30 * time.Minute, PendingInterval: 15 * time.Minute, FinalMargin: 5 * time.Minute, DBURL: dbURL, PoolMax: 16, PoolMin: 1, BodyMax: 8 * 1024 * 1024, BatchMax: 1000, KeyRate: 10000, KeyBurst: 10000, IPRate: 10000, IPBurst: 10000, ReportConcurrency: 4, ReportTimeout: 10 * time.Second, AcceptTimeout: 5 * time.Second, HTTPTimeout: time.Second, Lease: 60 * time.Second, VerifyAfter: time.Hour, UnknownAfter: 24 * time.Hour, MaxAttempts: 5, Pepper: []byte(strings.Repeat("a", 32)), CursorKey: []byte(strings.Repeat("b", 32)), Location: time.UTC}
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
	t.Run("upgrade from previous schema", func(t *testing.T) { testPrepaidUpgrade(t, ctx, s) })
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
		if e := s.financialCommand(ctx, "customer-price-set", id, "test", "", "", "", 300); e != nil {
			t.Fatal(e)
		}
		if e := s.financialCommand(ctx, "wallet-topup", id, "test", "seed", "initial", "", 30000); e != nil {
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
	if _, e = s.pool.Exec(ctx, `INSERT INTO customer_senders(customer_id,sender_id,valid_from) VALUES($1,'snd_test',now()-interval '1 day'),($2,'snd_b',now()-interval '1 day')`, a, b); e != nil {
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
		start := func(customer string) time.Time {
			t.Helper()
			var at time.Time
			if err := s.pool.QueryRow(ctx, `SELECT valid_from FROM customer_senders WHERE sender_id=$1 AND customer_id=$2 AND valid_until IS NULL`, sender, customer).Scan(&at); err != nil {
				t.Fatal(err)
			}
			return at
		}
		first := start(original)
		if err := command("sender-reassign", next, "--from-customer", original); err != nil {
			t.Fatal("transfer", err)
		}
		second := start(next)
		if err := command("sender-reassign", original, "--from-customer", next); err != nil {
			t.Fatal("return transfer", err)
		}
		third := start(original)
		if err := command("sender-assign", original, "--inbound"); err != nil || !start(original).Equal(third) {
			t.Fatal("repeat assignment changed the boundary", err)
		}
		if err := command("sender-unassign", original); err != nil {
			t.Fatal(err)
		}
		var released time.Time
		if err := s.pool.QueryRow(ctx, `SELECT max(valid_until) FROM customer_senders WHERE sender_id=$1`, sender).Scan(&released); err != nil {
			t.Fatal(err)
		}
		if err := command("sender-assign", next); err != nil {
			t.Fatal("assign after release", err)
		}
		// Import a delayed page after all transfers, including records exactly on boundaries.
		times := []time.Time{first.Add(-time.Microsecond), first, second, third, released, start(next)}
		page := InboundPage{TotalPages: 1, TotalItems: int64(len(times))}
		for i, at := range times {
			page.Items = append(page.Items, InboundRecord{ProviderID: int64(900 + i), ServiceNumber: "982142750002", MobileNumber: "989121234567", Message: fmt.Sprint(i), ReceivedDate: at.Format(time.RFC3339Nano)})
		}
		if err := s.persistInbound(ctx, page, time.Now(), 0, time.UTC); err != nil {
			t.Fatal(err)
		}
		for owner, expected := range map[string]string{original: "31", next: "52"} {
			items, err := s.inbound(ctx, owner, Filter{Sender: sender, Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			var received string
			for _, item := range items.Items {
				received += item.Message
			}
			if received != expected {
				t.Fatalf("customer read messages %q, want %q", received, expected)
			}
			senders, err := s.senders(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, item := range senders {
				if item.ID == sender {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("repeated assignment listed sender %d times", count)
			}
		}
		if _, err := s.pool.Exec(ctx, `INSERT INTO customer_senders(customer_id,sender_id,enabled,valid_from,valid_until) VALUES($1,$2,false,$3,$4)`, next, sender, first, third); err == nil {
			t.Fatal("database allowed overlapping historical periods")
		}

	})
	c.StatusEnabled, c.StatusRate, c.StatusBatch = true, 100, 10
	provider := &testStatusProvider{}
	worker := newWorkers(s, provider, c)
	worker.status.readyAt = time.Now().Add(-time.Second)
	// This HTTP fixture has no running scheduler. Readiness is exercised
	// separately against a live advisory-lock session below.
	worker.admission.Store(true)
	worker.lastCheck.Store(time.Now().UnixNano())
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
	// No implicit route even when the environment contains a valid Candoo key.
	want(request("POST", "/v1/messages", akey, idem, basicJSON), 503)
	want(request("POST", "/v1/messages/batch", akey, idem, `{"messages":[`+basicJSON+`]}`), 503)
	var envKey string
	if e = s.pool.QueryRow(ctx, `SELECT id::text FROM provider_credentials WHERE is_global`).Scan(&envKey); e != nil {
		t.Fatal(e)
	}
	assign := func(op, key, customer string) error {
		return s.manageCredential(ctx, "provider-key-"+op, key, "", customer, "", "tester")
	}
	if e = assign("assign", envKey, a); e != nil {
		t.Fatal(e)
	}
	if assign("assign", envKey, b) == nil {
		t.Fatal("environment key shared")
	}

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
	if e = json.Unmarshal(rr.Body.Bytes(), &detail); e != nil || detail.Financial != "charged" || detail.ChargedAmountToman == nil || *detail.ChargedAmountToman != 300 || detail.ReservedAmountToman != nil {
		t.Fatal("finance compatibility", e)
	}
	if _, e = s.pool.Exec(ctx, `UPDATE messages SET submitted_at=now(),status='provider_accepted',verification_state='provisional' WHERE id=$1`, first.Message.ID); e != nil {
		t.Fatal(e)
	}
	// This lookup fixture simulates a submitted message outside the worker.
	// It must no longer contribute to the unsent backlog.
	if _, e = s.pool.Exec(ctx, "DELETE FROM message_jobs WHERE message_id=$1", first.Message.ID); e != nil {
		t.Fatal(e)
	}
	var firstCorrelation int64
	if e = s.pool.QueryRow(ctx, `SELECT provider_customer_id FROM messages WHERE id=$1`, first.Message.ID).Scan(&firstCorrelation); e != nil {
		t.Fatal(e)
	}
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q],"client_message_ids":["order-1","missing"]}`, first.Message.ID))
	want(rr, 200)
	var lookup MessageLookupResponse
	if e = json.Unmarshal(rr.Body.Bytes(), &lookup); e != nil || len(lookup.Items) != 1 || lookup.Items[0].Status != "delivered" || lookup.Items[0].Verification != "provisional" || lookup.Items[0].LastStatus == nil {
		t.Fatal("lookup duplicates", e)
	}
	if got := lookup.Items[0]; got.Delivered == nil || !got.Delivered.Equal(*got.LastStatus) {
		t.Fatalf("fresh delivery lacks its observation time: %+v", got)
	}
	provider.lookupFn = func(context.Context, StatusQuery) (map[int64]Observation, error) {
		return nil, errors.New("provider unavailable")
	}
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q]}`, first.Message.ID))
	want(rr, 503)
	if strings.Contains(rr.Body.String(), "provider_accepted") {
		t.Fatal("provider failure returned stale status")
	}
	provider.lookupFn = func(context.Context, StatusQuery) (map[int64]Observation, error) {
		return map[int64]Observation{}, nil
	}
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q]}`, first.Message.ID))
	want(rr, 503)
	provider.lookupFn = func(_ context.Context, q StatusQuery) (map[int64]Observation, error) {
		return map[int64]Observation{q.IDs[0]: {Code: -1, Status: "NOT FOUND", Valid: true}}, nil
	}
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q]}`, first.Message.ID))
	want(rr, 503)
	provider.lookupFn = nil

	unsubmittedID := accepted.Messages[0].ID
	provider.clearQueries()
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q]}`, unsubmittedID))
	want(rr, 409)
	if len(provider.recordedQueries()) != 0 {
		t.Fatal("unsubmitted message was queried")
	}

	batchLookup := fmt.Sprintf(`{"message_ids":[%q,%q]}`, accepted.Messages[0].ID, accepted.Messages[1].ID)
	current := map[int64]Observation{}
	var correlations [2]int64
	for i, msg := range accepted.Messages {
		if err := s.pool.QueryRow(ctx, `UPDATE messages SET submitted_at=now() WHERE id=$1 RETURNING provider_customer_id`, msg.ID).Scan(&correlations[i]); err != nil {
			t.Fatal(err)
		}
		current[correlations[i]] = Observation{Correlation: correlations[i], Code: 2, Valid: true}
	}
	provider.lookupFn = func(_ context.Context, q StatusQuery) (map[int64]Observation, error) {
		result := make(map[int64]Observation)
		for _, id := range q.IDs {
			if o, ok := current[id]; ok {
				result[id] = o
			}
		}
		return result, nil
	}
	checkBatch := func(firstStatus, secondStatus string) {
		t.Helper()
		reply := request("POST", "/v1/messages/lookup", akey, "", batchLookup)
		want(reply, 200)
		var result MessageLookupResponse
		if err := json.Unmarshal(reply.Body.Bytes(), &result); err != nil || len(result.Items) != 2 {
			t.Fatalf("batch lookup returned %s", reply.Body.String())
		}
		statuses := map[string]string{}
		for _, item := range result.Items {
			statuses[item.ID] = item.Status
		}
		if statuses[accepted.Messages[0].ID] != firstStatus || statuses[accepted.Messages[1].ID] != secondStatus {
			t.Fatalf("unexpected batch statuses: %v", statuses)
		}
	}
	checkBatch("delivery_pending", "delivery_pending")
	current[correlations[0]] = Observation{Correlation: correlations[0], Code: 1, Valid: true}
	current[correlations[1]] = Observation{Correlation: correlations[1], Code: 3, Valid: true}
	checkBatch("delivered", "failed")
	delete(current, correlations[1])
	rr = request("POST", "/v1/messages/lookup", akey, "", batchLookup)
	want(rr, 503)
	var failure struct {
		Code  string          `json:"code"`
		Items json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &failure); err != nil || failure.Code != "STATUS_UNAVAILABLE" || failure.Items != nil {
		t.Fatalf("incomplete batch lookup returned %s", rr.Body.String())
	}
	provider.lookupFn = nil

	bBody := strings.Replace(strings.Replace(basicJSON, "order-1", "tenant-b-message", 1), "snd_test", "snd_b", 1)
	want(request("POST", "/v1/messages", bkey, "idem_b_message_12345678", bBody), 503)
	bKeyID := uuid()
	if _, e = s.pool.Exec(ctx, `INSERT INTO provider_credentials(id,label) VALUES($1,'tenant-b')`, bKeyID); e != nil {
		t.Fatal(e)
	}
	if e = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.saveVersion(ctx, tx, bKeyID, "tenant-b-secret") }); e != nil {
		t.Fatal(e)
	}
	t.Run("credential-specific cooldowns", func(t *testing.T) { testVersionCooldowns(t, ctx, s, bKeyID) })
	if e = assign("assign", bKeyID, b); e != nil {
		t.Fatal(e)
	}
	rr = request("POST", "/v1/messages", bkey, "idem_b_message_12345678", bBody)
	want(rr, 202)
	var bAccepted SingleResponse
	if e = json.Unmarshal(rr.Body.Bytes(), &bAccepted); e != nil {
		t.Fatal(e)
	}
	if _, e = s.pool.Exec(ctx, `UPDATE messages SET submitted_at=now() WHERE id=$1`, bAccepted.Message.ID); e != nil {
		t.Fatal(e)
	}
	var bCorrelation int64
	if e = s.pool.QueryRow(ctx, `SELECT provider_customer_id FROM messages WHERE id=$1`, bAccepted.Message.ID).Scan(&bCorrelation); e != nil {
		t.Fatal(e)
	}
	provider.clearQueries()
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q,%q]}`, first.Message.ID, bAccepted.Message.ID))
	want(rr, 200)
	if e = json.Unmarshal(rr.Body.Bytes(), &lookup); e != nil || len(lookup.Items) != 1 {
		t.Fatal("cross-tenant lookup result", e)
	}
	queries := provider.recordedQueries()
	if len(queries) != 1 || len(queries[0].IDs) != 1 || queries[0].IDs[0] != firstCorrelation || queries[0].IDs[0] == bCorrelation {
		t.Fatalf("cross-tenant status queried: %+v", queries)
	}

	archiveProviderID := int64(987654321)
	if _, e = s.pool.Exec(ctx, `UPDATE messages SET submitted_at=now()-interval '72 hours',provider_message_id=$2 WHERE id=$1`, first.Message.ID, archiveProviderID); e != nil {
		t.Fatal(e)
	}
	provider.clearQueries()
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q]}`, first.Message.ID))
	want(rr, 200)
	queries = provider.recordedQueries()
	if len(queries) != 1 || !queries[0].ByMessageID || queries[0].ArchiveDate == "" || len(queries[0].IDs) != 1 || queries[0].IDs[0] != archiveProviderID {
		t.Fatalf("archive status lookup not selected: %+v", queries)
	}

	if _, e = s.pool.Exec(ctx, `UPDATE messages SET submitted_at=now()-interval '72 hours',provider_message_id=NULL WHERE id=$1`, unsubmittedID); e != nil {
		t.Fatal(e)
	}
	provider.clearQueries()
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q]}`, unsubmittedID))
	want(rr, 503)
	if len(provider.recordedQueries()) != 0 {
		t.Fatal("unconfigured archive lookup reached provider")
	}

	worker.cfg.StatusEnabled = false
	provider.clearQueries()
	rr = request("POST", "/v1/messages/lookup", akey, "", fmt.Sprintf(`{"message_ids":[%q]}`, first.Message.ID))
	want(rr, 503)
	if len(provider.recordedQueries()) != 0 {
		t.Fatal("provider queried while status checking disabled")
	}
	worker.cfg.StatusEnabled = true
	rr = request("GET", "/v1/senders", bkey, "", "")
	want(rr, 200)
	if strings.Contains(rr.Body.String(), "snd_test") {
		t.Fatal("cross-tenant sender leak")
	}
	want(request("GET", "/v1/account/balance", akey, "", ""), 200)
	want(request("GET", "/v1/account/ledger", akey, "", ""), 200)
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
	// The first lease must not reserve another credential's work, even
	// while the first worker is still waiting for its provider.
	claimTwoVersions := func(submit bool) []Job {
		t.Helper()
		var all []Job
		for i := 0; i < 2; i++ {
			group, err := s.claim(ctx, submit, 10)
			if err != nil || len(group) == 0 || group[0].Version == "" {
				t.Fatalf("missing independent provider batch: %d %v", len(group), err)
			}
			for _, job := range group {
				if job.Version != group[0].Version || len(all) > 0 && job.Version == all[0].Version {
					t.Fatal("mixed or repeated provider lease")
				}
			}
			all = append(all, group...)
		}
		if len(all) != 3 {
			t.Fatalf("expected three eligible jobs across two credentials, got %d", len(all))
		}
		return all
	}
	unexpiredJobs := claimTwoVersions(true)
	for _, j := range unexpiredJobs {
		if e = s.release(ctx, j, 0, ""); e != nil {
			t.Fatal(e)
		}
	}
	if e = s.expireSubmissions(ctx); e != nil {
		t.Fatal(e)
	}
	var expiredState, expiredVerification string
	if e = s.pool.QueryRow(ctx, `SELECT status,verification_state FROM messages WHERE customer_id=$1 AND client_message_id='order-expired'`, a).Scan(&expiredState, &expiredVerification); e != nil || expiredState != "failed" || expiredVerification != "verified" {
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
	incomplete := InboundPage{Items: []InboundRecord{}, TotalPages: 1, TotalItems: 10}
	if e = s.persistInbound(ctx, incomplete, end, 0, time.UTC); e == nil {
		t.Fatal("inconsistent empty page was persisted")
	}
	var checkpointPreserved bool
	if e = s.pool.QueryRow(ctx, `SELECT window_start < $1 AND page=0 FROM inbound_sync_state WHERE id=1`, end).Scan(&checkpointPreserved); e != nil || !checkpointPreserved {
		t.Fatalf("invalid page advanced the inbound checkpoint: %v", e)
	}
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
	jobs := claimTwoVersions(true)
	original, e := acquireGatewaySession(ctx, s)
	if e != nil {
		t.Fatal(e)
	}
	defer original.conn.Close(context.Background())
	if other, err := acquireGatewaySession(ctx, s); err == nil {
		other.conn.Close(ctx)
		t.Fatal("second gateway acquired a live session's lock")
	}
	leaderCfg := c
	leaderCfg.SendEnabled, leaderCfg.MaxPending = true, 4
	leader := newWorkers(s, provider, leaderCfg)
	replica := newWorkers(s, provider, leaderCfg)
	checkReadiness := func(ready, open bool) {
		t.Helper()
		if err := replica.refreshAdmission(ctx); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		(&API{store: s, workers: replica, cfg: leaderCfg}).health(w, httptest.NewRequest("GET", "/health", nil))
		if (w.Code == 200) != ready || replica.admissionOpen() != open {
			t.Fatalf("health=%d admission=%v, expected ready=%v open=%v", w.Code, replica.admissionOpen(), ready, open)
		}
	}
	publish := func(session *gatewaySession) {
		t.Helper()
		if err := leader.publishActivity(ctx, session.conn.PgConn().PID()); err != nil {
			t.Fatal(err)
		}
	}
	checkReadiness(false, false)
	publish(original)
	checkReadiness(true, true)
	replica.cfg.MaxPending = 3
	checkReadiness(true, false)
	replica.cfg.MaxPending = 4
	if _, err := s.pool.Exec(ctx, "UPDATE gateway_activity SET submit_waiting_since=now()-interval '10 minutes'"); err != nil {
		t.Fatal(err)
	}
	publish(original)
	checkReadiness(false, false)
	leader.submitProgress.Store(true)
	publish(original)
	checkReadiness(true, true)
	if _, err := s.pool.Exec(ctx, "UPDATE gateway_activity SET observed_at=now()-interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	checkReadiness(false, false)
	publish(original)
	checkReadiness(true, true)
	var terminated bool
	if e = s.pool.QueryRow(ctx, `SELECT pg_terminate_backend($1, 5000)`, original.conn.PgConn().PID()).Scan(&terminated); e != nil || !terminated {
		t.Fatalf("terminate test lock session: %v", e)
	}
	session, e := acquireGatewaySession(ctx, s)
	if e != nil {
		t.Fatal("replacement gateway", e)
	}
	defer session.conn.Close(context.Background())
	checkReadiness(false, false) // old PID is invalid even with a fresh heartbeat
	publish(session)
	checkReadiness(true, true)
	if stale, err := original.markSubmitting(ctx, jobs, c.HTTPTimeout+5*time.Second); err == nil || len(stale) != 0 {
		t.Fatal("lost lock session authorized a submission")
	}
	probe, cancelProbe := context.WithTimeout(ctx, 5*time.Second)
	defer cancelProbe()
	if err := original.monitor(probe); err == nil {
		t.Fatal("lock monitor failed to report the dead session")
	}
	attempts := map[string]string{}
	for _, job := range jobs {
		marked, err := session.markSubmitting(ctx, []Job{job}, c.HTTPTimeout+5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range marked {
			attempts[k] = v
		}
	}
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
	if changed, err := s.commitSubmissions(ctx, jobs, attempts, SubmitResult{}); err != nil || changed {
		t.Fatal("stale submission reported progress", err)
	}
	j2, e := s.claim(ctx, true, 10)
	if e != nil || len(j2) != 0 {
		t.Fatal("ambiguous submission requeued for send", len(j2), e)
	}
	if _, e = s.pool.Exec(ctx, `UPDATE message_jobs SET due_at=now()`); e != nil {
		t.Fatal(e)
	}
	replica.cfg.MaxPending = 1
	checkReadiness(true, false)
	if _, err := s.pool.Exec(ctx, "UPDATE message_jobs SET due_at=now()+interval '18 hours'"); err != nil {
		t.Fatal(err)
	}
	publish(session)
	checkReadiness(true, true)
	replica.cfg.MaxDatabaseBytes = 1
	checkReadiness(true, false)
	replica.cfg.MaxDatabaseBytes = 0
	if _, err := s.pool.Exec(ctx, "UPDATE message_jobs SET due_at=now(); UPDATE gateway_activity SET status_waiting_since=now()-interval '10 minutes'"); err != nil {
		t.Fatal(err)
	}
	leader.submitProgress.Store(true) // unrelated progress must not mask stalled status checks
	publish(session)
	checkReadiness(false, false)
	leader.statusProgress.Store(true)
	publish(session)
	checkReadiness(true, false)
	statusJobs := claimTwoVersions(false)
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
	if s.settleBatch(ctx, statusJobs[:1], nil) {
		t.Fatal("stale status claim reported progress")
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
	t.Run("conflicting provider ID isolates only that result", func(t *testing.T) {
		for _, clientID := range []string{"conflict", "success", "rejection"} {
			body := strings.Replace(basicJSON, "order-1", clientID, 1)
			want(request("POST", "/v1/messages", akey, "idem_conflict_test_"+clientID, body), 202)
		}
		batchJobs, err := s.claim(ctx, true, 3)
		if err != nil || len(batchJobs) != 3 {
			t.Fatalf("claim collision test jobs: %d %v", len(batchJobs), err)
		}
		batchAttempts, err := session.markSubmitting(ctx, batchJobs, c.HTTPTimeout+5*time.Second)
		if err != nil || len(batchAttempts) != 3 {
			t.Fatalf("mark collision test jobs: %d %v", len(batchAttempts), err)
		}
		archiveProviderID = 987654
		conflict, success, rejection := batchJobs[0], batchJobs[1], batchJobs[2]
		result := SubmitResult{Items: map[int64]Observation{
			conflict.Correlation:  {MessageID: archiveProviderID, Code: 200, Status: "ACCEPTED", Valid: true},
			success.Correlation:   {MessageID: 7654321, Code: 200, Status: "ACCEPTED", Valid: true},
			rejection.Correlation: {Code: 400, Status: "REJECTED", Valid: true},
		}}
		if err := s.finishSubmissions(ctx, batchJobs, batchAttempts, result); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			job                  Job
			state, kind, outcome string
			mid                  int64
		}{
			{conflict, "submission_unknown", "reconcile", "ambiguous", 0},
			{success, "provider_accepted", "status", "accepted", 7654321},
			{rejection, "provider_rejected", "", "rejected", 0},
		} {
			var matches bool
			err := s.pool.QueryRow(ctx, `SELECT m.status=$2 AND coalesce(j.kind,'')=$3 AND a.outcome=$4 AND COALESCE(m.provider_message_id,0)=$5 AND CASE WHEN $2='provider_rejected' THEN verification_state='verified' AND financial_state='refunded' ELSE verification_state='provisional' END FROM messages m LEFT JOIN message_jobs j ON j.message_id=m.id JOIN submission_attempts a ON a.message_id=m.id WHERE m.id=$1`, tc.job.ID, tc.state, tc.kind, tc.outcome, tc.mid).Scan(&matches)
			if err != nil || !matches {
				t.Fatalf("unexpected stored result for %s: %v", tc.state, err)
			}
		}
		if _, err := s.pool.Exec(ctx, `UPDATE message_jobs SET due_at=now()-interval '1 day' WHERE message_id=$1`, conflict.ID); err != nil {
			t.Fatal(err)
		}
		claimed, err := s.claim(ctx, false, 1)
		if err != nil || len(claimed) != 1 || claimed[0].ID != conflict.ID {
			t.Fatalf("claim conflict for reconciliation: %v %v", claimed, err)
		}
		if err := s.finishStatus(ctx, claimed[0], Observation{MessageID: archiveProviderID, Code: 1, Valid: true}); err != nil {
			t.Fatal(err)
		}
		var unresolved bool
		if err := s.pool.QueryRow(ctx, `SELECT status='submission_unknown' AND provider_message_id IS NULL AND delivered_at IS NULL AND claim_token IS NULL AND due_at>now() FROM messages m JOIN message_jobs j ON j.message_id=m.id WHERE m.id=$1`, conflict.ID).Scan(&unresolved); err != nil || !unresolved {
			t.Fatalf("repeated conflict was not deferred: %v", err)
		}
	})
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
	if e = assign("unassign", envKey, a); e != nil {
		t.Fatal(e)
	}
	want(request("POST", "/v1/messages", akey, idem, basicJSON), 202)
	if _, e = s.pool.Exec(ctx, `UPDATE api_keys SET active=false WHERE id=$1`, akid); e != nil {
		t.Fatal(e)
	}
	want(request("GET", "/v1/senders", akey, "", ""), 401)
	t.Run("prepaid", func(t *testing.T) {
		id, kid, _ := createTenant("prepaid", perms)
		testBilling(t, ctx, s, session, Auth{id, kid, perms}, a)
	})
	t.Run("restore retired provider versions", func(t *testing.T) {
		testProviderReactivation(t, ctx, s, bKeyID, envKey)
	})
	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
}

func testVersionCooldowns(t *testing.T, ctx context.Context, s *Store, key string) {
	var first, other string
	if err := s.pool.QueryRow(ctx, `SELECT v.id::text,o.id::text FROM provider_versions v CROSS JOIN provider_versions o WHERE v.credential_id=$1 AND o.credential_id<>$1 LIMIT 1`, key).Scan(&first, &other); err != nil {
		t.Fatal(err)
	}
	defer s.pool.Exec(ctx, `DELETE FROM provider_cooldowns WHERE version_id=$1`, first)
	provider := &testStatusProvider{lookupFn: func(_ context.Context, q StatusQuery) (map[int64]Observation, error) {
		if q.IDs[0] == 1 {
			return nil, &ProviderError{HTTPStatus: 429, RetryAfter: time.Minute}
		}
		return map[int64]Observation{2: {Valid: true, Code: 1}}, nil
	}}
	cfg := Config{StatusEnabled: true, StatusRate: 10, StatusBatch: 10, Lease: time.Minute}
	w := newWorkers(s, provider, cfg)
	w.status.readyAt = time.Now()
	targets := []statusTarget{{Correlation: 1, Version: first}}
	if err := w.freshStatus(ctx, targets); err == nil {
		t.Fatal("provider failure accepted")
	}
	w.blockVersion(first, "status", time.Second)
	replica := newWorkers(s, provider, cfg)
	replica.status.readyAt = time.Now()
	if err := replica.freshStatus(ctx, targets); err == nil || len(provider.recordedQueries()) != 1 {
		t.Fatal("replica ignored cooldown")
	}
	if len(replica.status.events) != 0 {
		t.Fatal("blocked request consumed shared quota")
	}
	if err := replica.freshStatus(ctx, []statusTarget{{Correlation: 2, Version: other}}); err != nil {
		t.Fatal("unrelated credential blocked", err)
	}
	var valid bool
	if err := s.pool.QueryRow(ctx, `SELECT blocked_until>now()+interval '30 seconds' FROM provider_cooldowns WHERE version_id=$1 AND operation='status'`, first).Scan(&valid); err != nil || !valid {
		t.Fatal("shortened Retry-After", err)
	}
}
