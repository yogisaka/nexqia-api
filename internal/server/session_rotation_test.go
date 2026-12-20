//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// refreshCookieWith posts /auth/refresh with the given cookie.
func refreshCookieWith(router *gin.Engine, companyID string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	req.Header.Set("X-Company-ID", companyID)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// backdateRefreshTokens runs an UPDATE on the user's active refresh-token rows;
// setExpr is a SQL expression owned by the test (e.g. "last_used_at = now() - interval '25 hours'").
func backdateRefreshTokens(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, setExpr string) {
	t.Helper()
	if _, err := pool.Exec(ctx, "UPDATE core.refresh_token SET "+setExpr+" WHERE user_id = $1 AND revoked_at IS NULL", userID); err != nil {
		t.Fatalf("backdate refresh tokens (%s): %v", setExpr, err)
	}
}

// activeRefreshTokenCount counts the user's unrevoked rows.
func activeRefreshTokenCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM core.refresh_token WHERE user_id = $1 AND revoked_at IS NULL", userID).Scan(&n); err != nil {
		t.Fatalf("count active refresh tokens: %v", err)
	}
	return n
}

// activeSessionExpiry reads expires_at of the user's single active row.
func activeSessionExpiry(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string) time.Time {
	t.Helper()
	var at time.Time
	if err := pool.QueryRow(ctx, "SELECT expires_at FROM core.refresh_token WHERE user_id = $1 AND revoked_at IS NULL", userID).Scan(&at); err != nil {
		t.Fatalf("read expires_at: %v", err)
	}
	return at
}

// assertSessionExpired401 checks the unified 401 body for the session paths.
const sessionExpiredBody = `{"error":"session expired or revoked, please log in again"}`

// sessionExpiredMessage is the "error" field inside sessionExpiredBody.
const sessionExpiredMessage = "session expired or revoked, please log in again"

func assertSessionExpired401(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode 401 body: %v", err)
	}
	if got.Error != sessionExpiredMessage {
		t.Fatalf("401 error body = %q, want %q", got.Error, sessionExpiredMessage)
	}
}

// TestTenantRefresh_ConcurrentSameCookieOneWinner — two concurrent refreshes with
// the same cookie: FOR UPDATE serializes them, exactly one rotation wins, the
// loser's reuse detection revokes the whole device chain (@AC-1).
func TestTenantRefresh_ConcurrentSameCookieOneWinner(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, cookie := seedAccountOwner(t, ctx, pool, router, "rot.concurrent", "081234090101")

	start := make(chan struct{})
	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			recs[i] = refreshCookieWith(router, companyID, cookie)
		}(i)
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, rec := range recs {
		switch rec.Code {
		case http.StatusOK:
			if winner != -1 {
				t.Fatalf("two winners among concurrent refreshes: %d and %d", recs[0].Code, recs[1].Code)
			}
			winner = i
		case http.StatusUnauthorized:
		default:
			t.Fatalf("concurrent refresh got unexpected status %d: %s", rec.Code, rec.Body.String())
		}
	}
	if winner == -1 {
		t.Fatalf("no winner among concurrent refreshes: %d and %d", recs[0].Code, recs[1].Code)
	}
	if n := activeRefreshTokenCount(t, ctx, pool, userID); n != 0 {
		t.Fatalf("active refresh tokens = %d after concurrent refresh, want 0 (reuse revokes chain)", n)
	}
	// The winner's rotated cookie is dead too — the chain revocation killed it.
	winnerCookie := cookieNamed(t, recs[winner], "refresh_token")
	if rec := refreshCookieWith(router, companyID, winnerCookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("winner's rotated cookie expected 401 after chain revocation, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestTenantRefresh_RotationInheritsExpiresAt — rotation keeps the original
// absolute expiry; once it passes, refresh is rejected and the row revoked (@AC-3).
func TestTenantRefresh_RotationInheritsExpiresAt(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, cookie := seedAccountOwner(t, ctx, pool, router, "rot.inherit", "081234090111")

	e0 := activeSessionExpiry(t, ctx, pool, userID)
	rec := refreshCookieWith(router, companyID, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("first refresh expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	cookie2 := cookieNamed(t, rec, "refresh_token")
	if at := activeSessionExpiry(t, ctx, pool, userID); !at.Equal(e0) {
		t.Fatalf("expires_at after rotation = %v, want inherited %v", at, e0)
	}
	rec = refreshCookieWith(router, companyID, cookie2)
	if rec.Code != http.StatusOK {
		t.Fatalf("second refresh expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	cookie3 := cookieNamed(t, rec, "refresh_token")
	if at := activeSessionExpiry(t, ctx, pool, userID); !at.Equal(e0) {
		t.Fatalf("expires_at after second rotation = %v, want inherited %v", at, e0)
	}

	backdateRefreshTokens(t, ctx, pool, userID, "expires_at = now() - interval '1 second'")
	assertSessionExpired401(t, refreshCookieWith(router, companyID, cookie3))
	if n := activeRefreshTokenCount(t, ctx, pool, userID); n != 0 {
		t.Fatalf("active refresh tokens = %d after absolute expiry, want 0", n)
	}
}

// TestTenantRefresh_IdleBoundary — refresh succeeds just inside the 24h idle
// window and is rejected (with revocation) just past it (@AC-4).
func TestTenantRefresh_IdleBoundary(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, cookie := seedAccountOwner(t, ctx, pool, router, "rot.idle", "081234090121")

	backdateRefreshTokens(t, ctx, pool, userID, "last_used_at = now() - interval '23 hours 59 minutes'")
	rec := refreshCookieWith(router, companyID, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh at 23h59m idle expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	cookie2 := cookieNamed(t, rec, "refresh_token")

	backdateRefreshTokens(t, ctx, pool, userID, "last_used_at = now() - interval '24 hours 1 minutes'")
	assertSessionExpired401(t, refreshCookieWith(router, companyID, cookie2))
	if n := activeRefreshTokenCount(t, ctx, pool, userID); n != 0 {
		t.Fatalf("active refresh tokens = %d after idle expiry, want 0", n)
	}
}

// TestTenantRefresh_AccessTokenClampedToSessionExpiry — when the session's
// absolute expiry is nearer than the access-token TTL, expires_in is clamped
// to the remaining session lifetime (@AC-25).
func TestTenantRefresh_AccessTokenClampedToSessionExpiry(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, cookie := seedAccountOwner(t, ctx, pool, router, "rot.clamp", "081234090131")

	backdateRefreshTokens(t, ctx, pool, userID, "expires_at = now() + interval '5 minutes'")
	target := activeSessionExpiry(t, ctx, pool, userID)
	rec := refreshCookieWith(router, companyID, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			ExpiresIn int `json:"expires_in"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode refresh response: %v", err)
	}
	if resp.Data.ExpiresIn <= 0 || resp.Data.ExpiresIn > 300 {
		t.Fatalf("expires_in = %d, want > 0 and <= 300 (clamped to 5m session remainder)", resp.Data.ExpiresIn)
	}
	if at := activeSessionExpiry(t, ctx, pool, userID); !at.Equal(target) {
		t.Fatalf("expires_at after rotation = %v, want preserved %v", at, target)
	}
}

// TestTenantRefresh_InactiveUserRevokesAll — a deactivated account loses every
// active session with a unified 401, never a 500 (@AC-5).
func TestTenantRefresh_InactiveUserRevokesAll(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, cookie := seedAccountOwner(t, ctx, pool, router, "rot.inactive", "081234090141")

	if _, err := pool.Exec(ctx, "UPDATE core.app_user SET is_active = false WHERE id = $1", userID); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}
	assertSessionExpired401(t, refreshCookieWith(router, companyID, cookie))
	if n := activeRefreshTokenCount(t, ctx, pool, userID); n != 0 {
		t.Fatalf("active refresh tokens = %d after deactivation, want 0", n)
	}
}

// TestTenantRefresh_DeletedUserRejected401 — a deleted account is rejected with
// the unified 401 and loses every active session (@AC-5).
func TestTenantRefresh_DeletedUserRejected401(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, cookie := seedAccountOwner(t, ctx, pool, router, "rot.deleted", "081234090151")

	// chk_user_soft_delete requires deleted_at AND deleted_by set together.
	if _, err := pool.Exec(ctx, "UPDATE core.app_user SET deleted_at = now(), deleted_by = id WHERE id = $1", userID); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	assertSessionExpired401(t, refreshCookieWith(router, companyID, cookie))
	if n := activeRefreshTokenCount(t, ctx, pool, userID); n != 0 {
		t.Fatalf("active refresh tokens = %d after deletion, want 0", n)
	}
}

// TestTenantSwitch_IdleExpiredRejected — switch-merchant on an idle-expired
// session returns the unified 401 and the revoked row persists (@AC-18).
func TestTenantSwitch_IdleExpiredRejected(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, userID, token, cookie := seedAccountOwner(t, ctx, pool, router, "rot.switch", "081234090161")

	backdateRefreshTokens(t, ctx, pool, userID, "last_used_at = now() - interval '25 hours'")
	body := []byte(`{"merchant_id":"` + merchantID + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/switch-merchant", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assertSessionExpired401(t, rec)
	if n := activeRefreshTokenCount(t, ctx, pool, userID); n != 0 {
		t.Fatalf("active refresh tokens = %d after idle-expired switch, want 0", n)
	}
}
