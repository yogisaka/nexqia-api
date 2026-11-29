//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Gizi G2 katalog pangan tests (plan 2026-11-28-gizi-stunting-g2 Task 2, spec
// §6). Fixture inserts the active edition + 5 items + 9 nutrient values with
// SQL langsung; each test gets its own Postgres container so fixed UUIDs are
// safe. Expectations are computed from the contract/DDL, not from handlers.

const giziCatalogEdition = "tkpi-2017" // seeded active by migration 000112

// seedFoodCatalogFixture seeds the catalog fixture and an owner with
// master.food_catalog.view; returns the tenant triple.
func seedFoodCatalogFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, label string) (companyID, merchantID, token string) {
	t.Helper()
	compID, merchID, _, tok := noSeedEnv(t, ctx, pool, router, label)
	companyID, merchantID, token = compID, merchID, tok
	// Owner system role sudah memegang master.food_catalog.view via
	// migration 000112 (grant ke role 'Owner' is_system).
	// Edition: migration 000112 already inserts the active one; idempotent.
	if _, err := pool.Exec(ctx, `INSERT INTO ref.food_catalog_edition
		(source_version, source_name, attribution, is_active) VALUES ($1, 'TKPI 2017', 'Kemenkes RI', true)
		ON CONFLICT (source_version) DO NOTHING`, giziCatalogEdition); err != nil {
		t.Fatalf("seed edition: %v", err)
	}
	items := []struct {
		id, code, name, group, kind string
		bdd                         string
	}{
		{"a1000000-0000-0000-0000-000000000001", "AR001", "Beras giling, mentah", "serealia", "R", "100.00"},
		{"a1000000-0000-0000-0000-000000000002", "AR002", "Beras merah", "serealia", "R", "100.00"},
		{"a1000000-0000-0000-0000-000000000003", "AR003", "Beras pecah", "serealia", "R", "100.00"},
		{"a1000000-0000-0000-0000-000000000004", "SG001", "Bayam hijau", "sayuran", "R", "85.00"},
		{"a1000000-0000-0000-0000-000000000005", "BU001", "Pisang ambon mentah", "buah", "R", "60.00"},
	}
	for _, it := range items {
		if _, err := pool.Exec(ctx, `INSERT INTO ref.food_item
			(id, code, source_version, name, group_code, kind, bdd_pct)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			it.id, it.code, giziCatalogEdition, it.name, it.group, it.kind, it.bdd); err != nil {
			t.Fatalf("seed food_item %s: %v", it.code, err)
		}
	}
	// 9 nutrient rows: AR001/AR002 full analytical, AR003 energi NULL imputed,
	// SG001 energi NULL analytical, BU001 full analytical.
	values := []struct {
		item, code string
		value      *string
		valueType  string
	}{
		{"a1000000-0000-0000-0000-000000000001", "energi", strPtr("357.0000"), "analytical"},
		{"a1000000-0000-0000-0000-000000000001", "protein", strPtr("8.4000"), "analytical"},
		{"a1000000-0000-0000-0000-000000000002", "energi", strPtr("355.0000"), "analytical"},
		{"a1000000-0000-0000-0000-000000000002", "protein", strPtr("7.5000"), "analytical"},
		{"a1000000-0000-0000-0000-000000000003", "energi", nil, "imputed"},
		{"a1000000-0000-0000-0000-000000000004", "energi", nil, "analytical"},
		{"a1000000-0000-0000-0000-000000000004", "protein", strPtr("3.0000"), "analytical"},
		{"a1000000-0000-0000-0000-000000000005", "energi", strPtr("99.0000"), "analytical"},
		{"a1000000-0000-0000-0000-000000000005", "protein", strPtr("1.0000"), "analytical"},
	}
	for _, v := range values {
		if _, err := pool.Exec(ctx, `INSERT INTO ref.food_nutrient_value
			(food_item_id, nutrient_code, value, value_type, source_version)
			VALUES ($1, $2, $3, $4, $5)`,
			v.item, v.code, v.value, v.valueType, giziCatalogEdition); err != nil {
			t.Fatalf("seed nutrient %s/%s: %v", v.item, v.code, err)
		}
	}
	// Harga AR001: 18500 per 1000 g → price_per_100g = 18500/1000*100 = 1850.
	if _, err := pool.Exec(ctx, `INSERT INTO clinical.merchant_food_price
		(company_id, merchant_id, food_item_id, price, gram_per_unit)
		VALUES ($1, $2, 'a1000000-0000-0000-0000-000000000001', 18500.00, 1000.00)`,
		companyID, merchantID); err != nil {
		t.Fatalf("seed price: %v", err)
	}
	return companyID, merchantID, token
}

func strPtr(s string) *string { return &s }

// TestFoodItemsListMetaTotal — meta.total counts the filtered set, not the
// page: no filter → 5, group=serealia → 3.
func TestFoodItemsListMetaTotal(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "meta")

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
	}
	meta := resp["meta"].(map[string]any)
	if meta["total"].(float64) != 5 || meta["limit"].(float64) != 20 || meta["offset"].(float64) != 0 {
		t.Fatalf("meta = %v, want total 5 limit 20 offset 0", meta)
	}
	if len(resp["data"].([]any)) != 5 {
		t.Fatalf("page len = %d, want 5", len(resp["data"].([]any)))
	}
	// ORDER BY group_code, code (kontrak): buah < sayuran < serealia
	// alfabetis → item pertama BU001, terakhir AR001..AR003.
	first := resp["data"].([]any)[0].(map[string]any)
	if first["code"] != "BU001" || first["group_code"] != "buah" || first["bdd_pct"] != "60.00" {
		t.Fatalf("list[0] = %v", first)
	}
	// AR001 (urut serealia pertama setelah buah+sayuran, dianalisa):
	// energi 357, protein 8.4 (kontrak, angka JSON).
	last := resp["data"].([]any)[2].(map[string]any)
	if last["code"] != "AR001" || last["energi_kcal"].(float64) != 357 || last["protein_g"].(float64) != 8.4 {
		t.Fatalf("list[4] = %v", last)
	}

	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items?group=serealia", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered list = %d: %s", rec.Code, rec.Body.String())
	}
	meta = resp["meta"].(map[string]any)
	if meta["total"].(float64) != 3 || len(resp["data"].([]any)) != 3 {
		t.Fatalf("serealia meta = %v, page = %d", meta, len(resp["data"].([]any)))
	}
}

// TestFoodItemsListSearch — search matches name OR code; NULL energi renders
// as null (SG001, AR003 tidak dianalisa pada kolom energi).
func TestFoodItemsListSearch(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "search")

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items?search=beras", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("search = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].([]any)
	if resp["meta"].(map[string]any)["total"].(float64) != 3 || len(data) != 3 {
		t.Fatalf("search beras: total %v, page %d", resp["meta"], len(data))
	}

	// Pencarian kode.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items?search=BU001", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK || len(resp["data"].([]any)) != 1 {
		t.Fatalf("search code = %d: %s", rec.Code, rec.Body.String())
	}
	item := resp["data"].([]any)[0].(map[string]any)
	if item["code"] != "BU001" || item["energi_kcal"].(float64) != 99 {
		t.Fatalf("code hit = %v", item)
	}
	// SG001: energi null, protein 3.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items?search=SG001", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("search SG001 = %d: %s", rec.Code, rec.Body.String())
	}
	sg := resp["data"].([]any)[0].(map[string]any)
	if sg["energi_kcal"] != nil || sg["protein_g"].(float64) != 3 {
		t.Fatalf("SG001 = %v (energi must be null)", sg)
	}
}

// TestFoodItemDetailNotFound — kode di luar edisi aktif → 404 flat.
func TestFoodItemDetailNotFound(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "nf")

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items/ZZ999", token, companyID, merchantID, nil)
	if rec.Code != http.StatusNotFound || resp["error"] != "Item katalog tidak ditemukan" {
		t.Fatalf("not found = %d %v", rec.Code, resp)
	}
}

// TestFoodItemDetailImputedNull — detail AR003: nilai energi imputed → value
// null + value_type imputed (FE bertanda ≈ bila != analytical); detail AR001
// memuat harga merchant dengan price_per_100g = 18500/1000*100 = 1850.
func TestFoodItemDetailImputedNull(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "imp")

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items/AR003", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d: %s", rec.Code, rec.Body.String())
	}
	item := resp["data"].(map[string]any)
	if item["code"] != "AR003" || item["source_version"] != giziCatalogEdition || item["glossary"] != nil {
		t.Fatalf("detail base = %v", item)
	}
	nutrients := item["nutrients"].([]any)
	if len(nutrients) != 1 {
		t.Fatalf("nutrients = %d rows, want 1", len(nutrients))
	}
	n := nutrients[0].(map[string]any)
	if n["code"] != "energi" || n["value"] != nil || n["value_type"] != "imputed" {
		t.Fatalf("imputed nutrient = %v", n)
	}

	// Detail dengan harga + nullable fields.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items/AR001", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail AR001 = %d: %s", rec.Code, rec.Body.String())
	}
	ar1 := resp["data"].(map[string]any)
	price := ar1["price"].(map[string]any)
	if price["price"].(float64) != 18500 || price["gram_per_unit"].(float64) != 1000 || price["price_per_100g"].(float64) != 1850 {
		t.Fatalf("price = %v, want 1850 per 100g", price)
	}
}

// TestFoodItemsForbiddenTanpaIzin — user tanpa master.food_catalog.view → 403.
func TestFoodItemsForbiddenTanpaIzin(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, _ := seedFoodCatalogFixture(t, ctx, pool, router, "forb")
	none := cfSeedUserWithPerms(t, ctx, pool, router, companyID, merchantID, "gz.catalog.noperm")

	rec, _ := cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items", none, companyID, merchantID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("list no-perm = %d, want 403", rec.Code)
	}
	rec, _ = cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items/AR001", none, companyID, merchantID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("detail no-perm = %d, want 403", rec.Code)
	}
}

// TestFoodPriceUpsertRoundtrip — PUT AR001 (konflik dengan baris seed 18500/
// 1000) harus update: harga baru 12000/500 → price_per_100g = 12000/500×100
// = 2400; PUT AR002 (belum ada baris) insert: 50000/1000 → 5000. Nilai DB
// dicek langsung dari pool.
func TestFoodPriceUpsertRoundtrip(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "price")

	rec, resp := cfDo(t, router, http.MethodPut, "/api/v1/clinical/food-items/AR001/price", token, companyID, merchantID,
		map[string]any{"price": 12000.00, "gram_per_unit": 500.00})
	if rec.Code != http.StatusOK {
		t.Fatalf("update price = %d: %s", rec.Code, rec.Body.String())
	}
	if resp["price"].(float64) != 12000 || resp["gram_per_unit"].(float64) != 500 || resp["price_per_100g"].(float64) != 2400 {
		t.Fatalf("update resp = %v, want 2400 per 100g", resp)
	}
	var price, gram string
	if err := pool.QueryRow(ctx, `SELECT price::text, gram_per_unit::text FROM clinical.merchant_food_price
		WHERE merchant_id = $1 AND food_item_id = 'a1000000-0000-0000-0000-000000000001'`,
		merchantID).Scan(&price, &gram); err != nil {
		t.Fatalf("read updated row: %v", err)
	}
	if price != "12000.00" || gram != "500.00" {
		t.Fatalf("row = %s/%s, want 12000.00/500.00", price, gram)
	}

	// Insert baru (AR002 belum punya baris harga).
	rec, resp = cfDo(t, router, http.MethodPut, "/api/v1/clinical/food-items/AR002/price", token, companyID, merchantID,
		map[string]any{"price": 50000.00, "gram_per_unit": 1000.00})
	if rec.Code != http.StatusOK {
		t.Fatalf("insert price = %d: %s", rec.Code, rec.Body.String())
	}
	if resp["price_per_100g"].(float64) != 5000 {
		t.Fatalf("insert resp = %v, want 5000 per 100g", resp)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM clinical.merchant_food_price
		WHERE merchant_id = $1 AND food_item_id = 'a1000000-0000-0000-0000-000000000002'`,
		merchantID).Scan(&price); err != nil {
		t.Fatalf("count AR002: %v", err)
	}
	if price != "1" {
		t.Fatalf("AR002 rows = %s, want 1", price)
	}
}

// TestFoodPriceValidation400 — price/gram kosong atau nol → 400 flat dengan
// pesan kontrak.
func TestFoodPriceValidation400(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "val400")

	cases := []map[string]any{
		{},
		{"price": 18500.00},
		{"gram_per_unit": 1000.00},
		{"price": 0, "gram_per_unit": 1000.00},
		{"price": 18500.00, "gram_per_unit": 0},
	}
	for i, body := range cases {
		rec, resp := cfDo(t, router, http.MethodPut, "/api/v1/clinical/food-items/AR001/price", token, companyID, merchantID, body)
		if rec.Code != http.StatusBadRequest || resp["error"] != "Harga dan berat per satuan wajib lebih dari 0" {
			t.Fatalf("case %d = %d %v, want 400 flat", i, rec.Code, resp)
		}
	}
}

// TestFoodPriceForbidden — user dengan master.food_catalog.view TAPI tanpa
// master.food_price.manage → 403 (review focus #5).
func TestFoodPriceForbidden(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, _ := seedFoodCatalogFixture(t, ctx, pool, router, "priceforb")
	viewOnly := cfSeedUserWithPerms(t, ctx, pool, router, companyID, merchantID, "gz.price.viewonly", "master.food_catalog.view")

	rec, _ := cfDo(t, router, http.MethodPut, "/api/v1/clinical/food-items/AR001/price", viewOnly, companyID, merchantID,
		map[string]any{"price": 18500.00, "gram_per_unit": 1000.00})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("price view-only = %d, want 403", rec.Code)
	}
}
