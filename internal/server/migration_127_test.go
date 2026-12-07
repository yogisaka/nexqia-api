//go:build integration

package server_test

import (
	"context"
	"testing"
)

// TestMigration127ComplianceColumns — migration 000127: kolom kepatuhan gudang.
// Kolom ada (information_schema), receipt_no NOT NULL, CHECK kind/temp/idle_days
// menolak nilai di luar domain, dan validated_at boleh NULL.
func TestMigration127ComplianceColumns(t *testing.T) {
	ctx := context.Background()
	pool, _ := migration123Pool(t, ctx)

	// (a) Semua kolom baru ada; receipt_no NOT NULL, validated_at nullable.
	type colCheck struct {
		table      string
		column     string
		nullable   string
		dataTypes  []string
		defaultVal string
	}
	checks := []colCheck{
		{table: "goods_receipt", column: "receipt_no", nullable: "NO", dataTypes: []string{"text"}},
		{table: "goods_receipt_line", column: "inspection_note", nullable: "YES", dataTypes: []string{"text"}},
		{table: "fridge", column: "kind", nullable: "NO", dataTypes: []string{"text"}, defaultVal: "fridge"},
		{table: "fridge", column: "temp_min", nullable: "NO", dataTypes: []string{"numeric"}, defaultVal: "2"},
		{table: "fridge", column: "temp_max", nullable: "NO", dataTypes: []string{"numeric"}, defaultVal: "8"},
		{table: "fridge", column: "validated_at", nullable: "YES", dataTypes: []string{"date"}},
		{table: "merchant_setting", column: "idle_days", nullable: "NO", dataTypes: []string{"integer"}, defaultVal: "90"},
		{table: "merchant_setting", column: "fridge_validation_months", nullable: "NO", dataTypes: []string{"integer"}, defaultVal: "12"},
		{table: "merchant_setting", column: "opname_interval_days", nullable: "NO", dataTypes: []string{"integer"}, defaultVal: "31"},
		{table: "lot", column: "recalled_at", nullable: "YES", dataTypes: []string{"timestamp with time zone"}},
	}
	for _, ck := range checks {
		var nullable, dataType string
		var columnDefault *string
		if err := pool.QueryRow(ctx, `
			SELECT is_nullable, data_type, column_default
			FROM information_schema.columns
			WHERE table_schema = 'inventory' AND table_name = $1 AND column_name = $2`,
			ck.table, ck.column).Scan(&nullable, &dataType, &columnDefault); err != nil {
			t.Fatalf("column inventory.%s.%s missing: %v", ck.table, ck.column, err)
		}
		if nullable != ck.nullable {
			t.Fatalf("inventory.%s.%s is_nullable = %s, want %s", ck.table, ck.column, nullable, ck.nullable)
		}
		okType := false
		for _, dt := range ck.dataTypes {
			if dataType == dt {
				okType = true
			}
		}
		if !okType {
			t.Fatalf("inventory.%s.%s data_type = %q, want one of %v", ck.table, ck.column, dataType, ck.dataTypes)
		}
		if ck.defaultVal != "" {
			if columnDefault == nil {
				t.Fatalf("inventory.%s.%s has no default, want %s", ck.table, ck.column, ck.defaultVal)
			}
		}
	}

	// Seed tenant minimal.
	var companyID, merchantID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.company (code, name) VALUES ('C-127','Co 127') RETURNING id::text",
	).Scan(&companyID); err != nil {
		t.Fatalf("insert company: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.merchant (company_id, code, name) VALUES ($1,'M-127','Mer 127') RETURNING id::text",
		companyID,
	).Scan(&merchantID); err != nil {
		t.Fatalf("insert merchant: %v", err)
	}

	// (b) fridge kind='x' ditolak CHECK.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.fridge (company_id, merchant_id, name, kind)
		VALUES ($1,$2,'Lemari Uji','x')`, companyID, merchantID); err == nil {
		t.Fatalf("expected fridge kind='x' to be rejected by CHECK")
	}

	// (c) temp_min >= temp_max ditolak chk_fridge_temp_range.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.fridge (company_id, merchant_id, name, temp_min, temp_max)
		VALUES ($1,$2,'Lemari Uji',8,8)`, companyID, merchantID); err == nil {
		t.Fatalf("expected temp_min >= temp_max to be rejected by chk_fridge_temp_range")
	}

	// (d) merchant_setting idle_days=0 ditolak CHECK.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.merchant_setting
			(merchant_id, company_id, idle_days)
		VALUES ($1,$2,0)`, merchantID, companyID); err == nil {
		t.Fatalf("expected idle_days=0 to be rejected by CHECK")
	}

	// (e) fridge.validated_at boleh NULL — insert tanpa kolom itu lolos,
	// dan nilai default kind/temp tetap terisi.
	var kind string
	var tempMin, tempMax string
	var validatedAt *string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.fridge (company_id, merchant_id, name)
		VALUES ($1,$2,'Lemari Valid') RETURNING kind, temp_min::text, temp_max::text, validated_at::text`,
		companyID, merchantID,
	).Scan(&kind, &tempMin, &tempMax, &validatedAt); err != nil {
		t.Fatalf("insert fridge without validated_at: %v", err)
	}
	// numeric(4,1) → teks "2.0"/"8.0".
	if kind != "fridge" || tempMin != "2.0" || tempMax != "8.0" || validatedAt != nil {
		t.Fatalf("fridge defaults kind=%s temp=%s..%s validated_at=%v, want fridge 2..8 nil", kind, tempMin, tempMax, validatedAt)
	}
}
