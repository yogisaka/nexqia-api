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

// migration128Pool starts a fresh Postgres container migrated all the way up
// (including 000128) — same container image and migrate setup as
// migration123Pool (migration123_db_test.go) but self-contained so this file
// does not depend on another lane's WIP helper.
func migration128Pool(t *testing.T, ctx context.Context) (*pgxpool.Pool, *migrate.Migrate) {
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

// migration128SeedMove plants one tenant + item + lot + location and returns
// the ids needed to insert a stock_move row directly (owner connection
// bypasses RLS — same as the migration123/124/125 tests).
func migration128SeedMove(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (companyID, merchantID, locationID, itemID, lotID string) {
	t.Helper()
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.company (code, name) VALUES ('C-128','Co 128') RETURNING id::text",
	).Scan(&companyID); err != nil {
		t.Fatalf("insert company: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.merchant (company_id, code, name) VALUES ($1,'M-128','Mer 128') RETURNING id::text",
		companyID,
	).Scan(&merchantID); err != nil {
		t.Fatalf("insert merchant: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','GUD-128','Gudang 128', ARRAY['warehouse']::text[]) RETURNING id::text`,
		companyID, merchantID,
	).Scan(&locationID); err != nil {
		t.Fatalf("insert location: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class)
		SELECT $1,'ITM-128','Obat Uji 128','drug','generic', u.id,'93100128','keras'
		FROM inventory.unit u WHERE u.code = 'tablet' RETURNING id::text`,
		companyID,
	).Scan(&itemID); err != nil {
		t.Fatalf("insert item: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.lot (company_id, item_id, batch_no, expiry_date)
		VALUES ($1,$2,'B-128','2028-01-01') RETURNING id::text`,
		companyID, itemID,
	).Scan(&lotID); err != nil {
		t.Fatalf("insert lot: %v", err)
	}
	return companyID, merchantID, locationID, itemID, lotID
}

// TestMigration128EffectiveDate — migration 000128 adds the nullable
// inventory.stock_move.effective_date column (plan 2026-12-07-gudang-p2b-api-
// mockup-align): a status_change record may carry an explicit effective date
// while others stay NULL (the history COALESCEs to created_at); the column
// survives a down → up round trip (idempoten up-down).
func TestMigration128EffectiveDate(t *testing.T) {
	ctx := context.Background()
	pool, m := migration128Pool(t, ctx)
	_, _, locationID, itemID, lotID := migration128SeedMove(t, ctx, pool)
	var companyID, merchantID string
	if err := pool.QueryRow(ctx,
		"SELECT company_id::text, merchant_id::text FROM core.location WHERE id = $1",
		locationID,
	).Scan(&companyID, &merchantID); err != nil {
		t.Fatalf("read seed tenant: %v", err)
	}

	// UP: move with an explicit effective_date persists it; without one it
	// stays NULL.
	var got *string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.stock_move
			(company_id, merchant_id, move_date, move_type, location_id, item_id, lot_id,
			 source, status, quantity, unit_cost, effective_date)
		VALUES ($1,$2,'2026-12-01','status_change',$3,$4,$5,'purchase','available',1.000,0,'2026-12-01')
		RETURNING effective_date::text`,
		companyID, merchantID, locationID, itemID, lotID,
	).Scan(&got); err != nil {
		t.Fatalf("insert move with effective_date: %v", err)
	}
	if got == nil || *got != "2026-12-01" {
		t.Fatalf("effective_date = %v, want 2026-12-01", got)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.stock_move
			(company_id, merchant_id, move_date, move_type, location_id, item_id, lot_id,
			 source, status, quantity, unit_cost)
		VALUES ($1,$2,'2026-12-01','status_change',$3,$4,$5,'purchase','quarantine',1.000,0)
		RETURNING effective_date::text`,
		companyID, merchantID, locationID, itemID, lotID,
	).Scan(&got); err != nil {
		t.Fatalf("insert move without effective_date: %v", err)
	}
	if got != nil {
		t.Fatalf("effective_date = %v, want NULL", *got)
	}

	// DOWN: the column is gone. Two steps — 000129 (chk_repack_locations)
	// now sits on top of 000128 as the head.
	if err := m.Steps(-2); err != nil {
		t.Fatalf("migrate down two steps: %v", err)
	}
	if _, err := pool.Exec(ctx,
		"SELECT effective_date FROM inventory.stock_move LIMIT 0"); err == nil {
		t.Fatalf("expected effective_date column to be dropped by DOWN")
	}

	// UP again (idempoten up-down-up): the column is back and usable — the
	// DOWN legitimately dropped its data, so insert a fresh move.
	if err := m.Up(); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.stock_move
			(company_id, merchant_id, move_date, move_type, location_id, item_id, lot_id,
			 source, status, quantity, unit_cost, effective_date)
		VALUES ($1,$2,'2026-12-01','status_change',$3,$4,$5,'purchase','available',1.000,0,'2026-12-01')
		RETURNING effective_date::text`,
		companyID, merchantID, locationID, itemID, lotID,
	).Scan(&got); err != nil {
		t.Fatalf("insert move after re-up: %v", err)
	}
	if got == nil || *got != "2026-12-01" {
		t.Fatalf("effective_date after re-up = %v, want 2026-12-01", got)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM inventory.stock_move WHERE effective_date = '2026-12-01'`,
	).Scan(&n); err != nil {
		t.Fatalf("count moves after re-up: %v", err)
	}
	if n != 1 {
		t.Fatalf("moves with effective_date after re-up = %d, want 1", n)
	}
}
