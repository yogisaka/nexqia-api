//go:build integration

package server_test

import (
	"context"
	"math"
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

	// Katalog utuh FE: limit 1000 diterima (helper catalogLimitOffset);
	// di atas 1000 di-clamp ke 1000 (bukan fallback default 20 → 429 burst).
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items?limit=1000", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("limit=1000 list = %d: %s", rec.Code, rec.Body.String())
	}
	meta = resp["meta"].(map[string]any)
	if meta["limit"].(float64) != 1000 {
		t.Fatalf("limit=1000 meta = %v, want limit 1000", meta)
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/food-items?limit=1500", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("limit=1500 list = %d: %s", rec.Code, rec.Body.String())
	}
	meta = resp["meta"].(map[string]any)
	if meta["limit"].(float64) != 1000 {
		t.Fatalf("limit=1500 meta = %v, want clamped limit 1000", meta)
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

// --- Preskripsi multi-paket + override G2 Task 6 (spec §5.2 #11-13) ---

// gzWant membandingkan angka JSON (gzNum) dengan ekspektasi kontrak
// (toleransi 1e-6; nilai numeric(10,3) dirender float).
func gzWant(t *testing.T, v any, want float64, label string) {
	t.Helper()
	if f := gzNum(t, v); math.Abs(f-want) > 1e-6 {
		t.Fatalf("%s = %v, want %v", label, f, want)
	}
}

// gzSeedOrder menyiapkan tenant + admission + order aktif (fixture bersama
// Task 6). Returns order id.
func gzSeedOrder(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, token, companyID, merchantID, label string) string {
	t.Helper()
	_, admissionID := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, label)
	dietID := noSeedDiet(t, ctx, pool, companyID, merchantID, "GZ-"+label+"-DIET", true)
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders", token, companyID, merchantID, map[string]any{
		"admission_id": admissionID, "diet_type_id": dietID, "route": "oral",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed order = %d: %s", rec.Code, rec.Body.String())
	}
	return resp["data"].(map[string]any)["id"].(string)
}

// gzSeedPackage membuat paket via API (Task 5 endpoint) dan mengembalikan id.
func gzSeedPackage(t *testing.T, router *gin.Engine, token, companyID, merchantID, name, kind string, items any) string {
	t.Helper()
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID,
		map[string]any{"name": name, "kind": kind, "items": items})
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed package %s = %d: %s", name, rec.Code, rec.Body.String())
	}
	return resp["data"].(map[string]any)["id"].(string)
}

// TestNutritionOrderPackagesSnapshot — 2 paket → grand_totals = Σ snapshot;
// snapshot beku (ubah katalog SETELAH insert tidak mengubah angka — review
// focus #2); hapus baris → snapshot cascade + grand_totals turun.
//
// Hitungan dari fixture (per 100 g BDD): paket A = AR001 100 g + AR002 200 g
// → energi/portion = 357×1 + 355×2 = 1067, protein = 8.4 + 7.5×2 = 23.4;
// servings 2 → snapshot energi 2134.000, protein 46.800. Paket B = BU001
// 100 g → energi 99, protein 1; servings 1. Grand = energi 2233, protein 47.8.
func TestNutritionOrderPackagesSnapshot(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "snap")
	orderID := gzSeedOrder(t, ctx, pool, router, token, companyID, merchantID, "snap")

	pkgA := gzSeedPackage(t, router, token, companyID, merchantID, "PMT A", "pmt", []map[string]any{
		{"code": "AR001", "grams": 100.0}, {"code": "AR002", "grams": 200.0},
	})
	pkgB := gzSeedPackage(t, router, token, companyID, merchantID, "BU Snack", "mpasi", []map[string]any{
		{"code": "BU001", "grams": 100.0},
	})

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders/"+orderID+"/packages", token, companyID, merchantID,
		map[string]any{"package_id": pkgA, "servings_per_day": 2.0})
	if rec.Code != http.StatusCreated {
		t.Fatalf("attach A = %d: %s", rec.Code, rec.Body.String())
	}
	added := resp["data"].(map[string]any)
	rowA := added["id"].(string)
	if added["package_name"] != "PMT A" || added["kind"] != "pmt" {
		t.Fatalf("attach A echo = %v", added)
	}
	gzWant(t, added["servings_per_day"], 2, "servings_per_day")

	if rec, _ = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders/"+orderID+"/packages", token, companyID, merchantID,
		map[string]any{"package_id": pkgB, "servings_per_day": 1.0}); rec.Code != http.StatusCreated {
		t.Fatalf("attach B = %d: %s", rec.Code, rec.Body.String())
	}

	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-orders/"+orderID, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get order = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].(map[string]any)
	packages := data["packages"].([]any)
	if len(packages) != 2 {
		t.Fatalf("packages = %d rows, want 2", len(packages))
	}
	pA := packages[0].(map[string]any)
	if pA["package_id"] != pkgA || pA["package_name"] != "PMT A" {
		t.Fatalf("package row A = %v", pA)
	}
	nutrients := pA["nutrients"].([]any)
	if len(nutrients) != 2 {
		t.Fatalf("A nutrients = %d, want 2 (energi+protein)", len(nutrients))
	}
	n0 := nutrients[0].(map[string]any) // energi sort pertama
	if n0["nutrient_code"] != "energi" {
		t.Fatalf("A nutrient[0] = %v", n0)
	}
	gzWant(t, n0["value_per_day"], 2134, "A energi_per_day")

	grand := data["grand_totals"].([]any)
	if len(grand) != 2 {
		t.Fatalf("grand_totals = %d, want 2", len(grand))
	}
	g0 := grand[0].(map[string]any)
	if g0["nutrient_code"] != "energi" {
		t.Fatalf("grand[0] = %v", g0)
	}
	gzWant(t, g0["value_per_day"], 2233, "grand energi")

	// Snapshot beku: naikkan nilai katalog AR001 energi 357 → 999 SETELAH
	// insert; snapshot + grand_totals tidak boleh berubah (spec §5.2 #12).
	if _, err := pool.Exec(ctx, `UPDATE ref.food_nutrient_value SET value = '999.0000'
		WHERE food_item_id = 'a1000000-0000-0000-0000-000000000001' AND nutrient_code = 'energi'`); err != nil {
		t.Fatalf("bump catalog: %v", err)
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-orders/"+orderID, token, companyID, merchantID, nil)
	g0 = resp["data"].(map[string]any)["grand_totals"].([]any)[0].(map[string]any)
	gzWant(t, g0["value_per_day"], 2233, "grand energi after catalog bump")

	// DELETE baris A → 204; snapshot cascade; grand_totals hanya paket B.
	if rec, _ = cfDo(t, router, http.MethodDelete, "/api/v1/clinical/nutrition-orders/"+orderID+"/packages/"+rowA, token, companyID, merchantID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete row A = %d: %s", rec.Code, rec.Body.String())
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-orders/"+orderID, token, companyID, merchantID, nil)
	data = resp["data"].(map[string]any)
	if len(data["packages"].([]any)) != 1 {
		t.Fatalf("packages after delete = %d, want 1", len(data["packages"].([]any)))
	}
	g0 = data["grand_totals"].([]any)[0].(map[string]any)
	gzWant(t, g0["value_per_day"], 99, "grand energi after delete")
}

// TestNutritionOrderPackagesInactiveOrder400 — order completed → attach paket
// 400 {"error":"Order tidak aktif"} (kontrak Task 6).
func TestNutritionOrderPackagesInactiveOrder400(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "inact")
	orderID := gzSeedOrder(t, ctx, pool, router, token, companyID, merchantID, "inact")
	if rec, _ := cfDo(t, router, http.MethodPatch, "/api/v1/clinical/nutrition-orders/"+orderID, token, companyID, merchantID,
		map[string]any{"status": "completed", "row_version": 1}); rec.Code != http.StatusOK {
		t.Fatalf("complete = %d: %s", rec.Code, rec.Body.String())
	}
	pkgA := gzSeedPackage(t, router, token, companyID, merchantID, "PMT OFF", "pmt", []map[string]any{
		{"code": "AR001", "grams": 100.0},
	})
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders/"+orderID+"/packages", token, companyID, merchantID,
		map[string]any{"package_id": pkgA, "servings_per_day": 2.0})
	if rec.Code != http.StatusBadRequest || resp["error"] != "Order tidak aktif" {
		t.Fatalf("inactive order = %d %v, want 400 flat", rec.Code, resp)
	}
	// servings_per_day <= 0 → 400.
	activeOrder := gzSeedOrder(t, ctx, pool, router, token, companyID, merchantID, "inact2")
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders/"+activeOrder+"/packages", token, companyID, merchantID,
		map[string]any{"package_id": pkgA, "servings_per_day": 0})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("servings 0 = %d %v, want 400", rec.Code, resp)
	}
}

// TestNutritionOrderTargetOverrideReasonRequired400 — reason kosong → 400
// "Alasan wajib diisi" (D-G2-01/02).
func TestNutritionOrderTargetOverrideReasonRequired400(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "ovr400")
	orderID := gzSeedOrder(t, ctx, pool, router, token, companyID, merchantID, "ovr400")

	for _, body := range []map[string]any{
		{"nutrient_code": "energi", "value": 1485.000, "reason": "   ", "kind": "override"},
		{"nutrient_code": "energi", "value": 1485.000, "kind": "override"},
	} {
		rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders/"+orderID+"/target-overrides", token, companyID, merchantID, body)
		if rec.Code != http.StatusBadRequest || resp["error"] != "Alasan wajib diisi" {
			t.Fatalf("reason blank = %d %v, want 400 flat", rec.Code, resp)
		}
	}
}

// TestNutritionOrderTargetOverrideListed — override valid → 201 + tampil di
// GET order (target.overrides, audit created_by/created_at); duplikat
// (order, nutrient, kind) → 409 (UNIQUE 000112 §11); DELETE → 204.
func TestNutritionOrderTargetOverrideListed(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedFoodCatalogFixture(t, ctx, pool, router, "ovr")
	orderID := gzSeedOrder(t, ctx, pool, router, token, companyID, merchantID, "ovr")

	body := map[string]any{
		"nutrient_code": "energi", "value": 1485.000,
		"reason": "BBTB kurang — target dinaikkan +10%", "kind": "override",
	}
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders/"+orderID+"/target-overrides", token, companyID, merchantID, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create override = %d: %s", rec.Code, rec.Body.String())
	}
	ovr := resp["data"].(map[string]any)
	if ovr["nutrient_code"] != "energi" || ovr["kind"] != "override" || ovr["reason"] != body["reason"] {
		t.Fatalf("override echo = %v", ovr)
	}
	overrideID := ovr["id"].(string)
	if _, okBy := ovr["created_by"].(string); !okBy {
		t.Fatalf("created_by = %v, want uuid string", ovr["created_by"])
	}

	// Duplikat (order, nutrient, kind) → 409 flat.
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders/"+orderID+"/target-overrides", token, companyID, merchantID, body)
	if rec.Code != http.StatusConflict || resp["error"] != "Override untuk zat gizi itu sudah ada" {
		t.Fatalf("duplicate override = %d %v", rec.Code, resp)
	}

	// Exception berbeda kind → boleh (UNIQUE menyertakan kind).
	exc := map[string]any{"nutrient_code": "energi", "value": 2000.000, "reason": "kondisi khusus", "kind": "exception"}
	if rec, _ = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders/"+orderID+"/target-overrides", token, companyID, merchantID, exc); rec.Code != http.StatusCreated {
		t.Fatalf("exception create = %d: %s", rec.Code, rec.Body.String())
	}

	// GET order: grand_totals ada + overrides/exceptions terpisah sesuai kind.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-orders/"+orderID, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get order = %d: %s", rec.Code, rec.Body.String())
	}
	target := resp["data"].(map[string]any)["target"].(map[string]any)
	overrides := target["overrides"].([]any)
	exceptions := target["exceptions"].([]any)
	if len(overrides) != 1 || len(exceptions) != 1 {
		t.Fatalf("overrides = %d, exceptions = %d, want 1/1", len(overrides), len(exceptions))
	}
	got := overrides[0].(map[string]any)
	if got["value"].(float64) != 1485 || got["kind"] != "override" {
		t.Fatalf("listed override = %v", got)
	}
	if _, okTS := got["created_at"].(string); !okTS {
		t.Fatalf("created_at = %v, want RFC3339 string", got["created_at"])
	}

	// DELETE override → 204, GET tidak menampilkannya lagi.
	if rec, _ = cfDo(t, router, http.MethodDelete, "/api/v1/clinical/nutrition-orders/"+orderID+"/target-overrides/"+overrideID, token, companyID, merchantID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete override = %d: %s", rec.Code, rec.Body.String())
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-orders/"+orderID, token, companyID, merchantID, nil)
	target = resp["data"].(map[string]any)["target"].(map[string]any)
	if len(target["overrides"].([]any)) != 0 {
		t.Fatalf("overrides after delete = %v", target["overrides"])
	}
}
