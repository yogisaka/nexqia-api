//go:build integration

package server_test

import (
	"context"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// migration123Pool starts a fresh Postgres container migrated all the way up
// (including 000123) — same container image and migrate setup as
// newTestPostgresPool.
func migration123Pool(t *testing.T, ctx context.Context) (*pgxpool.Pool, *migrate.Migrate) {
	t.Helper()
	container, err := postgres.Run(ctx, "nexqia-api-postgres-test:latest",
		postgres.WithDatabase("nexqia_test"),
		postgres.WithUsername("nexqia"),
		postgres.WithPassword("nexqia"),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("5432/tcp")),
	)
	if err != nil {
		t.Fatalf("failed to start postgres container: %v", err)
	}
	t.Cleanup(func() { container.Terminate(ctx) })

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("failed to get connection string: %v", err)
	}
	m, err := migrate.New("file://../../migrations", dsn)
	if err != nil {
		t.Fatalf("failed to init migrate: %v", err)
	}
	if err := m.Up(); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("failed to create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, m
}

// TestMigration123NoDuplicatePermission — migration 000123 must insert each
// new permission code exactly once: idempotent seed data, no duplicates.
func TestMigration123NoDuplicatePermission(t *testing.T) {
	ctx := context.Background()
	pool, _ := migration123Pool(t, ctx)

	for _, code := range []string{"inventory.consignment.settle", "inventory.barcode.manage"} {
		var n int
		if err := pool.QueryRow(ctx,
			"SELECT count(*) FROM core.permission WHERE code = $1", code).Scan(&n); err != nil {
			t.Fatalf("count permission %s: %v", code, err)
		}
		if n != 1 {
			t.Fatalf("expected exactly 1 row for permission %s, got %d", code, n)
		}
	}
}

// TestMigration124AmountGenerated — migration 000124 creates
// inventory.consignment_settlement(_line); `amount` is a GENERATED ALWAYS
// STORED column (repo first), so an INSERT writing only qty + unit_price must
// succeed and persist amount = qty * unit_price.
func TestMigration124AmountGenerated(t *testing.T) {
	ctx := context.Background()
	pool, _ := migration123Pool(t, ctx)

	// Minimal tenant + supplier + item seed (expected amount computed from the
	// contract: qty 2.500 × unit_price 1500.75 = 3751.875 → numeric(18,2) rounds to 3751.88).
	var companyID, merchantID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.company (code, name) VALUES ('C-124','Co 124') RETURNING id::text",
	).Scan(&companyID); err != nil {
		t.Fatalf("insert company: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.merchant (company_id, code, name) VALUES ($1,'M-124','Mer 124') RETURNING id::text",
		companyID,
	).Scan(&merchantID); err != nil {
		t.Fatalf("insert merchant: %v", err)
	}
	var supplierID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.supplier (company_id, merchant_id, code, name) VALUES ($1,$2,'SUP-124','Supplier 124') RETURNING id::text",
		companyID, merchantID,
	).Scan(&supplierID); err != nil {
		t.Fatalf("insert supplier: %v", err)
	}
	var itemID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class)
		SELECT $1,'ITM-124','Obat Uji 124','drug','generic', u.id,'93100124','keras'
		FROM inventory.unit u WHERE u.code = 'tablet' RETURNING id::text`,
		companyID,
	).Scan(&itemID); err != nil {
		t.Fatalf("insert item: %v", err)
	}

	var headerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.consignment_settlement
			(company_id, merchant_id, supplier_id, settlement_no, period_start, period_end)
		VALUES ($1,$2,$3,'ST-20261207-0001','2026-12-01','2026-12-07')
		RETURNING id::text`,
		companyID, merchantID, supplierID,
	).Scan(&headerID); err != nil {
		t.Fatalf("insert settlement header: %v", err)
	}

	var amount string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.consignment_settlement_line
			(company_id, merchant_id, settlement_id, item_id, qty, unit_price)
		VALUES ($1,$2,$3,$4, 2.500, 1500.75)
		RETURNING amount::text`,
		companyID, merchantID, headerID, itemID,
	).Scan(&amount); err != nil {
		t.Fatalf("insert settlement line without amount: %v", err)
	}
	if amount != "3751.88" { // 2.500 * 1500.75 = 3751.875 → numeric(18,2)
		t.Fatalf("expected generated amount 3751.88, got %s", amount)
	}

	// amount must reject an explicit INSERT value.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.consignment_settlement_line
			(company_id, merchant_id, settlement_id, item_id, qty, unit_price, amount)
		VALUES ($1,$2,$3,$4, 1.000, 10.00, 10.00)`,
		companyID, merchantID, headerID, itemID,
	); err == nil {
		t.Fatalf("expected INSERT with explicit amount to fail on GENERATED column")
	}
}

// TestMigration125BarcodeUnique — migration 000125 creates
// inventory.item_barcode with a sentinel COALESCE unique index: two identical
// GLOBAL barcodes (merchant_id NULL) must be rejected, and the same barcode
// under a real merchant must coexist with the global one.
func TestMigration125BarcodeUnique(t *testing.T) {
	ctx := context.Background()
	pool, _ := migration123Pool(t, ctx)

	var companyID, merchantID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.company (code, name) VALUES ('C-125','Co 125') RETURNING id::text",
	).Scan(&companyID); err != nil {
		t.Fatalf("insert company: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.merchant (company_id, code, name) VALUES ($1,'M-125','Mer 125') RETURNING id::text",
		companyID,
	).Scan(&merchantID); err != nil {
		t.Fatalf("insert merchant: %v", err)
	}
	var itemID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class)
		SELECT $1,'ITM-125','Obat Uji 125','drug','generic', u.id,'93100125','keras'
		FROM inventory.unit u WHERE u.code = 'tablet' RETURNING id::text`,
		companyID,
	).Scan(&itemID); err != nil {
		t.Fatalf("insert item: %v", err)
	}

	// First global barcode (merchant_id NULL) inserts fine.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.item_barcode (company_id, merchant_id, item_id, barcode, kind)
		VALUES ($1, NULL, $2, '01234567890125', 'gs1')`,
		companyID, itemID,
	); err != nil {
		t.Fatalf("insert first global barcode: %v", err)
	}

	// Second identical global barcode must hit the sentinel unique index.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.item_barcode (company_id, merchant_id, item_id, barcode, kind)
		VALUES ($1, NULL, $2, '01234567890125', 'gs1')`,
		companyID, itemID,
	); err == nil {
		t.Fatalf("expected duplicate global barcode to be rejected by sentinel unique index")
	}

	// Same barcode scoped to a real merchant coexists with the global one.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.item_barcode (company_id, merchant_id, item_id, barcode, kind)
		VALUES ($1, $2, $3, '01234567890125', 'gs1')`,
		companyID, merchantID, itemID,
	); err != nil {
		t.Fatalf("merchant-scoped same barcode should coexist with global: %v", err)
	}

	// Soft delete path: active=false is an UPDATE, trg_touch_row needs updated_at.
	if _, err := pool.Exec(ctx, `
		UPDATE inventory.item_barcode SET active = false
		WHERE company_id = $1 AND barcode = '01234567890125' AND merchant_id IS NULL`,
		companyID,
	); err != nil {
		t.Fatalf("soft delete (active=false) update: %v", err)
	}
}
