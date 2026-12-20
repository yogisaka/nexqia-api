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
)

// seedStaffUser creates a non-owner user (with person) who can log in.
func seedStaffUser(t *testing.T, router *gin.Engine, token, companyID, merchantID, suffix, nik string) (userID, personID string) {
	t.Helper()
	rec := postWithPersonUser(t, router, token, companyID, merchantID, map[string]string{
		"company_id": companyID,
		"full_name":  "Staf Revoke " + suffix,
		"nik":        nik,
		"birth_date": "1991-06-02",
		"gender":     "female",
		"phone":      "0812346400" + suffix,
		"email":      "revoke." + suffix + "@revoke.test",
		"address":    "Jl. Revoke 1",
		"username":   "revoke." + suffix,
		"password":   "Passw0rd123!",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("with-person %s = %d, want 201: %s", suffix, rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode with-person response: %v", err)
	}
	data, _ := out["data"].(map[string]any)
	id, _ := data["ID"].(string)
	pid, _ := data["PersonID"].(string)
	if id == "" || pid == "" {
		t.Fatalf("user/person id missing: %v", data)
	}
	return id, pid
}

// staffSession logs the staff user in from deviceID at merchantID and returns
// the refresh cookie (single-merchant users are logged in directly).
func staffSession(t *testing.T, router *gin.Engine, companyID, username, deviceID, merchantID string) *http.Cookie {
	t.Helper()
	rec := loginFromDevice(router, companyID, username, deviceID, nil)
	var data map[string]any
	if rec.Code == http.StatusOK {
		data = decodePlatformData(t, rec)
	}
	if data["requires_merchant_selection"] == true {
		selBody, _ := json.Marshal(map[string]string{"selection_token": data["selection_token"].(string), "merchant_id": merchantID})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/select-merchant", bytes.NewReader(selBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Company-ID", companyID)
		req.Header.Set("X-Device-Id", deviceID)
		sel := httptest.NewRecorder()
		router.ServeHTTP(sel, req)
		rec = sel
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("staff login %s from %s = %d, want 200: %s", username, deviceID, rec.Code, rec.Body.String())
	}
	return cookieNamed(t, rec, "refresh_token")
}

// assignMerchantRole inserts a user_merchant_role and returns its id.
func assignMerchantRole(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, merchantID, roleID string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.user_merchant_role (user_id, merchant_id, role_id) VALUES ($1, $2, $3) RETURNING id::text",
		userID, merchantID, roleID).Scan(&id); err != nil {
		t.Fatalf("seed assignment: %v", err)
	}
	return id
}

// seedRole inserts a test role (UNIQUE (company_id, name)).
func seedRole(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID, name string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.role (company_id, name, requires_physician_data) VALUES ($1, $2, false) RETURNING id::text",
		companyID, name).Scan(&id); err != nil {
		t.Fatalf("seed role %s: %v", name, err)
	}
	return id
}

// newRevokeTestEnv spins up pool+redis+router, lifts the API rate limit and
// config keys (pgcrypto rejects empty keys — pattern rbac_physician_cleanup_test.go),
// seeds the account owner and returns the qeEnv.
func newRevokeTestEnv(t *testing.T) (context.Context, *pgxpool.Pool, *gin.Engine, string, string, string, *http.Cookie, *qeEnv) {
	t.Helper()
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	cfg := testConfig()
	cfg.RateLimitAPITokensPerMinute = 1000
	cfg.RateLimitAPIBurst = 1000
	cfg.NIKEncryptionKey = "test-nik-key"
	cfg.NIKSearchKey = "test-search-key"
	router := server.NewRouter(pool, redisClient, cfg)
	companyID, merchantID, ownerID, token, ownerCookie := seedAccountOwner(t, ctx, pool, router, "revoke.owner", "081234640001")
	env := &qeEnv{pool: pool, router: router, companyID: companyID, merchantID: merchantID, token: token}
	return ctx, pool, router, companyID, merchantID, ownerID, ownerCookie, env
}

// seedStaffSessions creates the staff user and two active sessions
// (devices rev-dev-a, rev-dev-b), returning ids + cookies.
func seedStaffSessions(t *testing.T, ctx context.Context, env *qeEnv, companyID, merchantID, suffix string) (staffID, personID, username string, cookieA, cookieB *http.Cookie) {
	t.Helper()
	setMaxSessions(t, ctx, env.pool, companyID, 10)
	username = "revoke." + suffix
	staffID, personID = seedStaffUser(t, env.router, env.token, companyID, merchantID, suffix, "32010101010100"+suffix)
	cookieA = staffSession(t, env.router, companyID, username, "rev-dev-a", merchantID)
	cookieB = staffSession(t, env.router, companyID, username, "rev-dev-b", merchantID)
	return staffID, personID, username, cookieA, cookieB
}

// TestSessionRevoke_UserDeactivated covers AC-6 / R4.2: deactivating an
// account via PATCH /users/:id revokes all of its sessions in the same tx.
func TestSessionRevoke_UserDeactivated(t *testing.T) {
	// @AC-6: PATCH users/:id is_active=false → 200, semua sesi staf tercabut, refresh cookie staf → 401.
	ctx, pool, _, companyID, merchantID, _, _, env := newRevokeTestEnv(t)
	staffID, personID, _, cookieA, cookieB := seedStaffSessions(t, ctx, env, companyID, merchantID, "01")

	code, _ := qeRequest(t, env, http.MethodPatch, "/api/v1/users/"+staffID, map[string]any{
		"person_id": personID, "is_active": false,
	})
	if code != http.StatusOK {
		t.Fatalf("deactivate user = %d, want 200", code)
	}
	if got := activeRefreshTokenCount(t, ctx, pool, staffID); got != 0 {
		t.Fatalf("active staff sessions after deactivate = %d, want 0", got)
	}
	if rec := refreshCookieWith(env.router, companyID, cookieA); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh cookie A after deactivate = %d, want 401", rec.Code)
	}
	if rec := refreshCookieWith(env.router, companyID, cookieB); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh cookie B after deactivate = %d, want 401", rec.Code)
	}
}

// TestSessionRevoke_PasswordResetByAdmin covers AC-6 / R4.3+R4.5: an admin
// reset of another user's password revokes every session of the target while
// the admin's own sessions survive.
func TestSessionRevoke_PasswordResetByAdmin(t *testing.T) {
	// @AC-6: PUT users/:id/password oleh owner → 204, sesi staf tercabut, sesi owner tetap aktif.
	ctx, pool, _, companyID, merchantID, ownerID, _, env := newRevokeTestEnv(t)
	staffID, _, _, cookieA, cookieB := seedStaffSessions(t, ctx, env, companyID, merchantID, "02")

	code, _ := qeRequest(t, env, http.MethodPut, "/api/v1/users/"+staffID+"/password", map[string]any{
		"password": "NewPassw0rd123!",
	})
	if code != http.StatusNoContent {
		t.Fatalf("admin password reset = %d, want 204", code)
	}
	if got := activeRefreshTokenCount(t, ctx, pool, staffID); got != 0 {
		t.Fatalf("active staff sessions after reset = %d, want 0", got)
	}
	if got := activeRefreshTokenCount(t, ctx, pool, ownerID); got < 1 {
		t.Fatalf("active owner sessions after reset = %d, want >= 1", got)
	}
	if rec := refreshCookieWith(env.router, companyID, cookieA); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh cookie A after reset = %d, want 401", rec.Code)
	}
	if rec := refreshCookieWith(env.router, companyID, cookieB); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh cookie B after reset = %d, want 401", rec.Code)
	}
}

// TestSessionRevoke_UserDeleted covers AC-6 / R4.4: soft-deleting an account
// revokes all of its sessions in the same transaction.
func TestSessionRevoke_UserDeleted(t *testing.T) {
	// @AC-6: DELETE users/:id → 204, semua sesi staf tercabut, refresh cookie staf → 401.
	ctx, pool, _, companyID, merchantID, _, _, env := newRevokeTestEnv(t)
	staffID, _, _, cookieA, cookieB := seedStaffSessions(t, ctx, env, companyID, merchantID, "03")

	code, _ := qeRequest(t, env, http.MethodDelete, "/api/v1/users/"+staffID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete user = %d, want 204", code)
	}
	if got := activeRefreshTokenCount(t, ctx, pool, staffID); got != 0 {
		t.Fatalf("active staff sessions after delete = %d, want 0", got)
	}
	if rec := refreshCookieWith(env.router, companyID, cookieA); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh cookie A after delete = %d, want 401", rec.Code)
	}
	if rec := refreshCookieWith(env.router, companyID, cookieB); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh cookie B after delete = %d, want 401", rec.Code)
	}
}

// TestSessionRevoke_MerchantRoleRemoved covers AC-20 / R11.1: removing a
// user-merchant role revokes only the sessions bound to that merchant.
func TestSessionRevoke_MerchantRoleRemoved(t *testing.T) {
	// @AC-20: DELETE merchant-roles/:id → 204, baris sesi merchant B revoked_at NOT NULL,
	// baris merchant A revoked_at NULL, refresh cookie A → 200, cookie B → 401.
	ctx, pool, router, companyID, merchantID, _, ownerCookie, env := newRevokeTestEnv(t)
	setMaxSessions(t, ctx, pool, companyID, 10)
	merchantB := createTenantMerchant(t, ctx, pool, router, env.token, ownerCookie, companyID, "Klinik B revoke")
	staffID, _, username, _, _ := seedStaffSessions(t, ctx, env, companyID, merchantID, "04")
	roleA := seedRole(t, ctx, pool, companyID, "Role Revoke A")
	roleB := seedRole(t, ctx, pool, companyID, "Role Revoke B")
	assignA := assignMerchantRole(t, ctx, pool, staffID, merchantID, roleA)
	assignB := assignMerchantRole(t, ctx, pool, staffID, merchantB, roleB)
	_ = assignA

	// Staff now has two merchants → each login selects its merchant.
	cookieA := staffSession(t, router, companyID, username, "rev-dev-a", merchantID)
	cookieB := staffSession(t, router, companyID, username, "rev-dev-b", merchantB)

	code, _ := qeRequest(t, env, http.MethodDelete, "/api/v1/merchant-roles/"+assignB, nil)
	if code != http.StatusNoContent {
		t.Fatalf("remove merchant role = %d, want 204", code)
	}
	var revokedB, activeA int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM core.refresh_token WHERE user_id = $1 AND merchant_id = $2 AND revoked_at IS NOT NULL",
		staffID, merchantB).Scan(&revokedB); err != nil {
		t.Fatalf("count revoked rows merchant B: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM core.refresh_token WHERE user_id = $1 AND merchant_id = $2 AND revoked_at IS NULL",
		staffID, merchantID).Scan(&activeA); err != nil {
		t.Fatalf("count active rows merchant A: %v", err)
	}
	if revokedB == 0 {
		t.Fatal("no revoked session rows for merchant B, want >= 1")
	}
	if activeA == 0 {
		t.Fatal("no active session rows for merchant A, want >= 1")
	}
	if rec := refreshCookieWith(router, companyID, cookieA); rec.Code != http.StatusOK {
		t.Fatalf("refresh cookie A after role removal = %d, want 200", rec.Code)
	}
	if rec := refreshCookieWith(router, companyID, cookieB); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh cookie B after role removal = %d, want 401", rec.Code)
	}
}
