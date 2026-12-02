//go:build integration

package server_test

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Gizi G2 formulasi paket tests (plan 2026-11-28-gizi-stunting-g2-api Task 5,
// spec §5.6). Fixture reuse seedFoodCatalogFixture (Task 2) + mpasi_group pada
// item + requirement bayi_6_11. Expectations computed from the contract, not
// from handler output:
//   - per-portion energi = 357×50/100 + 355×40/100 + (NULL di-skip) + 99×50/100
//     = 178.5 + 142 + 49.5 = 370.0; × servings 2 = 740.0
//   - per-portion protein = 8.4×0.5 + 7.5×0.4 + 3.0×1.0 + 1.0×0.5 = 10.7;
//     × 2 = 21.4
//   - % = total/target×100: energi 740/400×100 = 185.0; protein 21.4/20×100 = 107.0
//   - MDD = 4 grup mpasi berbeda (pokok, nabati, sayur_a, buah_lain) → "4/8";
//     band 9_11 mdd_min 5 → mdd_met false; mmf_min 4
//   - biaya: hanya AR001 berharga (1850 per 100 g × 50 g = 925; ×2 = 1850);
//     3 item tanpa harga → partial missing_count 3
func seedPackageFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, label string) (companyID, merchantID, token string) {
	t.Helper()
	companyID, merchantID, token = seedFoodCatalogFixture(t, ctx, pool, router, label)
	// mpasi_group per item (grup MDD) — kolom ref.food_item (DDL 000112 §3).
	groups := map[string]string{
		"AR001": "pokok", "AR002": "nabati", "SG001": "sayur_a", "BU001": "buah_lain",
	}
	for code, grp := range groups {
		if _, err := pool.Exec(ctx, `UPDATE ref.food_item SET mpasi_group = $1
			WHERE code = $2 AND source_version = $3`, grp, code, giziCatalogEdition); err != nil {
			t.Fatalf("seed mpasi_group %s: %v", code, err)
		}
	}
	// Requirement bayi_6_11 (target %): energi 400, protein 20.
	reqs := []struct{ code, value string }{
		{"energi", "400.000"}, {"protein", "20.000"},
	}
	for _, r := range reqs {
		if _, err := pool.Exec(ctx, `INSERT INTO ref.nutrient_requirement
			(group_key, nutrient_code, value) VALUES ('bayi_6_11', $1, $2)
			ON CONFLICT (group_key, nutrient_code) DO UPDATE SET value = EXCLUDED.value`,
			r.code, r.value); err != nil {
			t.Fatalf("seed requirement %s: %v", r.code, err)
		}
	}
	return companyID, merchantID, token
}

// packageCreateBody — 4 item (bukan 3): MDD kontrak "4/8" butuh 4 grup mpasi
// berbeda dan 3 item maksimal menghasilkan 3 grup.
func packageCreateBody() map[string]any {
	return map[string]any{
		"name": "Paket Uji G2", "kind": "mpasi", "notes": nil,
		"items": []map[string]any{
			{"code": "AR001", "grams": 50.00},
			{"code": "AR002", "grams": 40.00},
			{"code": "SG001", "grams": 100.00},
			{"code": "BU001", "grams": 50.00},
		},
	}
}

func packageCreate(t *testing.T, router *gin.Engine, token, companyID, merchantID string, body map[string]any) map[string]any {
	t.Helper()
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create package = %d: %s", rec.Code, rec.Body.String())
	}
	return resp["data"].(map[string]any)
}

// TestNutritionPackageCreateAndCompute — create 201 + detail item, list
// meta.total + item_count, compute %AKG + MDD 4/8 + biaya parsial (servings 2).
func TestNutritionPackageCreateAndCompute(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedPackageFixture(t, ctx, pool, router, "pkgcomp")

	pkg := packageCreate(t, router, token, companyID, merchantID, packageCreateBody())
	if pkg["kind"] != "mpasi" || pkg["notes"] != nil || pkg["row_version"].(float64) != 1 {
		t.Fatalf("created = %v", pkg)
	}
	items := pkg["items"].([]any)
	if len(items) != 4 {
		t.Fatalf("items = %d, want 4", len(items))
	}
	first := items[0].(map[string]any)
	if first["code"] != "AR001" || first["grams"].(float64) != 50 || first["price"] == nil {
		t.Fatalf("item[0] = %v (AR001 berharga)", first)
	}

	// List: search nama → total 1, item_count 4.
	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages?search="+url.QueryEscape("Paket Uji"), token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
	}
	if resp["meta"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("list meta = %v", resp["meta"])
	}
	row := resp["data"].([]any)[0].(map[string]any)
	if row["item_count"].(float64) != 4 || row["kind"] != "mpasi" {
		t.Fatalf("list row = %v", row)
	}

	// Detail by id: item + harga per item.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages/"+pkg["id"].(string), token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d: %s", rec.Code, rec.Body.String())
	}
	detail := resp["data"].(map[string]any)
	if len(detail["items"].([]any)) != 4 {
		t.Fatalf("detail items = %v", detail["items"])
	}

	// Compute: profile balita usia 9 bl → band 9_11, group bayi_6_11.
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages/"+pkg["id"].(string)+"/compute",
		token, companyID, merchantID, map[string]any{
			"profile": "balita", "age_months": 9, "gender": "u",
			"condition": nil, "servings_per_day": 2.0,
		})
	if rec.Code != http.StatusOK {
		t.Fatalf("compute = %d: %s", rec.Code, rec.Body.String())
	}
	// Konvensi repo: sukses ter-envelope {"data": ...} (apiFetch FE baca body.data).
	data, okData := resp["data"].(map[string]any)
	if !okData {
		t.Fatalf("compute tanpa envelope data: %v", resp)
	}
	resp = data
	if resp["target_group"] != "bayi_6_11" {
		t.Fatalf("target_group = %v", resp["target_group"])
	}
	totals := map[string]float64{}
	for _, tv := range resp["totals"].([]any) {
		m := tv.(map[string]any)
		totals[m["nutrient_code"].(string)] = m["value"].(float64)
	}
	// 370.0 × 2 = 740.0; 10.7 × 2 = 21.4 (SG001 energi NULL tidak berkontribusi).
	if totals["energi"] != 740.0 || totals["protein"] != 21.4 {
		t.Fatalf("totals = %v, want energi 740 protein 21.4", totals)
	}
	pcts := map[string]any{}
	for _, tv := range resp["percentages"].([]any) {
		m := tv.(map[string]any)
		pcts[m["nutrient_code"].(string)] = m["percent"]
	}
	// % = total/target×100: 740/400×100 = 185; 21.4/20×100 = 107.
	if pcts["energi"].(float64) != 185 || pcts["protein"].(float64) != 107 {
		t.Fatalf("percentages = %v, want energi 185 protein 107", pcts)
	}
	mpasi := resp["mpasi"].(map[string]any)
	if mpasi["band"] != "9_11" || mpasi["mdd"] != "4/8" || mpasi["mdd_met"] != false || mpasi["mmf_min"].(float64) != 4 {
		t.Fatalf("mpasi = %v, want band 9_11 mdd 4/8 met false mmf 4", mpasi)
	}
	cost := resp["cost"].(map[string]any)
	if cost["partial"] != true || cost["missing_count"].(float64) != 3 {
		t.Fatalf("cost = %v, want partial missing 3", cost)
	}
}

// TestNutritionPackageCreateConflict409 — duplikat nama merchant → 409 kontrak;
// nama kosong / items kosong / kode tak dikenal → 400 flat.
func TestNutritionPackageCreateConflict409(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedPackageFixture(t, ctx, pool, router, "pkgdup")

	packageCreate(t, router, token, companyID, merchantID, packageCreateBody())
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID, packageCreateBody())
	if rec.Code != http.StatusConflict || resp["error"] != "Paket dengan nama itu sudah ada" {
		t.Fatalf("duplicate = %d %v", rec.Code, resp)
	}

	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID,
		map[string]any{"name": "  ", "kind": "mpasi", "items": []map[string]any{{"code": "AR001", "grams": 1.0}}})
	if rec.Code != http.StatusBadRequest || resp["error"] != "Nama paket wajib diisi" {
		t.Fatalf("blank name = %d %v", rec.Code, resp)
	}
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID,
		map[string]any{"name": "Tanpa Item", "kind": "mpasi", "items": []map[string]any{}})
	if rec.Code != http.StatusBadRequest || resp["error"] != "Paket minimal 1 bahan" {
		t.Fatalf("empty items = %d %v", rec.Code, resp)
	}
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID,
		map[string]any{"name": "Kode Aneh", "kind": "mpasi",
			"items": []map[string]any{{"code": "XX999", "grams": 1.0}, {"code": "YY888", "grams": 2.0}}})
	if rec.Code != http.StatusBadRequest || resp["error"] != "Kode item tidak dikenal: XX999, YY888" {
		t.Fatalf("unknown code = %d %v", rec.Code, resp)
	}
}

// TestNutritionPackagePatchReplaceSet — PATCH mengganti seluruh set (replace
// bukan merge) + row_version optimistic (beda → 409 kontrak).
func TestNutritionPackagePatchReplaceSet(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedPackageFixture(t, ctx, pool, router, "pkgpatch")

	pkg := packageCreate(t, router, token, companyID, merchantID, map[string]any{
		"name": "Paket Replace", "kind": "pmt",
		"items": []map[string]any{
			{"code": "AR001", "grams": 10.0}, {"code": "AR002", "grams": 20.0},
		},
	})

	// expected_row_version benar → 200, item lama terganti seluruhnya.
	rec, resp := cfDo(t, router, http.MethodPatch, "/api/v1/clinical/nutrition-packages/"+pkg["id"].(string),
		token, companyID, merchantID, map[string]any{
			"name": "Paket Replace Baru", "kind": "mpasi", "notes": "revisi",
			"items":                []map[string]any{{"code": "SG001", "grams": 200.0}},
			"expected_row_version": 1,
		})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch = %d: %s", rec.Code, rec.Body.String())
	}
	updated := resp["data"].(map[string]any)
	if updated["name"] != "Paket Replace Baru" || updated["notes"] != "revisi" {
		t.Fatalf("patched = %v", updated)
	}
	if updated["row_version"].(float64) != 2 {
		t.Fatalf("row_version = %v, want 2", updated["row_version"])
	}
	items := updated["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["code"] != "SG001" {
		t.Fatalf("items after replace = %v, want hanya SG001", items)
	}

	// expected_row_version basi → 409 "Paket sudah diubah pengguna lain".
	rec, resp = cfDo(t, router, http.MethodPatch, "/api/v1/clinical/nutrition-packages/"+pkg["id"].(string),
		token, companyID, merchantID, map[string]any{
			"name": "Lagi", "kind": "mpasi", "items": []map[string]any{{"code": "SG001", "grams": 1.0}},
			"expected_row_version": 1,
		})
	if rec.Code != http.StatusConflict || resp["error"] != "Paket sudah diubah pengguna lain" {
		t.Fatalf("stale patch = %d %v", rec.Code, resp)
	}
}

// TestNutritionPackageDeleteSnapshotAman — paket dipakai order → DELETE 204 →
// baris order_package tetap: package_id NULL + package_name snapshot + angka
// nutrient snapshot tetap (FK SET NULL, DDL 000112 §10). DELETE ulang tetap 204.
func TestNutritionPackageDeleteSnapshotAman(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedPackageFixture(t, ctx, pool, router, "pkgdel")

	pkg := packageCreate(t, router, token, companyID, merchantID, map[string]any{
		"name": "Paket Snapshot", "kind": "mpasi",
		"items": []map[string]any{{"code": "AR001", "grams": 50.0}},
	})
	pkgID := pkg["id"].(string)

	// Order aktif + baris preskripsi snapshot (angka beku saat simpan).
	dietID := noSeedDiet(t, ctx, pool, companyID, merchantID, "SNAP-DIET", true)
	_, admissionID := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, "pkgdel")
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-orders", token, companyID, merchantID, map[string]any{
		"admission_id": admissionID, "diet_type_id": dietID, "route": "oral",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("order = %d: %s", rec.Code, rec.Body.String())
	}
	orderID := resp["data"].(map[string]any)["id"].(string)
	if _, err := pool.Exec(ctx, `INSERT INTO clinical.nutrition_order_package
		(company_id, merchant_id, order_id, package_id, package_name, kind, servings_per_day)
		VALUES ($1, $2, $3, $4, 'Paket Snapshot', 'mpasi', 2.0)`,
		companyID, merchantID, orderID, pkgID); err != nil {
		t.Fatalf("seed order_package: %v", err)
	}
	var opID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM clinical.nutrition_order_package WHERE order_id = $1`, orderID).Scan(&opID); err != nil {
		t.Fatalf("read order_package: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO clinical.nutrition_order_package_nutrient
		(order_package_id, nutrient_code, value_per_day) VALUES ($1, 'energi', 178.500)`, opID); err != nil {
		t.Fatalf("seed snapshot nutrient: %v", err)
	}

	// DELETE → 204; ulangi → tetap 204 (kontrak: 204 SELALU).
	for i := 0; i < 2; i++ {
		rec, _ = cfDo(t, router, http.MethodDelete, "/api/v1/clinical/nutrition-packages/"+pkgID, token, companyID, merchantID, nil)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete #%d = %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	// Snapshot utuh: package_id NULL, nama & angka tetap.
	var pkgAny *string
	var pkgName, kind string
	var val string
	if err := pool.QueryRow(ctx, `SELECT package_id::text, package_name, kind FROM clinical.nutrition_order_package WHERE id = $1`, opID).
		Scan(&pkgAny, &pkgName, &kind); err != nil {
		t.Fatalf("re-read order_package: %v", err)
	}
	if pkgAny != nil || pkgName != "Paket Snapshot" || kind != "mpasi" {
		t.Fatalf("snapshot = %v/%s/%s, want NULL/Paket Snapshot/mpasi", pkgAny, pkgName, kind)
	}
	if err := pool.QueryRow(ctx, `SELECT value_per_day::text FROM clinical.nutrition_order_package_nutrient
		WHERE order_package_id = $1 AND nutrient_code = 'energi'`, opID).Scan(&val); err != nil {
		t.Fatalf("re-read nutrient snapshot: %v", err)
	}
	if val != "178.500" {
		t.Fatalf("nutrient snapshot = %s, want 178.500", val)
	}
}

// TestNutritionPackageForbidden403 — user tanpa clinical.nutrition.write → 403.
func TestNutritionPackageForbidden403(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, _ := seedPackageFixture(t, ctx, pool, router, "pkgforb")
	none := cfSeedUserWithPerms(t, ctx, pool, router, companyID, merchantID, "gz.pkg.noperm")

	rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", none, companyID, merchantID, packageCreateBody())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create no-perm = %d, want 403", rec.Code)
	}
	rec, _ = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages", none, companyID, merchantID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("list no-perm = %d, want 403", rec.Code)
	}
}

// packageTarget — baca 3 field sasaran dari payload detail GET.
func packageTarget(t *testing.T, router *gin.Engine, token, companyID, merchantID, pkgID string) map[string]any {
	t.Helper()
	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages/"+pkgID, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d: %s", rec.Code, rec.Body.String())
	}
	return resp["data"].(map[string]any)
}

// TestNutritionPackageTarget — kontrak sasaran paket formulasi (plan
// 2026-12-02-gizi-g2-ui-revisi-api Task 2, spec §4/§6): create/get null vs
// lengkap; validasi 400 flat; PATCH replace-set menghapus & menulis sasaran.
func TestNutritionPackageTarget(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedPackageFixture(t, ctx, pool, router, "pkgtarget")

	// 1) Create tanpa sasaran → get target_* = null.
	pkg := packageCreate(t, router, token, companyID, merchantID, packageCreateBody())
	pkgID := pkg["id"].(string)
	d := packageTarget(t, router, token, companyID, merchantID, pkgID)
	if d["target_profile"] != nil || d["target_age_months"] != nil || d["target_gender"] != nil {
		t.Fatalf("tanpa sasaran: target = %v/%v/%v, want null semua",
			d["target_profile"], d["target_age_months"], d["target_gender"])
	}

	// 2) Create dengan sasaran lengkap → get mengembalikan sama.
	full := packageCreateBody()
	full["name"] = "Paket Sasaran Lengkap" // nama unik per paket (UNIQUE merchant+nama)
	full["target_profile"] = "balita"
	full["target_age_months"] = 10
	full["target_gender"] = "u"
	pkgFull := packageCreate(t, router, token, companyID, merchantID, full)
	d = packageTarget(t, router, token, companyID, merchantID, pkgFull["id"].(string))
	if d["target_profile"] != "balita" || d["target_age_months"].(float64) != 10 || d["target_gender"] != "u" {
		t.Fatalf("sasaran lengkap = %v/%v/%v, want balita/10/u",
			d["target_profile"], d["target_age_months"], d["target_gender"])
	}

	// 3) Create hanya target_profile → 400 "Sasaran paket tidak lengkap".
	partial := packageCreateBody()
	partial["target_profile"] = "balita"
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID, partial)
	if rec.Code != http.StatusBadRequest || resp["error"] != "Sasaran paket tidak lengkap" {
		t.Fatalf("partial = %d %v", rec.Code, resp)
	}

	// 4) Profil di luar validGiziProfiles → 400 "Profil sasaran tidak valid".
	bad := packageCreateBody()
	bad["target_profile"], bad["target_age_months"], bad["target_gender"] = "xxx", 10, "u"
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID, bad)
	if rec.Code != http.StatusBadRequest || resp["error"] != "Profil sasaran tidak valid" {
		t.Fatalf("bad profile = %d %v", rec.Code, resp)
	}

	// 5) Gender bukan m|f|u → 400 "Gender sasaran tidak valid".
	badG := packageCreateBody()
	badG["target_profile"], badG["target_age_months"], badG["target_gender"] = "balita", 10, "z"
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID, badG)
	if rec.Code != http.StatusBadRequest || resp["error"] != "Gender sasaran tidak valid" {
		t.Fatalf("bad gender = %d %v", rec.Code, resp)
	}

	// 6) Usia di luar 0–1200 → 400 "Usia sasaran tidak valid".
	badA := packageCreateBody()
	badA["target_profile"], badA["target_age_months"], badA["target_gender"] = "balita", 1201, "u"
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-packages", token, companyID, merchantID, badA)
	if rec.Code != http.StatusBadRequest || resp["error"] != "Usia sasaran tidak valid" {
		t.Fatalf("bad age = %d %v", rec.Code, resp)
	}

	// 7) PATCH replace-set TANPA field sasaran → target_* = null (terhapus).
	patchBody := map[string]any{
		"name": "Paket Sasaran Revisi", "kind": "mpasi", "notes": "revisi",
		"items":                []map[string]any{{"code": "SG001", "grams": 200.0}},
		"expected_row_version": 1,
	}
	rec, resp = cfDo(t, router, http.MethodPatch, "/api/v1/clinical/nutrition-packages/"+pkgFull["id"].(string),
		token, companyID, merchantID, patchBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch tanpa sasaran = %d: %s", rec.Code, rec.Body.String())
	}
	d = packageTarget(t, router, token, companyID, merchantID, pkgFull["id"].(string))
	if d["target_profile"] != nil || d["target_age_months"] != nil || d["target_gender"] != nil {
		t.Fatalf("patch tanpa sasaran: target = %v/%v/%v, want null semua",
			d["target_profile"], d["target_age_months"], d["target_gender"])
	}

	// 8) PATCH dengan sasaran baru (row_version kini 2) → tersimpan.
	patchBody["target_profile"] = "anak"
	patchBody["target_age_months"] = 30
	patchBody["target_gender"] = "f"
	patchBody["expected_row_version"] = 2
	rec, resp = cfDo(t, router, http.MethodPatch, "/api/v1/clinical/nutrition-packages/"+pkgFull["id"].(string),
		token, companyID, merchantID, patchBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch sasaran = %d: %s", rec.Code, rec.Body.String())
	}
	d = packageTarget(t, router, token, companyID, merchantID, pkgFull["id"].(string))
	if d["target_profile"] != "anak" || d["target_age_months"].(float64) != 30 || d["target_gender"] != "f" {
		t.Fatalf("patch sasaran = %v/%v/%v, want anak/30/f",
			d["target_profile"], d["target_age_months"], d["target_gender"])
	}
}

// 2026-12-02-gizi-g2-ui-revisi-api Task 3, spec §4/§6: list mengembalikan
// sasaran + biaya/porsi (agregat LATERAL) + filter target_profile & sort.
// Hitungan dari definisi kontrak (bukan output handler):
//   - harga AR001 = 18500/1000 g (seed catalog) → per gram 18.5
//   - harga AR002 di-seed 12000/1000 g → per gram 12
//   - Paket B (AR001 120 g + AR002 120 g): 18.5×120 + 12×120 = 2220 + 1440
//     = 3660.00 (2 desimal), partial false
//   - Paket A (body 4 item): biaya dihitung SAAT LIST (LATERAL) — seed harga
//     AR002 sudah ada saat list dijalankan → hanya SG001 + BU001 tanpa harga:
//     missing_count 2, partial true, total null
func TestNutritionPackageListCost(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedPackageFixture(t, ctx, pool, router, "pkgcost")

	// Paket A dibuat SEBELUM seed harga AR002 (3 item tanpa harga).
	pkgA := packageCreate(t, router, token, companyID, merchantID, packageCreateBody())

	// Harga AR002: 12000 per 1000 g (contoh kontrak: 12 × 120 = 1440).
	if _, err := pool.Exec(ctx, `INSERT INTO clinical.merchant_food_price
		(company_id, merchant_id, food_item_id, price, gram_per_unit)
		VALUES ($1, $2, 'a1000000-0000-0000-0000-000000000002', 12000.00, 1000.00)`,
		companyID, merchantID); err != nil {
		t.Fatalf("seed price AR002: %v", err)
	}

	fullB := map[string]any{
		"name": "Paket Berharga", "kind": "mpasi",
		"items": []map[string]any{
			{"code": "AR001", "grams": 120.0},
			{"code": "AR002", "grams": 120.0},
		},
	}
	pkgB := packageCreate(t, router, token, companyID, merchantID, fullB)

	// Kasus kontrak "paket 2 item, 1 tanpa harga": AR001 berharga +
	// SG001 tanpa harga → partial true, missing_count 1, total null.
	partialC := map[string]any{
		"name": "Paket Sebagian", "kind": "mpasi",
		"items": []map[string]any{
			{"code": "AR001", "grams": 50.0},
			{"code": "SG001", "grams": 10.0},
		},
	}
	pkgC := packageCreate(t, router, token, companyID, merchantID, partialC)

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages?search="+url.QueryEscape("Paket"), token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
	}
	if resp["meta"].(map[string]any)["total"].(float64) != 3 {
		t.Fatalf("meta = %v, want total 3", resp["meta"])
	}
	// limit 1000 diterima utuh di list paket (helper catalogLimitOffset).
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages?limit=1000", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("limit=1000 list = %d: %s", rec.Code, rec.Body.String())
	}
	if resp["meta"].(map[string]any)["limit"].(float64) != 1000 {
		t.Fatalf("limit=1000 meta = %v, want limit 1000", resp["meta"])
	}
	byID := map[string]map[string]any{}
	for _, r := range resp["data"].([]any) {
		m := r.(map[string]any)
		byID[m["id"].(string)] = m
		if _, ok := m["created_at"]; !ok {
			t.Fatalf("row tanpa created_at: %v", m)
		}
	}

	a := byID[pkgA["id"].(string)]
	costA := a["cost"].(map[string]any)
	if costA["partial"] != true || costA["total"] != nil || costA["missing_count"].(float64) != 2 {
		t.Fatalf("cost A = %v (row A = %v), want partial true total null missing 2", costA, a)
	}
	b := byID[pkgB["id"].(string)]
	costB := b["cost"].(map[string]any)
	if costB["partial"] != false || costB["missing_count"].(float64) != 0 {
		t.Fatalf("cost B = %v, want partial false missing 0", costB)
	}
	if tb, _ := costB["total"].(float64); math.Round(tb*100)/100 != 3660 {
		t.Fatalf("cost B total = %v, want 3660", costB["total"])
	}
	c := byID[pkgC["id"].(string)]
	costC := c["cost"].(map[string]any)
	if costC["partial"] != true || costC["total"] != nil || costC["missing_count"].(float64) != 1 {
		t.Fatalf("cost C = %v, want partial true total null missing 1", costC)
	}
}

// Kontrak Task 3: sort=name_asc → baris[0].name < baris[1].name; sort tak
// dikenal → urutan sama dengan default; target_profile=balita → hanya paket
// balita dan meta.total sesuai.
func TestNutritionPackageListSort(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedPackageFixture(t, ctx, pool, router, "pkgsort")

	one := func(name string, extra map[string]any) map[string]any {
		body := map[string]any{
			"name": name, "kind": "mpasi",
			"items": []map[string]any{{"code": "AR001", "grams": 10.0}},
		}
		for k, v := range extra {
			body[k] = v
		}
		return packageCreate(t, router, token, companyID, merchantID, body)
	}
	one("Paket Zulu", nil)
	one("Paket Alpha", map[string]any{"target_profile": "balita", "target_age_months": 10, "target_gender": "u"})
	one("Paket Mike", map[string]any{"target_profile": "dewasa", "target_age_months": 30, "target_gender": "f"})

	listNames := func(query string) []string {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages"+query, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("list %s = %d: %s", query, rec.Code, rec.Body.String())
		}
		names := []string{}
		for _, r := range resp["data"].([]any) {
			names = append(names, r.(map[string]any)["name"].(string))
		}
		return names
	}

	def := listNames("")
	if len(def) != 3 {
		t.Fatalf("default len = %d, want 3", len(def))
	}
	if foo := listNames("?sort=foo"); strings.Join(foo, "|") != strings.Join(def, "|") {
		t.Fatalf("sort=foo %v != default %v", foo, def)
	}
	asc := listNames("?sort=name_asc")
	if !(asc[0] < asc[1] && asc[1] < asc[2]) {
		t.Fatalf("sort=name_asc = %v, want naik", asc)
	}
	if desc := listNames("?sort=name_desc"); desc[0] != asc[2] {
		t.Fatalf("sort=name_desc[0] = %s, want %s", desc[0], asc[2])
	}

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages?target_profile=balita", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filter = %d: %s", rec.Code, rec.Body.String())
	}
	if resp["meta"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("filter meta = %v, want total 1", resp["meta"])
	}
	rows := resp["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["target_profile"] != "balita" {
		t.Fatalf("filter rows = %v, want hanya balita", rows)
	}
	// Baris respons memuat sasaran + cost sesuai kontrak.
	row := rows[0].(map[string]any)
	if row["target_age_months"].(float64) != 10 || row["target_gender"] != "u" || row["cost"] == nil {
		t.Fatalf("row = %v", row)
	}
}

// TestNutritionPackageListFractionalPrice — harga PECAHAN tidak boleh 500:
// sum(price/gram_per_unit*grams) numeric pecahan dulu gagal scan ke int64;
// kini round(COALESCE(...),2)::float8 (CostSum float64). Fixture: AR001
// diubah ke price 1850.5 / gram_per_unit 500, paket 1 item grams 137 → cost
// per item 1850.5/500×137 = 507.037 → round 2 = 507.04, list tetap 200.
func TestNutritionPackageListFractionalPrice(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedPackageFixture(t, ctx, pool, router, "pkgfrac")

	// Harga pecahan untuk AR001 (satu-satunya item berharga di fixture).
	if _, err := pool.Exec(ctx, `UPDATE clinical.merchant_food_price
		SET price = 1850.5, gram_per_unit = 500.00
		WHERE food_item_id = 'a1000000-0000-0000-0000-000000000001' AND merchant_id = $1`,
		merchantID); err != nil {
		t.Fatalf("update fractional price: %v", err)
	}

	pkg := packageCreate(t, router, token, companyID, merchantID, map[string]any{
		"name": "Paket Harga Pecahan", "kind": "mpasi",
		"items": []map[string]any{{"code": "AR001", "grams": 137.0}},
	})
	if pkg["id"] == nil {
		t.Fatalf("create = %v", pkg)
	}

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages?search="+url.QueryEscape("Pecahan"), token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list fractional = %d: %s", rec.Code, rec.Body.String())
	}
	rows := resp["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	cost := rows[0].(map[string]any)["cost"].(map[string]any)
	// 1850.5 / 500 × 137 = 507.037 → round 2 desimal → 507.04 (float8).
	if cost["total"].(float64) != 507.04 || cost["partial"] != false || cost["missing_count"].(float64) != 0 {
		t.Fatalf("cost = %v, want total 507.04 partial false missing 0", cost)
	}
}

// TestNutritionPackageListZeroItems — paket TANPA item (INSERT langsung;
// create API mewajibkan ≥1 item) → list 200 bukan 500: sum() kosong = NULL
// sebelumnya gagal scan ke CostSum int64; COALESCE(…, 0)::bigint → item_count
// 0, cost.total null (guard handler gizi_catalog.go ItemCount > 0).
func TestNutritionPackageListZeroItems(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, userID, token := noSeedEnv(t, ctx, pool, router, "pkgzero")

	if _, err := pool.Exec(ctx, `INSERT INTO clinical.nutrition_package
		(company_id, merchant_id, name, kind, created_by) VALUES ($1, $2, $3, 'mpasi', $4)`,
		companyID, merchantID, "Paket Kosong", userID); err != nil {
		t.Fatalf("seed zero-item package: %v", err)
	}

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-packages?search="+url.QueryEscape("Kosong"), token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list zero-item = %d: %s", rec.Code, rec.Body.String())
	}
	rows := resp["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	row := rows[0].(map[string]any)
	if row["item_count"].(float64) != 0 {
		t.Fatalf("item_count = %v, want 0", row["item_count"])
	}
	cost := row["cost"].(map[string]any)
	if cost["total"] != nil || cost["partial"] != false || cost["missing_count"].(float64) != 0 {
		t.Fatalf("cost = %v, want total null partial false missing 0", cost)
	}
}
