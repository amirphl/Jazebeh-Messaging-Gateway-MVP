package main

import (
	"context"
	"testing"
)

func testProviderReactivation(t *testing.T, ctx context.Context, s *Store, key, global string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	version := func(key string) string {
		t.Helper()
		var id string
		must(s.pool.QueryRow(ctx, "SELECT id::text FROM provider_versions WHERE credential_id=$1 AND retired_at IS NULL", key).Scan(&id))
		return id
	}
	run := func(store *Store, op, id, secret string) error {
		return store.credentialOperation(ctx, "provider-key-"+op, id, "", "", "", "test-operator", secret)
	}
	first := version(key)
	must(run(s, "rotate", key, "new-private-secret"))
	second := version(key)
	if second == first {
		t.Fatal("rotation did not issue a new version")
	}
	for secret, want := range map[string]string{
		"not-a-retired-secret": "PROVIDER_VERSION_NOT_FOUND",
		s.cfg.ProviderKey:      "PROVIDER_SECRET_IN_USE",
	} {
		if err := run(s, "reactivate", key, secret); safeError(err) != want || version(key) != second {
			t.Fatalf("invalid reactivation changed active key or returned wrong error: %v", err)
		}
	}
	// A corrupt retired version must leave the current one untouched.
	var sealed []byte
	must(s.pool.QueryRow(ctx, "SELECT encrypted_secret FROM provider_versions WHERE id=$1", first).Scan(&sealed))
	_, err := s.pool.Exec(ctx, "UPDATE provider_versions SET encrypted_secret='broken' WHERE id=$1", first)
	must(err)
	if err := run(s, "reactivate", key, "tenant-b-secret"); safeError(err) != "PROVIDER_VAULT_UNREADABLE" || version(key) != second {
		t.Fatal("reactivated a corrupt credential", err)
	}
	_, err = s.pool.Exec(ctx, "UPDATE provider_versions SET encrypted_secret=$1 WHERE id=$2", sealed, first)
	must(err)
	// Concurrent retries serialize on the credential. Never create a duplicate version.
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- run(s, "reactivate", key, "tenant-b-secret") }()
	}
	for range 2 {
		must(<-results)
	}
	var count int
	must(s.pool.QueryRow(ctx, "SELECT count(*) FROM provider_versions WHERE credential_id=$1", key).Scan(&count))
	if count != 2 || version(key) != first {
		t.Fatal("reactivation failed to reuse the original version")
	}
	previous, err := s.providerVersion(ctx, &Candoo{}, second)
	must(err)
	if previous.cfg.ProviderKey != "new-private-secret" {
		t.Fatal("reactivation broke a pinned historical lookup")
	}
	must(s.pool.QueryRow(ctx, "SELECT count(*) FROM admin_audit WHERE operation='provider-key-reactivate' AND object_id=$1", key+" test-operator").Scan(&count))
	if count != 2 {
		t.Fatal("missing reactivation audit events")
	}

	// Ordinary startup must not silently roll a global credential backwards.
	original := version(global)
	updated := *s
	updated.cfg.ProviderKey = "replacement-global"
	must(updated.migrate(ctx))
	current := version(global)
	if err := s.migrate(ctx); safeError(err) != "PROVIDER_REACTIVATION_REQUIRED" || version(global) != current {
		t.Fatal("stale environment reversed a rotation", err)
	}
	if err := run(&updated, "reactivate", global, s.cfg.ProviderKey); safeError(err) != "ENV_MANAGED_CREDENTIAL" {
		t.Fatal("global credential restored without matching environment", err)
	}
	must(run(s, "reactivate", global, s.cfg.ProviderKey))
	must(s.migrate(ctx))
	if version(global) != original {
		t.Fatal("global reactivation lost original version")
	}
	if err := updated.migrate(ctx); safeError(err) != "PROVIDER_REACTIVATION_REQUIRED" {
		t.Fatal("stale replica reactivated a retired credential", err)
	}
}
