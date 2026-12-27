//go:build integration

package server_test

// TestSipnap* — Laporan SIPNAP (spec 2026-12-27-sipnap-bulanan): migrasi, agregat ringkasan, laporan khusus, pelaporan.

import (
	"context"
	"testing"
)

// @AC-6 — migrasi 000143: skema reporting, izin reporting.sipnap.view, tabel pelaporan, RLS, grant runtime.
func TestSipnapMigration_SchemaPermissionTable(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)

	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.schemata WHERE schema_name = 'reporting'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("skema reporting: err=%v count=%d", err, n)
	}

	var id string
	if err := pool.QueryRow(ctx, "SELECT id::text FROM core.permission WHERE code = 'reporting.sipnap.view'").Scan(&id); err != nil || id != "00000000-0000-0000-0004-000000000078" {
		t.Fatalf("izin reporting.sipnap.view: err=%v id=%s", err, id)
	}

	if err := pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'reporting' AND table_name = 'sipnap_submission'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("tabel reporting.sipnap_submission: err=%v count=%d", err, n)
	}

	if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_policies WHERE schemaname = 'reporting' AND policyname = 'sipnap_submission_isolation'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("policy sipnap_submission_isolation: err=%v count=%d", err, n)
	}

	if err := pool.QueryRow(ctx, "SELECT count(*) FROM core.template_role_permission tr JOIN core.permission p ON p.id = tr.permission_id WHERE p.code = 'reporting.sipnap.view'").Scan(&n); err != nil || n < 1 {
		t.Fatalf("template_role_permission reporting.sipnap.view: err=%v count=%d", err, n)
	}

	var ok bool
	if err := pool.QueryRow(ctx, "SELECT has_schema_privilege('app_runtime', 'reporting', 'USAGE')").Scan(&ok); err != nil || !ok {
		t.Fatalf("has_schema_privilege app_runtime reporting USAGE: err=%v ok=%v", err, ok)
	}
}
