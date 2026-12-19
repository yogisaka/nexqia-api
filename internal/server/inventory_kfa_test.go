//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestInventoryKFA_* — proxy pencarian pabrik KFA (manufaktur-management
// plan-02 Task 3, spec §5.3): agregasi farmasi v2 + alkes v3, validasi q,
// kredensial belum diisi, upstream gagal, tanpa bocor secret/token, izin.
// Upstream di-stub dengan SATU httptest.Server melayani token + kedua
// endpoint produk; kredensial company disimpan lewat PUT Task 2 dengan
// base_url = URL stub.

func kfaSearchRouter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) *gin.Engine {
	t.Helper()
	return satusehatCredRouter(t, ctx, pool, key)
}

func kfaSearchPath(q string) string {
	return "/api/v1/inventory/manufacturers/kfa-search?q=" + q
}

// kfaSearchStub melayani /oauth2/v1/accesstoken, /kfa-v2/products/all,
// /kfa-v3/alkes/products. Status/body produk dikonfigurasi per test.
func kfaSearchStub(t *testing.T, farmasiStatus int, farmasiBody string, alkesStatus int, alkesBody string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/oauth2/v1/accesstoken":
			_, _ = w.Write([]byte(`{"access_token":"stub-token","expires_in":3600}`))
		case r.URL.Path == "/kfa-v2/products/all":
			w.WriteHeader(farmasiStatus)
			_, _ = w.Write([]byte(farmasiBody))
		case r.URL.Path == "/kfa-v3/alkes/products":
			w.WriteHeader(alkesStatus)
			_, _ = w.Write([]byte(alkesBody))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// kfaSearchSeed membuat tenant + router dan menyimpan kredensial company
// dengan base_url = URL stub (PUT Task 2).
func kfaSearchSeed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, stubURL string) (companyID, merchantID, token string) {
	t.Helper()
	companyID, merchantID, token = satusehatCredSeed(t, ctx, pool, router)
	satusehatCredPut(t, router, token, companyID, merchantID, map[string]any{
		"base_url": stubURL, "client_id": "cid", "client_secret": "rahasia-abc123",
	})
	return companyID, merchantID, token
}

func kfaSearchDo(t *testing.T, router *gin.Engine, token, companyID, merchantID, q string) (int, string) {
	t.Helper()
	path := "/api/v1/inventory/manufacturers/kfa-search"
	if q != "" {
		path += "?q=" + q
	}
	rec := accountRequest(router, http.MethodGet, path, token, companyID, merchantID, nil)
	return rec.Code, rec.Body.String()
}

func kfaSearchDecode(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("decode response: %v — raw: %s", err, raw)
	}
	return resp.Data
}

const (
	kfaFarmasiFixture = `{"items":{"data":[` +
		`{"manufacturer":"PT Sanbe Farma","nama_dagang":"Sanmol Tab","produksi_buatan":"lokal"},` +
		`{"manufacturer":" pt sanbe farma ","nama_dagang":"Trimopan","produksi_buatan":"lokal"},` +
		`{"manufacturer":null,"nama_dagang":"Tanpa Pabrik","produksi_buatan":"lokal"}]}}`
	kfaAlkesFixture = `{"data":[` +
		`{"manufacturer":"SYSMEX CORPORATION.","nama_dagang":"XP-100","manufacturer_country":{"code":"JP","name":"Japan"}},` +
		`{"manufacturer":"PT Sanbe Farma","nama_dagang":"Alat S","manufacturer_country":{"code":"ID","name":"Indonesia"}}]}`
)

// TestInventoryKFA_Search_Results @AC-1 — dedup (trim/lowercase), jumlah produk
// gabungan, negara alkes menang, farmasi lokal → "ID", manufacturer null
// dilewati, urutan product_count DESC.
// Hitungan ekspektasi dari definisi kontrak: farmasi PT Sanbe Farma (2: "PT
// Sanbe Farma" + " sanbe farma " — dedup kunci sama) + alkes PT Sanbe Farma
// (1) = product_count 3; SYSMEX hanya alkes = 1.
func TestInventoryKFA_Search_Results(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := kfaSearchRouter(t, ctx, pool, satusehatCredTestKey)
	stub := kfaSearchStub(t, http.StatusOK, kfaFarmasiFixture, http.StatusOK, kfaAlkesFixture)
	defer stub.Close()
	companyID, merchantID, token := kfaSearchSeed(t, ctx, pool, router, stub.URL)

	code, raw := kfaSearchDo(t, router, token, companyID, merchantID, "paracetamol")
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", code, raw)
	}
	data := kfaSearchDecode(t, raw)
	if len(data) != 2 {
		t.Fatalf("expected 2 kandidat, got %d: %s", len(data), raw)
	}
	first := data[0]
	if first["name"] != "PT Sanbe Farma" {
		t.Fatalf("kandidat pertama = %v, want PT Sanbe Farma", first["name"])
	}
	if first["product_count"].(float64) != 3 {
		t.Fatalf("PT Sanbe Farma product_count = %v, want 3", first["product_count"])
	}
	if first["country"] != "ID" {
		t.Fatalf("PT Sanbe Farma country = %v, want ID (alkes menang)", first["country"])
	}
	second := data[1]
	if second["name"] != "SYSMEX CORPORATION." || second["product_count"].(float64) != 1 || second["country"] != "JP" {
		t.Fatalf("SYSMEX kandidat = %v", second)
	}
}

// TestInventoryKFA_Search_NotConfigured @AC-2 — tanpa baris kredensial → 503.
func TestInventoryKFA_Search_NotConfigured(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := kfaSearchRouter(t, ctx, pool, satusehatCredTestKey)
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	code, raw := kfaSearchDo(t, router, token, companyID, merchantID, "paracetamol")
	if code != http.StatusServiceUnavailable || !strings.Contains(raw, "satusehat_not_configured") {
		t.Fatalf("expected 503 satusehat_not_configured, got %d: %s", code, raw)
	}
}

// TestInventoryKFA_Search_KeyMissing @AC-3 — kunci enkripsi kosong → 503.
func TestInventoryKFA_Search_KeyMissing(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := kfaSearchRouter(t, ctx, pool, "")
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	code, raw := kfaSearchDo(t, router, token, companyID, merchantID, "paracetamol")
	if code != http.StatusServiceUnavailable || !strings.Contains(raw, "credential_key_missing") {
		t.Fatalf("expected 503 credential_key_missing, got %d: %s", code, raw)
	}
}

// TestInventoryKFA_Search_Validation @AC-4 — q=ab dan tanpa q → 400 (bukan 404).
func TestInventoryKFA_Search_Validation(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := kfaSearchRouter(t, ctx, pool, satusehatCredTestKey)
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	code, raw := kfaSearchDo(t, router, token, companyID, merchantID, "ab")
	if code != http.StatusBadRequest || !strings.Contains(raw, "validation_failed") {
		t.Fatalf("q=ab expected 400 validation_failed, got %d: %s", code, raw)
	}
	code, raw = kfaSearchDo(t, router, token, companyID, merchantID, "")
	if code != http.StatusBadRequest || code == http.StatusNotFound || !strings.Contains(raw, "validation_failed") {
		t.Fatalf("tanpa q expected 400 validation_failed (bukan 404), got %d: %s", code, raw)
	}
}

// TestInventoryKFA_Search_UpstreamDown @AC-5 — kedua endpoint produk 500 → 502.
func TestInventoryKFA_Search_UpstreamDown(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := kfaSearchRouter(t, ctx, pool, satusehatCredTestKey)
	stub := kfaSearchStub(t, http.StatusInternalServerError, `{"error":"x"}`, http.StatusInternalServerError, `{"error":"x"}`)
	defer stub.Close()
	companyID, merchantID, token := kfaSearchSeed(t, ctx, pool, router, stub.URL)

	code, raw := kfaSearchDo(t, router, token, companyID, merchantID, "paracetamol")
	if code != http.StatusBadGateway || !strings.Contains(raw, "satusehat_unavailable") {
		t.Fatalf("expected 502 satusehat_unavailable, got %d: %s", code, raw)
	}
}

// TestInventoryKFA_Search_Partial @AC-6 — farmasi 500, alkes 200 → 200 dengan
// kandidat alkes saja (SYSMEX 1, PT Sanbe Farma 1).
func TestInventoryKFA_Search_Partial(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := kfaSearchRouter(t, ctx, pool, satusehatCredTestKey)
	stub := kfaSearchStub(t, http.StatusInternalServerError, ``, http.StatusOK, kfaAlkesFixture)
	defer stub.Close()
	companyID, merchantID, token := kfaSearchSeed(t, ctx, pool, router, stub.URL)

	code, raw := kfaSearchDo(t, router, token, companyID, merchantID, "hematologi")
	if code != http.StatusOK {
		t.Fatalf("expected 200 partial, got %d: %s", code, raw)
	}
	data := kfaSearchDecode(t, raw)
	if len(data) != 2 {
		t.Fatalf("expected 2 kandidat alkes, got %d: %s", len(data), raw)
	}
	if data[0]["name"] != "PT Sanbe Farma" || data[0]["product_count"].(float64) != 1 {
		t.Fatalf("kandidat pertama = %v", data[0])
	}
	if data[1]["name"] != "SYSMEX CORPORATION." {
		t.Fatalf("kandidat kedua = %v", data[1])
	}
}

// TestInventoryKFA_Search_NoSecretInResponse @AC-7 — body respons tidak memuat
// client_secret maupun token akses.
func TestInventoryKFA_Search_NoSecretInResponse(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := kfaSearchRouter(t, ctx, pool, satusehatCredTestKey)
	stub := kfaSearchStub(t, http.StatusOK, kfaFarmasiFixture, http.StatusOK, kfaAlkesFixture)
	defer stub.Close()
	companyID, merchantID, token := kfaSearchSeed(t, ctx, pool, router, stub.URL)

	code, raw := kfaSearchDo(t, router, token, companyID, merchantID, "paracetamol")
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", code, raw)
	}
	for _, secret := range []string{"client_secret", "rahasia-abc123", "stub-token"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("respons memuat %q: %s", secret, raw)
		}
	}
}

// TestInventoryKFA_Search_RequiresPermission @AC-8 — tanpa izin
// inventory.item.manage → 403.
func TestInventoryKFA_Search_RequiresPermission(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := kfaSearchRouter(t, ctx, pool, satusehatCredTestKey)
	companyID, merchantID, token := satusehatCredSeed(t, ctx, pool, router)

	if _, err := pool.Exec(ctx, `DELETE FROM core.role_permission rp
		USING core.role r, core.permission p
		WHERE rp.role_id = r.id AND rp.permission_id = p.id
		  AND r.name = 'Owner' AND r.is_system AND p.code = 'inventory.item.manage'`); err != nil {
		t.Fatalf("revoke permission: %v", err)
	}

	code, _ := kfaSearchDo(t, router, token, companyID, merchantID, "paracetamol")
	if code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", code)
	}
}
