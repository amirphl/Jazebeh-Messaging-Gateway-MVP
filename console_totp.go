package main

import (
	"context"
	"crypto/hmac"
	"errors"

	"github.com/jackc/pgx/v5"
)

func totpVerifier(key []byte) []byte {
	return digest(key, "jazebeh/admin-totp/v1")
}

func matchTOTPVerifier(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, expected []byte) error {
	var stored []byte
	if err := db.QueryRow(ctx, "SELECT verifier FROM administration.totp_key_check WHERE singleton").Scan(&stored); err != nil {
		return err
	}
	if !hmac.Equal(stored, expected) {
		return problem(500, "ADMIN_TOTP_KEY_MISMATCH", "")
	}
	return nil
}

// Validate every recoverable account before adopting a key on a legacy database.
// Disabled accounts can be reactivated. Removed accounts cannot.
func verifyExistingSeeds(ctx context.Context, tx pgx.Tx, key []byte) (bool, error) {
	vault, err := (Config{MasterKey: key}).vault()
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, "SELECT username,seed FROM administration.accounts WHERE NOT removed")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var username string
		var sealed []byte
		if err := rows.Scan(&username, &sealed); err != nil {
			return false, err
		}
		seed, err := vault.Open(nil, nil, sealed, []byte(username))
		if err != nil || len(seed) != 20 {
			return false, problem(500, "ADMIN_TOTP_SEED_UNREADABLE", "")
		}
		clear(seed)
		found = true
	}
	return found, rows.Err()
}

// Serialize the initial key choice with enrollment. A first account and its
// verifier must commit together. Preflight also supports pre-003 databases.
func checkTOTPKey(ctx context.Context, tx pgx.Tx, key []byte, preflight, creating bool) error {
	if !preflight {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(861927124)"); err != nil {
			return err
		}
	}
	var migrated bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass('administration.totp_key_check') IS NOT NULL").Scan(&migrated); err != nil {
		return err
	}
	if !migrated && !preflight {
		return problem(500, "ADMIN_TOTP_MIGRATION_REQUIRED", "")
	}
	expected := totpVerifier(key)
	if migrated {
		err := matchTOTPVerifier(ctx, tx, expected)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	found, err := verifyExistingSeeds(ctx, tx, key)
	if err != nil {
		return err
	}
	if !found && !creating {
		return problem(500, "ADMIN_TOTP_ENROLLMENT_REQUIRED", "")
	}
	if preflight {
		return nil
	}
	_, err = tx.Exec(ctx, "INSERT INTO administration.totp_key_check(verifier) VALUES($1)", expected)
	return err
}
