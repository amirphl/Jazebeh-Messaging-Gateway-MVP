package main

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/hmac"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed web/console/*
var panelFiles embed.FS
var panelTemplate = template.Must(template.ParseFS(panelFiles, "web/console/index.html"))

const panelOrigin = "https://api.jazebeh.ir"

type panel struct {
	store           *Store
	prefix          string
	proxy           netip.Addr
	key, totpCheck  []byte
	vault           cipher.AEAD
	idle, lifetime  time.Duration
	send            func(context.Context, string, string) bool
	hashes, reports chan struct{}
	writes          bool
}

func (p *panel) configure(cfg Config, totpKey []byte) error {
	path := os.Getenv("ADMIN_PREFIX")
	sms := os.Getenv("ADMIN_SMS_KEY")
	sender := os.Getenv("ADMIN_SMS_SENDER")
	if !regexp.MustCompile(`^[a-f0-9]{32,64}$`).MatchString(path) || !sourceRE.MatchString(sender) ||
		!regexp.MustCompile(`^[!-~]+$`).MatchString(sms) || cfg.ProviderKey != "" || cfg.AllowHTTP ||
		cfg.SendEnabled || cfg.StatusEnabled || cfg.InboundEnabled || len(cfg.MasterKey) != 32 || cfg.PoolMax > 5 {
		return problem(500, "INVALID_ADMIN_CONFIG", "")
	}
	p.prefix = "/" + path + "/"
	var err error
	p.proxy, err = netip.ParseAddr(os.Getenv("ADMIN_PROXY_IP"))
	if err != nil || p.proxy.Zone() != "" || !p.proxy.IsGlobalUnicast() || p.proxy.Is4In6() {
		return problem(500, "INVALID_ADMIN_PROXY_IP", "")
	}
	p.key, err = consoleKey("ADMIN_AUTH_KEY")
	if err != nil {
		return err
	}
	keys := [][]byte{cfg.MasterKey, cfg.Pepper, cfg.CursorKey, p.key, totpKey}
	for i, k := range keys {
		for _, other := range keys[:i] {
			if hmac.Equal(k, other) {
				return problem(500, "ADMIN_SECRET_REUSED", "")
			}
		}
	}
	p.vault, err = (Config{MasterKey: totpKey}).vault()
	if err != nil {
		return err
	}
	p.totpCheck = totpVerifier(totpKey)
	p.idle, p.lifetime = 15*time.Minute, 8*time.Hour
	for name, d := range map[string]*time.Duration{"ADMIN_IDLE": &p.idle, "ADMIN_LIFETIME": &p.lifetime} {
		if v, set := os.LookupEnv(name); set {
			*d, err = time.ParseDuration(v)
			if err != nil || *d < time.Minute || *d > 24*time.Hour {
				return problem(500, "INVALID_ADMIN_DURATION", "")
			}
		}
	}
	if p.idle > p.lifetime {
		return problem(500, "INVALID_ADMIN_DURATION", "")
	}
	writes, set := os.LookupEnv("ADMIN_WRITES")
	if set && writes != "true" && writes != "false" {
		return problem(500, "INVALID_ADMIN_WRITES", "")
	}
	p.writes = writes == "true"
	return nil
}

func (p *panel) validateStartup(ctx context.Context, preflight bool) error {
	k, err := consoleKey("ADMIN_TOTP_KEY")
	if err != nil {
		return err
	}
	s := p.store
	if err := p.configure(s.cfg, k); err != nil {
		return err
	}
	var safe, pepperTable, versions bool
	err = s.pool.QueryRow(ctx, `SELECT current_user='jazebeh_console'
 AND NOT has_table_privilege('administration.accounts','UPDATE')
 AND NOT has_table_privilege('administration.events','DELETE'),
 to_regclass('public.gateway_pepper_check') IS NOT NULL,
 to_regclass('administration.schema_migrations') IS NOT NULL`).Scan(&safe, &pepperTable, &versions)
	if err != nil || !safe {
		return problem(500, "UNSAFE_ADMIN_ROLE", "")
	}
	if versions {
		var version int
		err = s.pool.QueryRow(ctx, "SELECT max(version) FROM administration.schema_migrations").Scan(&version)
		if err != nil || version != 3 && !(preflight && version == 2) {
			return problem(500, "ADMIN_MIGRATION_REQUIRED", "")
		}
	} else if !preflight {
		return problem(500, "ADMIN_MIGRATION_REQUIRED", "")
	}
	if err := s.checkMaster(ctx, nil, false); err != nil {
		return err
	}
	if pepperTable || !preflight {
		if err := s.checkPepper(ctx, nil); err != nil {
			return err
		}
	}
	opts := pgx.TxOptions{}
	if preflight {
		opts.AccessMode = pgx.ReadOnly
	}
	tx, err := s.pool.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err := checkTOTPKey(ctx, tx, k, preflight, false); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func serveConsole(ctx context.Context, s *Store) error {
	p := &panel{store: s, hashes: make(chan struct{}, 2), reports: make(chan struct{}, 2)}
	if err := p.validateStartup(ctx, false); err != nil {
		return err
	}
	cfg := s.cfg
	sms := os.Getenv("ADMIN_SMS_KEY")
	sender := os.Getenv("ADMIN_SMS_SENDER")
	cfg.ProviderKey = sms
	client := newCandoo(cfg)
	defer client.client.CloseIdleConnections()
	p.send = func(ctx context.Context, phone, code string) bool {
		id := time.Now().UnixMicro()
		res := client.Submit(ctx, []ProviderMessage{{Source: sender, Recipient: phone, Body: "Jazebeh login: " + code, Correlation: id, Type: 1, Validity: 120}})
		o := res.Items[id]
		return o.Valid && o.Status == "ACCEPTED"
	}
	go p.cleanup(ctx)
	srv := &http.Server{Addr: ":8090", Handler: p, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 45 * time.Second, MaxHeaderBytes: 16384}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	select {
	case e := <-done:
		return e
	case <-ctx.Done():
		c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return srv.Shutdown(c)
	}
}
func (p *panel) cleanup(ctx context.Context) {
	for sleep(ctx, time.Minute) {
		for _, q := range []string{"DELETE FROM administration.limits WHERE until_at<now()", "DELETE FROM administration.challenges WHERE expires<now()", "DELETE FROM administration.sessions WHERE created<now()-interval '24 hours'"} {
			if _, e := p.store.pool.Exec(ctx, q); e != nil {
				slog.Warn("panel cleanup failed")
			}
		}
	}
}

type panelRequest struct {
	*panel
	ctx                                                                context.Context
	tx                                                                 pgx.Tx
	id, ip, agent, action, actor, target, method, token, account, user string
	permissions                                                        []string
	details                                                            map[string]any
	input                                                              struct {
		Username, Password, Captcha, Answer, SMS, TOTP, Intent string
		Prepare                                                bool
		Data                                                   operationInput
		IDs                                                    []string
		Query, Cursor, Filter, Sort                            string
		PageSize                                               *int
		Desc                                                   bool
	}
	cookie    string
	remaining int
}

func (p *panel) mac(v string) string { return hex.EncodeToString(digest(p.key, v)) }
func (a *panelRequest) audit(outcome string) error {
	_, e := a.tx.Exec(a.ctx, `INSERT INTO administration.events(actor,action,target,request_id,ip,method,agent,outcome,details) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.actor, a.action, a.target, a.id, a.ip, a.method, a.agent, outcome, a.details)
	return e
}
func (p *panel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' data:; media-src data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	addr, err := netip.ParseAddrPort(r.RemoteAddr)
	if err == nil && addr.Addr().IsLoopback() && r.URL.Path == "/health" {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if matchTOTPVerifier(ctx, p.store.pool, p.totpCheck) != nil {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(200)
		}
		return
	}
	ip, e := netip.ParseAddr(r.Header.Get("X-Real-IP"))
	if err != nil || e != nil || addr.Addr().Unmap() != p.proxy || r.Host != "api.jazebeh.ir" || r.Header.Get("X-Forwarded-Proto") != "https" || !strings.HasPrefix(r.URL.EscapedPath(), p.prefix) || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	path := strings.TrimPrefix(r.URL.EscapedPath(), p.prefix)
	if r.Method == "GET" {
		switch path {
		case "":
			h.Set("Content-Type", "text/html; charset=utf-8")
			_ = panelTemplate.Execute(w, nil)
			return
		case "assets/app.js", "assets/app.css", "assets/fonts/Vazir.woff2", "assets/fonts/Vazir-Medium.woff2", "assets/fonts/Vazir-Bold.woff2":
			typ := "text/javascript; charset=utf-8"
			switch {
			case strings.HasSuffix(path, ".css"):
				typ = "text/css; charset=utf-8"
			case strings.HasSuffix(path, ".woff2"):
				typ = "font/woff2"
			}
			b, err := panelFiles.ReadFile("web/console/" + strings.TrimPrefix(path, "assets/"))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			h.Set("Content-Type", typ)
			w.Write(b)
			return
		}
	}
	if !strings.HasPrefix(path, "api/v1/") || r.Method != "POST" {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	a := &panelRequest{panel: p, ctx: ctx, id: uuid(), agent: p.mac("agent:" + r.UserAgent()), ip: ip.String(), method: r.Method, actor: "anonymous", action: strings.TrimPrefix(path, "api/v1/"), details: map[string]any{}}
	h.Set("X-Request-ID", a.id)
	defer func() {
		if recover() != nil {
			slog.Error("panel handler panic", "request_id", a.id)
			w.WriteHeader(500)
		}
	}()
	if c, e := r.Cookie("__Secure-jz"); e == nil {
		a.token = c.Value
	}
	_, viewKnown := panelViews[a.action]
	_, opKnown := panelActions[strings.TrimPrefix(a.action, "actions/")]
	if !viewKnown && !(strings.HasPrefix(a.action, "actions/") && opKnown) && a.action != "providers/balance" && a.action != "auth/start" && a.action != "auth/login" && a.action != "auth/verify" && a.action != "auth/logout" {
		a.action = "unknown"
	}
	valid := r.Header.Get("Origin") == panelOrigin && r.Header.Get("Content-Type") == "application/json" && (r.Header.Get("Sec-Fetch-Site") == "" || r.Header.Get("Sec-Fetch-Site") == "same-origin")
	if a.action != "auth/start" {
		valid = valid && len(a.token) == 64 && hmac.Equal([]byte(r.Header.Get("X-CSRF")), []byte(p.mac("csrf:"+a.token)))
	}
	body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 16384))
	valid = valid && readErr == nil && checkJSON(body) == nil
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	valid = valid && dec.Decode(&a.input) == nil && dec.Decode(new(any)) == io.EOF
	result, status := a.run(valid)
	if status == 429 {
		h.Set("Retry-After", "60")
	}
	if a.cookie != "" && status == 200 {
		http.SetCookie(w, &http.Cookie{Name: "__Secure-jz", Value: a.cookie, Path: p.prefix, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	}
	if status == 422 {
		if batch, ok := result.(map[string]any); ok {
			batch["code"] = "BATCH_FAILED"
			batch["request_id"] = a.id
			jsonResponse(w, status, batch)
			return
		}
	}
	if status >= 400 {
		code := panelErrorCode(result, status)
		jsonResponse(w, status, map[string]any{"code": code, "request_id": a.id})
		return
	}
	jsonResponse(w, status, result)
}
func panelErrorCode(result any, status int) string {
	code := map[int]string{402: "INSUFFICIENT_BALANCE", 422: "INVALID_VALUE", 400: "INVALID_REQUEST", 401: "AUTHENTICATION_FAILED", 403: "ACCESS_DENIED", 404: "NOT_FOUND", 409: "OPERATION_CONFLICT", 429: "RATE_LIMITED", 503: "UNAVAILABLE"}[status]
	if v, ok := result.(string); ok {
		code = v
	}
	return code
}

// Commit the reservation and its audit event before releasing the connection
// for expensive CPU work or external I/O. Revalidate state in the next transaction.
func (a *panelRequest) checkpoint(stage string) error {
	if err := a.audit(stage); err != nil {
		return err
	}
	return a.tx.Commit(a.ctx)
}
func (a *panelRequest) resume() error {
	tx, e := a.store.pool.Begin(a.ctx)
	if e == nil {
		a.tx = tx
	}
	return e
}
func (a *panelRequest) run(valid bool) (any, int) {
	var e error
	// Use a single auto-committed statement so an expensive report never holds
	// the IP bucket lock against login and logout requests on the same network.
	allowed := true
	if valid {
		allowed, e = a.reserve(a.store.pool, "ip:"+a.ip, 120, 60)
		if e != nil {
			return nil, 503
		}
	}
	a.tx, e = a.store.pool.Begin(a.ctx)
	if e != nil {
		return nil, 503
	}
	defer func() {
		if a.tx != nil {
			rollback(a.tx)
		}
	}()
	var result any
	status := 403
	if valid {
		if !allowed {
			status = 429
		} else {
			result, status = a.dispatch()
		}
	}
	if status >= 400 {
		a.details["error"] = panelErrorCode(result, status)
		if _, ok := result.(map[string]any); ok {
			a.details["error"] = "BATCH_FAILED"
		}
	}
	outcome := fmt.Sprint(status)
	if status == 503 || a.audit(outcome) != nil || a.tx.Commit(a.ctx) != nil {
		slog.Error("console transaction or audit unavailable", "request_id", a.id)
		rollback(a.tx)
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		a.ctx = c
		// A failed commit does not establish that the proposed changes happened.
		a.details = map[string]any{"error": "UNAVAILABLE"}
		if a.resume() == nil {
			if a.audit("503") != nil || a.tx.Commit(c) != nil {
				slog.Error("console failure audit unavailable", "request_id", a.id)
			}
		}
		status = 503
		result = nil
	}
	slog.Info("panel request", "request_id", a.id, "action", a.action, "actor", a.actor, "status", status)
	return result, status
}
func (a *panelRequest) limit(key string, max, seconds int) bool {
	ok, e := a.reserve(a.tx, key, max, seconds)
	return e == nil && ok
}
func (a *panelRequest) reserve(db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, key string, max, seconds int) (bool, error) {
	var hits int
	e := db.QueryRow(a.ctx, `INSERT INTO administration.limits AS l VALUES($1,now()+make_interval(secs=>$2),1)
 ON CONFLICT(bucket) DO UPDATE SET hits=CASE WHEN l.until_at<=now() THEN 1 ELSE l.hits+1 END,
 until_at=CASE WHEN l.until_at<=now() THEN excluded.until_at ELSE l.until_at END RETURNING hits`, digest(a.key, key), seconds).Scan(&hits)
	return hits <= max, e
}
