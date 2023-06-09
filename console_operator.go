package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"jazebeh/gateway/internal/console"
)

var accountName = regexp.MustCompile(`^[a-z][a-z0-9._-]{2,62}$`)

func consoleKey(name string) ([]byte, error) {
	b, e := hex.DecodeString(os.Getenv(name))
	if e != nil || len(b) != 32 {
		return nil, errors.New("invalid console key")
	}
	return b, nil
}

// admin-account ACTION USER. Additional values come from protected stdin, one per line.
func provision(args []string) error {
	if len(args) != 2 || !accountName.MatchString(args[1]) || os.Getenv("ADMIN_OPERATOR_URL") == "" {
		return errors.New("invalid account arguments")
	}
	op, user := args[0], args[1]
	scanner := bufio.NewScanner(os.Stdin)
	read := func() string {
		if scanner.Scan() {
			return scanner.Text()
		}
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, e := pgx.Connect(ctx, os.Getenv("ADMIN_OPERATOR_URL"))
	if e != nil {
		return e
	}
	defer db.Close(ctx)
	tx, e := db.Begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	var actor string
	if e = tx.QueryRow(ctx, "SELECT session_user").Scan(&actor); e != nil {
		return e
	}
	var seed, salt, hash, sealed []byte
	if op == "create" || op == "password" {
		p := read()
		if !console.AcceptPassword(p, user) {
			return problem(400, "WEAK_PASSWORD", "")
		}
		salt = make([]byte, 16)
		rand.Read(salt)
		hash = console.Password(p, salt)
	}
	var id, phone string
	if op == "create" || op == "phone" {
		phone = strings.TrimPrefix(read(), "+")
		if !phoneRE.MatchString(phone) {
			return errors.New("invalid phone")
		}
	}
	if op == "create" || op == "totp" {
		key, err := consoleKey("ADMIN_TOTP_KEY")
		if err != nil {
			return err
		}
		if err := checkTOTPKey(ctx, tx, key, false, op == "create"); err != nil {
			return err
		}
		vault, err := (Config{MasterKey: key}).vault()
		if err != nil {
			return err
		}
		seed = make([]byte, 20)
		rand.Read(seed)
		sealed = vault.Seal(nil, nil, seed, []byte(user))
	}
	if op == "create" {
		e = tx.QueryRow(ctx, `INSERT INTO administration.accounts(username,phone,salt,password_hash,seed) VALUES($1,$2,$3,$4,$5) RETURNING id::text`, user, phone, salt, hash, sealed).Scan(&id)
		if e == nil {
			_, e = tx.Exec(ctx, "INSERT INTO administration.factors(account) VALUES($1)", id)
		}
		if e != nil {
			return e
		}
	}
	// Serialize lifecycle operations with login, verification and sensitive writes.
	if e = tx.QueryRow(ctx, `SELECT u.id::text FROM administration.accounts u JOIN administration.factors f ON u.id=f.account WHERE u.username=$1 AND NOT removed FOR UPDATE OF f`, user).Scan(&id); e != nil {
		return e
	}
	if e = tx.QueryRow(ctx, "SELECT id::text FROM administration.accounts WHERE id=$1 AND NOT removed FOR UPDATE", id).Scan(&id); e != nil {
		return e
	}
	target := id
	switch op {
	case "create", "revoke-sessions":
	case "phone":
		_, e = tx.Exec(ctx, "UPDATE administration.accounts SET phone=$2 WHERE id=$1", id, phone)
	case "password":
		_, e = tx.Exec(ctx, "UPDATE administration.accounts SET salt=$2,password_hash=$3 WHERE id=$1", id, salt, hash)
	case "totp":
		_, e = tx.Exec(ctx, "UPDATE administration.accounts SET seed=$2 WHERE id=$1", id, sealed)
	case "activate", "disable", "remove":
		_, e = tx.Exec(ctx, "UPDATE administration.accounts SET active=$2,removed=$3 WHERE id=$1", id, op == "activate", op == "remove")
	case "unlock":
		_, e = tx.Exec(ctx, "UPDATE administration.factors SET failures=0,locked_until=NULL WHERE account=$1", id)
	case "grant", "revoke":
		role := read()
		var valid bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM administration.roles WHERE name=$1)", role).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return problem(400, "UNKNOWN_ADMIN_ROLE", "")
		}
		target += " " + role
		query := "INSERT INTO administration.membership(account,role) VALUES($1,$2)"
		if op == "revoke" {
			query = "DELETE FROM administration.membership WHERE account=$1 AND role=$2"
		}
		tag, err := tx.Exec(ctx, query, id, role)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return problem(409, "ROLE_NOT_ASSIGNED", "")
		}
	default:
		return errors.New("unknown account action")
	}
	if e != nil {
		return e
	}
	for _, table := range []string{"sessions", "challenges"} {
		if _, e = tx.Exec(ctx, "DELETE FROM administration."+table+" WHERE account=$1", id); e != nil {
			return e
		}
	}
	if _, e = tx.Exec(ctx, `INSERT INTO administration.events(actor,action,target,request_id,method,agent,outcome) VALUES($1,$2,$3,gen_random_uuid(),'CLI','','ok')`, actor, "account."+op, target); e != nil {
		return e
	}
	if e = tx.Commit(ctx); e != nil {
		return e
	}
	if seed != nil {
		fmt.Println(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(seed))
	}
	return nil
}
