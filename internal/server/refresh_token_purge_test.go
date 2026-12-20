//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
	"github.com/yogisaka/nexqia-api/internal/session"
)

// insertStaleRefreshToken inserts a refresh-token row with the given device and
// offsets; expiresAtSQL/issuedAtSQL are SQL expressions on now().
func insertStaleRefreshToken(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, companyID, deviceID, tokenHash, issuedAtSQL, expiresAtSQL string) {
	t.Helper()
	if _, err := pool.Exec(ctx,
		`INSERT INTO core.refresh_token (user_id, company_id, merchant_id, device_id, device_label, token_hash, issued_at, last_used_at, expires_at, created_ip)
		 VALUES ($1, $2, NULL, $3, 'Purge test', $4, `+issuedAtSQL+`, `+issuedAtSQL+`, `+expiresAtSQL+`, '127.0.0.1')`,
		userID, companyID, deviceID, tokenHash); err != nil {
		t.Fatalf("insert stale refresh token %s: %v", deviceID, err)
	}
}

// deviceRows counts refresh-token rows for a device (any status).
func deviceRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, deviceID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM core.refresh_token WHERE user_id = $1 AND device_id = $2", userID, deviceID).Scan(&n); err != nil {
		t.Fatalf("count rows for %s: %v", deviceID, err)
	}
	return n
}

// deviceSeenNow reports core.user_device_seen for the user/device.
func deviceSeenNow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, deviceID string) bool {
	t.Helper()
	var seen bool
	if err := pool.QueryRow(ctx, "SELECT core.user_device_seen($1, $2)", userID, deviceID).Scan(&seen); err != nil {
		t.Fatalf("user_device_seen(%s): %v", deviceID, err)
	}
	return seen
}

// loginOnDevice logs the seeded owner in from deviceID via the real login
// endpoint (raises max_concurrent_sessions first — pattern
// loginAccountSecondDevice) so an ACTIVE refresh-token row exists on the device.
func loginOnDevice(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, companyID, username, deviceID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, "UPDATE core.company SET max_concurrent_sessions = 10 WHERE id = $1", companyID); err != nil {
		t.Fatalf("raise max_concurrent_sessions: %v", err)
	}
	body, _ := json.Marshal(map[string]string{"username": username, "password": "Passw0rd123!"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Device-Id", deviceID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login on %s expected 200, got %d: %s", deviceID, rec.Code, rec.Body.String())
	}
}

// TestRefreshTokenPurge_KeepsNewestPerDevice @AC-7 — the purge deletes expired
// rows older than 7 days EXCEPT the newest row of each (user_id, device_id);
// devices keep exactly one row afterwards and last-seen survives even when the
// single row of a device is deleted.
//
// n calculation (migration 000138): dev-a 3 stale (< newest active) + dev-d 1
// stale (row -9d; the -8d row is the newest of dev-d and is kept) = 4.
// dev-c single row is the newest of its device (kept, device_seen stays true);
// dev-e expires -6d (fresh cut-off, kept); dev-a/dev-b active rows (kept).
func TestRefreshTokenPurge_KeepsNewestPerDevice(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, _ := seedAccountOwner(t, ctx, pool, router, "purge.owner", "081234650001")
	loginOnDevice(t, ctx, pool, router, companyID, "purge.owner", "dev-a")
	loginOnDevice(t, ctx, pool, router, companyID, "purge.owner", "dev-b")

	// dev-a: 3 stale rows behind the active one (deleted = 3).
	for i := 1; i <= 3; i++ {
		insertStaleRefreshToken(t, ctx, pool, userID, companyID, "dev-a",
			"purge-a-"+string(rune('0'+i)), "now() - interval '9 days'", "now() - interval '8 days'")
	}
	// dev-c: single row, 30 days old — newest of its device, never deleted.
	insertStaleRefreshToken(t, ctx, pool, userID, companyID, "dev-c",
		"purge-c-1", "now() - interval '31 days'", "now() - interval '30 days'")
	// dev-d: -9d (deleted) and -8d (newest of the device, kept).
	insertStaleRefreshToken(t, ctx, pool, userID, companyID, "dev-d",
		"purge-d-1", "now() - interval '9 days'", "now() - interval '8 days'")
	insertStaleRefreshToken(t, ctx, pool, userID, companyID, "dev-d",
		"purge-d-2", "now() - interval '8 days'", "now() - interval '7 days'")
	// dev-e: expired only 6 days ago — inside the 7-day cut-off, kept.
	insertStaleRefreshToken(t, ctx, pool, userID, companyID, "dev-e",
		"purge-e-1", "now() - interval '7 days'", "now() - interval '6 days'")

	n, err := session.PurgeExpiredRefreshTokens(ctx, pool)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n != 4 {
		t.Fatalf("expected 4 purged rows (3 dev-a + 1 dev-d), got %d", n)
	}
	if got := deviceRows(t, ctx, pool, userID, "dev-a"); got != 1 {
		t.Fatalf("dev-a: expected 1 active row, got %d", got)
	}
	if got := deviceRows(t, ctx, pool, userID, "dev-c"); got != 1 {
		t.Fatalf("dev-c: expected 1 newest row kept, got %d", got)
	}
	if got := deviceRows(t, ctx, pool, userID, "dev-d"); got != 1 {
		t.Fatalf("dev-d: expected 1 newest row kept, got %d", got)
	}
	if got := deviceRows(t, ctx, pool, userID, "dev-e"); got != 1 {
		t.Fatalf("dev-e: expected 1 row inside cut-off, got %d", got)
	}
	if got := deviceRows(t, ctx, pool, userID, "dev-b"); got != 1 {
		t.Fatalf("dev-b: expected 1 active row, got %d", got)
	}
	if !deviceSeenNow(t, ctx, pool, userID, "dev-c") {
		t.Fatal("dev-c: user_device_seen must survive purge of the device's only row")
	}
}

// TestRefreshTokenPurge_MultipleBatches @AC-7 — 10001 stale rows + 1 active row
// on the same device: the batched sweep deletes all 10001 (10000 + 1) and keeps
// only the active row. n from contract: generate_series rows are all expired
// and older than the active row → 10001.
func TestRefreshTokenPurge_MultipleBatches(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	companyID, _, userID, _, _ := seedAccountOwner(t, ctx, pool, newTestRouter(t, ctx, pool), "purge.bulk", "081234650002")

	if _, err := pool.Exec(ctx,
		`INSERT INTO core.refresh_token (user_id, company_id, merchant_id, device_id, device_label, token_hash, issued_at, last_used_at, expires_at, created_ip)
		 SELECT $1, $2, NULL, 'dev-bulk', 'Purge bulk', 'purge-bulk-' || g, now() - interval '40 days', now() - interval '40 days', now() - interval '20 days', '127.0.0.1'
		 FROM generate_series(1, 10001) g`, userID, companyID); err != nil {
		t.Fatalf("bulk insert: %v", err)
	}
	insertStaleRefreshToken(t, ctx, pool, userID, companyID, "dev-bulk",
		"purge-bulk-active", "now()", "now() + interval '30 days'")

	n, err := session.PurgeExpiredRefreshTokens(ctx, pool)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n != 10001 {
		t.Fatalf("expected 10001 purged rows, got %d", n)
	}
	if got := deviceRows(t, ctx, pool, userID, "dev-bulk"); got != 1 {
		t.Fatalf("dev-bulk: expected 1 active row, got %d", got)
	}
}

// TestRefreshTokenPurge_RunnableAsAppRuntime — the SECURITY DEFINER function is
// executable by app_runtime without any tenant GUC set.
func TestRefreshTokenPurge_RunnableAsAppRuntime(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	tx := beginAsRuntime(t, ctx, pool)
	var n int
	if err := tx.QueryRow(ctx, "SELECT core.purge_expired_refresh_tokens($1)", 1).Scan(&n); err != nil {
		t.Fatalf("purge as app_runtime: %v", err)
	}
	if n < 0 {
		t.Fatalf("purge returned negative count %d", n)
	}
	_ = tx.Rollback(ctx)
}
