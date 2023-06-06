package main

import (
	"bytes"
	"crypto/hmac"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dchest/captcha"
	"github.com/jackc/pgx/v5"
	"jazebeh/gateway/internal/console"
)

func (a *panelRequest) rotate() string {
	a.cookie = randomHex(32)
	return a.mac("csrf:" + a.cookie)
}
func (a *panelRequest) dispatch() (any, int) {
	switch a.action {
	case "auth/start":
		if a.session(false) {
			return a.profile(), 200
		}
		if !a.limit("captcha:"+a.ip, 15, 60) {
			return nil, 429
		}
		id := captcha.New()
		var image, audio bytes.Buffer
		if captcha.WriteImage(&image, id, 240, 80) != nil || captcha.WriteAudio(&audio, id, "en") != nil {
			return nil, 503
		}
		ticket := id + "." + strconv.FormatInt(time.Now().Unix()+120, 10)
		csrf := a.rotate()
		return map[string]any{"csrf": csrf, "captcha": ticket + "." + a.mac(ticket+a.cookie), "image": base64.StdEncoding.EncodeToString(image.Bytes()), "audio": base64.StdEncoding.EncodeToString(audio.Bytes())}, 200
	case "auth/login":
		return a.login()
	case "auth/verify":
		return a.verify()
	}
	if !a.session(true) {
		return nil, 401
	}
	if a.action == "auth/logout" {
		if _, e := a.tx.Exec(a.ctx, "DELETE FROM administration.sessions WHERE token=$1", digest(a.key, a.token)); e != nil {
			return nil, 503
		}
		a.rotate()
		return map[string]bool{"ok": true}, 200
	}
	return a.business()
}
func (a *panelRequest) profile() any {
	actions := map[string]string{}
	if a.writes {
		for op, perm := range panelActions {
			if !a.can(perm) {
				continue
			}
			module, _, _ := strings.Cut(perm, ".")
			if module == "configuration" {
				module = "operations"
			}
			actions[op] = module
		}
	}
	if a.can("providers.read") {
		actions["providers/balance"] = "providers"
	}
	allowed := []string{}
	for scope := range scopes {
		if a.can("keys.grant." + scope) {
			allowed = append(allowed, scope)
		}
	}
	slices.Sort(allowed)
	return map[string]any{"scopes": allowed, "remaining": a.remaining, "idle": int(a.idle.Seconds()), "actions": actions, "username": a.user, "csrf": a.mac("csrf:" + a.token), "permissions": a.permissions, "writes": a.writes}
}
func (a *panelRequest) session(touch bool) bool {
	if len(a.token) != 64 {
		return false
	}
	hash := digest(a.key, a.token)
	// Lifecycle commands, login verification and mutations all lock factors first.
	if strings.HasPrefix(a.action, "actions/") {
		if err := a.tx.QueryRow(a.ctx, `SELECT f.account::text FROM administration.factors f JOIN administration.sessions s USING(account)
  WHERE s.token=$1 FOR UPDATE OF f`, hash).Scan(&a.account); err != nil {
			return false
		}
	}
	e := a.tx.QueryRow(a.ctx, `SELECT u.id::text,u.username,
 ARRAY(SELECT DISTINCT permission FROM administration.membership m JOIN administration.grants g USING(role) WHERE m.account=u.id),
 greatest(1,floor(least($3-extract(epoch FROM now()-s.seen)::float8,$4-extract(epoch FROM now()-s.created)::float8)))::int
 FROM administration.sessions s JOIN administration.accounts u ON s.account=u.id
 WHERE u.active AND s.token=$1 AND s.agent=$2 AND s.seen>now()-make_interval(secs=>$3)
 AND s.created>now()-make_interval(secs=>$4)`, hash, []byte(a.agent), a.idle.Seconds(), a.lifetime.Seconds()).Scan(&a.account, &a.user, &a.permissions, &a.remaining)
	if e != nil {
		return false
	}
	if touch {
		tag, e := a.tx.Exec(a.ctx, "UPDATE administration.sessions SET seen=greatest(seen,now()) WHERE token=$1", hash)
		if e != nil || tag.RowsAffected() != 1 {
			return false
		}
	}
	a.actor = a.account
	return true
}
func (a *panelRequest) failFactor() (any, int) {
	var locked bool
	e := a.tx.QueryRow(a.ctx, `UPDATE administration.factors SET failures=failures+1,
 locked_until=CASE WHEN (failures+1)%5=0 THEN now()+make_interval(mins=>least(120,15*(failures/5+1))) ELSE locked_until END
 WHERE account=$1 RETURNING coalesce(locked_until>now(),false)`, a.account).Scan(&locked)
	if e != nil {
		return nil, 503
	}
	if locked {
		a.details["locked"] = true
	}
	return nil, 401
}
func (a *panelRequest) login() (any, int) {
	in := a.input
	if !a.limit("login:"+a.ip, 10, 60) {
		return nil, 429
	}
	parts := strings.Split(in.Captcha, ".")
	if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(a.mac(parts[0]+"."+parts[1]+a.token))) {
		return nil, 401
	}
	expires, e := strconv.ParseInt(parts[1], 10, 64)
	if e != nil || expires <= time.Now().Unix() || !captcha.VerifyString(parts[0], in.Answer) || !accountName.MatchString(in.Username) || len(in.Password) > 512 {
		return nil, 401
	}
	a.target = a.mac("username:" + in.Username)
	if !a.limit("name:"+in.Username, 12, 900) {
		return nil, 429
	}
	select {
	case a.hashes <- struct{}{}:
	default:
		return nil, 429
	}
	var phone string
	var salt, hash []byte
	e = a.tx.QueryRow(a.ctx, "SELECT id::text,salt,password_hash FROM administration.accounts WHERE username=$1 AND active", in.Username).Scan(&a.account, &salt, &hash)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		<-a.hashes
		return nil, 503
	}
	if a.account == "" {
		salt = make([]byte, 16)
	}
	if e = a.checkpoint("password_pending"); e != nil {
		<-a.hashes
		return nil, 503
	}
	computed := console.Password(in.Password, salt)
	<-a.hashes
	if a.resume() != nil {
		return nil, 503
	}
	if a.account == "" {
		return nil, 401
	}
	a.actor = a.account
	var allowed bool
	e = a.tx.QueryRow(a.ctx, `SELECT coalesce(locked_until<=clock_timestamp(),true) FROM administration.factors WHERE account=$1 FOR UPDATE`, a.account).Scan(&allowed)
	if e != nil {
		return nil, 503
	}
	if !allowed {
		return "AUTHENTICATION_FAILED", 401
	}
	// The operator may have reset this password during hashing.
	e = a.tx.QueryRow(a.ctx, "SELECT phone FROM administration.accounts WHERE id=$1 AND active AND password_hash=$2 AND salt=$3", a.account, hash, salt).Scan(&phone)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, 401
	}
	if e != nil {
		return nil, 503
	}
	if !hmac.Equal(hash, computed) {
		return a.failFactor()
	}
	tag, e := a.tx.Exec(a.ctx, `UPDATE administration.factors SET last_sms=now() WHERE account=$1 AND (last_sms IS NULL OR last_sms<=now()-interval '60 seconds')`, a.account)
	if e != nil {
		return nil, 503
	}
	if tag.RowsAffected() != 1 || !a.limit("sms:"+a.account, 5, 3600) || !a.limit("sms:ip:"+a.ip, 15, 3600) || !a.limit("sms:all", 100, 3600) {
		return nil, 429
	}
	digits := captcha.RandomDigits(6)
	for i := range digits {
		digits[i] += '0'
	}
	code := string(digits)
	csrf := a.rotate()
	if _, e = a.tx.Exec(a.ctx, `DELETE FROM administration.challenges WHERE account=$1`, a.account); e != nil {
		return nil, 503
	}
	token := digest(a.key, a.cookie)
	_, e = a.tx.Exec(a.ctx, `INSERT INTO administration.challenges(account,token,proof,expires) VALUES($1,$2,$3,clock_timestamp()+interval '2 minutes')`, a.account, token, digest(a.key, a.cookie+code))
	if e != nil || a.checkpoint("sms_reserved") != nil {
		return nil, 503
	}
	delivered := a.send(a.ctx, phone, code)
	if a.resume() != nil {
		return nil, 503
	}
	if !delivered {
		if _, e = a.tx.Exec(a.ctx, "DELETE FROM administration.challenges WHERE token=$1", token); e != nil {
			return nil, 503
		}
		return "SMS_UNAVAILABLE", 409
	}
	// Do not recreate a superseded, expired or operator-revoked challenge.
	tag, e = a.tx.Exec(a.ctx, "UPDATE administration.challenges SET delivered=true WHERE token=$1 AND expires>clock_timestamp()", token)
	if e != nil {
		return nil, 503
	}
	if tag.RowsAffected() != 1 {
		return "CHALLENGE_EXPIRED", 409
	}
	return map[string]string{"csrf": csrf}, 200
}
func (a *panelRequest) verify() (any, int) {
	var proof []byte
	if err := a.tx.QueryRow(a.ctx, `SELECT f.account::text FROM administration.factors f JOIN administration.challenges c USING(account)
 WHERE c.token=$1 AND c.delivered FOR UPDATE OF f`, digest(a.key, a.token)).Scan(&a.account); err != nil {
		return nil, 401
	}
	e := a.tx.QueryRow(a.ctx, `UPDATE administration.challenges SET attempts=attempts+1 WHERE token=$1 AND delivered AND attempts<5 AND expires>clock_timestamp() RETURNING account::text,proof`, digest(a.key, a.token)).Scan(&a.account, &proof)
	if e != nil {
		return nil, 401
	}
	a.actor = a.account
	if !hmac.Equal(proof, digest(a.key, a.token+a.input.SMS)) {
		return a.failFactor()
	}
	if ok, err := a.totp(); err != nil {
		return nil, 503
	} else if !ok {
		return a.failFactor()
	}
	if _, e = a.tx.Exec(a.ctx, "DELETE FROM administration.challenges WHERE account=$1", a.account); e != nil {
		return nil, 503
	}
	a.details["verification"] = "password+captcha+sms+totp"
	a.rotate()
	a.token = a.cookie
	if _, e = a.tx.Exec(a.ctx, `INSERT INTO administration.sessions(token,account,agent,ip) VALUES($1,$2,$3,$4)`, digest(a.key, a.token), a.account, []byte(a.agent), a.ip); e != nil {
		return nil, 503
	}
	if !a.session(true) {
		return nil, 503
	}
	return a.profile(), 200
}
func (a *panelRequest) totp() (bool, error) {
	var last int64
	var sealed []byte
	var name string
	e := a.tx.QueryRow(a.ctx, `SELECT f.last_step,u.seed,u.username FROM administration.factors f JOIN administration.accounts u ON f.account=u.id
 WHERE f.account=$1 AND u.active AND (locked_until IS NULL OR locked_until<=now()) FOR UPDATE OF f`, a.account).Scan(&last, &sealed, &name)
	if errors.Is(e, pgx.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	seed, e := a.vault.Open(nil, nil, sealed, []byte(name))
	if e != nil {
		return false, e
	}
	step, ok := console.Verify(seed, a.input.TOTP, time.Now().Unix()/30, last)
	if !ok {
		return false, nil
	}
	_, e = a.tx.Exec(a.ctx, "UPDATE administration.factors SET last_step=$2,failures=0,locked_until=NULL WHERE account=$1", a.account, step)
	return e == nil, e
}
func (a *panelRequest) can(permission string) bool {
	return permission != "" && slices.Contains(a.permissions, permission)
}
