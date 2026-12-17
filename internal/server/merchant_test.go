// internal/server/merchant_test.go
//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
	"github.com/yogisaka/nexqia-api/internal/server"
	"github.com/yogisaka/nexqia-api/internal/session"
)

func TestCreateMerchantHandler_ActivatesNewMerchantForMerchantLessCaller(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	cfg := testConfig()
	router := server.NewRouter(pool, redisClient, cfg)

	companyID := "40404040-4040-4040-4040-404040404040"
	userID := "50505050-5050-5050-5050-505050505050"
	roleID := "60606060-6060-6060-6060-606060606060"
	permissionID := "70707070-7070-7070-7070-707070707070"

	if _, err := pool.Exec(ctx, "INSERT INTO core.company (id, code, name) VALUES ($1, 'merch-co', 'Merchant Test Co')", companyID); err != nil {
		t.Fatalf("failed to seed company: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO core.role (id, company_id, name, is_system) VALUES ($1, $2, 'Owner', true)", roleID, companyID); err != nil {
		t.Fatalf("failed to seed role: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO core.permission (id, code, description, module) VALUES ($1, 'core.merchant.manage', 'test', 'core') ON CONFLICT DO NOTHING", permissionID); err != nil {
		t.Fatalf("failed to seed permission: %v", err)
	}
	// Migration 000043 already ships core.merchant.manage, so the insert above
	// may be skipped on UNIQUE(code) — resolve the real id for role_permission.
	if err := pool.QueryRow(ctx, "SELECT id FROM core.permission WHERE code = 'core.merchant.manage'").Scan(&permissionID); err != nil {
		t.Fatalf("failed to fetch core.merchant.manage permission id: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO core.role_permission (role_id, permission_id) VALUES ($1, $2)", roleID, permissionID); err != nil {
		t.Fatalf("failed to seed role_permission: %v", err)
	}
	passwordHash, err := testHasher().Hash(ctx, "correct-horse")
	if err != nil {
		t.Fatalf("failed to hash password: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO core.app_user (id, company_id, username, password_hash, is_active) VALUES ($1, $2, 'merch.owner', $3, true)", userID, companyID, passwordHash); err != nil {
		t.Fatalf("failed to seed app_user: %v", err)
	}
	// The point of this test: user_company_role ONLY, zero user_merchant_role rows.
	if _, err := pool.Exec(ctx, "INSERT INTO core.user_company_role (user_id, company_id, role_id) VALUES ($1, $2, $3)", userID, companyID, roleID); err != nil {
		t.Fatalf("failed to seed user_company_role: %v", err)
	}

	var userUUID, companyUUID pgtype.UUID
	if err := userUUID.Scan(userID); err != nil {
		t.Fatalf("failed to parse userID: %v", err)
	}
	if err := companyUUID.Scan(companyID); err != nil {
		t.Fatalf("failed to parse companyID: %v", err)
	}
	q := sqlcgen.New(pool)
	issued, err := session.Issue(ctx, q, session.Config{
		JWTSecret:      cfg.JWTSecret,
		AccessTokenTTL: time.Duration(cfg.AccessTokenTTLMinutes) * time.Minute,
		IdleTimeout:    time.Duration(cfg.RefreshTokenIdleTimeoutHours) * time.Hour,
		AbsoluteTTL:    time.Duration(cfg.RefreshTokenAbsoluteTTLDays) * 24 * time.Hour,
	}, session.IssueParams{
		UserID: userUUID, CompanyID: companyUUID, MerchantID: pgtype.UUID{}, // no merchant yet
		Username: "merch.owner", DeviceID: "merch-device", DeviceLabel: "Merch Device",
		IP: netip.MustParseAddr("127.0.0.1"),
	})
	if err != nil {
		t.Fatalf("failed to issue test session: %v", err)
	}

	body, _ := json.Marshal(map[string]string{
		"company_id": companyID, "name": "Klinik Pertama", "timezone": "Asia/Jakarta",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/merchants", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+issued.AccessToken)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "refresh_token", Value: issued.RefreshToken})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Merchant struct {
				ID string `json:"ID"`
			} `json:"merchant"`
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Data.Token == "" || resp.Data.Token == issued.AccessToken {
		t.Fatalf("expected a NEW, different token in response, got %q", resp.Data.Token)
	}
	if resp.Data.Merchant.ID == "" {
		t.Fatalf("expected merchant.ID in response, got empty")
	}
}

// TestCreateMerchantHandler_EnablesPinLock — spec §3: every new merchant gets an
// auth.pin_lock feature flag with {"enabled":true} at creation time.
func TestCreateMerchantHandler_EnablesPinLock(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, token, ownerCookie := registerTenantMFAOwner(t, router, "pinlock.owner", "081234520001")
	merchantID := createTenantMerchant(t, ctx, pool, router, token, ownerCookie, companyID, "Klinik PinLock")

	var enabled string
	if err := pool.QueryRow(ctx, "SELECT flag_value->>'enabled' FROM core.feature_flag WHERE merchant_id = $1 AND flag_key = 'auth.pin_lock'", merchantID).Scan(&enabled); err != nil {
		t.Fatalf("query auth.pin_lock flag for new merchant: %v", err)
	}
	if enabled != "true" {
		t.Fatalf("expected auth.pin_lock enabled = true for new merchant, got %q", enabled)
	}
}

// TestCreateMerchantHandler_PinNudgeOnNextLogin — spec §3: after the flag exists,
// a user without a PIN logging into that merchant gets pin_nudge in the response.
func TestCreateMerchantHandler_PinNudgeOnNextLogin(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, token, ownerCookie := registerTenantMFAOwner(t, router, "pinnudge.owner", "081234520002")
	merchantID := createTenantMerchant(t, ctx, pool, router, token, ownerCookie, companyID, "Klinik PinNudge")
	_ = merchantID

	// Logout revokes the register auto-login session so login below doesn't hit
	// checkDeviceLimit.
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.Header.Set("X-Company-ID", companyID)
	logoutReq.AddCookie(ownerCookie)
	logoutRec := httptest.NewRecorder()
	router.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout expected 200, got %d: %s", logoutRec.Code, logoutRec.Body.String())
	}

	// Exactly one merchant → login selects it directly and issues the session.
	loginRec := tenantLogin(t, router, companyID, "pinnudge.owner", "Passw0rd123!", "")
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login expected 200, got %d: %s", loginRec.Code, loginRec.Body.String())
	}
	data := decodePlatformData(t, loginRec)
	if data["requires_merchant_selection"] == true {
		t.Fatalf("expected single-merchant login, got selection payload %+v", data)
	}
	if nudge, ok := data["pin_nudge"].(bool); !ok || !nudge {
		t.Fatalf("expected pin_nudge: true for PIN-less user on pin-locked merchant, got %+v", data)
	}
}

// TestMerchantAddressPhoneAndMe — plan 2026-12-10-inventory-dokumen-bukti
// Task 2 @AC: master merchant menyimpan address + phone (aturan nil/""/trim/
// max-len) dan GET /auth/me membawa objek merchant dari X-Merchant-ID.
func TestMerchantAddressPhoneAndMe(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, _, token, ownerCookie := registerTenantMFAOwner(t, router, "alamat.owner", "081234520003")

	// (a) POST dengan address + phone → respons create membawa PascalCase
	// Address/Phone (struct sqlcgen tanpa json-tag).
	body, _ := json.Marshal(map[string]string{
		"company_id": companyID, "code": "alam", "name": "RS Uji Alamat",
		"timezone": "Asia/Jakarta", "address": "Jl. Uji No. 1", "phone": "(022) 123",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/merchants", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(ownerCookie)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create merchant expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Data struct {
			Merchant struct {
				ID      string  `json:"ID"`
				Address *string `json:"Address"`
				Phone   *string `json:"Phone"`
			} `json:"merchant"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	merchantID := createResp.Data.Merchant.ID
	if merchantID == "" {
		t.Fatalf("expected merchant.ID in create response")
	}
	if a := createResp.Data.Merchant.Address; a == nil || *a != "Jl. Uji No. 1" {
		t.Fatalf("create: merchant.Address = %v, want \"Jl. Uji No. 1\"", createResp.Data.Merchant.Address)
	}
	if p := createResp.Data.Merchant.Phone; p == nil || *p != "(022) 123" {
		t.Fatalf("create: merchant.Phone = %v, want \"(022) 123\"", createResp.Data.Merchant.Phone)
	}

	patchMerchant := func(t *testing.T, extra map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		payload := map[string]any{"name": "RS Uji Alamat", "timezone": "Asia/Jakarta", "is_active": true}
		for k, v := range extra {
			payload[k] = v
		}
		pb, _ := json.Marshal(payload)
		preq := httptest.NewRequest(http.MethodPatch, "/api/v1/merchants/"+merchantID, bytes.NewReader(pb))
		preq.Header.Set("Authorization", "Bearer "+token)
		preq.Header.Set("X-Company-ID", companyID)
		preq.Header.Set("Content-Type", "application/json")
		preq.AddCookie(ownerCookie)
		prec := httptest.NewRecorder()
		router.ServeHTTP(prec, preq)
		return prec
	}
	var patchResp struct {
		Data struct {
			Address *string `json:"Address"`
			Phone   *string `json:"Phone"`
		} `json:"data"`
	}
	decodePatch := func(t *testing.T, prec *httptest.ResponseRecorder) {
		t.Helper()
		if err := json.Unmarshal(prec.Body.Bytes(), &patchResp); err != nil {
			t.Fatalf("decode patch response: %v", err)
		}
	}

	// (b1) PATCH tanpa address/phone → nilai lama tetap (nil = tidak diisi).
	prec1 := patchMerchant(t, nil)
	if prec1.Code != http.StatusOK {
		t.Fatalf("patch (tanpa address/phone) expected 200, got %d: %s", prec1.Code, prec1.Body.String())
	}
	decodePatch(t, prec1)
	if a := patchResp.Data.Address; a == nil || *a != "Jl. Uji No. 1" {
		t.Fatalf("patch keep: data.Address = %v, want \"Jl. Uji No. 1\"", patchResp.Data.Address)
	}
	if p := patchResp.Data.Phone; p == nil || *p != "(022) 123" {
		t.Fatalf("patch keep: data.Phone = %v, want \"(022) 123\"", patchResp.Data.Phone)
	}

	// (b2) PATCH address "" → NULL (data.Address == nil), phone tetap.
	prec2 := patchMerchant(t, map[string]any{"address": ""})
	if prec2.Code != http.StatusOK {
		t.Fatalf("patch (address \"\") expected 200, got %d: %s", prec2.Code, prec2.Body.String())
	}
	decodePatch(t, prec2)
	if patchResp.Data.Address != nil {
		t.Fatalf("patch clear: data.Address = %q, want null", *patchResp.Data.Address)
	}
	if p := patchResp.Data.Phone; p == nil || *p != "(022) 123" {
		t.Fatalf("patch clear: data.Phone = %v, want tetap \"(022) 123\"", patchResp.Data.Phone)
	}

	// (b3) PATCH phone 41 karakter → 400.
	longPhone := strings.Repeat("1", 41)
	if prec := patchMerchant(t, map[string]any{"phone": longPhone}); prec.Code != http.StatusBadRequest {
		t.Fatalf("patch (phone 41 char) expected 400, got %d: %s", prec.Code, prec.Body.String())
	}

	// Set ulang address sebelum (c) — b2 sengaja mengosongkannya; juga membuktikan
	// nilai bisa diisi kembali setelah NULL.
	prec3 := patchMerchant(t, map[string]any{"address": "Jl. Uji No. 1"})
	if prec3.Code != http.StatusOK {
		t.Fatalf("patch (set address ulang) expected 200, got %d: %s", prec3.Code, prec3.Body.String())
	}

	// (c) GET /auth/me dengan X-Merchant-ID merchant itu → objek merchant.
	meRec := accountRequest(router, http.MethodGet, "/api/v1/auth/me", token, companyID, merchantID, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /auth/me expected 200, got %d: %s", meRec.Code, meRec.Body.String())
	}
	var meResp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(meRec.Body.Bytes(), &meResp); err != nil {
		t.Fatalf("decode me response: %v", err)
	}
	m, ok := meResp.Data["merchant"].(map[string]any)
	if !ok {
		t.Fatalf("expected data.merchant object, got %v", meResp.Data["merchant"])
	}
	if m["name"] != "RS Uji Alamat" {
		t.Errorf("merchant.name = %v, want RS Uji Alamat", m["name"])
	}
	if m["address"] != "Jl. Uji No. 1" {
		t.Errorf("merchant.address = %v, want Jl. Uji No. 1", m["address"])
	}
	if m["phone"] != "(022) 123" {
		t.Errorf("merchant.phone = %v, want (022) 123", m["phone"])
	}

	// (d) merchant tanpa alamat → merchant.address null.
	merchantID2 := createTenantMerchant(t, ctx, pool, router, token, ownerCookie, companyID, "RS Uji Tanpa Alamat")
	meRec2 := accountRequest(router, http.MethodGet, "/api/v1/auth/me", token, companyID, merchantID2, nil)
	if meRec2.Code != http.StatusOK {
		t.Fatalf("GET /auth/me (merchant 2) expected 200, got %d: %s", meRec2.Code, meRec2.Body.String())
	}
	var meResp2 struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(meRec2.Body.Bytes(), &meResp2); err != nil {
		t.Fatalf("decode me response (merchant 2): %v", err)
	}
	m2, ok := meResp2.Data["merchant"].(map[string]any)
	if !ok {
		t.Fatalf("expected data.merchant object for merchant 2, got %v", meResp2.Data["merchant"])
	}
	if addr, exists := m2["address"]; !exists || addr != nil {
		t.Errorf("merchant.address = %v (exists=%v), want null", addr, exists)
	}
	if phone, exists := m2["phone"]; !exists || phone != nil {
		t.Errorf("merchant.phone = %v (exists=%v), want null", phone, exists)
	}
}
