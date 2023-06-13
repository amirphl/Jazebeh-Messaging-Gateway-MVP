package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dchest/captcha"
	"jazebeh/gateway/internal/console"
)

func panelEnv(t *testing.T) {
	t.Helper()
	for name, value := range map[string]string{
		"ADMIN_PREFIX": strings.Repeat("a", 48), "ADMIN_PROXY_IP": "192.0.2.1",
		"ADMIN_SMS_KEY": "test-key", "ADMIN_SMS_SENDER": "9812345",
		"ADMIN_TOTP_KEY": strings.Repeat("04", 32), "ADMIN_AUTH_KEY": strings.Repeat("05", 32),
		"ADMIN_IDLE": "1m3.5s", "ADMIN_LIFETIME": "8h", "ADMIN_WRITES": "false",
	} {
		t.Setenv(name, value)
	}
}

func TestPanelConfiguration(t *testing.T) {
	panelEnv(t)
	cfg := Config{PoolMax: 5, MasterKey: bytes.Repeat([]byte{1}, 32), Pepper: bytes.Repeat([]byte{2}, 32), CursorKey: bytes.Repeat([]byte{3}, 32)}
	var p panel
	key := bytes.Repeat([]byte{4}, 32)
	if err := p.configure(cfg, key); err != nil {
		t.Fatal(err)
	}
	for name, invalid := range map[string]string{
		"ADMIN_PREFIX": "invalid", "ADMIN_PROXY_IP": "0.0.0.0", "ADMIN_SMS_KEY": "a b",
		"ADMIN_SMS_SENDER": "123", "ADMIN_AUTH_KEY": hex.EncodeToString(key),
		"ADMIN_IDLE": "59s", "ADMIN_LIFETIME": "1m", "ADMIN_WRITES": "yes",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, invalid)
			if err := p.configure(cfg, key); err == nil {
				t.Fatal("invalid setting accepted")
			}
		})
	}
}

func TestPanelBoundary(t *testing.T) {
	p := panel{proxy: netip.MustParseAddr("192.0.2.1"), prefix: "/private/"}
	for _, path := range []string{"/admin", "/panel", "/dashboard", "/health", "/private/", "/private/assets/app.js", "/private/assets/fonts/Vazir.woff2", "/private/assets/fonts/Vazir-Medium.woff2", "/private/assets/fonts/Vazir-Bold.woff2"} {
		r := httptest.NewRequest("GET", panelOrigin+path, nil)
		r.RemoteAddr = "192.0.2.1:80"
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != 404 {
			t.Fatal("accepted missing proxy headers")
		}
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Real-IP", "203.0.113.1")
		w = httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if strings.HasPrefix(path, p.prefix) {
			if strings.HasSuffix(path, ".woff2") && (w.Header().Get("Content-Type") != "font/woff2" || !strings.HasPrefix(w.Body.String(), "wOF2") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "font-src 'self'")) {
				t.Fatal("invalid font response", path)
			}
			if w.Code != 200 || w.Body.Len() == 0 || w.Header().Get("Content-Security-Policy") == "" {
				t.Fatal(path)
			}
		} else if w.Code != 404 {
			t.Fatal(path)
		}
	}
}

// Only run with a fresh disposable PostgreSQL cluster. This installs cluster-level roles.
func TestPanelPostgres(t *testing.T) {
	raw := os.Getenv("PANEL_FRESH_CLUSTER_URL")
	if raw == "" {
		t.Skip("requires disposable cluster")
	}
	ctx := context.Background()
	cfg := Config{DBURL: raw, PoolMax: 5, MasterKey: bytes.Repeat([]byte{1}, 32), Pepper: bytes.Repeat([]byte{2}, 32)}
	owner, e := openStore(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.pool.Close()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	must(owner.migrate(ctx))
	sql, e := os.ReadFile("deploy/administration.sql")
	must(e)
	_, e = owner.pool.Exec(ctx, string(sql))
	must(e)
	upgrade, err := os.ReadFile("deploy/admin-migrations/002_access.sql")
	must(err)
	for range 2 {
		_, err = owner.pool.Exec(ctx, string(upgrade))
		must(err)
	}
	u, e := url.Parse(raw)
	must(e)
	u.User = url.User("jazebeh_console")
	cfg.DBURL = u.String()
	s, e := openStore(ctx, cfg)
	must(e)
	defer s.pool.Close()
	must(s.checkPepper(ctx, nil))
	wrong := *s
	wrong.cfg.Pepper = bytes.Repeat([]byte{7}, 32)
	if wrong.checkPepper(ctx, nil) == nil {
		t.Fatal("pepper mismatch accepted")
	}
	for _, q := range []string{"DELETE FROM administration.events", "UPDATE administration.accounts SET active=true", "INSERT INTO administration.roles VALUES('x')", "SELECT digest FROM api_keys", "SELECT body FROM messages", "SELECT from_number FROM inbound_messages", "UPDATE administration.sessions SET account=gen_random_uuid()"} {
		if _, e = s.pool.Exec(ctx, q); e == nil {
			t.Fatal("excess privilege", q)
		}
	}
	panelEnv(t)
	s.cfg.CursorKey = bytes.Repeat([]byte{3}, 32)
	totpKey := bytes.Repeat([]byte{4}, 32)
	vault, e := (Config{MasterKey: totpKey}).vault()
	must(e)
	seed := []byte(randomHex(10))
	salt := []byte(randomHex(8))
	password := randomHex(24)
	id := uuid()
	_, e = owner.pool.Exec(ctx, `INSERT INTO administration.accounts VALUES($1,'tester','989123456789',$2,$3,$4,true,false)`, id, salt, console.Password(password, salt), vault.Seal(nil, nil, seed, []byte("tester")))
	must(e)
	_, e = owner.pool.Exec(ctx, `INSERT INTO administration.factors(account) VALUES($1)`, id)
	must(e)
	_, e = owner.pool.Exec(ctx, `INSERT INTO administration.membership VALUES($1,'platform')`, id)
	must(e)
	startup := &panel{store: s}
	must(startup.validateStartup(ctx, true)) // read-only check on version 2
	t.Setenv("ADMIN_TOTP_KEY", strings.Repeat("06", 32))
	if err := startup.validateStartup(ctx, true); safeError(err) != "ADMIN_TOTP_SEED_UNREADABLE" {
		t.Fatalf("legacy preflight accepted wrong key: %v", err)
	}
	migration, err := os.ReadFile("deploy/admin-migrations/003_totp_key.sql")
	must(err)
	for range 2 {
		_, err = owner.pool.Exec(ctx, string(migration))
		must(err)
	}
	// Simulate first enrollment inside a rolled-back transaction. Only the
	// operator may initialize an empty installation through the create path.
	enrollmentTx, err := owner.pool.Begin(ctx)
	must(err)
	defer rollback(enrollmentTx)
	_, err = enrollmentTx.Exec(ctx, "UPDATE administration.accounts SET removed=true,active=false; SET LOCAL ROLE jazebeh_operator")
	must(err)
	if err := checkTOTPKey(ctx, enrollmentTx, totpKey, false, false); safeError(err) != "ADMIN_TOTP_ENROLLMENT_REQUIRED" {
		t.Fatalf("empty database accepted without enrollment: %v", err)
	}
	must(checkTOTPKey(ctx, enrollmentTx, totpKey, false, true))
	must(matchTOTPVerifier(ctx, enrollmentTx, totpVerifier(totpKey)))
	must(enrollmentTx.Rollback(ctx))
	if err := startup.validateStartup(ctx, false); safeError(err) != "ADMIN_TOTP_SEED_UNREADABLE" {
		t.Fatalf("adopted incorrect key: %v", err)
	}
	t.Setenv("ADMIN_TOTP_KEY", hex.EncodeToString(totpKey))
	_, e = owner.pool.Exec(ctx, `INSERT INTO administration.accounts(username,phone,salt,password_hash,seed)
 VALUES('disabled','989123456780',$1,$2,$3)`, salt, salt, []byte("damaged"))
	must(e)
	if err := startup.validateStartup(ctx, false); safeError(err) != "ADMIN_TOTP_SEED_UNREADABLE" {
		t.Fatalf("unreadable disabled account ignored: %v", err)
	}
	_, e = owner.pool.Exec(ctx, "DELETE FROM administration.accounts WHERE username='disabled'")
	must(e)
	must(startup.validateStartup(ctx, true))
	var pins int
	must(owner.pool.QueryRow(ctx, "SELECT count(*) FROM administration.totp_key_check").Scan(&pins))
	if pins != 0 {
		t.Fatal("failed startup or read-only check persisted a verifier")
	}
	must(startup.validateStartup(ctx, false))
	must(startup.validateStartup(ctx, true))
	must(matchTOTPVerifier(ctx, s.pool, totpVerifier(totpKey)))
	for _, q := range []string{"DELETE FROM administration.totp_key_check", "UPDATE administration.totp_key_check SET verifier=verifier"} {
		if _, err := s.pool.Exec(ctx, q); err == nil {
			t.Fatal("console can replace the TOTP verifier")
		}
	}
	health := func(want int) {
		r := httptest.NewRequest("GET", "/health", nil)
		r.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		startup.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("health returned %d, want %d", w.Code, want)
		}
	}
	health(200)
	t.Setenv("ADMIN_TOTP_KEY", strings.Repeat("06", 32))
	for _, preflight := range []bool{true, false} {
		if err := startup.validateStartup(ctx, preflight); safeError(err) != "ADMIN_TOTP_KEY_MISMATCH" {
			t.Fatalf("wrong key after enrollment: %v", err)
		}
	}
	health(503)
	t.Setenv("ADMIN_TOTP_KEY", hex.EncodeToString(totpKey))
	var sms string
	p := panel{store: s, prefix: "/private/", key: cfg.Pepper, vault: vault, proxy: netip.MustParseAddr("192.0.2.1"), idle: 15 * time.Minute, lifetime: 8 * time.Hour, writes: true, hashes: make(chan struct{}, 2), send: func(_ context.Context, _, code string) bool {
		var free bool
		must(owner.pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM pg_stat_activity WHERE usename='jazebeh_console' AND xact_start IS NOT NULL)`).Scan(&free))
		if !free {
			t.Fatal("provider call holds transaction")
		}
		sms = code
		return true
	}}
	var cookie *http.Cookie
	csrf := ""
	post := func(path string, data any, want int) map[string]any {
		t.Helper()
		b, e := json.Marshal(data)
		must(e)
		r := httptest.NewRequest("POST", panelOrigin+p.prefix+"api/v1/"+path, bytes.NewReader(b))
		r.RemoteAddr = "192.0.2.1:80"
		for k, v := range map[string]string{"X-Real-IP": "203.0.113.2", "X-Forwarded-Proto": "https", "Origin": panelOrigin, "Content-Type": "application/json", "X-CSRF": csrf} {
			r.Header.Set(k, v)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s got %d expected %d: %.160s", path, w.Code, want, w.Body.String())
		}
		if list := w.Result().Cookies(); len(list) > 0 {
			cookie = list[0]
			if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != p.prefix {
				t.Fatal("cookie")
			}
		}
		var out map[string]any
		must(json.Unmarshal(w.Body.Bytes(), &out))
		if v, ok := out["csrf"].(string); ok {
			csrf = v
		}
		return out
	}
	store := captcha.NewMemoryStore(10, time.Minute)
	captcha.SetCustomStore(store)
	defer captcha.SetCustomStore(captcha.NewMemoryStore(100, time.Minute))
	start := post("auth/start", struct{}{}, 200)
	ticket := start["captcha"].(string)
	answer := ""
	for _, v := range store.Get(strings.Split(ticket, ".")[0], false) {
		answer += fmt.Sprint(v)
	}
	login := map[string]string{"Username": "tester", "Password": password, "Captcha": ticket, "Answer": answer}
	post("auth/login", login, 200)
	if len(sms) != 6 {
		t.Fatal("no SMS")
	}
	challenge, proof := cookie, csrf
	code := console.Code(seed, time.Now().Unix()/30)
	verify := map[string]string{"SMS": sms, "TOTP": code}
	_, e = owner.pool.Exec(ctx, "UPDATE administration.challenges SET expires=now()-interval '1 minute'")
	must(e)
	post("auth/verify", verify, 401)
	_, e = owner.pool.Exec(ctx, "UPDATE administration.challenges SET expires=now()+interval '2 minutes'")
	must(e)
	for i := 0; i < 5; i++ {
		post("auth/verify", map[string]string{"SMS": "invalid"}, 401)
	}
	var locked bool
	must(owner.pool.QueryRow(ctx, "SELECT locked_until>now() FROM administration.factors").Scan(&locked))
	if !locked {
		t.Fatal("missing lockout")
	}
	post("auth/verify", verify, 401)
	_, e = owner.pool.Exec(ctx, "UPDATE administration.challenges SET attempts=0;UPDATE administration.factors SET failures=0,locked_until=NULL")
	must(e)
	badVault, err := (Config{MasterKey: bytes.Repeat([]byte{9}, 32)}).vault()
	must(err)
	p.vault = badVault
	post("auth/verify", verify, 503)
	var failures int
	must(owner.pool.QueryRow(ctx, "SELECT failures FROM administration.factors").Scan(&failures))
	if failures != 0 {
		t.Fatal("configuration failure counted against administrator")
	}
	p.vault = vault
	post("auth/verify", verify, 200)
	session, token := cookie, csrf
	cookie, csrf = challenge, proof
	post("auth/verify", verify, 401)
	cookie, csrf = session, "bad"
	post("customers", struct{}{}, 403)
	csrf = token
	for path := range panelViews {
		post(path, struct{}{}, 200)
	}
	var seen time.Time
	must(owner.pool.QueryRow(ctx, "SELECT seen FROM administration.sessions").Scan(&seen))
	post("auth/start", struct{}{}, 200)
	var after time.Time
	must(owner.pool.QueryRow(ctx, "SELECT seen FROM administration.sessions").Scan(&after))
	if !seen.Equal(after) {
		t.Fatal("passive refresh extended session")
	}
	prepare := func(op string, in operationInput, ids []string) map[string]any {
		t.Helper()
		res := post("actions/"+op, map[string]any{"Data": in, "IDs": append([]string{}, ids...), "Prepare": true}, 200)
		return map[string]any{"Data": in, "Intent": res["intent"], "IDs": append([]string{}, ids...), "TOTP": console.Code(seed, time.Now().Unix()/30)}
	}
	sample := operationInput{Name: "Sample", Reason: "setup"}
	input := prepare("customer-create", sample, nil)
	input["Data"] = operationInput{Name: "different", Reason: "setup"}
	post("actions/customer-create", input, 403)
	input["Data"] = sample
	input["TOTP"] = code
	post("actions/customer-create", input, 403)
	perform := func(op string, in operationInput) map[string]any {
		t.Helper()
		_, e := owner.pool.Exec(ctx, "UPDATE administration.factors SET last_step=-1")
		must(e)
		in.Reason = "test operation"
		return post("actions/"+op, prepare(op, in, nil), 200)
	}
	customer := perform("customer-create", operationInput{Name: "Example"})["id"].(string)
	perform("customer-price-set", operationInput{Customer: customer, Amount: 300})
	for i := 0; i < 2; i++ {
		perform("wallet-topup", operationInput{Customer: customer, Amount: 10000, Idempotency: "test"})
	}
	key := perform("key-issue", operationInput{Customer: customer, Scopes: "messages:read"})
	perform("key-revoke", operationInput{Key: key["id"].(string)})
	sender := perform("sender-create", operationInput{Label: "Test", Number: "982142750000"})["id"].(string)
	perform("sender-assign", operationInput{Sender: sender, Customer: customer})
	provider := perform("provider-key-create", operationInput{Label: "SMS", Secret: "mock-secret"})["id"].(string)
	perform("provider-key-assign", operationInput{Key: provider, Customer: customer})
	perform("provider-key-rotate", operationInput{Key: provider, Secret: "mock-rotated"})
	perform("provider-key-reactivate", operationInput{Key: provider, Secret: "mock-secret"})
	perform("pause-admission", operationInput{})
	var balance int
	must(owner.pool.QueryRow(ctx, "SELECT balance_toman FROM customer_wallets WHERE customer_id=$1", customer).Scan(&balance))
	if balance != 10000 {
		t.Fatal(balance)
	}
	for path := range panelViews {
		post(path, map[string]string{"Filter": customer}, 200)
		empty := post(path, map[string]any{"Query": "no-such-fixture-row", "Filter": "foo", "PageSize": 1}, 200)
		if items, ok := empty["items"].([]any); !ok || len(items) != 0 || empty["next"] != "" || empty["page_size"] != float64(1) {
			t.Fatalf("%s returned an invalid empty page: %v", path, empty)
		}
	}
	// Two matching rows tie on the default sort. The other two match only one filter.
	_, e = owner.pool.Exec(ctx, `INSERT INTO senders(id, service_number, label, active) VALUES
	 ('page-a','982100000001','page fixture',true), ('page-b','982100000002','page fixture',true),
	 ('page-c','982100000003','page fixture',false), ('page-d','982100000004','other fixture',true)`)
	must(e)
	for _, desc := range []bool{false, true} {
		params := map[string]any{"Query": "page fixture", "Filter": "true", "PageSize": 1, "Desc": desc}
		want := []string{"page-a", "page-b"}
		if desc {
			want[0], want[1] = want[1], want[0]
		}
		for i, id := range want {
			page := post("senders", params, 200)
			rows := page["items"].([]any)
			if len(rows) != 1 || rows[0].(map[string]any)["id"] != id || (page["next"] == "") != (i == len(want)-1) {
				t.Fatalf("unexpected filtered senders page %d: %v", i+1, page)
			}
			params["Cursor"] = page["next"]
			if i == 0 {
				post("senders", map[string]any{"Query": "page fixture", "Filter": "false", "Desc": desc, "Cursor": page["next"]}, 400)
			}
		}
	}
	for i := 0; i < 5; i++ {
		post("providers/balance", map[string]any{"Data": operationInput{Key: uuid()}}, 503)
	}
	post("providers/balance", map[string]any{"Data": operationInput{Key: uuid()}}, 429)
	_, e = owner.pool.Exec(ctx, "DELETE FROM administration.limits")
	must(e)
	first := post("audit", map[string]bool{"Desc": true}, 200)
	var audit string
	must(owner.pool.QueryRow(ctx, "SELECT json_agg(e)::text FROM administration.events e").Scan(&audit))
	if !strings.Contains(audit, "idempotent_replay") || !strings.Contains(audit, "balance_toman") {
		t.Fatal("financial audit incomplete")
	}
	next := first["next"].(string)
	if next == "" {
		t.Fatal("missing audit cursor")
	}
	post("audit", map[string]any{"Desc": true, "Cursor": next}, 200)
	post("audit", map[string]string{"Cursor": next + "x"}, 400)
	for _, invalid := range []int{0, -1, 101} {
		post("audit", map[string]int{"PageSize": invalid}, 400)
	}
	firstPage := post("audit", map[string]any{"PageSize": 1, "Sort": "id"}, 200)
	secondPage := post("audit", map[string]any{"PageSize": 1, "Sort": "id", "Cursor": firstPage["next"]}, 200)
	for _, page := range []map[string]any{firstPage, secondPage} {
		if len(page["items"].([]any)) != 1 || page["page_size"] != float64(1) || page["sort"] != "id" {
			t.Fatal("incorrect audit page", page)
		}
	}
	if firstPage["items"].([]any)[0].(map[string]any)["id"] == secondPage["items"].([]any)[0].(map[string]any)["id"] {
		t.Fatal("audit continuation repeated the first row")
	}
	for _, secret := range []string{password, key["api_key"].(string), "mock-secret", token, cookie.Value} {
		if strings.Contains(audit, secret) {
			t.Fatal("audit leaked secret")
		}
	}
	_, e = owner.pool.Exec(ctx, "UPDATE administration.factors SET last_step=-1")
	must(e)
	input = prepare("customer-create", sample, nil)
	input["TOTP"] = console.Code(seed, time.Now().Unix()/30)
	_, e = owner.pool.Exec(ctx, `UPDATE administration.factors SET last_step=-1;
 REVOKE INSERT ON administration.events FROM jazebeh_console`)
	must(e)
	post("actions/customer-create", input, 503)
	var count int
	must(owner.pool.QueryRow(ctx, "SELECT count(*) FROM customers").Scan(&count))
	if count != 1 {
		t.Fatal("mutation survived failed audit")
	}
	_, e = owner.pool.Exec(ctx, `GRANT INSERT ON administration.events TO jazebeh_console;
 UPDATE administration.sessions SET seen=now()-interval '20 minutes'`)
	must(e)
	post("sessions", struct{}{}, 401)
	_, e = owner.pool.Exec(ctx, "UPDATE administration.sessions SET seen=now(); UPDATE administration.accounts SET active=false")
	must(e)
	post("sessions", struct{}{}, 401)
	_, e = owner.pool.Exec(ctx, "UPDATE administration.accounts SET active=true")
	must(e)
	_, e = owner.pool.Exec(ctx, "DELETE FROM administration.limits; UPDATE administration.factors SET last_step=-1")
	must(e)
	post("actions/customer-disable", map[string]any{"IDs": []string{customer, strings.ToUpper(customer)}, "Prepare": true, "Data": sample}, 400)
	batch := prepare("customer-disable", operationInput{Reason: "Testing"}, []string{customer, uuid()})
	result := post("actions/customer-disable", batch, 207)
	if result["failed"] != float64(1) {
		t.Fatal(result)
	}
	post("actions/customer-disable", batch, 403)
	_, e = owner.pool.Exec(ctx, "UPDATE administration.factors SET last_step=-1")
	must(e)
	post("actions/customer-disable", prepare("customer-disable", operationInput{Reason: "Testing"}, []string{uuid()}), 422)
	_, e = owner.pool.Exec(ctx, "UPDATE administration.membership SET role='credentials'")
	must(e)
	for scope := range scopes {
		want := 403
		if scope == "senders:read" {
			want = 200
		}
		post("actions/key-issue", map[string]any{"Prepare": true, "Data": operationInput{Customer: customer, Scopes: scope, Reason: "Testing"}}, want)
	}
	for role, allowed := range map[string]string{
		"support":     "customers messages inbound",
		"operations":  "customers senders messages inbound operations providers",
		"auditor":     "audit operations",
		"finance":     "customers pricing wallets",
		"credentials": "customers keys providers",
	} {
		_, e = owner.pool.Exec(ctx, "UPDATE administration.membership SET role=$1", role)
		must(e)
		_, e = owner.pool.Exec(ctx, "DELETE FROM administration.limits")
		must(e)
		for path := range panelViews {
			module, _, _ := strings.Cut(path, "/")
			want := 403
			if module == "sessions" || strings.Contains(" "+allowed+" ", " "+module+" ") {
				want = 200
			}
			post(path, struct{}{}, want)
		}
	}
	_, e = owner.pool.Exec(ctx, "DELETE FROM administration.membership")
	must(e)
	post("customers", struct{}{}, 403)
	for action := range panelActions {
		post("actions/"+action, input, 403)
	}
	post("auth/logout", struct{}{}, 200)
	cookie, csrf = session, token
	post("sessions", struct{}{}, 401)
	// Concurrent verification must yield a single winner, including across IPs.
	nonce := randomHex(32)
	_, e = owner.pool.Exec(ctx, "UPDATE administration.factors SET last_step=-1")
	must(e)
	_, e = owner.pool.Exec(ctx, `INSERT INTO administration.challenges(account,token,proof,expires,delivered) VALUES($1,$2,$3,now()+interval '2 minutes',true)`, id, digest(p.key, nonce), digest(p.key, nonce+sms))
	must(e)
	statuses := make(chan int, 2)
	for _, ip := range []string{"192.0.2.3", "192.0.2.4"} {
		go func() {
			a := panelRequest{panel: &p, ctx: ctx, id: uuid(), agent: "test", ip: ip, method: "POST", actor: "anonymous", action: "auth/verify", token: nonce, details: map[string]any{}}
			a.input.SMS = sms
			a.input.TOTP = console.Code(seed, time.Now().Unix()/30)
			_, status := a.run(true)
			statuses <- status
		}()
	}
	a, b := <-statuses, <-statuses
	if !(a == 200 && b == 401 || a == 401 && b == 200) {
		t.Fatalf("concurrent verify returned %d and %d", a, b)
	}
}
