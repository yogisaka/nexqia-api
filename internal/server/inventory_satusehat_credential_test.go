//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// TestInventorySatusehatCredential_* — kredensial SatuSehat per company
// (manufaktur-management plan-02 Task 2, spec §5.3): status tanpa secret,
// upsert terenkripsi, uji koneksi dengan stub token, izin inventory.item.manage.
// Kunci enkripsi test = string tetap non-kosong (bukan rahasia); upstream
// di-stub dengan httptest.Server — tanpa jaringan nyata.

const satusehatCredTestKey = "test-credential-key"

func satusehatCredRouter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) *gin.Engine {
	t.Helper()
	cfg := testConfig()
	cfg.IntegrationCredentialKey = key
	return server.NewRouter(pool, newTestRedisClient(t, ctx), cfg)
}

func satusehatCredSeed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine) (companyID, merchantID, token string) {
	t.Helper()
	return invSeed(t, ctx, pool, router, "satusehat", "081234620001")
}

func satusehatCredPath(suffix string) string {
	return "/api/v1/inventory/manufacturers/satusehat-config" + suffix
}

func satusehatCredPut(t *testing.T, router *gin.Engine, token, companyID, merchantID string, body map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := accountRequest(router, http.MethodPut, satusehatCredPath(""), token, companyID, merchantID, raw)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	return satusehatCredData(t, rec)
}

func satusehatCredGet(t *testing.T, router *gin.Engine, token, companyID, merchantID string) (int, map[string]any, string) {
	t.Helper()
	rec := accountRequest(router, http.MethodGet, satusehatCredPath(""), token, companyID, merchantID, nil)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func satusehatCredTest(t *testing.T, router *gin.Engine, token, companyID, merchantID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	rec := accountRequest(router, http.MethodPost, satusehatCredPath("/test"), token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func satusehatCredData(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp.Data
}

// satusehatCredStubToken starts a stub token endpoint. expectedSecret != ""
// means the stub rejects (401) any request whose client_secret differs —
// proving which secret the API actually used.
func satusehatCredStubToken(t *testing.T, expectedSecret string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		}
		_ = json.Unmarshal(body, &req)
		if expectedSecret != "" && req.ClientSecret != expectedSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"stub-token","expires_in":3600}`))
	}))
}

// TestInventorySatusehatCredential_Get_NeverReturnsSecret — GET status tidak
// pernah memuat secret maupun key client_secret.
func TestInventorySatusehatCredential_Get_NeverReturnsSecret(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := satusehatCredRouter(t, ctx, pool, satusehatCredTestKey)
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	satusehatCredPut(t, router, token, companyID, merchantID, map[string]any{
		"base_url": "https://api.satusehat.test", "client_id": "cid", "client_secret": "rahasia-abc123",
	})

	code, out, raw := satusehatCredGet(t, router, token, companyID, merchantID)
	if code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d: %s", code, raw)
	}
	if strings.Contains(raw, "rahasia-abc123") {
		t.Fatalf("GET response leaks secret: %s", raw)
	}
	if _, has := out["data"].(map[string]any)["client_secret"]; has {
		t.Fatalf("GET response contains client_secret key")
	}
	data := out["data"].(map[string]any)
	if data["configured"] != true || data["key_missing"] != false {
		t.Fatalf("status = %v", data)
	}
}

// TestInventorySatusehatCredential_Put_KeyMissing — kunci kosong → 503 sebelum
// tulisan apa pun; baris tetap belum ada.
func TestInventorySatusehatCredential_Put_KeyMissing(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := satusehatCredRouter(t, ctx, pool, "")
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	raw, _ := json.Marshal(map[string]any{"base_url": "https://api.satusehat.test", "client_id": "cid", "client_secret": "s"})
	rec := accountRequest(router, http.MethodPut, satusehatCredPath(""), token, companyID, merchantID, raw)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT without key expected 503, got %d: %s", rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["error"] != "credential_key_missing" {
		t.Fatalf("error = %v", out)
	}

	// GET pakai router berkunci kosong juga → configured tetap false.
	code, getOut, _ := satusehatCredGet(t, router, token, companyID, merchantID)
	if code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d", code)
	}
	if getOut["data"].(map[string]any)["configured"] != false {
		t.Fatalf("configured should be false, got %v", getOut["data"])
	}
}

// TestInventorySatusehatCredential_Put_EmptySecretKeepsOld — PUT tanpa secret
// mempertahankan secret lama (dibuktikan lewat test sukses) dan menulis
// client_id baru.
func TestInventorySatusehatCredential_Put_EmptySecretKeepsOld(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := satusehatCredRouter(t, ctx, pool, satusehatCredTestKey)
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	stub := satusehatCredStubToken(t, "satu")
	defer stub.Close()

	satusehatCredPut(t, router, token, companyID, merchantID, map[string]any{
		"base_url": stub.URL, "client_id": "lama", "client_secret": "satu",
	})

	code, testOut := satusehatCredTest(t, router, token, companyID, merchantID, nil)
	if code != http.StatusOK {
		t.Fatalf("test expected 200, got %d", code)
	}
	if testOut["data"].(map[string]any)["ok"] != true {
		t.Fatalf("test with old secret should succeed: %v", testOut)
	}

	// PUT dengan secret kosong + client_id baru → secret lama dipertahankan.
	data := satusehatCredPut(t, router, token, companyID, merchantID, map[string]any{
		"base_url": stub.URL, "client_id": "baru", "client_secret": "",
	})
	if data["client_id"] != "baru" {
		t.Fatalf("client_id = %v, want baru", data["client_id"])
	}

	code, testOut = satusehatCredTest(t, router, token, companyID, merchantID, nil)
	if code != http.StatusOK || testOut["data"].(map[string]any)["ok"] != true {
		t.Fatalf("test after keep-secret should succeed (stub still accepts 'satu'): %d %v", code, testOut)
	}
}

// TestInventorySatusehatCredential_Put_FirstTimeRequiresSecret — belum ada
// baris + secret kosong → 400 validation_failed.
func TestInventorySatusehatCredential_Put_FirstTimeRequiresSecret(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := satusehatCredRouter(t, ctx, pool, satusehatCredTestKey)
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	raw, _ := json.Marshal(map[string]any{"base_url": "https://api.satusehat.test", "client_id": "cid", "client_secret": ""})
	rec := accountRequest(router, http.MethodPut, satusehatCredPath(""), token, companyID, merchantID, raw)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("first-time PUT without secret expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["error"] != "validation_failed" {
		t.Fatalf("error = %v", out)
	}
}

// TestInventorySatusehatCredential_Test_OkAndFail — stub 200 → ok true +
// last_test_ok true; stub 401 → ok false "ditolak" (status tetap 200); stub
// mati → ok false "tidak dapat dijangkau".
func TestInventorySatusehatCredential_Test_OkAndFail(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := satusehatCredRouter(t, ctx, pool, satusehatCredTestKey)
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	// Sukses.
	stubOK := satusehatCredStubToken(t, "")
	defer stubOK.Close()
	satusehatCredPut(t, router, token, companyID, merchantID, map[string]any{
		"base_url": stubOK.URL, "client_id": "cid", "client_secret": "s",
	})
	code, out := satusehatCredTest(t, router, token, companyID, merchantID, nil)
	data := out["data"].(map[string]any)
	if code != http.StatusOK || data["ok"] != true || data["message"] != "Koneksi berhasil" {
		t.Fatalf("ok case = %d %v", code, out)
	}
	_, getOut, _ := satusehatCredGet(t, router, token, companyID, merchantID)
	if getOut["data"].(map[string]any)["last_test_ok"] != true {
		t.Fatalf("last_test_ok should be true, got %v", getOut["data"])
	}

	// Secret ditolak (401).
	stub401 := satusehatCredStubToken(t, "bukan-ini")
	defer stub401.Close()
	satusehatCredPut(t, router, token, companyID, merchantID, map[string]any{
		"base_url": stub401.URL, "client_id": "cid", "client_secret": "salah",
	})
	code, out = satusehatCredTest(t, router, token, companyID, merchantID, nil)
	data = out["data"].(map[string]any)
	if code != http.StatusOK || data["ok"] != false || !strings.Contains(data["message"].(string), "ditolak") {
		t.Fatalf("401 case = %d %v", code, out)
	}

	// Stub mati (server ditutup).
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	satusehatCredPut(t, router, token, companyID, merchantID, map[string]any{
		"base_url": deadURL, "client_id": "cid", "client_secret": "s",
	})
	code, out = satusehatCredTest(t, router, token, companyID, merchantID, nil)
	data = out["data"].(map[string]any)
	if code != http.StatusOK || data["ok"] != false || !strings.Contains(data["message"].(string), "tidak dapat dijangkau") {
		t.Fatalf("dead-stub case = %d %v", code, out)
	}
}

// TestInventorySatusehatCredential_RequiresPermission — tanpa izin
// inventory.item.manage → 403 di ketiga endpoint.
func TestInventorySatusehatCredential_RequiresPermission(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := satusehatCredRouter(t, ctx, pool, satusehatCredTestKey)
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	if _, err := pool.Exec(ctx, `DELETE FROM core.role_permission rp
		USING core.role r, core.permission p
		WHERE rp.role_id = r.id AND rp.permission_id = p.id
		  AND r.name = 'Owner' AND r.is_system AND p.code = 'inventory.item.manage'`); err != nil {
		t.Fatalf("revoke permission: %v", err)
	}

	raw, _ := json.Marshal(map[string]any{"base_url": "https://api.satusehat.test", "client_id": "cid", "client_secret": "s"})
	cases := []struct {
		method, path string
		body         []byte
	}{
		{http.MethodGet, satusehatCredPath(""), nil},
		{http.MethodPut, satusehatCredPath(""), raw},
		{http.MethodPost, satusehatCredPath("/test"), nil},
	}
	for _, tc := range cases {
		rec := accountRequest(router, tc.method, tc.path, token, companyID, merchantID, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s without permission expected 403, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}
