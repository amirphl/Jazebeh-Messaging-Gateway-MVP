package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProviderBatchAndLostResponse(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != candooPrefix+"/send" || r.Method != "POST" || r.Header.Get("X-API-Key") != "test" {
			t.Error("bad provider request")
		}
		var items []ProviderMessage
		if e := json.NewDecoder(r.Body).Decode(&items); e != nil || len(items) != 2 || items[0].Correlation != 9007199254740993 {
			t.Errorf("invalid batch %+v %v", items, e)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"customerId":2,"messageId":91,"status":"REJECTED","statusCode":400},{"customerId":9007199254740993,"messageId":9007199254740995,"status":"ACCEPTED","statusCode":200}]`)
	}))
	defer srv.Close()
	p := newCandoo(Config{BaseURL: srv.URL, ProviderKey: "test", HTTPTimeout: time.Second, Location: time.UTC})
	r := p.Submit(context.Background(), []ProviderMessage{{Correlation: 9007199254740993}, {Correlation: 2}})
	if len(r.Items) != 2 || r.Items[9007199254740993].MessageID != 9007199254740995 || r.Items[2].Status != "REJECTED" {
		t.Fatalf("provider parse: %+v", r)
	}
	_ = p.Submit(context.Background(), make([]ProviderMessage, 101))
	if calls != 1 {
		t.Fatal("oversize sent")
	}
	lost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		c, _, e := w.(http.Hijacker).Hijack()
		if e == nil {
			_ = c.Close()
		}
	}))
	defer lost.Close()
	p.cfg.BaseURL = lost.URL
	r = p.Submit(context.Background(), []ProviderMessage{{Correlation: 9}})
	if r.SafeRetry || len(r.Items) != 0 {
		t.Fatal("lost response incorrectly retryable")
	}
}
func TestProviderStatusAndInbound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case candooPrefix + "/get-status-customer-id":
			_, _ = io.WriteString(w, `[{"customerId":11,"messageId":22,"status":"DELIVERED","statusCode":1},{"customerId":12,"statusCode":-1}]`)
		case candooPrefix + "/get-status-archive/2026-01-01":
			_, _ = io.WriteString(w, `[{"messageId":22,"status":"DELIVERED","statusCode":1}]`)
		case candooPrefix + "/inbound-messages":
			if r.Method != "GET" || r.URL.Query().Get("size") != "100" {
				t.Error("bad inbound query")
			}
			_, _ = io.WriteString(w, `{"inboundMessages":[{"messageId":5,"serviceNumber":"9821","mobileNumber":"989121234567","message":"hello","receivedDate":"2026-01-01T10:00:00"}],"currentPage":0,"totalPages":1,"totalItems":1}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	p := newCandoo(Config{BaseURL: srv.URL, HTTPTimeout: time.Second, Location: time.UTC})
	o, e := p.Lookup(context.Background(), StatusQuery{IDs: []int64{11, 12}})
	if e != nil || o[11].Code != 1 || o[12].Code != -1 {
		t.Fatalf("status %v %v", o, e)
	}
	o, e = p.Lookup(context.Background(), StatusQuery{IDs: []int64{22}, ByMessageID: true, ArchiveDate: "2026-01-01"})
	if e != nil || o[22].Code != 1 {
		t.Fatal("archive lookup")
	}
	if _, e = p.Lookup(context.Background(), StatusQuery{IDs: []int64{11}, ArchiveDate: "2026-01-01"}); e == nil {
		t.Fatal("guessed archive path")
	}
	page, e := p.FetchInbound(context.Background(), time.Now().Add(-time.Hour), time.Now(), 0)
	if e != nil || len(page.Items) != 1 || page.Items[0].ProviderID != 5 {
		t.Fatalf("inbound %v %v", page, e)
	}
	if _, e = providerTime(page.Items[0].ReceivedDate, time.UTC); e != nil {
		t.Fatal(e)
	}
}
func TestProviderDuplicateAndPartialResponses(t *testing.T) {
	o, e := parseObservations([]byte(`[{"customerId":1,"messageId":2,"status":"ACCEPTED","statusCode":200},{"customerId":1,"messageId":3,"status":"ACCEPTED","statusCode":200},{"customerId":4,"status":"ACCEPTED","statusCode":200},{"customerId":5,"status":"REJECTED","statusCode":400}]`), false, true)
	if e != nil || len(o) != 1 || o[5].Status != "REJECTED" {
		t.Fatalf("duplicates/partial not excluded: %v %v", o, e)
	}
	o, e = parseObservations([]byte(`[{"customerId":1,"messageId":2,"status":"ACCEPTED","statusCode":200},{"customerId":3,"messageId":2,"status":"ACCEPTED","statusCode":200}]`), false, true)
	if e != nil || len(o) != 0 {
		t.Fatalf("duplicate provider message ID not excluded: %v %v", o, e)
	}
	if _, e = parseObservations([]byte(`{"unexpected":[]}`), false, false); e == nil {
		t.Fatal("invalid envelope accepted")
	}
	if _, e = parseObservations([]byte(strings.Repeat("{", 4)), false, false); e == nil {
		t.Fatal("malformed JSON accepted")
	}
}

func TestProviderRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "37")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	p := newCandoo(Config{BaseURL: srv.URL, HTTPTimeout: time.Second, Location: time.UTC})
	r := p.Submit(context.Background(), []ProviderMessage{{Correlation: 1}})
	if r.ErrorCode != "HTTP_429" || r.RetryAfter != 37*time.Second || r.SafeRetry {
		t.Fatalf("retry-after not preserved: %+v", r)
	}
	if _, e := p.Lookup(context.Background(), StatusQuery{IDs: []int64{1}}); retryAfter(e) != 37*time.Second {
		t.Fatalf("status retry-after not preserved: %v", e)
	}
	if _, e := p.FetchInbound(context.Background(), time.Now().Add(-time.Hour), time.Now(), 0); retryAfter(e) != 37*time.Second {
		t.Fatalf("inbound retry-after not preserved: %v", e)
	}
	if d := parseRetryAfter("37", time.Now()); d != 37*time.Second {
		t.Fatalf("retry-after parse failed: %s", d)
	}
}

func TestInboundPaginationCounts(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		page, pages, total, count int
		want                      bool
	}{
		{"empty zero pages", 0, 0, 0, 0, true},
		{"empty single page", 0, 1, 0, 0, true},
		{"empty nonempty result", 0, 1, 10, 0, false},
		{"short intermediate page", 0, 2, 101, 99, false},
		{"full intermediate page", 0, 2, 101, 100, true},
		{"partial final page", 1, 2, 101, 1, true},
		{"short final page", 1, 2, 102, 1, false},
		{"full final page", 1, 2, 200, 100, true},
		{"missing page", 0, 1, 101, 100, false},
		{"page past end", 1, 1, 99, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := InboundPage{Items: make([]InboundRecord, tc.count), CurrentPage: tc.page, TotalPages: tc.pages, TotalItems: int64(tc.total)}
			if got := page.validCounts(tc.page); got != tc.want {
				t.Errorf("validCounts = %v, want %v", got, tc.want)
			}
		})
	}
}
