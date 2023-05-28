package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var phoneRE = regexp.MustCompile(`^\+?989[0-9]{9}$`)
var sourceRE = regexp.MustCompile(`^98[0-9]{3,18}$`)
var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var types = map[string]int{"standard": 0, "otp": 1, "transactional": 2, "commitment": 3, "informational": 4, "advertising": 5}
var states = map[string]bool{"accepted": true, "queued": true, "submitting": true, "submission_unknown": true, "provider_accepted": true, "provider_rejected": true, "delivery_pending": true, "delivered": true, "failed": true, "blacklisted": true, "manual_review": true}
var scopes = map[string]bool{"messages:send": true, "messages:read": true, "senders:read": true, "account:read": true, "reports:read": true, "inbound:read": true}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic("crypto/rand failed")
	}
	return hex.EncodeToString(b)
}
func uuid() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic("crypto/rand failed")
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	s := hex.EncodeToString(b)
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}
func digest(secret []byte, s string) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(s))
	return h.Sum(nil)
}
func newKey() (string, string) { p := randomHex(8); return p, "jz_" + p + "_" + randomHex(32) }
func keyPrefix(s string) string {
	if len(s) != 84 || !strings.HasPrefix(s, "jz_") || s[19] != '_' {
		return ""
	}
	if _, e := hex.DecodeString(s[3:19] + s[20:]); e != nil {
		return ""
	}
	return s[3:19]
}

func bounded(s string, min, max int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) >= min && utf8.RuneCountInString(s) <= max && !strings.ContainsRune(s, 0)
}
func normalize(items []SendMessage, max int) error {
	if len(items) == 0 || len(items) > max {
		return errors.New("invalid batch size")
	}
	seen := map[string]bool{}
	for i := range items {
		m := &items[i]
		if !bounded(m.ClientID, 1, 128) || !bounded(m.SenderID, 1, 64) || !phoneRE.MatchString(m.Recipient) || !bounded(m.Body, 1, 900) || len(m.Body) > 3600 || m.Reference != nil && !bounded(*m.Reference, 1, 128) {
			return fmt.Errorf("invalid message at index %d", i)
		}
		if seen[m.ClientID] {
			return fmt.Errorf("duplicate client_message_id at index %d", i)
		}
		seen[m.ClientID] = true
		m.Recipient = strings.TrimPrefix(m.Recipient, "+")
		if m.Type == "" {
			m.Type = "standard"
		}
		if _, ok := types[m.Type]; !ok || m.Options.Retry < 0 || m.Options.Retry > 10 || m.Options.Validity < 0 || m.Options.Validity > 172800 {
			return fmt.Errorf("invalid options at index %d", i)
		}
	}
	return nil
}
func canonical(op string, items []SendMessage) []byte {
	b, _ := json.Marshal(items)
	h := sha256.New()
	h.Write([]byte("v1:" + op + ":"))
	h.Write(b)
	return h.Sum(nil)
}

// Strict token walk rejects duplicate keys, explicit null and deeply nested inputs before typed decoding.
func checkJSON(data []byte) error { return checkJSONMode(data, false) }

// Go's JSON decoder replaces unpaired UTF-16 surrogates with U+FFFD. Reject these
// malformed sequences explicitly so the stored SMS is exactly what the client sent.
func validJSONSurrogates(data []byte) bool {
	inString := false
	for i := 0; i < len(data); i++ {
		b := data[i]
		if b == '"' {
			inString = !inString
			continue
		}
		if !inString || b != '\\' {
			continue
		}
		i++
		if i >= len(data) {
			return false
		}
		if data[i] != 'u' {
			continue
		}
		if i+4 >= len(data) {
			return false
		}
		n, e := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		if e != nil {
			return false
		}
		i += 4
		if n >= 0xDC00 && n <= 0xDFFF {
			return false
		}
		if n >= 0xD800 && n <= 0xDBFF {
			if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
				return false
			}
			m, e := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
			if e != nil || m < 0xDC00 || m > 0xDFFF {
				return false
			}
			i += 6
		}
	}
	return true
}
func checkJSONMode(data []byte, allowNull bool) error {
	if !utf8.Valid(data) || !validJSONSurrogates(data) {
		return errors.New("invalid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 20 {
			return errors.New("JSON depth exceeded")
		}
		t, e := d.Token()
		if e != nil {
			return e
		}
		if t == nil {
			if allowNull {
				return nil
			}
			return errors.New("null not allowed")
		}
		switch t {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, e := d.Token()
				if e != nil {
					return e
				}
				s, ok := k.(string)
				if !ok || seen[s] {
					return errors.New("duplicate JSON property")
				}
				seen[s] = true
				if e = walk(depth + 1); e != nil {
					return e
				}
			}
			_, e = d.Token()
			return e
		case json.Delim('['):
			for d.More() {
				if e = walk(depth + 1); e != nil {
					return e
				}
			}
			_, e = d.Token()
			return e
		}
		return nil
	}
	if e := walk(0); e != nil {
		return e
	}
	if _, e := d.Token(); e != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}
func strictDecode(data []byte, dst any) error {
	if e := checkJSON(data); e != nil {
		return e
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(dst)
}

// Exact property spelling and optional default vs explicit empty are verified before decoding.
func validateSendShape(raw json.RawMessage) error {
	var m map[string]json.RawMessage
	if e := json.Unmarshal(raw, &m); e != nil || m == nil {
		return errors.New("expected message object")
	}
	allowed := map[string]bool{"client_message_id": true, "sender_id": true, "recipient": true, "body": true, "message_type": true, "client_reference": true, "delivery_options": true}
	for k := range m {
		if !allowed[k] {
			return errors.New("unknown message property")
		}
	}
	for _, k := range []string{"client_message_id", "sender_id", "recipient", "body"} {
		if _, ok := m[k]; !ok {
			return errors.New("missing required message field")
		}
	}
	if b, ok := m["message_type"]; ok {
		var s string
		if json.Unmarshal(b, &s) != nil {
			return errors.New("invalid message_type")
		}
		if _, ok := types[s]; !ok {
			return errors.New("invalid message_type")
		}
	}
	if b, ok := m["delivery_options"]; ok {
		var opts map[string]json.RawMessage
		if json.Unmarshal(b, &opts) != nil || opts == nil {
			return errors.New("invalid delivery_options")
		}
		for k := range opts {
			if k != "retry_count" && k != "validity_period_seconds" {
				return errors.New("unknown delivery option")
			}
		}
	}
	return nil
}
func parseLookupRequest(b []byte) (Lookup, error) {
	var raw map[string]json.RawMessage
	var l Lookup
	if json.Unmarshal(b, &raw) != nil || raw == nil || strictDecode(b, &l) != nil || len(l.IDs)+len(l.ClientIDs) == 0 || len(l.IDs)+len(l.ClientIDs) > 100 {
		return Lookup{}, errors.New("invalid lookup request")
	}
	for k := range raw {
		if k != "message_ids" && k != "client_message_ids" {
			return Lookup{}, errors.New("unknown lookup property")
		}
	}
	for i, v := range l.IDs {
		if !uuidRE.MatchString(v) {
			return Lookup{}, errors.New("invalid message UUID")
		}
		l.IDs[i] = strings.ToLower(v)
	}
	for _, v := range l.ClientIDs {
		if !bounded(v, 1, 128) {
			return Lookup{}, errors.New("invalid client message ID")
		}
	}
	return l, nil
}

func parseSend(data []byte, batch bool, max int) ([]SendMessage, error) {
	if e := checkJSON(data); e != nil {
		return nil, e
	}
	var items []SendMessage
	if batch {
		var obj map[string]json.RawMessage
		if json.Unmarshal(data, &obj) != nil || len(obj) != 1 || obj["messages"] == nil {
			return nil, errors.New("expected messages array")
		}
		var raw []json.RawMessage
		if e := json.Unmarshal(obj["messages"], &raw); e != nil {
			return nil, e
		}
		if len(raw) == 0 || len(raw) > max {
			return nil, errors.New("invalid batch size")
		}
		for _, r := range raw {
			if e := validateSendShape(r); e != nil {
				return nil, e
			}
			var m SendMessage
			if e := json.Unmarshal(r, &m); e != nil {
				return nil, e
			}
			items = append(items, m)
		}
	} else {
		if e := validateSendShape(data); e != nil {
			return nil, e
		}
		var m SendMessage
		if e := json.Unmarshal(data, &m); e != nil {
			return nil, e
		}
		items = []SendMessage{m}
	}
	return items, normalize(items, max)
}

type bucket struct {
	tokens float64
	at     time.Time
}
type Limiter struct {
	mu          sync.Mutex
	buckets     map[string]bucket
	rate, burst int
	max         int
	lastSweep   time.Time
}

func newLimiter(rate, burst int) *Limiter {
	return &Limiter{buckets: map[string]bucket{}, rate: rate, burst: burst, max: 50000}
}
func (l *Limiter) allow(key string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastSweep) > time.Minute {
		for k, b := range l.buckets {
			if now.Sub(b.at) > 10*time.Minute {
				delete(l.buckets, k)
			}
		}
		l.lastSweep = now
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.max {
			return false, 0
		}
		b = bucket{float64(l.burst), now}
	}
	b.tokens = math.Min(float64(l.burst), b.tokens+math.Max(0, now.Sub(b.at).Seconds())*float64(l.rate))
	b.at = now
	allowed := b.tokens >= 1
	if allowed {
		b.tokens--
	}
	l.buckets[key] = b
	return allowed, int(b.tokens)
}

type Cursor struct {
	Tenant string    `json:"tenant"`
	Route  string    `json:"route"`
	Filter string    `json:"filter"`
	Time   time.Time `json:"time"`
	ID     string    `json:"id"`
}

func encodeCursor(secret []byte, c Cursor) string {
	b, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + base64.RawURLEncoding.EncodeToString(digest(secret, p))
}
func decodeCursor(secret []byte, s, tenant, route, filter string) (Cursor, error) {
	var c Cursor
	if len(s) > 2048 {
		return c, errors.New("invalid cursor")
	}
	p, tag, ok := strings.Cut(s, ".")
	sig, e := base64.RawURLEncoding.DecodeString(tag)
	if !ok || e != nil || !hmac.Equal(sig, digest(secret, p)) {
		return c, errors.New("invalid cursor")
	}
	b, e := base64.RawURLEncoding.DecodeString(p)
	if e != nil || json.Unmarshal(b, &c) != nil || c.Tenant != tenant || c.Route != route || c.Filter != filter || !uuidRE.MatchString(c.ID) || c.Time.IsZero() {
		return c, errors.New("invalid cursor")
	}
	return c, nil
}
