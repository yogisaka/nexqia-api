//go:build integration

package server_test

import (
	"context"
	"testing"
)

// TestMigration126ImportBatchTable — migration 000126: tabel jejak batch
// impor inventory.import_batch. CHECK kind/status menolak nilai di luar
// domain, UNIQUE (merchant_id, kind, batch_key) aktif, dan jalur idempotensi
// (INSERT duplikat key lalu UPDATE) menaikkan row_version via trg_touch_row.
func TestMigration126ImportBatchTable(t *testing.T) {
	ctx := context.Background()
	pool, _ := migration123Pool(t, ctx)

	// Seed tenant minimal + user pembuat.
	var companyID, merchantID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.company (code, name) VALUES ('C-126','Co 126') RETURNING id::text",
	).Scan(&companyID); err != nil {
		t.Fatalf("insert company: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.merchant (company_id, code, name) VALUES ($1,'M-126','Mer 126') RETURNING id::text",
		companyID,
	).Scan(&merchantID); err != nil {
		t.Fatalf("insert merchant: %v", err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.app_user (company_id, username, password_hash, is_active)
		VALUES ($1,'u126','x',true) RETURNING id::text`,
		companyID,
	).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	// (a) kind di luar domain ditolak CHECK.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.import_batch
			(company_id, merchant_id, kind, batch_key, file_name, total_rows, created_by)
		VALUES ($1,$2,'bogus','k1','f.csv',1,$3)`,
		companyID, merchantID, userID); err == nil {
		t.Fatalf("expected kind='bogus' to be rejected by CHECK")
	}

	// (b) status di luar domain ditolak CHECK.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.import_batch
			(company_id, merchant_id, kind, batch_key, file_name, total_rows, status, created_by)
		VALUES ($1,$2,'opening_balance','k2','f.csv',1,'bogus',$3)`,
		companyID, merchantID, userID); err == nil {
		t.Fatalf("expected status='bogus' to be rejected by CHECK")
	}

	// (c) INSERT pertama lolos; default status='validated', failed_rows=0,
	// row_version=1 (kontrak: failed_rows NOT NULL DEFAULT 0,
	// status DEFAULT 'validated', row_version DEFAULT 1).
	var status string
	var failedRows, rowVersion int
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.import_batch
			(company_id, merchant_id, kind, batch_key, file_name, total_rows, created_by)
		VALUES ($1,$2,'opening_balance','batch-126','saldo.csv',10,$3)
		RETURNING status, failed_rows, row_version`,
		companyID, merchantID, userID,
	).Scan(&status, &failedRows, &rowVersion); err != nil {
		t.Fatalf("insert import_batch: %v", err)
	}
	if status != "validated" || failedRows != 0 || rowVersion != 1 {
		t.Fatalf("defaults status=%s failed_rows=%d row_version=%d, want validated/0/1", status, failedRows, rowVersion)
	}

	// (d) UNIQUE (merchant_id, kind, batch_key): duplikat ditolak.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.import_batch
			(company_id, merchant_id, kind, batch_key, file_name, total_rows, created_by)
		VALUES ($1,$2,'opening_balance','batch-126','saldo.csv',10,$3)`,
		companyID, merchantID, userID); err == nil {
		t.Fatalf("expected duplicate (merchant, kind, batch_key) to be rejected by UNIQUE")
	}

	// (e) Jalur idempotensi = UPDATE menimpa baris → trg_touch_row
	// menaikkan row_version dan memperbarui updated_at.
	var rowVersion2 int
	if err := pool.QueryRow(ctx, `
		UPDATE inventory.import_batch
		   SET total_rows = 12, failed_rows = 2, status = 'applied'
		 WHERE merchant_id = $1 AND kind = 'opening_balance' AND batch_key = 'batch-126'
		RETURNING row_version`,
		merchantID,
	).Scan(&rowVersion2); err != nil {
		t.Fatalf("update import_batch: %v", err)
	}
	if rowVersion2 != rowVersion+1 {
		t.Fatalf("row_version after UPDATE = %d, want %d (trg_touch_row bump)", rowVersion2, rowVersion+1)
	}
}

// TestMigration126NoDuplicatePermission — migration 000126 must insert each
// new permission code exactly once: idempotent seed data, no duplicates.
func TestMigration126NoDuplicatePermission(t *testing.T) {
	ctx := context.Background()
	pool, _ := migration123Pool(t, ctx)

	var n int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM core.permission WHERE code = $1", "inventory.stock.import").Scan(&n); err != nil {
		t.Fatalf("count permission inventory.stock.import: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected exactly 1 row for permission inventory.stock.import, got %d", n)
	}

	// Izin terikat ke role sistem (migrasi memakai ON CONFLICT DO NOTHING;
	// DB test ini tidak menjalankan seed, jadi assertion hanya bila role
	// sistem memang ada) + template petugas_gudang.
	var nSysRole int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM core.role
		WHERE name IN ('Admin Klinik', 'Admin RS', 'Owner') AND is_system`).Scan(&nSysRole); err != nil {
		t.Fatalf("count system roles: %v", err)
	}
	if nSysRole > 0 {
		var nRole int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM core.role_permission rp
			JOIN core.permission p ON p.id = rp.permission_id
			JOIN core.role r ON r.id = rp.role_id
			WHERE p.code = 'inventory.stock.import' AND r.is_system`).Scan(&nRole); err != nil {
			t.Fatalf("count role_permission: %v", err)
		}
		if nRole == 0 {
			t.Fatalf("expected inventory.stock.import granted to at least one system role")
		}
	}
	var nTpl int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM core.template_role_permission trp
		JOIN core.permission p ON p.id = trp.permission_id
		JOIN core.template_role tr ON tr.id = trp.template_role_id
		JOIN core.template t ON t.id = tr.template_id
		WHERE p.code = 'inventory.stock.import' AND t.code = 'petugas_gudang'`).Scan(&nTpl); err != nil {
		t.Fatalf("count template_role_permission: %v", err)
	}
	if nTpl == 0 {
		t.Fatalf("expected inventory.stock.import in petugas_gudang role template")
	}
}
