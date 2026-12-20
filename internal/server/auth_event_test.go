//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

type authEventRow struct {
	EventType string
	UserID    *string
	SessionID *string
	Detail    []byte
}

// authEvents lists the company's auth_event rows oldest first.
func authEvents(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID string) []authEventRow {
	t.Helper()
	rows, err := pool.Query(ctx, "SELECT event_type, user_id::text, session_id::text, detail FROM core.auth_event WHERE company_id = $1 ORDER BY created_at, id", companyID)
	if err != nil {
		t.Fatalf("read auth_event: %v", err)
	}
	defer rows.Close()
	var out []authEventRow
	for rows.Next() {
		var r authEventRow
		if err := rows.Scan(&r.EventType, &r.UserID, &r.SessionID, &r.Detail); err != nil {
			t.Fatalf("scan auth_event: %v", err)
		}
		out = append(out, r)
	}
	return out
}

// eventTypes returns the ordered event_type list.
func eventTypes(events []authEventRow) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.EventType)
	}
	return out
}

// eventsMentioning counts rows whose detail contains the given secret strings — must be 0 (spec R10.3).
func eventsMentioning(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID string, secrets ...string) int {
	t.Helper()
	var n int
	for _, s := range secrets {
		var c int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM core.auth_event WHERE company_id = $1 AND detail::text LIKE '%' || $2 || '%'", companyID, s).Scan(&c); err != nil {
			t.Fatalf("count auth_event mentioning secret: %v", err)
		}
		n += c
	}
	return n
}

// logout posts /auth/logout, optionally carrying the refresh cookie.
func logout(router *gin.Engine, companyID string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.Header.Set("X-Company-ID", companyID)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// lastEvent asserts at least one event exists and returns the newest.
func lastEvent(t *testing.T, events []authEventRow) authEventRow {
	t.Helper()
	if len(events) == 0 {
		t.Fatalf("expected at least one auth_event row, got 0")
	}
	return events[len(events)-1]
}

// eventDetail parses a stored jsonb detail (jsonb text form may contain spaces
// after separators, so compare parsed maps, not raw strings).
func eventDetail(t *testing.T, r authEventRow) map[string]string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal(r.Detail, &m); err != nil {
		t.Fatalf("decode detail %s: %v", r.Detail, err)
	}
	return m
}

// detailEquals reports whether the stored detail equals the expected key/values.
func detailEquals(t *testing.T, r authEventRow, want map[string]string) bool {
	t.Helper()
	got := eventDetail(t, r)
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

// @AC-19 login_success/login_failed each leave exactly one trail row in the same
// transaction as the login, kept across the 401, with short reason codes only —
// never the password (tried or correct) in detail.
func TestAuthEvent_LoginSuccessAndFailed(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	cfg := testConfig()
	cfg.RateLimitLoginMaxAttempts = 50
	router := server.NewRouter(pool, redisClient, cfg)

	companyID, merchantID, userID, _, ownerCookie := seedAccountOwner(t, ctx, pool, router, "autev.login", "081234640001")

	// Registration auto-login does not write trail rows.
	if events := authEvents(t, ctx, pool, companyID); len(events) != 0 {
		t.Fatalf("registration expected 0 auth_event rows, got %d: %v", len(events), eventTypes(events))
	}

	// Logout revokes the register auto-login session and trails it.
	if rec := logout(router, companyID, ownerCookie); rec.Code != http.StatusOK {
		t.Fatalf("logout expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if events := authEvents(t, ctx, pool, companyID); len(eventTypes(events)) != 1 || eventTypes(events)[0] != "logout" {
		t.Fatalf("after logout expected [logout], got %v", eventTypes(events))
	}

	// Correct login from devA trails login_success with the issued session and merchant.
	loginRec := loginFromDevice(router, companyID, "autev.login", devA, nil)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login expected 200, got %d: %s", loginRec.Code, loginRec.Body.String())
	}
	events := authEvents(t, ctx, pool, companyID)
	ev := lastEvent(t, events)
	if ev.EventType != "login_success" {
		t.Fatalf("expected login_success, got %s", ev.EventType)
	}
	if ev.UserID == nil || *ev.UserID != userID {
		t.Fatalf("login_success user_id = %v, want %s", ev.UserID, userID)
	}
	if !detailEquals(t, ev, map[string]string{"merchant_id": merchantID}) {
		t.Fatalf("login_success detail = %s, want merchant_id=%s", ev.Detail, merchantID)
	}

	// Wrong password trails login_failed {"reason":"password"} — the 401 keeps the row.
	if rec := loginFromDevice(router, companyID, "autev.login", devA, map[string]string{"password": "wrong-pass"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-password login expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
	events = authEvents(t, ctx, pool, companyID)
	ev = lastEvent(t, events)
	if ev.EventType != "login_failed" {
		t.Fatalf("expected login_failed, got %s", ev.EventType)
	}
	if ev.UserID == nil || *ev.UserID != userID {
		t.Fatalf("login_failed user_id = %v, want %s", ev.UserID, userID)
	}
	if !detailEquals(t, ev, map[string]string{"reason": "password"}) {
		t.Fatalf("login_failed detail = %s, want reason=password", ev.Detail)
	}

	// R10.3: no secret material ever lands in detail.
	if n := eventsMentioning(t, ctx, pool, companyID, "Passw0rd123!", "wrong-pass"); n != 0 {
		t.Fatalf("detail mentions secrets in %d rows", n)
	}
}

// @AC-19 logout only trails when an active row was actually revoked: no cookie
// and an already-revoked cookie both leave the trail untouched.
func TestAuthEvent_LogoutOnlyWhenRowRevoked(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, _, _, ownerCookie := seedAccountOwner(t, ctx, pool, router, "autev.logout", "081234640002")

	// Logout without a cookie: 200, nothing revoked, no trail row.
	if rec := logout(router, companyID, nil); rec.Code != http.StatusOK {
		t.Fatalf("cookie-less logout expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if events := authEvents(t, ctx, pool, companyID); len(events) != 0 {
		t.Fatalf("cookie-less logout expected 0 rows, got %v", eventTypes(events))
	}

	// Logout with the cookie: exactly one logout row.
	if rec := logout(router, companyID, ownerCookie); rec.Code != http.StatusOK {
		t.Fatalf("logout expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if events := authEvents(t, ctx, pool, companyID); len(events) != 1 || events[0].EventType != "logout" {
		t.Fatalf("expected exactly one logout row, got %v", eventTypes(events))
	}

	// Replaying the same cookie: row already revoked — still exactly one.
	if rec := logout(router, companyID, ownerCookie); rec.Code != http.StatusOK {
		t.Fatalf("repeated logout expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if events := authEvents(t, ctx, pool, companyID); len(events) != 1 {
		t.Fatalf("repeated logout must not add a row, got %v", eventTypes(events))
	}
}

// @AC-19 refresh_reuse, session_expired (idle/absolute), device_limit_reached
// (surviving the 409 with prior handler writes rolled back) and session_revoked
// each trail exactly one row with the expected session link and short detail.
func TestAuthEvent_ReuseExpiredDeviceLimit(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	cfg := testConfig()
	cfg.RateLimitLoginMaxAttempts = 50
	router := server.NewRouter(pool, redisClient, cfg)

	companyID, merchantID, userID, _, ownerCookie := seedAccountOwner(t, ctx, pool, router, "autev.reuse", "081234640003")

	// (a) Rotate, then replay the old cookie → refresh_reuse linked to the OLD row.
	oldID := activeSessionID(t, ctx, pool, userID, devA)
	rotRec := refreshCookieWith(router, companyID, ownerCookie)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotation expected 200, got %d: %s", rotRec.Code, rotRec.Body.String())
	}
	if rec := refreshCookieWith(router, companyID, ownerCookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("reuse expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
	var reuse *authEventRow
	for _, e := range authEvents(t, ctx, pool, companyID) {
		if e.EventType == "refresh_reuse" {
			e := e
			reuse = &e
		}
	}
	if reuse == nil {
		t.Fatalf("expected a refresh_reuse row, got %v", eventTypes(authEvents(t, ctx, pool, companyID)))
	}
	if reuse.SessionID == nil || *reuse.SessionID != oldID {
		t.Fatalf("refresh_reuse session_id = %v, want old row %s", reuse.SessionID, oldID)
	}

	newSession := func() *http.Cookie {
		rec := loginFromDevice(router, companyID, "autev.reuse", devA, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("fresh login expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		return cookieNamed(t, rec, "refresh_token")
	}
	idleCount := func(reason string) int {
		n := 0
		for _, e := range authEvents(t, ctx, pool, companyID) {
			if e.EventType == "session_expired" && detailEquals(t, e, map[string]string{"reason": reason}) {
				n++
			}
		}
		return n
	}

	// (b) Idle-exceeded session → session_expired {"reason":"idle"}.
	cookieB := newSession()
	backdateRefreshTokens(t, ctx, pool, userID, "last_used_at = now() - interval '25 hours'")
	if rec := refreshCookieWith(router, companyID, cookieB); rec.Code != http.StatusUnauthorized {
		t.Fatalf("idle refresh expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
	if idleCount("idle") != 1 {
		t.Fatalf("expected exactly one idle session_expired row")
	}

	// (c) Absolutely-expired session → session_expired {"reason":"absolute"}.
	cookieC := newSession()
	backdateRefreshTokens(t, ctx, pool, userID, "expires_at = now() - interval '1 hour'")
	if rec := refreshCookieWith(router, companyID, cookieC); rec.Code != http.StatusUnauthorized {
		t.Fatalf("absolute refresh expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
	if idleCount("absolute") != 1 {
		t.Fatalf("expected exactly one absolute session_expired row")
	}

	// (d) Device limit: devB fills the single slot, devC gets a 409 — the trail
	// row survives while the pre-409 writes roll back.
	setMaxSessions(t, ctx, pool, companyID, 1)
	if rec := loginFromDevice(router, companyID, "autev.reuse", devB, nil); rec.Code != http.StatusOK {
		t.Fatalf("devB login expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	idB := activeSessionID(t, ctx, pool, userID, devB)
	if rec := loginFromDevice(router, companyID, "autev.reuse", devC, nil); rec.Code != http.StatusConflict {
		t.Fatalf("devC login expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	var limit *authEventRow
	for _, e := range authEvents(t, ctx, pool, companyID) {
		if e.EventType == "device_limit_reached" {
			e := e
			limit = &e
		}
	}
	if limit == nil {
		t.Fatalf("expected a device_limit_reached row")
	}
	if !detailEquals(t, *limit, map[string]string{"limit": "1", "active": "1"}) {
		t.Fatalf("device_limit_reached detail = %s, want limit=1 active=1", limit.Detail)
	}

	// (e) After raising the limit, devC revokes devB's session → session_revoked.
	setMaxSessions(t, ctx, pool, companyID, 2)
	recC := loginFromDevice(router, companyID, "autev.reuse", devC, nil)
	if recC.Code != http.StatusOK {
		t.Fatalf("devC login after raise expected 200, got %d: %s", recC.Code, recC.Body.String())
	}
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/auth/sessions/"+idB, nil)
	delReq.Header.Set("X-Company-ID", companyID)
	delReq.Header.Set("X-Merchant-ID", merchantID)
	delReq.Header.Set("X-Device-Id", devC)
	delReq.Header.Set("Authorization", "Bearer "+loginToken(t, recC))
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE session expected 200, got %d: %s", delRec.Code, delRec.Body.String())
	}
	var revoked *authEventRow
	for _, e := range authEvents(t, ctx, pool, companyID) {
		if e.EventType == "session_revoked" {
			e := e
			revoked = &e
		}
	}
	if revoked == nil {
		t.Fatalf("expected a session_revoked row")
	}
	if revoked.SessionID == nil || *revoked.SessionID != idB {
		t.Fatalf("session_revoked session_id = %v, want %s", revoked.SessionID, idB)
	}
}
