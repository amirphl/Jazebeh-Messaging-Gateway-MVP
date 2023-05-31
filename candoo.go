package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const candooPrefix = "/api/v3.0.1"

type ProviderMessage struct {
	Source      string `json:"srcNum"`
	Recipient   string `json:"recipient"`
	Body        string `json:"body"`
	Correlation int64  `json:"customerId"`
	Type        int    `json:"type"`
	Retry       int    `json:"retryCount"`
	Validity    int    `json:"validityPeriod"`
}
type Observation struct {
	Correlation int64
	MessageID   int64
	Code        int
	Status      string
	Valid       bool
}
type SubmitResult struct {
	Items      map[int64]Observation
	SafeRetry  bool
	ErrorCode  string
	RetryAfter time.Duration
}
type StatusQuery struct {
	IDs         []int64
	ByMessageID bool
	ArchiveDate string
}
type ProviderError struct {
	HTTPStatus int
	RetryAfter time.Duration
}

func (e *ProviderError) Error() string { return "provider request failed" }
func retryAfter(err error) time.Duration {
	var providerErr *ProviderError
	if errors.As(err, &providerErr) {
		return providerErr.RetryAfter
	}
	return 0
}

type InboundRecord struct {
	ProviderID    int64  `json:"messageId"`
	ServiceNumber string `json:"serviceNumber"`
	MobileNumber  string `json:"mobileNumber"`
	Message       string `json:"message"`
	ReceivedDate  string `json:"receivedDate"`
}

const inboundPageSize = 100

type InboundPage struct {
	Items                   []InboundRecord
	CurrentPage, TotalPages int
	TotalItems              int64
}

// Candoo deployments can represent an empty result as zero pages or one empty page.
func (p InboundPage) validCounts(page int) bool {
	if page < 0 || p.CurrentPage != page || p.Items == nil || p.TotalItems < 0 {
		return false
	}
	if p.TotalItems == 0 {
		return page == 0 && len(p.Items) == 0 && (p.TotalPages == 0 || p.TotalPages == 1)
	}
	last := (p.TotalItems - 1) / inboundPageSize
	if int64(p.TotalPages) != last+1 || int64(page) > last {
		return false
	}
	expected := min(int64(inboundPageSize), p.TotalItems-int64(page)*inboundPageSize)
	return int64(len(p.Items)) == expected
}

type Provider interface {
	Submit(context.Context, []ProviderMessage) SubmitResult
	Lookup(context.Context, StatusQuery) (map[int64]Observation, error)
	FetchInbound(context.Context, time.Time, time.Time, int) (InboundPage, error)
}
type Candoo struct {
	cfg    Config
	client *http.Client
}

func newCandoo(c Config) *Candoo {
	tr := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ForceAttemptHTTP2: true, MaxIdleConns: 128, MaxIdleConnsPerHost: 64, MaxConnsPerHost: 64, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: c.HTTPTimeout, MaxResponseHeaderBytes: 65536}
	return &Candoo{c, &http.Client{Transport: tr, Timeout: c.HTTPTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (p *Candoo) request(ctx context.Context, method, path string, body any) ([]byte, int, time.Duration, bool, error) {
	var r io.Reader
	if body != nil {
		b, e := json.Marshal(body)
		if e != nil {
			return nil, 0, 0, false, e
		}
		r = bytes.NewReader(b)
	}
	req, e := http.NewRequestWithContext(ctx, method, p.cfg.BaseURL+path, r)
	if e != nil {
		return nil, 0, 0, false, e
	}
	req.Header.Set("X-API-Key", p.cfg.ProviderKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	var got atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { got.Store(true) }}))
	res, e := p.client.Do(req)
	if e != nil {
		var de *net.DNSError
		var oe *net.OpError
		safe := !got.Load() && (errors.As(e, &de) || (errors.As(e, &oe) && oe.Op == "dial"))
		return nil, 0, 0, safe, errors.New("provider transport failure")
	}
	defer res.Body.Close()
	b, e := io.ReadAll(io.LimitReader(res.Body, 4*1024*1024+1))
	if e != nil || len(b) > 4*1024*1024 {
		return nil, res.StatusCode, 0, false, errors.New("invalid provider response size")
	}
	return b, res.StatusCode, parseRetryAfter(res.Header.Get("Retry-After"), time.Now()), false, nil
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	if seconds, e := strconv.ParseInt(strings.TrimSpace(value), 10, 64); e == nil && seconds > 0 && seconds <= int64((365*24*time.Hour)/time.Second) {
		return time.Duration(seconds) * time.Second
	}
	if at, e := http.ParseTime(value); e == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}
func asInt(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	s := string(raw)
	if raw[0] == '"' {
		if json.Unmarshal(raw, &s) != nil {
			return 0, false
		}
	}
	i, e := strconv.ParseInt(s, 10, 64)
	return i, e == nil
}
func rawString(raw json.RawMessage) string { var s string; _ = json.Unmarshal(raw, &s); return s }

// Documented provider responses are arrays. Status response shape is not supplied in PDF;
// permit a bare array or a specifically named array wrapper, reject other shapes.
func parseObservations(b []byte, byMessage bool, submit bool) (map[int64]Observation, error) {
	if e := checkJSONMode(b, true); e != nil {
		return nil, errors.New("malformed provider JSON")
	}
	var items []map[string]json.RawMessage
	if e := json.Unmarshal(b, &items); e != nil || items == nil {
		var wrapper map[string]json.RawMessage
		if json.Unmarshal(b, &wrapper) != nil {
			return nil, errors.New("invalid provider response")
		}
		found := false
		for _, k := range []string{"payload", "items", "statuses"} {
			if raw, ok := wrapper[k]; ok && json.Unmarshal(raw, &items) == nil && items != nil {
				found = true
				break
			}
		}
		if !found {
			return nil, errors.New("unknown provider response shape")
		}
	}
	out := map[int64]Observation{}
	duplicates := map[int64]bool{}
	seen := map[int64]bool{}
	duplicateMessageIDs := map[int64]bool{}
	seenMessageIDs := map[int64]bool{}
	for _, item := range items {
		cid, _ := asInt(item["customerId"])
		mid, _ := asInt(item["messageId"])
		key := cid
		if byMessage {
			key = mid
		}
		if key <= 0 {
			continue
		}
		if mid > 0 {
			if seenMessageIDs[mid] {
				duplicateMessageIDs[mid] = true
			}
			seenMessageIDs[mid] = true
		}
		if seen[key] {
			duplicates[key] = true
			continue
		}
		seen[key] = true
		code, ok := asInt(item["statusCode"])
		if !ok {
			code, ok = asInt(item["code"])
		}
		status := strings.ToUpper(strings.TrimSpace(rawString(item["status"])))
		status = strings.ReplaceAll(status, "_", " ")
		if submit {
			if status != "ACCEPTED" && status != "REJECTED" {
				continue
			}
			if !ok || status == "ACCEPTED" && (code != 200 || mid <= 0) {
				continue
			}
		} else { // Status codes 0..7 are different from HTTP/send codes.
			codes := map[string]int64{"NOT FOUND": -1, "ENQUEUED": 0, "DELIVERED": 1, "PENDING": 2, "FAILED": 3, "BLACKLISTED": 4, "REJECTED": 7}
			if v, known := codes[status]; known {
				if ok && code != v && code != 200 {
					continue
				}
				code = v
				ok = true
			} else if n, yes := asInt(item["status"]); yes {
				if ok && code != n && code != 200 {
					continue
				}
				code = n
				ok = true
			}
			if !ok || code < -1 || code > 100000 {
				continue
			}
		}
		if code > 2147483647 || code < -2147483648 {
			continue
		}
		if len(status) > 64 {
			status = "UNKNOWN"
		}
		out[key] = Observation{cid, mid, int(code), status, true}
	}
	for k := range duplicates {
		delete(out, k)
	}
	for k, o := range out {
		if duplicateMessageIDs[o.MessageID] {
			delete(out, k)
		}
	}
	return out, nil
}
func (p *Candoo) Submit(ctx context.Context, items []ProviderMessage) SubmitResult {
	out := SubmitResult{Items: map[int64]Observation{}}
	if len(items) == 0 || len(items) > 100 {
		out.ErrorCode = "INVALID_PROVIDER_BATCH"
		return out
	}
	b, code, retryAfter, safe, e := p.request(ctx, "POST", candooPrefix+"/send", items)
	out.RetryAfter = retryAfter
	if e != nil {
		out.SafeRetry = safe
		out.ErrorCode = "TRANSPORT_FAILURE"
		return out
	}
	if code != 200 {
		out.ErrorCode = fmt.Sprintf("HTTP_%d", code)
		return out
	}
	out.Items, e = parseObservations(b, false, true)
	if e != nil {
		out.Items = map[int64]Observation{}
		out.ErrorCode = "INVALID_PROVIDER_RESPONSE"
	}
	return out
}
func (p *Candoo) Lookup(ctx context.Context, q StatusQuery) (map[int64]Observation, error) {
	path := candooPrefix + "/get-status-customer-id"
	if q.ByMessageID {
		path = candooPrefix + "/get-status"
	}
	if q.ArchiveDate != "" {
		if q.ByMessageID {
			path = candooPrefix + "/get-status-archive/" + q.ArchiveDate
		} else {
			if p.cfg.ArchiveCustomerPath == "" {
				return nil, errors.New("archive correlation endpoint not confirmed")
			}
			path = strings.ReplaceAll(p.cfg.ArchiveCustomerPath, "{date}", q.ArchiveDate)
		}
	}
	b, code, retry, _, e := p.request(ctx, "POST", path, q.IDs)
	if e != nil {
		return nil, errors.New("status request failed")
	}
	if code != 200 {
		return nil, &ProviderError{HTTPStatus: code, RetryAfter: retry}
	}
	return parseObservations(b, q.ByMessageID, false)
}
func (p *Candoo) FetchInbound(ctx context.Context, from, to time.Time, page int) (InboundPage, error) {
	out := InboundPage{}
	q := url.Values{"dateFrom": {from.In(p.cfg.Location).Format("2006-01-02T15:04:05")}, "dateTo": {to.In(p.cfg.Location).Format("2006-01-02T15:04:05")}, "page": {strconv.Itoa(page)}, "size": {strconv.Itoa(inboundPageSize)}}
	b, code, retry, _, e := p.request(ctx, "GET", candooPrefix+"/inbound-messages?"+q.Encode(), nil)
	if e != nil {
		return out, e
	}
	if code != 200 {
		return out, &ProviderError{HTTPStatus: code, RetryAfter: retry}
	}
	var raw struct {
		Items       []InboundRecord `json:"inboundMessages"`
		Alternate   []InboundRecord `json:"inboundMessage"`
		CurrentPage *int            `json:"currentPage"`
		TotalPages  *int            `json:"totalPages"`
		TotalItems  *int64          `json:"totalItems"`
	}
	if checkJSONMode(b, true) != nil || json.Unmarshal(b, &raw) != nil || raw.CurrentPage == nil || raw.TotalPages == nil || raw.TotalItems == nil || raw.Items != nil && raw.Alternate != nil {
		return out, errors.New("invalid inbound page")
	}
	out.Items = raw.Items
	if out.Items == nil {
		out.Items = raw.Alternate
	}
	out.CurrentPage = *raw.CurrentPage
	out.TotalPages = *raw.TotalPages
	out.TotalItems = *raw.TotalItems
	if !out.validCounts(page) {
		return InboundPage{}, errors.New("inconsistent inbound page counts")
	}
	return out, nil
}
func (p *Candoo) balance(ctx context.Context) (json.Number, error) {
	b, code, _, _, e := p.request(ctx, "POST", candooPrefix+"/balance", nil)
	if e != nil || code != 200 {
		return "", errors.New("balance request failed")
	}
	var n json.Number
	if json.Unmarshal(b, &n) != nil || n == "" {
		return "", errors.New("invalid balance response")
	}
	return n, nil
}
func providerTime(s string, loc *time.Location) (time.Time, error) {
	if t, e := time.Parse(time.RFC3339Nano, s); e == nil {
		return t.UTC(), nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if t, e := time.ParseInLocation(layout, s, loc); e == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, errors.New("invalid provider time")
}

// A shared sliding-window limiter charges each message and request before a call.
// A reservation is never refunded: conservative after failures. One-second rolling window.
type permit struct {
	at time.Time
	n  int
}
type Pacer struct {
	mu            sync.Mutex
	events        []permit
	used          int
	rate, reqRate int
	readyAt       time.Time
	cooldownUntil time.Time
}

func newPacer(rate, reqRate int) *Pacer {
	return &Pacer{rate: rate, reqRate: reqRate, readyAt: time.Now().Add(time.Second)}
}
func (p *Pacer) cooldown(delay time.Duration) {
	if delay <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if until := time.Now().Add(delay); until.After(p.cooldownUntil) {
		p.cooldownUntil = until
	}
}
func (p *Pacer) wait(ctx context.Context, n int) error {
	if n <= 0 || n > p.rate || p.reqRate <= 0 {
		return errors.New("provider limit disabled or batch too large")
	}
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		p.mu.Lock()
		now := time.Now()
		wait := time.Second
		if now.Before(p.cooldownUntil) {
			wait = p.cooldownUntil.Sub(now)
		} else if now.Before(p.readyAt) {
			wait = p.readyAt.Sub(now)
		} else {
			cut := 0
			for cut < len(p.events) && now.Sub(p.events[cut].at) >= time.Second {
				p.used -= p.events[cut].n
				cut++
			}
			if cut > 0 {
				p.events = p.events[cut:]
			}
			if p.used+n <= p.rate && len(p.events) < p.reqRate {
				p.events = append(p.events, permit{now, n})
				p.used += n
				p.mu.Unlock()
				return nil
			}
			if len(p.events) > 0 {
				wait = time.Second - now.Sub(p.events[0].at)
			}
		}
		p.mu.Unlock()
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
