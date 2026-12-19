//go:build integration

package server_test

// TestInventoryManufacturer_API_* — CRUD master pabrik (plan-01 Task 4,
// spec 2026-12-07-manufaktur-management §5.2): list paginasi + filter status,
// auto-code MFR-#### berurutan, bentrok kode/nama eksplisit, validasi field,
// patch null-eksplisit + optimistic locking, guard hapus dipakai item,
// detail + seed negara (AC-09: 249 negara, ID pertama).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// mfrEnv boots the integration stack and seeds one tenant owner per test.
// Setiap test integration menyalakan container Postgres + Redis sendiri,
// jadi suffix dan telepon statis unik per test sudah cukup.
func mfrEnv(t *testing.T, suffix, phone string) (context.Context, *pgxpool.Pool, *gin.Engine, string, string, string) {
	t.Helper()
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	// List_Pagination membuat 55 pabrik lewat API — angkat rate limit per-user
	// (pola gzNewRouter / rbac_physician_cleanup_test.go).
	cfg := testConfig()
	cfg.RateLimitAPITokensPerMinute = 6000
	cfg.RateLimitAPIBurst = 1000
	router := server.NewRouter(pool, newTestRedisClient(t, ctx), cfg)
	companyID, merchantID, token := invSeed(t, ctx, pool, router, suffix, phone)
	return ctx, pool, router, companyID, merchantID, token
}

// mfrReq performs an inventory manufacturers request and decodes the JSON body.
func mfrReq(t *testing.T, router *gin.Engine, method, path, token, companyID, merchantID string, body any) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	rec := accountRequest(router, method, path, token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// mfrData extracts the data object of a response.
func mfrData(t *testing.T, status int, want int, out map[string]any) map[string]any {
	t.Helper()
	if status != want {
		t.Fatalf("status = %d, want %d: %v", status, want, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	return data
}

func mfrNum(v any) float64 {
	n, _ := v.(float64)
	return n
}

func mfrStr(v any) string {
	s, _ := v.(string)
	return s
}

// @AC-1 TestInventoryManufacturer_API_List_Pagination — 55 pabrik,
// limit=20&offset=40 → 15 baris, meta.total == 55.
func TestInventoryManufacturer_API_List_Pagination(t *testing.T) {
	_, pool, router, companyID, merchantID, token := mfrEnv(t, "mfrpag", "081234610101")
	for i := 0; i < 55; i++ {
		status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
			map[string]any{"name": fmt.Sprintf("Pabrik Pag %02d", i)})
		mfrData(t, status, http.StatusCreated, out)
	}
	status, out := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers?limit=20&offset=40", token, companyID, merchantID, nil)
	data, _ := out["data"].([]any)
	if status != http.StatusOK || len(data) != 15 {
		t.Fatalf("page 3 expected 15 rows (200), got %d rows, status %d: %v", len(data), status, out)
	}
	meta, _ := out["meta"].(map[string]any)
	if mfrNum(meta["total"]) != 55 || mfrNum(meta["limit"]) != 20 || mfrNum(meta["offset"]) != 40 {
		t.Fatalf("meta = %v, want total 55 limit 20 offset 40", meta)
	}
	_ = pool
}

// @AC-1 TestInventoryManufacturer_API_List_StatusFilter — 1 aktif + 1
// nonaktif; status=active total 1, inactive total 1, bogus → 400.
func TestInventoryManufacturer_API_List_StatusFilter(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrst", "081234610102")
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Aktif"})
	mfrData(t, status, http.StatusCreated, out)
	status, out = mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Nonaktif", "is_active": false})
	mfrData(t, status, http.StatusCreated, out)

	for _, tc := range []struct {
		q    string
		want float64
	}{
		{"?status=active", 1},
		{"?status=inactive", 1},
	} {
		st, out := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers"+tc.q, token, companyID, merchantID, nil)
		meta, _ := out["meta"].(map[string]any)
		if st != http.StatusOK || mfrNum(meta["total"]) != tc.want {
			t.Fatalf("list %q expected total %v, got %d status %v", tc.q, tc.want, st, meta)
		}
	}
	st, out := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers?status=bogus", token, companyID, merchantID, nil)
	if st != http.StatusBadRequest || invErr(out) != "validation_failed" {
		t.Fatalf("status=bogus expected 400 validation_failed, got %d: %v", st, out)
	}
}

// @AC-1 TestInventoryManufacturer_API_Create_AutoCode_Sequential — dua create
// tanpa code → MFR-0001 lalu MFR-0002 (company baru).
func TestInventoryManufacturer_API_Create_AutoCode_Sequential(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfraut", "081234610103")
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Auto Satu"})
	data := mfrData(t, status, http.StatusCreated, out)
	first := mfrStr(data["code"])
	if first != "MFR-0001" {
		t.Fatalf("first auto-code = %q, want MFR-0001", first)
	}
	status, out = mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Auto Dua"})
	data = mfrData(t, status, http.StatusCreated, out)
	second := mfrStr(data["code"])
	if second != "MFR-0002" || second == first {
		t.Fatalf("second auto-code = %q, want MFR-0002 distinct from %q", second, first)
	}
}

// @AC-1 TestInventoryManufacturer_API_Create_ManualCode_Conflict — kode
// "ABC-1" dua kali → 409 manufacturer_code_exists; nama sama → 409
// manufacturer_exists.
func TestInventoryManufacturer_API_Create_ManualCode_Conflict(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrcon", "081234610104")
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Kode", "code": "ABC-1"})
	mfrData(t, status, http.StatusCreated, out)

	status, out = mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Kode Lain", "code": "ABC-1"})
	if status != http.StatusConflict || invErr(out) != "manufacturer_code_exists" {
		t.Fatalf("duplicate code expected 409 manufacturer_code_exists, got %d: %v", status, out)
	}

	status, out = mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Nama"})
	mfrData(t, status, http.StatusCreated, out)
	status, out = mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Nama"})
	if status != http.StatusConflict || invErr(out) != "manufacturer_exists" {
		t.Fatalf("duplicate name expected 409 manufacturer_exists, got %d: %v", status, out)
	}
}

// @AC-1 TestInventoryManufacturer_API_Create_Validation — country tidak
// dikenal → invalid_country; npwp & tanggal salah → validation_failed; tanpa
// name → 400.
func TestInventoryManufacturer_API_Create_Validation(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrval", "081234610105")
	cases := []struct {
		body  map[string]any
		code  string
		class string
	}{
		{map[string]any{"name": "P V", "country": "IDN"}, "invalid_country", "invalid_country"},
		{map[string]any{"name": "P V", "npwp": "12"}, "npwp", "validation_failed"},
		{map[string]any{"name": "P V", "license_valid_until": "31/02/2027"}, "tanggal", "validation_failed"},
		{map[string]any{"code": "ZZ-1"}, "tanpa nama", "validation_failed"},
	}
	for _, tc := range cases {
		st, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID, tc.body)
		if st != http.StatusBadRequest || invErr(out) != tc.class {
			t.Fatalf("case %s expected 400 %s, got %d: %v", tc.code, tc.class, st, out)
		}
	}
}

// @AC-1 TestInventoryManufacturer_API_Patch_NullClears — null mengosongkan
// (row_version 2), patch tanpa field tetap (row_version 3), row_version
// usang → 409 stale_version.
func TestInventoryManufacturer_API_Patch_NullClears(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrpat", "081234610106")
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Patch", "city": "Bandung"})
	data := mfrData(t, status, http.StatusCreated, out)
	id := mfrStr(data["id"])

	status, out = mfrReq(t, router, http.MethodPatch, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID,
		map[string]any{"city": nil, "row_version": 1})
	data = mfrData(t, status, http.StatusOK, out)
	if city, ok := data["city"]; ok && city != nil {
		t.Fatalf("city after null patch = %v, want null", city)
	}
	if mfrNum(data["row_version"]) != 2 {
		t.Fatalf("row_version = %v, want 2", data["row_version"])
	}

	// Patch tanpa field lain: semua nilai tetap, versi naik 1.
	status, out = mfrReq(t, router, http.MethodPatch, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID,
		map[string]any{"row_version": 2})
	data = mfrData(t, status, http.StatusOK, out)
	if mfrStr(data["name"]) != "Pabrik Patch" || mfrNum(data["row_version"]) != 3 {
		t.Fatalf("no-op patch changed data: %v", data)
	}

	// row_version usang → 409 stale_version.
	status, out = mfrReq(t, router, http.MethodPatch, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID,
		map[string]any{"name": "Pabrik Patch Baru", "row_version": 1})
	if status != http.StatusConflict || invErr(out) != "stale_version" {
		t.Fatalf("stale patch expected 409 stale_version, got %d: %v", status, out)
	}
}

// @AC-1 TestInventoryManufacturer_API_Patch_RequiredFields — patch
// {"code":null} / {"name":null} → 400 validation_failed pada field itu,
// SEBELUM sentuh DB; {"city":null} tetap mengosongkan kota (regresi nullable).
func TestInventoryManufacturer_API_Patch_RequiredFields(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrreq", "081234610109")
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Wajib", "code": "MFR-REQ", "city": "Surabaya"})
	data := mfrData(t, status, http.StatusCreated, out)
	id := mfrStr(data["id"])

	for _, tc := range []struct{ key string }{{"code"}, {"name"}} {
		st, out := mfrReq(t, router, http.MethodPatch, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID,
			map[string]any{tc.key: nil, "row_version": 1})
		if st != http.StatusBadRequest || invErr(out) != "validation_failed" {
			t.Fatalf("patch %s:null expected 400 validation_failed, got %d: %v", tc.key, st, out)
		}
		if msg, _ := out["message"].(string); !strings.Contains(msg, tc.key) {
			t.Fatalf("patch %s:null message %q, want mentions field", tc.key, out["message"])
		}
	}

	// Regresi nullable: city tetap bisa dikosongkan via null.
	status, out = mfrReq(t, router, http.MethodPatch, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID,
		map[string]any{"city": nil, "row_version": 1})
	data = mfrData(t, status, http.StatusOK, out)
	if city, ok := data["city"]; ok && city != nil {
		t.Fatalf("city after null patch = %v, want null", city)
	}
}

// @AC-1 TestInventoryManufacturer_API_Delete_InUse — pabrik dipakai 1 item
// nonaktif → 409 manufacturer_in_use (item_count 1); setelah item soft-delete
// → 204 dan GET berikutnya 404.
func TestInventoryManufacturer_API_Delete_InUse(t *testing.T) {
	ctx, pool, router, companyID, merchantID, token := mfrEnv(t, "mfrdel", "081234610107")
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Terpakai"})
	data := mfrData(t, status, http.StatusCreated, out)
	id := mfrStr(data["id"])

	// Item nonaktif tetap dihitung (P-MM-01: is_active item tidak diperhitungkan).
	st, iout, itemID := invCreateItem(t, router, token, companyID, merchantID, "MFRDEL1", map[string]any{
		"manufacturer_id": id, "is_active": false,
		"base_unit_id": invUnitID(t, ctx, pool, "tablet"),
		// Item obat wajib KFA atau non_kfa+alasan (chk_item_kfa) — pakai non-KFA.
		"non_kfa": true, "non_kfa_reason": "uji guard pabrik",
	})
	if st != http.StatusCreated || itemID == "" {
		t.Fatalf("seed item expected 201, got %d: %v", st, iout)
	}

	status, out = mfrReq(t, router, http.MethodDelete, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID, nil)
	if status != http.StatusConflict || invErr(out) != "manufacturer_in_use" {
		t.Fatalf("delete in-use expected 409 manufacturer_in_use, got %d: %v", status, out)
	}
	if mfrNum(out["item_count"]) != 1 {
		t.Fatalf("item_count = %v, want 1", out["item_count"])
	}

	// Soft-delete item, lalu pabrik bisa dihapus.
	st, dout := mfrReq(t, router, http.MethodDelete, "/api/v1/inventory/items/"+itemID, token, companyID, merchantID, nil)
	if st != http.StatusOK && st != http.StatusNoContent && st != http.StatusAccepted {
		t.Fatalf("soft-delete item expected success, got %d: %v", st, dout)
	}
	status, out = mfrReq(t, router, http.MethodDelete, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete expected 204, got %d: %v", status, out)
	}
	status, out = mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID, nil)
	if status != http.StatusNotFound || invErr(out) != "not_found" {
		t.Fatalf("get after delete expected 404 not_found, got %d: %v", status, out)
	}
}

// @AC-9 TestInventoryManufacturer_API_Detail — country "ID" → country_name
// "Indonesia"; seed negara lengkap 249 baris; GET /inventory/countries → 249
// elemen, data[0] = {code ID, name Indonesia}.
func TestInventoryManufacturer_API_Detail(t *testing.T) {
	ctx, pool, router, companyID, merchantID, token := mfrEnv(t, "mfrdet", "081234610108")
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": "Pabrik Detail", "country": "ID"})
	data := mfrData(t, status, http.StatusCreated, out)
	id := mfrStr(data["id"])
	if mfrStr(data["country_name"]) != "Indonesia" {
		t.Fatalf("country_name on create = %v, want Indonesia", data["country_name"])
	}

	status, out = mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID, nil)
	data = mfrData(t, status, http.StatusOK, out)
	if mfrStr(data["country_name"]) != "Indonesia" || mfrNum(data["item_count"]) != 0 {
		t.Fatalf("detail = country_name %v item_count %v, want Indonesia / 0", data["country_name"], data["item_count"])
	}

	// Bukti migrasi seed negara Task 2 berjalan di DB test: 249 baris.
	var count int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM inventory.country").Scan(&count); err != nil {
		t.Fatalf("count inventory.country: %v", err)
	}
	if count != 249 {
		t.Fatalf("inventory.country rows = %d, want 249", count)
	}

	status, out = mfrReq(t, router, http.MethodGet, "/api/v1/inventory/countries", token, companyID, merchantID, nil)
	countries, _ := out["data"].([]any)
	if status != http.StatusOK || len(countries) != 249 {
		t.Fatalf("countries expected 200 with 249 rows, got %d status, %d rows", status, len(countries))
	}
	first, _ := countries[0].(map[string]any)
	if mfrStr(first["code"]) != "ID" || mfrStr(first["name"]) != "Indonesia" {
		t.Fatalf("countries[0] = %v, want {ID, Indonesia}", first)
	}
}
