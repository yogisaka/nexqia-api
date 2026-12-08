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

// migration129Pool starts a fresh Postgres container migrated all the way up
// (including 000129) — same container image and migrate setup as
// migration128Pool (migration128_db_test.go) but self-contained.
func migration129Pool(t *testing.T, ctx context.Context) (*pgxpool.Pool, *migrate.Migrate) {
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

// repackConstraintExists reports whether chk_repack_locations is present on
// inventory.repack in the current schema.
func repackConstraintExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_constraint
			WHERE conrelid = 'inventory.repack'::regclass
			  AND conname = 'chk_repack_locations'
		)`).Scan(&exists); err != nil {
		t.Fatalf("check chk_repack_locations: %v", err)
	}
	return exists
}

// TestMigration129RelaxRepackLocations — migration 000129 drops
// inventory.repack.chk_repack_locations (keputusan user 2026-12-08: repack
// same-location diizinkan, API-mengikuti-mockup): a repack row with
// out_location_id = in_location_id is accepted after UP, the constraint is
// gone from the catalog, and the DOWN re-adds the exact same constraint
// (which then rejects same-location again). Idempoten up-down-up.
func TestMigration129RelaxRepackLocations(t *testing.T) {
	ctx := context.Background()
	pool, m := migration129Pool(t, ctx)

	var companyID, merchantID, locationID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.company (code, name) VALUES ('C-129','Co 129') RETURNING id::text",
	).Scan(&companyID); err != nil {
		t.Fatalf("insert company: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.merchant (company_id, code, name) VALUES ($1,'M-129','Mer 129') RETURNING id::text",
		companyID,
	).Scan(&merchantID); err != nil {
		t.Fatalf("insert merchant: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','GUD-129','Gudang 129', ARRAY['warehouse']::text[]) RETURNING id::text`,
		companyID, merchantID,
	).Scan(&locationID); err != nil {
		t.Fatalf("insert location: %v", err)
	}

	// UP: constraint absent and same-location repack accepted.
	if repackConstraintExists(t, ctx, pool) {
		t.Fatalf("chk_repack_locations masih ada setelah UP 000129, want hilang")
	}
	var repackID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.repack (company_id, merchant_id, out_location_id, in_location_id)
		VALUES ($1,$2,$3,$3) RETURNING id::text`,
		companyID, merchantID, locationID,
	).Scan(&repackID); err != nil {
		t.Fatalf("insert same-location repack after UP: %v", err)
	}

	// DOWN: constraint re-added exactly; same-location rejected again.
	// The witness row must be removed first — the re-added CHECK would
	// reject the existing same-location row (data is legitimately dropped
	// on down, same as the migration128 test).
	if _, err := pool.Exec(ctx, "DELETE FROM inventory.repack WHERE id = $1", repackID); err != nil {
		t.Fatalf("delete witness repack before DOWN: %v", err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("migrate down one step: %v", err)
	}
	if !repackConstraintExists(t, ctx, pool) {
		t.Fatalf("chk_repack_locations hilang setelah DOWN, want re-add")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.repack (company_id, merchant_id, out_location_id, in_location_id)
		VALUES ($1,$2,$3,$3)`,
		companyID, merchantID, locationID,
	); err == nil {
		t.Fatalf("expected same-location repack to violate chk_repack_locations after DOWN")
	}

	// UP again (idempoten up-down-up): constraint relaxed once more — a
	// fresh same-location repack is accepted again.
	if err := m.Up(); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
	if repackConstraintExists(t, ctx, pool) {
		t.Fatalf("chk_repack_locations masih ada setelah re-UP, want hilang")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.repack (company_id, merchant_id, out_location_id, in_location_id)
		VALUES ($1,$2,$3,$3)`,
		companyID, merchantID, locationID,
	); err != nil {
		t.Fatalf("insert same-location repack after re-UP: %v", err)
	}
}
