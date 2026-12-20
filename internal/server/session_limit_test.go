//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

const (
	devA = "tenant-mfa-test-device" // device register/helper uses
	devB = "limit-dev-b"
	devC = "limit-dev-c"
)

// loginFromDevice posts /auth/login from the given device; extra is merged
// into the JSON body (e.g. revoke_session_id).
func loginFromDevice(router *gin.Engine, companyID, username, deviceID string, extra map[string]string) *httptest.ResponseRecorder {
	payload := map[string]string{"username": username, "password": "Passw0rd123!"}
	for k, v := range extra {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Device-Id", deviceID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// loginToken extracts data.token from a login response.
func loginToken(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var resp struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	return resp.Data.Token
}

// setMaxSessions sets the company's device limit.
func setMaxSessions(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID string, n int) {
	t.Helper()
	if _, err := pool.Exec(ctx, "UPDATE core.company SET max_concurrent_sessions = $2 WHERE id = $1", companyID, n); err != nil {
		t.Fatalf("set max_concurrent_sessions: %v", err)
	}
}

// activeSessionID returns the id of the user's unrevoked row for a device.
func activeSessionID(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, deviceID string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, "SELECT id FROM core.refresh_token WHERE user_id = $1 AND device_id = $2 AND revoked_at IS NULL", userID, deviceID).Scan(&id); err != nil {
		t.Fatalf("resolve session id for device %s: %v", deviceID, err)
	}
	return id
}

// sessionRowRevoked reports whether the refresh-token row id is revoked.
func sessionRowRevoked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) bool {
	t.Helper()
	var revoked bool
	if err := pool.QueryRow(ctx, "SELECT revoked_at IS NOT NULL FROM core.refresh_token WHERE id = $1", id).Scan(&revoked); err != nil {
		t.Fatalf("read refresh token row %s: %v", id, err)
	}
	return revoked
}

// deviceLimitPayload decodes the 409 body; keys lists the raw keys of the first item.
func deviceLimitPayload(t *testing.T, rec *httptest.ResponseRecorder) (items []map[string]json.RawMessage, errText string) {
	t.Helper()
	var resp struct {
		Error string `json:"error"`
		Data  struct {
			ActiveSessions []map[string]json.RawMessage `json:"active_sessions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode 409 payload: %v", err)
	}
	return resp.Data.ActiveSessions, resp.Error
}

// requireDeviceLimitKeys asserts each 409 item carries the full R8.1 key set.
func requireDeviceLimitKeys(t *testing.T, items []map[string]json.RawMessage) {
	t.Helper()
	keys := []string{"id", "device_id", "device_label", "merchant_id", "merchant_name", "issued_at", "last_used_at"}
	for i, item := range items {
		for _, k := range keys {
			if _, ok := item[k]; !ok {
				t.Fatalf("409 item %d missing key %q", i, k)
			}
		}
	}
}

// merchantNameOf extracts merchant_name from one raw 409 item.
func merchantNameOf(t *testing.T, item map[string]json.RawMessage) string {
	t.Helper()
	var name string
	if err := json.Unmarshal(item["merchant_name"], &name); err != nil {
		t.Fatalf("decode merchant_name: %v", err)
	}
	return name
}

// listSessions returns the raw data array of GET /auth/sessions for token.
func listSessions(t *testing.T, router *gin.Engine, token, companyID, merchantID string) []map[string]any {
	t.Helper()
	rec := accountRequest(router, http.MethodGet, "/api/v1/auth/sessions", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list sessions expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode sessions response: %v", err)
	}
	return resp.Data
}

// @AC-11 Same-device relogin replaces the device's old row (R7.1) and never
// counts it twice against the device limit (R7.3).
func TestLogin_SameDeviceReplacesOldRow(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, userID, _, _ := seedAccountOwner(t, ctx, pool, router, "sesslim.replace", "081234520001")

	// Relogin from devA (register auto-login already holds its slot).
	if rec := loginFromDevice(router, companyID, "sesslim.replace", devA, nil); rec.Code != http.StatusOK {
		t.Fatalf("devA relogin expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Exactly one active row, marked current for the fresh token.
	rows := listSessions(t, router, loginToken(t, loginFromDevice(router, companyID, "sesslim.replace", devA, nil)), companyID, merchantID)
	if len(rows) != 1 {
		t.Fatalf("expected exactly 1 session row, got %d", len(rows))
	}
	if cur, _ := rows[0]["is_current"].(bool); !cur {
		t.Fatalf("expected the only session row to be is_current=true, got %+v", rows[0])
	}

	setMaxSessions(t, ctx, pool, companyID, 2)
	if rec := loginFromDevice(router, companyID, "sesslim.replace", devB, nil); rec.Code != http.StatusOK {
		t.Fatalf("devB login expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	idB := activeSessionID(t, ctx, pool, userID, devB)

	// devA relogin must succeed even though devB occupies slot 2 — the devA row
	// is replaced, not counted twice.
	recA := loginFromDevice(router, companyID, "sesslim.replace", devA, nil)
	if recA.Code != http.StatusOK {
		t.Fatalf("devA relogin with limit 2 expected 200, got %d: %s", recA.Code, recA.Body.String())
	}
	if got := listSessions(t, router, loginToken(t, recA), companyID, merchantID); len(got) != 2 {
		t.Fatalf("expected 2 session rows after devA relogin, got %d", len(got))
	}
	if sessionRowRevoked(t, ctx, pool, idB) {
		t.Fatalf("R7.3 violated: devB row was revoked by the devA relogin")
	}
}

// @AC-12 Hitting the device limit returns 409 with the full active-session
// list (snake_case keys, merchant_name enriched).
func TestLogin_DeviceLimit409ListsActiveSessions(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, _, _, _ := seedAccountOwner(t, ctx, pool, router, "sesslim.list", "081234520002")
	setMaxSessions(t, ctx, pool, companyID, 2)

	if rec := loginFromDevice(router, companyID, "sesslim.list", devB, nil); rec.Code != http.StatusOK {
		t.Fatalf("devB login expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rec := loginFromDevice(router, companyID, "sesslim.list", devC, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("devC login expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	items, errText := deviceLimitPayload(t, rec)
	if errText != "device limit reached" {
		t.Fatalf("expected error %q, got %q", "device limit reached", errText)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 active sessions in 409 payload, got %d", len(items))
	}
	requireDeviceLimitKeys(t, items)
	for i, item := range items {
		if name := merchantNameOf(t, item); name != "Klinik Akun Saya" {
			t.Fatalf("item %d merchant_name expected %q, got %q", i, "Klinik Akun Saya", name)
		}
	}
}

// @AC-12 A merchant-less session (owner without a merchant) appears in the 409
// payload with merchant_id=null and merchant_name="".
func TestLogin_DeviceLimit409MerchantlessSessionNameEmpty(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	// Fresh owner without any merchant: register auto-login used the only slot
	// (DDL default max_concurrent_sessions = 1) as a merchant-less session.
	companyID, _, _, _ := registerTenantMFAOwner(t, router, "sesslim.nomerc", "081234520003")

	rec := loginFromDevice(router, companyID, "sesslim.nomerc", devB, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("devB login expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	items, _ := deviceLimitPayload(t, rec)
	if len(items) != 1 {
		t.Fatalf("expected 1 active session in 409 payload, got %d", len(items))
	}
	item := items[0]
	requireDeviceLimitKeys(t, items)
	if string(item["merchant_id"]) != "null" {
		t.Fatalf("expected merchant_id null, got %s", string(item["merchant_id"]))
	}
	if name := merchantNameOf(t, item); name != "" {
		t.Fatalf("expected empty merchant_name, got %q", name)
	}
}

// @AC-13 revoke_session_id revokes the named session so the new login fits in
// the device limit.
func TestLogin_RevokeSessionIDFreesSlot(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, userID, _, _ := seedAccountOwner(t, ctx, pool, router, "sesslim.freeslot", "081234520004")
	setMaxSessions(t, ctx, pool, companyID, 2)

	if rec := loginFromDevice(router, companyID, "sesslim.freeslot", devB, nil); rec.Code != http.StatusOK {
		t.Fatalf("devB login expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	idB := activeSessionID(t, ctx, pool, userID, devB)

	recC := loginFromDevice(router, companyID, "sesslim.freeslot", devC, map[string]string{"revoke_session_id": idB})
	if recC.Code != http.StatusOK {
		t.Fatalf("devC login with revoke_session_id expected 200, got %d: %s", recC.Code, recC.Body.String())
	}
	if !sessionRowRevoked(t, ctx, pool, idB) {
		t.Fatalf("expected devB session %s to be revoked", idB)
	}
	if got := listSessions(t, router, loginToken(t, recC), companyID, merchantID); len(got) != 2 {
		t.Fatalf("expected 2 session rows after revoke_session_id login, got %d", len(got))
	}
}

// @AC-14 revoke_session_id pointing at another user's (or an already-revoked)
// session matches nothing and is ignored — the device limit still applies.
func TestLogin_RevokeSessionIDForeignOrStaleIgnored(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, _ := seedAccountOwner(t, ctx, pool, router, "sesslim.foreign", "081234520005")
	setMaxSessions(t, ctx, pool, companyID, 2)
	if rec := loginFromDevice(router, companyID, "sesslim.foreign", devB, nil); rec.Code != http.StatusOK {
		t.Fatalf("devB login expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Second user in a different company.
	companyU2, userU2, _, cookieU2 := registerTenantMFAOwner(t, router, "sesslim.foreign.u2", "081234520006")
	idX := activeSessionID(t, ctx, pool, userU2, devA)

	// (1) U1 tries to revoke U2's session: ignored, 409 with both of U1's sessions.
	rec := loginFromDevice(router, companyID, "sesslim.foreign", devC, map[string]string{"revoke_session_id": idX})
	if rec.Code != http.StatusConflict {
		t.Fatalf("devC login with foreign revoke_session_id expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	items, _ := deviceLimitPayload(t, rec)
	if len(items) != 2 {
		t.Fatalf("expected 2 active sessions in 409 payload, got %d", len(items))
	}
	if sessionRowRevoked(t, ctx, pool, idX) {
		t.Fatalf("foreign revoke_session_id must be ignored, but U2's session was revoked")
	}

	// (2) U2 logs out; the stale id now matches nothing — still ignored, 409.
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.Header.Set("X-Company-ID", companyU2)
	logoutReq.AddCookie(cookieU2)
	logoutRec := httptest.NewRecorder()
	router.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout expected 200, got %d: %s", logoutRec.Code, logoutRec.Body.String())
	}
	if !sessionRowRevoked(t, ctx, pool, idX) {
		t.Fatalf("expected U2's session to be revoked by its own logout")
	}
	rec = loginFromDevice(router, companyID, "sesslim.foreign", devC, map[string]string{"revoke_session_id": idX})
	if rec.Code != http.StatusConflict {
		t.Fatalf("devC login with stale revoke_session_id expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	items, _ = deviceLimitPayload(t, rec)
	if len(items) != 2 {
		t.Fatalf("expected 2 active sessions in stale-id 409 payload, got %d", len(items))
	}
	var active int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM core.refresh_token WHERE user_id = $1 AND revoked_at IS NULL", userID).Scan(&active); err != nil {
		t.Fatalf("count active sessions: %v", err)
	}
	if active != 2 {
		t.Fatalf("expected U1 to keep 2 active sessions, got %d", active)
	}
}

// @AC-15 A non-UUID revoke_session_id is rejected 400 with a fixed error on
// both /auth/login and /auth/select-merchant.
func TestLogin_RevokeSessionIDInvalid400(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, _, token, ownerCookie := seedAccountOwner(t, ctx, pool, router, "sesslim.invalid", "081234520007")

	rec := loginFromDevice(router, companyID, "sesslim.invalid", devC, map[string]string{"revoke_session_id": "not-a-uuid"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("login with invalid revoke_session_id expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	var errResp struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode 400 body: %v", err)
	}
	if errResp.Error != "invalid revoke_session_id" {
		t.Fatalf("expected error %q, got %q", "invalid revoke_session_id", errResp.Error)
	}

	// Same guard on /auth/select-merchant: give the owner a second merchant so
	// login pauses for selection (pola mfa_test.go:398-423).
	createTenantMerchant(t, ctx, pool, router, token, ownerCookie, companyID, "Klinik B sesslim")
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.Header.Set("X-Company-ID", companyID)
	logoutReq.AddCookie(ownerCookie)
	logoutRec := httptest.NewRecorder()
	router.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout expected 200, got %d: %s", logoutRec.Code, logoutRec.Body.String())
	}
	loginRec := tenantLogin(t, router, companyID, "sesslim.invalid", "Passw0rd123!", "")
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login expected 200, got %d: %s", loginRec.Code, loginRec.Body.String())
	}
	loginData := decodePlatformData(t, loginRec)
	selectionToken, _ := loginData["selection_token"].(string)
	if selectionToken == "" {
		t.Fatalf("expected requires_merchant_selection payload, got %+v", loginData)
	}
	merchantA, _ := loginData["merchants"].([]any)
	if len(merchantA) == 0 {
		t.Fatalf("expected merchants list in selection payload, got %+v", loginData)
	}
	first, _ := merchantA[0].(map[string]any)
	merchantID, _ := first["id"].(string)
	selBody, _ := json.Marshal(map[string]string{"selection_token": selectionToken, "merchant_id": merchantID, "revoke_session_id": "not-a-uuid"})
	selReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/select-merchant", bytes.NewReader(selBody))
	selReq.Header.Set("Content-Type", "application/json")
	selReq.Header.Set("X-Company-ID", companyID)
	selReq.Header.Set("X-Device-Id", devA)
	selRec := httptest.NewRecorder()
	router.ServeHTTP(selRec, selReq)
	if selRec.Code != http.StatusBadRequest {
		t.Fatalf("select-merchant with invalid revoke_session_id expected 400, got %d: %s", selRec.Code, selRec.Body.String())
	}
	if err := json.Unmarshal(selRec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode select-merchant 400 body: %v", err)
	}
	if errResp.Error != "invalid revoke_session_id" {
		t.Fatalf("expected error %q, got %q", "invalid revoke_session_id", errResp.Error)
	}
}

// lastLoginOf reads core.app_user.last_login (nil when never set).
func lastLoginOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string) *time.Time {
	t.Helper()
	var ts *time.Time
	if err := pool.QueryRow(ctx, "SELECT last_login_at FROM core.app_user WHERE id = $1", userID).Scan(&ts); err != nil {
		t.Fatalf("read last_login for %s: %v", userID, err)
	}
	return ts
}

// @AC-16 On a 409 device-limit response only an actual revoke_session_id
// revocation survives: a stale (already revoked) id rolls the handler writes
// back, so TouchAppUserLastLogin must NOT shift; a successful revoke branch
// (200) does shift last_login.
func TestDeviceLimit409StaleRevokeKeepsLastLogin(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, userID, _, _ := seedAccountOwner(t, ctx, pool, router, "sesslim.lastlogin", "081234520008")
	setMaxSessions(t, ctx, pool, companyID, 2)

	// Branch 1: stale revoke_session_id (revoked between steps by a device
	// relogin, R7.1) → 409, full rollback of TouchAppUserLastLogin.
	if rec := loginFromDevice(router, companyID, "sesslim.lastlogin", devB, nil); rec.Code != http.StatusOK {
		t.Fatalf("devB login expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	idB := activeSessionID(t, ctx, pool, userID, devB)
	// Relogin from devB replaces its old row (now revoked = stale id); active
	// count stays at 2 (devA + devB) so the limit still applies.
	if rec := loginFromDevice(router, companyID, "sesslim.lastlogin", devB, nil); rec.Code != http.StatusOK {
		t.Fatalf("devB relogin expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	lastAfterDevB := lastLoginOf(t, ctx, pool, userID)
	rec := loginFromDevice(router, companyID, "sesslim.lastlogin", devC, map[string]string{"revoke_session_id": idB})
	if rec.Code != http.StatusConflict {
		t.Fatalf("login with stale revoke_session_id expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	if last := lastLoginOf(t, ctx, pool, userID); last == nil || !last.Equal(*lastAfterDevB) {
		t.Fatalf("409 with stale revoke_session_id must not shift last_login: was %v, got %v", *lastAfterDevB, *last)
	}

	// Branch 2: fresh session + revoke_session_id that actually revokes → 200, last_login shifts.
	if rec := loginFromDevice(router, companyID, "sesslim.lastlogin", devB, nil); rec.Code != http.StatusOK {
		t.Fatalf("devB relogin expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	idB2 := activeSessionID(t, ctx, pool, userID, devB)
	lastAfterDevB2 := lastLoginOf(t, ctx, pool, userID)
	recOK := loginFromDevice(router, companyID, "sesslim.lastlogin", devC, map[string]string{"revoke_session_id": idB2})
	if recOK.Code != http.StatusOK {
		t.Fatalf("devC login with valid revoke_session_id expected 200, got %d: %s", recOK.Code, recOK.Body.String())
	}
	if !sessionRowRevoked(t, ctx, pool, idB2) {
		t.Fatalf("expected devB session %s to be revoked by revoke_session_id", idB2)
	}
	if last := lastLoginOf(t, ctx, pool, userID); last == nil || !last.After(*lastAfterDevB2) {
		t.Fatalf("successful login must shift last_login: was %v, got %v", *lastAfterDevB2, last)
	}
}
