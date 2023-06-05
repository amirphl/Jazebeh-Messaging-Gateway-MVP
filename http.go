package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

//go:embed openapi-mvp.yaml swagger/*
var webFS embed.FS

type API struct {
	store          *Store
	workers        *Workers
	cfg            Config
	ip, key        *Limiter
	proxies        []netip.Prefix
	sends, reports chan struct{}
	mux            *http.ServeMux
	ctx            context.Context
}
type identityKey struct{}
type requestKey struct{}

func newAPI(ctx context.Context, s *Store, w *Workers, c Config) (*API, error) {
	a := &API{store: s, workers: w, cfg: c, ip: newLimiter(c.IPRate, c.IPBurst), key: newLimiter(c.KeyRate, c.KeyBurst), sends: make(chan struct{}, 32), reports: make(chan struct{}, c.ReportConcurrency), mux: http.NewServeMux(), ctx: ctx}
	for _, v := range strings.Split(c.TrustedProxy, ",") {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		p, e := netip.ParsePrefix(v)
		if e != nil {
			return nil, errors.New("invalid TRUSTED_PROXY_CIDRS")
		}
		a.proxies = append(a.proxies, p)
	}
	a.routes()
	return a, nil
}
func requestID(r *http.Request) string { v, _ := r.Context().Value(requestKey{}).(string); return v }
func identity(r *http.Request) Auth    { return r.Context().Value(identityKey{}).(Auth) }
func jsonResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func respondError(w http.ResponseWriter, r *http.Request, e error) {
	var p *AppError
	if !errors.As(e, &p) {
		p = &AppError{500, "INTERNAL_ERROR", "Unexpected internal error."}
	}
	if p.Status == 503 || p.Status == 429 {
		w.Header().Set("Retry-After", "1")
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "about:blank", "title": http.StatusText(p.Status), "status": p.Status, "code": p.Code, "detail": p.Detail, "request_id": requestID(r)})
}
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rid := uuid()
	w.Header().Set("X-Request-Id", rid)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	ctx, cancel := context.WithTimeout(a.ctx, a.cfg.ReportTimeout)
	defer cancel()
	r = r.WithContext(context.WithValue(ctx, requestKey{}, rid))
	defer func() {
		if recover() != nil {
			slog.Error("handler panic", "request_id", rid)
			respondError(w, r, problem(500, "INTERNAL_ERROR", "Unexpected internal error."))
		}
		slog.Info("http request", "request_id", rid, "method", r.Method, "duration_ms", time.Since(start).Milliseconds())
	}()
	if v := r.Header.Get("X-Request-Id"); v != "" && !bounded(v, 1, 128) {
		respondError(w, r, problem(400, "INVALID_REQUEST_ID", "Request ID exceeds permitted length."))
		return
	}
	a.mux.ServeHTTP(w, r)
}
func (a *API) clientIP(r *http.Request) string {
	host, _, e := net.SplitHostPort(r.RemoteAddr)
	if e != nil {
		host = r.RemoteAddr
	}
	addr, e := netip.ParseAddr(host)
	if e != nil {
		return "unknown"
	}
	addr = addr.Unmap()
	for _, p := range a.proxies {
		if p.Contains(addr) {
			v := r.Header.Get("X-Real-IP")
			if parsed, e := netip.ParseAddr(v); e == nil {
				return parsed.Unmap().String()
			}
		}
	}
	return addr.String()
}
func (a *API) protected(scope string, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		ipOK, ipLeft := a.ip.allow(a.clientIP(r), now)
		limit := min(a.cfg.IPBurst, a.cfg.KeyBurst)
		w.Header().Set("X-RateLimit-Limit", fmt.Sprint(limit))
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprint(min(ipLeft, a.cfg.KeyBurst)))
		if !ipOK {
			respondError(w, r, problem(429, "RATE_LIMITED", "Request rate exceeded."))
			return
		}
		vals := r.Header.Values("X-API-Key")
		if len(vals) != 1 {
			respondError(w, r, problem(401, "UNAUTHORIZED", "API key required."))
			return
		}
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		auth, e := a.store.authenticate(c, vals[0])
		cancel()
		if e != nil {
			respondError(w, r, e)
			return
		}
		ok, left := a.key.allow(auth.Key, now)
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprint(min(ipLeft, left)))
		if !ok {
			respondError(w, r, problem(429, "RATE_LIMITED", "Request rate exceeded."))
			return
		}
		if !auth.has(scope) {
			respondError(w, r, problem(403, "FORBIDDEN", "API key lacks the required scope."))
			return
		}
		fn(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, auth)))
	}
}
func (a *API) routes() {
	handlers := map[string]http.HandlerFunc{"createMessage": a.create(false), "createMessageBatch": a.create(true), "getMessage": a.getMessage, "lookupMessages": a.lookup, "listSenders": a.listSenders, "getAccountBalance": a.finance, "listAccountLedger": a.finance, "listMessageReport": a.report("reports"), "getMessageReportSummary": a.report("summary"), "listInboundMessages": a.report("inbound")}
	for _, route := range contractRoutes {
		h, ok := handlers[route.Operation]
		if !ok {
			panic("missing contract handler: " + route.Operation)
		}
		a.mux.HandleFunc(route.Method+" /v1"+route.Path, a.protected(route.Scope, h))
	}
	a.mux.HandleFunc("GET /health", a.health)
	a.mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		b, _ := webFS.ReadFile("openapi-mvp.yaml")
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(b)
	})
	a.mux.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/docs/", http.StatusTemporaryRedirect)
	})
	sub, _ := fs.Sub(webFS, "swagger")
	docs := http.StripPrefix("/docs/", http.FileServer(http.FS(sub)))
	a.mux.HandleFunc("GET /docs/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		docs.ServeHTTP(w, r)
	})
	a.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		respondError(w, r, problem(404, "NOT_FOUND", "Endpoint not found."))
	})
}
func (a *API) health(w http.ResponseWriter, r *http.Request) {
	c, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if a.store.pool.Ping(c) != nil || !a.workers.healthy.Load() {
		respondError(w, r, problem(503, "UNAVAILABLE", "Service is not ready."))
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "admission_open": a.workers.admission.Load(), "sending_enabled": a.cfg.SendEnabled})
}
func (a *API) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	v, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || v != "application/json" {
		return nil, problem(400, "INVALID_CONTENT_TYPE", "Use application/json.")
	}
	if r.ContentLength > int64(a.cfg.BodyMax) {
		return nil, problem(413, "PAYLOAD_TOO_LARGE", "Request body is too large.")
	}
	b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(a.cfg.BodyMax)))
	if e != nil {
		var large *http.MaxBytesError
		if errors.As(e, &large) {
			return nil, problem(413, "PAYLOAD_TOO_LARGE", "Request body is too large.")
		}
		return nil, problem(400, "INVALID_BODY", "Unable to read request body.")
	}
	if e = checkJSON(b); e != nil {
		return nil, problem(400, "INVALID_JSON", "Malformed, duplicate-key, or unsupported JSON.")
	}
	return b, nil
}
func (a *API) create(batch bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case a.sends <- struct{}{}:
			defer func() { <-a.sends }()
		default:
			respondError(w, r, problem(503, "OVERLOADED", "Too many concurrent submissions."))
			return
		}
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) != 1 || !bounded(keys[0], 16, 128) {
			respondError(w, r, problem(400, "INVALID_IDEMPOTENCY_KEY", "Idempotency-Key must have 16–128 characters."))
			return
		}
		b, e := a.readBody(w, r)
		if e != nil {
			respondError(w, r, e)
			return
		}
		items, e := parseSend(b, batch, a.cfg.BatchMax)
		if e != nil {
			respondError(w, r, problem(422, "INVALID_MESSAGE", e.Error()))
			return
		}
		op := "createMessage"
		if batch {
			op = "createMessageBatch"
		}
		ctx, cancel := context.WithTimeout(r.Context(), a.cfg.AcceptTimeout)
		defer cancel()
		out, e := a.store.accept(ctx, identity(r), op, keys[0], requestID(r), items, a.workers.admission.Load())
		if e != nil {
			respondError(w, r, e)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(202)
		_, _ = w.Write(out)
	}
}
func (a *API) getMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("message_id")
	if !uuidRE.MatchString(id) {
		respondError(w, r, problem(404, "NOT_FOUND", "Message not found."))
		return
	}
	d, e := a.store.detail(r.Context(), identity(r).Customer, id)
	if e != nil {
		respondError(w, r, e)
		return
	}
	jsonResponse(w, 200, d)
}
func (a *API) lookup(w http.ResponseWriter, r *http.Request) {
	b, e := a.readBody(w, r)
	if e != nil {
		respondError(w, r, e)
		return
	}
	l, e := parseLookupRequest(b)
	if e != nil {
		respondError(w, r, problem(400, "INVALID_LOOKUP", "Provide up to 100 message IDs and/or client message IDs."))
		return
	}
	targets, e := a.store.lookupStatusTargets(r.Context(), identity(r).Customer, l)
	if e != nil {
		respondError(w, r, e)
		return
	}
	for _, tg := range targets {
		if tg.Detail.Submitted == nil {
			respondError(w, r, problem(409, "MESSAGE_NOT_SUBMITTED", "A requested message has not been submitted to the provider yet."))
			return
		}
	}
	if e = a.workers.freshStatus(r.Context(), targets); e != nil {
		respondError(w, r, e)
		return
	}
	items := make([]Detail, 0, len(targets))
	for _, tg := range targets {
		items = append(items, tg.Detail)
	}
	jsonResponse(w, 200, MessageLookupResponse{Items: items})
}
func (a *API) listSenders(w http.ResponseWriter, r *http.Request) {
	d, e := a.store.senders(r.Context(), identity(r).Customer)
	if e != nil {
		respondError(w, r, e)
		return
	}
	jsonResponse(w, 200, SenderList{Items: d})
}
func (a *API) finance(w http.ResponseWriter, r *http.Request) {
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		respondError(w, r, problem(400, "INVALID_FILTER", "Invalid query."))
		return
	}
	d, e := a.store.account(r.Context(), identity(r).Customer, strings.HasSuffix(r.URL.Path, "/balance"), q)
	if e != nil {
		respondError(w, r, e)
		return
	}
	jsonResponse(w, 200, d)
}
func (a *API) report(route string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q, e := url.ParseQuery(r.URL.RawQuery)
		if e != nil {
			respondError(w, r, problem(400, "INVALID_FILTER", "Invalid query string."))
			return
		}
		f, e := parseFilter(q, route)
		if e != nil {
			respondError(w, r, e)
			return
		}
		select {
		case a.reports <- struct{}{}:
			defer func() { <-a.reports }()
		default:
			respondError(w, r, problem(503, "REPORT_BUSY", "Too many concurrent reports."))
			return
		}
		tenant := identity(r).Customer
		var d any
		switch route {
		case "reports":
			d, e = a.store.report(r.Context(), tenant, f)
		case "summary":
			d, e = a.store.summary(r.Context(), tenant, f)
		case "inbound":
			d, e = a.store.inbound(r.Context(), tenant, f)
		}
		if e != nil {
			respondError(w, r, e)
			return
		}
		jsonResponse(w, 200, d)
	}
}
