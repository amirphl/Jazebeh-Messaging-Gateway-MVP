package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

const basicJSON = `{"client_message_id":"order-1","sender_id":"snd_test","recipient":"+989121234567","body":"سلام"}`

func TestSendValidation(t *testing.T) {
	m, e := parseSend([]byte(basicJSON), false, 1000)
	if e != nil || len(m) != 1 || m[0].Recipient != "989121234567" || m[0].Type != "standard" {
		t.Fatalf("normalization: %+v %v", m, e)
	}
	tests := []string{`{}`, `null`, basicJSON + ` {}`, strings.Replace(basicJSON, `"body":"سلام"`, `"body":""`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":null`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"Body":"سلام"`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":"x","body":"y"`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":"x","message_type":""`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":"x","message_type":"bad"`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":"x","delivery_options":{"retry_count":11}`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":"x","delivery_options":{"Retry_count":1}`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":"x","delivery_options":{"validity_period_seconds":172801}`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":"`+strings.Repeat("ا", 901)+`"`, 1), strings.Replace(basicJSON, `"recipient":"+989121234567"`, `"recipient":"09121234567"`, 1), strings.Replace(basicJSON, `"body":"سلام"`, `"body":"\u0000"`, 1)}
	for i, v := range tests {
		if _, e = parseSend([]byte(v), false, 1000); e == nil {
			t.Errorf("invalid case %d accepted", i)
		}
	}
	if _, e = parseSend([]byte(`{"messages":[`+basicJSON+`,`+basicJSON+`]}`), true, 1000); e == nil {
		t.Fatal("duplicate client ID accepted")
	}
	if _, e = parseSend([]byte(`{"messages":[`+basicJSON+`]}`), true, 1); e != nil {
		t.Fatal(e)
	}
	if _, e = parseSend([]byte(`{"messages":[`+basicJSON+`]}`), true, 0); e == nil {
		t.Fatal("oversized batch")
	}
	if e = checkJSON([]byte(`{"body":"\uD800"}`)); e == nil {
		t.Fatal("unpaired surrogate accepted")
	}
	if e = checkJSON([]byte(`{"body":"\uD83D\uDE00"}`)); e != nil {
		t.Fatal("valid surrogate pair rejected")
	}
	if e = checkJSON([]byte{0xff}); e == nil {
		t.Fatal("invalid UTF8 accepted")
	}
}
func TestLookupRequestLimit(t *testing.T) {
	makeIDs := func(n int) []string {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = uuid()
		}
		return ids
	}
	tests := []struct {
		name       string
		messageIDs int
		clientIDs  int
		wantErr    bool
	}{
		{name: "100 combined IDs accepted", messageIDs: 50, clientIDs: 50},
		{name: "101 combined IDs rejected", messageIDs: 50, clientIDs: 51, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, e := json.Marshal(Lookup{
				IDs:       makeIDs(tt.messageIDs),
				ClientIDs: makeIDs(tt.clientIDs),
			})
			if e != nil {
				t.Fatal(e)
			}
			_, e = parseLookupRequest(body)
			if (e != nil) != tt.wantErr {
				t.Fatalf("parseLookupRequest error = %v, wantErr %t", e, tt.wantErr)
			}
		})
	}
}
func TestCanonicalIdempotency(t *testing.T) {
	a, e := parseSend([]byte(basicJSON), false, 1000)
	if e != nil {
		t.Fatal(e)
	}
	b, e := parseSend([]byte(`{"body":"سلام","sender_id":"snd_test","recipient":"989121234567","client_message_id":"order-1","message_type":"standard","delivery_options":{"retry_count":0,"validity_period_seconds":0}}`), false, 1000)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(canonical("createMessage", a), canonical("createMessage", b)) {
		t.Fatal("equivalent requests differ")
	}
	if bytes.Equal(canonical("createMessage", a), canonical("createMessageBatch", b)) {
		t.Fatal("operation missing from hash")
	}
	b[0].Body += "!"
	if bytes.Equal(canonical("createMessage", a), canonical("createMessage", b)) {
		t.Fatal("different bodies match")
	}
}
func TestKeyCursorLimiter(t *testing.T) {
	p, k := newKey()
	if keyPrefix(k) != p || keyPrefix(k+"a") != "" || !uuidRE.MatchString(uuid()) {
		t.Fatal("key or UUID generation")
	}
	secret := []byte(strings.Repeat("a", 32))
	now := time.Now().UTC()
	c := Cursor{"tenant", "reports", "filter", now, uuid()}
	s := encodeCursor(secret, c)
	if _, e := decodeCursor(secret, s, "tenant", "reports", "filter"); e != nil {
		t.Fatal(e)
	}
	for _, arg := range []string{"other", ""} {
		if _, e := decodeCursor(secret, s, arg, "reports", "filter"); e == nil {
			t.Fatal("cross-tenant cursor")
		}
	}
	if _, e := decodeCursor(secret, s+"x", "tenant", "reports", "filter"); e == nil {
		t.Fatal("tampered cursor")
	}
	l := newLimiter(2, 2)
	for i := 0; i < 2; i++ {
		if ok, _ := l.allow("key", now); !ok {
			t.Fatal("unexpected limit")
		}
	}
	if ok, _ := l.allow("key", now); ok {
		t.Fatal("burst not enforced")
	}
	if ok, _ := l.allow("key", now.Add(time.Second/2)); !ok {
		t.Fatal("refill failed")
	}
}
func TestPacer(t *testing.T) {
	p := newPacer(2, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if e := p.wait(ctx, 1); e == nil {
		t.Fatal("initial provider burst permitted")
	}
	p.readyAt = time.Now().Add(-time.Second)
	if e := p.wait(context.Background(), 2); e != nil {
		t.Fatal(e)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if e := p.wait(ctx, 1); e == nil {
		t.Fatal("pacer exceeded limit")
	}
	if e := p.wait(context.Background(), 3); e == nil {
		t.Fatal("oversized permit")
	}
	p = newPacer(2, 10)
	p.readyAt = time.Now().Add(-time.Second)
	if e := p.wait(context.Background(), 1); e != nil {
		t.Fatal(e)
	}
	if e := p.wait(context.Background(), 1); e != nil {
		t.Fatal(e)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if e := p.wait(ctx, 1); e == nil {
		t.Fatal("message rate exceeded")
	}
}
func TestPacerHonorsSharedCooldown(t *testing.T) {
	p := newPacer(10, 10)
	p.readyAt = time.Now().Add(-time.Second)
	p.cooldown(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.wait(ctx, 1); err == nil {
		t.Fatal("permit granted during provider cooldown")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := p.wait(ctx2, 1); err != nil {
		t.Fatalf("permit not granted after cooldown: %v", err)
	}
}
func TestPacerObservesCooldownWhileWaiting(t *testing.T) {
	p := newPacer(10, 10)
	p.readyAt = time.Now().Add(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- p.wait(ctx, 1) }()
	time.Sleep(10 * time.Millisecond)
	p.cooldown(200 * time.Millisecond)
	if err := <-result; err == nil {
		t.Fatal("waiting worker ignored a new provider cooldown")
	}
}
func TestStatusTransitions(t *testing.T) {
	now := time.Now()
	j := Job{Status: "provider_accepted", Verification: "provisional", Created: now.Add(-30 * time.Minute)}
	o := Observation{Code: 1, Valid: true}
	s, v, _, done := statusTransition(j, o, now, time.Hour, 24*time.Hour)
	if s != "delivered" || v != "provisional" || done {
		t.Fatal("premature verification")
	}
	j.Status = s
	j.Created = now.Add(-2 * time.Hour)
	s, v, _, done = statusTransition(j, o, now, time.Hour, 24*time.Hour)
	if s != "delivered" || v != "verified" || !done {
		t.Fatal("terminal not verified")
	}
	j.Verification = v
	s, v, _, done = statusTransition(j, Observation{Code: 2, Valid: true}, now, time.Hour, 24*time.Hour)
	if s != "delivered" || v != "verified" || !done {
		t.Fatal("verified state overwritten")
	}
	j.Status = "submission_unknown"
	j.Verification = "provisional"
	j.Created = now.Add(-48 * time.Hour)
	s, v, _, done = statusTransition(j, Observation{Code: -1, Valid: true}, now, time.Hour, 24*time.Hour)
	if s != "manual_review" || v != "manual_review" || !done {
		t.Fatal("NOT FOUND treated as definitive")
	}
}
func TestConfig(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test@localhost/test")
	t.Setenv("API_KEY_PEPPER", strings.Repeat("ab", 32))
	t.Setenv("CURSOR_SECRET", strings.Repeat("cd", 32))
	t.Setenv("CANDOO_SEND_ENABLED", "false")
	t.Setenv("CANDOO_STATUS_ENABLED", "false")
	t.Setenv("CANDOO_INBOUND_ENABLED", "false")
	c, e := loadConfig()
	if e != nil || c.BatchMax != 1000 || c.PoolMax != 40 {
		t.Fatalf("config default failed: %v", e)
	}
	t.Setenv("CANDOO_SEND_ENABLED", "true")
	if _, e = loadConfig(); e == nil {
		t.Fatal("sending enabled without configured limits")
	}
	t.Setenv("CANDOO_SEND_ENABLED", "false")
	t.Setenv("JOB_LEASE", "1s")
	if _, e = loadConfig(); e == nil {
		t.Fatal("unsafe lease accepted")
	}
}
func TestDedicatedCredentialsOnly(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test@localhost/test")
	t.Setenv("API_KEY_PEPPER", strings.Repeat("ab", 32))
	t.Setenv("CURSOR_SECRET", strings.Repeat("cd", 32))
	t.Setenv("PROVIDER_MASTER_KEY", strings.Repeat("ef", 32))
	t.Setenv("CANDOO_API_KEY", "")
	t.Setenv("CANDOO_INBOUND_ENABLED", "false")
	t.Setenv("CANDOO_SEND_ENABLED", "true")
	t.Setenv("CANDOO_STATUS_ENABLED", "true")
	for _, k := range []string{"CANDOO_MESSAGES_PER_SECOND", "CANDOO_REQUESTS_PER_SECOND", "CANDOO_STATUS_REQUESTS_PER_SECOND"} {
		t.Setenv(k, "1")
	}
	if _, e := loadConfig(); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PROVIDER_MASTER_KEY", "")
	if _, e := loadConfig(); e == nil {
		t.Fatal("worker enabled without decryption key")
	}
}

func TestWireFixtures(t *testing.T) {
	b, e := os.ReadFile("testdata/wire-fixtures.json")
	if e != nil {
		t.Fatal(e)
	}
	var want map[string]json.RawMessage
	if e = json.Unmarshal(b, &want); e != nil {
		t.Fatal(e)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	id := "00000000-0000-4000-8000-000000000001"
	a := Accepted{id, "order-1", "accepted", "/v1/messages/" + id}
	unit, zero := int64(300), int64(0)
	models := map[string]any{"AcceptedMessageResponse": SingleResponse{"req", at, a}, "AcceptedMessageBatchResponse": BatchResponse{"req", at, 1, []Accepted{a}}, "MessageDetail": Detail{ID: id, ClientID: "order-1", Sender: "snd_test", Recipient: "989121234567", Type: "standard", Status: "accepted", Verification: "provisional", Financial: "charged", ChargedAmountToman: &unit, RefundedAmountToman: &zero, Created: at}, "MessageLookupResponse": MessageLookupResponse{Items: []Detail{}}, "SenderList": SenderList{Items: []Sender{{"snd_test", "sms", "Test", "active"}}}, "MessageReportPage": MessageReportPage{Items: []ReportItem{{ID: id, ClientID: "order-1", Created: at, Sender: "snd_test", Recipient: "989121234567", Type: "standard", Status: "accepted", Financial: "charged", ChargedAmountToman: &unit, RefundedAmountToman: &zero, Provider: "candoo"}}}, "MessageSummaryReport": Summary{"total", "TOMAN", []SummaryBucket{{Period: at, Total: 1, Pending: 1}}}, "InboundMessagePage": InboundMessagePage{Items: []InboundItem{}}, "Problem": Problem{Type: "about:blank", Title: "Payment Required", Status: 402, Code: "INSUFFICIENT_BALANCE", RequestID: "req"}}
	for n, v := range models {
		got, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		var gb, wb any
		_ = json.Unmarshal(got, &gb)
		if e = json.Unmarshal(want[n], &wb); e != nil {
			t.Fatalf("fixture %s missing: %v", n, e)
		}
		x, _ := json.Marshal(gb)
		y, _ := json.Marshal(wb)
		if !bytes.Equal(x, y) {
			t.Errorf("fixture %s mismatch\nactual %s\nexpected %s", n, x, y)
		}
	}
}
