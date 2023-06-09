package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Hold every provider call until all independent workers reach the same stage.
// A worker that leased several versions up front would block the other calls.
type heldProvider struct {
	testStatusProvider
	sends, checks               chan int
	releaseSends, releaseChecks chan struct{}
}

func (p *heldProvider) Submit(ctx context.Context, items []ProviderMessage) SubmitResult {
	select {
	case p.sends <- len(items):
	case <-ctx.Done():
		return SubmitResult{}
	}
	select {
	case <-p.releaseSends:
	case <-ctx.Done():
		return SubmitResult{}
	}
	out := SubmitResult{Items: map[int64]Observation{}}
	for _, m := range items {
		out.Items[m.Correlation] = Observation{Status: "ACCEPTED", MessageID: m.Correlation + 1, Valid: true}
	}
	return out
}

func (p *heldProvider) Lookup(ctx context.Context, q StatusQuery) (map[int64]Observation, error) {
	select {
	case p.checks <- len(q.IDs):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-p.releaseChecks:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.testStatusProvider.Lookup(ctx, q)
}

func testIndependentWorkers(t *testing.T, parent context.Context, store *Store) {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	s := *store
	s.cfg.VerifyAfter = 0
	s.cfg.ProviderBatch, s.cfg.StatusBatch = 100, 100
	s.cfg.SendRate, s.cfg.RequestRate, s.cfg.StatusRate = 100, 100, 100
	s.cfg.QueuePoll = 10 * time.Millisecond
	const providers = 6
	for i := range providers {
		label := fmt.Sprintf("route-%d", i)
		customer := uuid()
		_, err := s.pool.Exec(ctx, "INSERT INTO customers(id,name) VALUES($1,$2)", customer, label)
		if err != nil {
			t.Fatal(err)
		}
		out, err := s.operate(ctx, nil, "provider-key-create", "tester", operationInput{Label: label, Secret: "test-" + label})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.manageCredential(ctx, "provider-key-assign", out.ID, "", customer, "", "tester"); err != nil {
			t.Fatal(err)
		}
		_, err = s.pool.Exec(ctx, `WITH request AS (
 INSERT INTO send_requests(customer_id,idempotency_key,operation,canonical_hash,request_id,accepted_at)
 VALUES($1,'held','createMessage',$2,'held',now()) RETURNING customer_id
 ), queued AS (
 INSERT INTO messages(id,customer_id,client_message_id,idempotency_key,sender_id,source_number,recipient,body,message_type,retry_count,validity_seconds,created_at)
 SELECT gen_random_uuid(),customer_id,'held','held','legacy','982142750099','989121234567','test','standard',0,0,now() FROM request RETURNING id
 ) INSERT INTO message_jobs(message_id,kind) SELECT id,'submit' FROM queued`, customer, canonical("createMessage", nil))
		if err != nil {
			t.Fatal(err)
		}
	}
	session, err := acquireGatewaySession(ctx, &s)
	if err != nil {
		t.Fatal(err)
	}
	defer session.conn.Close(context.Background())
	provider := &heldProvider{sends: make(chan int), checks: make(chan int), releaseSends: make(chan struct{}), releaseChecks: make(chan struct{})}
	w := newWorkers(&s, provider, s.cfg)
	w.send.readyAt = time.Now()
	defer func() { cancel(); w.wg.Wait() }()
	for range providers {
		w.launch(ctx, func(ctx context.Context) { w.submitLoop(ctx, session) })
	}
	waitCalls := func(calls chan int, stage string) {
		t.Helper()
		for i := range providers {
			select {
			case n := <-calls:
				if n != 1 {
					t.Fatalf("%s batch mixed %d providers", stage, n)
				}
			case <-ctx.Done():
				t.Fatalf("only %d independent %s calls", i, stage)
			}
		}
	}
	waitCalls(provider.sends, "submit")
	close(provider.releaseSends)
	waitJobs := func(n int) {
		t.Helper()
		for {
			var count int
			if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM message_jobs WHERE kind='status'").Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count == n {
				return
			}
			if !sleep(ctx, 10*time.Millisecond) {
				t.Fatalf("expected %d status jobs, got %d", n, count)
			}
		}
	}
	waitJobs(providers)
	w.status.readyAt = time.Now()
	for range providers {
		w.launch(ctx, w.statusLoop)
	}
	waitCalls(provider.checks, "status")
	close(provider.releaseChecks)
	waitJobs(0)
	cancel()
	w.wg.Wait()
	var delivered int
	if err := s.pool.QueryRow(parent, "SELECT count(*) FROM messages WHERE status='delivered' AND verification_state='verified'").Scan(&delivered); err != nil || delivered != providers || !w.submitProgress.Load() || !w.statusProgress.Load() {
		t.Fatalf("failed to commit worker progress: %d delivered, %v", delivered, err)
	}
}
