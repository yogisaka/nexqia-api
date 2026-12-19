//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// TestInventoryItem_* covers the company-level item master API (spec
// 2026-10-07-tariff-c-drug-master-pricing §3.3-§3.5): create with ingredients,
// validation via CHECK constraints, packaging defaults and guards, optimistic
// locking and the inventory.item.manage permission.

// invSeed registers a fresh Owner and returns company/merchant/token.
func invSeed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, suffix, phone string) (companyID, merchantID, token string) {
	t.Helper()
	companyID, merchantID, _, token, _ = seedAccountOwner(t, ctx, pool, router, "inv."+suffix, phone)
	return companyID, merchantID, token
}

// invUnitID resolves a platform unit id by code.
func invUnitID(t *testing.T, ctx context.Context, pool *pgxpool.Pool, code string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, "SELECT id FROM inventory.unit WHERE code = $1", code).Scan(&id); err != nil {
		t.Fatalf("resolve unit %q: %v", code, err)
	}
	return id
}

// invSeedCategory creates a company category and returns its id
// (category_id is mandatory on create since 000120).
func invSeedCategory(t *testing.T, router *gin.Engine, token, companyID, merchantID, name string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"name": name})
	rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/categories", token, companyID, merchantID, raw)
	m := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	data, _ := m["data"].(map[string]any)
	id, _ := data["id"].(string)
	if rec.Code != http.StatusCreated || id == "" {
		t.Fatalf("seed category expected 201, got %d: %v", rec.Code, m)
	}
	return id
}

// invCreateItem posts a valid drug item and returns (status, body map, id).
// Kategori wajib untuk item baru (fondasi A, gate 000120): bila extra tidak
// membawa kunci "category_id", satu kategori di-seed otomatis. Tes yang
// sengaja menguji item tanpa kategori mengirim "category_id": nil eksplisit.
func invCreateItem(t *testing.T, router *gin.Engine, token, companyID, merchantID, code string, extra map[string]any) (int, map[string]any, string) {
	t.Helper()
	body := map[string]any{
		"code": code, "name": code + " name", "item_kind": "drug",
		"pricing_category": "generic", "drug_class": "keras",
	}
	for k, v := range extra {
		body[k] = v
	}
	if _, ok := body["category_id"]; !ok {
		body["category_id"] = invSeedCategory(t, router, token, companyID, merchantID, "Kat "+code)
	}
	raw, _ := json.Marshal(body)
	rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/items", token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	id := ""
	if data, ok := out["data"].(map[string]any); ok {
		id, _ = data["id"].(string)
	}
	return rec.Code, out, id
}

// invGet fetches the item detail.
func invGet(t *testing.T, router *gin.Engine, token, companyID, merchantID, itemID string) (int, map[string]any) {
	t.Helper()
	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/items/"+itemID, token, companyID, merchantID, nil)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// invDetail extracts the data object of a 200/201 item response.
func invDetail(t *testing.T, status int, out map[string]any, want int) map[string]any {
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

// invErr extracts the error message.
func invErr(out map[string]any) string {
	msg, _ := out["error"].(string)
	return msg
}

// TestInventoryItem_CreateAndGet — a drug with KFA code and 2 active
// ingredients is created; the detail carries the base unit packaging
// (factor "1.000", default purchase+issue) and track_batch true.
func TestInventoryItem_CreateAndGet(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "create", "081234610001")
	tablet := invUnitID(t, ctx, pool, "tablet")
	catID := invSeedCategory(t, router, token, companyID, merchantID, "Kat Create")

	status, out, itemID := invCreateItem(t, router, token, companyID, merchantID, "INV-CR-1", map[string]any{
		"base_unit_id": tablet,
		"category_id":  catID,
		"kfa_code":     "930000001",
		"het_amount":   "15000.00",
		// chk_item_het_pair: het_amount never travels alone.
		"het_effective_from": "2026-01-01",
		"ingredients": []map[string]any{
			{"ingredient_code": "910000001", "ingredient_name": "Paracetamol", "strength": "500", "strength_unit": "mg"},
			{"ingredient_name": "Caffeine", "strength": "50", "strength_unit": "mg", "per_quantity": "2"},
		},
	})
	if status != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", status, out)
	}
	if itemID == "" {
		t.Fatalf("missing item id: %v", out)
	}

	status, out = invGet(t, router, token, companyID, merchantID, itemID)
	data := invDetail(t, status, out, http.StatusOK)
	if data["code"] != "INV-CR-1" || data["track_batch"] != true || data["track_expiry"] != true {
		t.Fatalf("detail basics = %v", data)
	}
	if data["het_amount"] != "15000.00" {
		t.Fatalf("het_amount = %v, want 15000.00", data["het_amount"])
	}
	units, _ := data["units"].([]any)
	if len(units) != 1 {
		t.Fatalf("units = %v, want 1", units)
	}
	unit := units[0].(map[string]any)
	// Base unit packaging: factor 1 rendered with 3 fraction digits.
	if unit["factor"] != "1.000" || unit["is_default_purchase"] != true || unit["is_default_issue"] != true {
		t.Fatalf("base unit row = %v", unit)
	}
	baseUnit, _ := unit["unit"].(map[string]any)
	if baseUnit["code"] != "tablet" {
		t.Fatalf("base unit = %v, want tablet", baseUnit)
	}
	ings, _ := data["ingredients"].([]any)
	if len(ings) != 2 {
		t.Fatalf("ingredients = %v, want 2", ings)
	}
	first := ings[0].(map[string]any)
	if first["ingredient_name"] != "Paracetamol" || first["strength"] != "500.0000" {
		t.Fatalf("ingredient[0] = %v", first)
	}
	if data["row_version"].(float64) != 1 {
		t.Fatalf("row_version = %v, want 1", data["row_version"])
	}

	// List shows the ringkas shape.
	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/items", token, companyID, merchantID, nil)
	list := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %v", rec.Code, list)
	}
	rows, _ := list["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("list rows = %v, want 1", rows)
	}
	row := rows[0].(map[string]any)
	if row["base_unit_code"] != "tablet" || row["het_amount"] != "15000.00" || row["item_kind"] != "drug" {
		t.Fatalf("list row = %v", row)
	}
}

// TestInventoryItem_CreateFornasDates — periode Fornas sebagai date range:
// create dengan fornas_start/fornas_end ISO → detail memuat keduanya;
// fornas_end < fornas_start → 400 "fornas_end before fornas_start".
func TestInventoryItem_CreateFornasDates(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "fornasdate", "081234610003")
	tablet := invUnitID(t, ctx, pool, "tablet")
	catID := invSeedCategory(t, router, token, companyID, merchantID, "Kat FornasDate")

	status, out, itemID := invCreateItem(t, router, token, companyID, merchantID, "INV-FD-1", map[string]any{
		"base_unit_id": tablet, "category_id": catID, "kfa_code": "930000091",
		"fornas_start": "2023-01-01", "fornas_end": "2026-12-31",
	})
	if status != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", status, out)
	}
	st, out := invGet(t, router, token, companyID, merchantID, itemID)

	data := invDetail(t, st, out, http.StatusOK)
	if data["fornas_start"] != "2023-01-01" || data["fornas_end"] != "2026-12-31" {
		t.Fatalf("fornas dates = %v / %v, want 2023-01-01 / 2026-12-31", data["fornas_start"], data["fornas_end"])
	}

	// end < start → 400.
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-FD-2", map[string]any{
		"base_unit_id": tablet, "category_id": catID, "kfa_code": "930000092",
		"fornas_start": "2026-12-31", "fornas_end": "2023-01-01",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("end<start create expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "fornas_end before fornas_start" {
		t.Fatalf("error = %q", msg)
	}
}

// TestInventoryItem_CreateAutoCode — keputusan 2026-12-06 chain
// barang-obat-hulu-hilir: code opsional. Tanpa field code → backend
// generate "ITM-0001" (max suffix ITM- milik company = 0 → +1, pad 4
// digit); dengan code custom unik → dipakai apa adanya.
func TestInventoryItem_CreateAutoCode(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "autocode", "081234610002")
	tablet := invUnitID(t, ctx, pool, "tablet")
	catID := invSeedCategory(t, router, token, companyID, merchantID, "Kat AutoCode")

	body := map[string]any{
		// no "code": handler must generate ITM-0001 (fresh company, no ITM- rows).
		"name": "Auto item", "item_kind": "drug", "pricing_category": "generic",
		"drug_class": "keras", "base_unit_id": tablet, "category_id": catID,
		"kfa_code": "930000081",
	}
	raw, _ := json.Marshal(body)
	rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/items", token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	data := invDetail(t, rec.Code, out, http.StatusCreated)
	generated, _ := data["code"].(string)
	if !regexp.MustCompile(`^ITM-\d{4}$`).MatchString(generated) {
		t.Fatalf("generated code = %q, want ITM-\\d{4}", generated)
	}

	// Custom code is taken as-is.
	status, out, _ := invCreateItem(t, router, token, companyID, merchantID, "MY-CUSTOM-1", map[string]any{
		"base_unit_id": tablet,
		"category_id":  catID,
		"kfa_code":     "930000083",
	})
	data = invDetail(t, status, out, http.StatusCreated)
	if data["code"] != "MY-CUSTOM-1" {
		t.Fatalf("custom code = %v, want MY-CUSTOM-1", data["code"])
	}

	// Second auto create continues the sequence: max suffix now 1 → ITM-0002.
	body2 := map[string]any{
		"name": "Auto item 2", "item_kind": "drug", "pricing_category": "generic",
		"drug_class": "keras", "base_unit_id": tablet, "category_id": catID,
		"kfa_code": "930000082",
	}
	raw2, _ := json.Marshal(body2)
	rec2 := accountRequest(router, http.MethodPost, "/api/v1/inventory/items", token, companyID, merchantID, raw2)
	out2 := map[string]any{}
	_ = json.Unmarshal(rec2.Body.Bytes(), &out2)
	data2 := invDetail(t, rec2.Code, out2, http.StatusCreated)
	if data2["code"] != "ITM-0002" {
		t.Fatalf("second generated code = %v, want ITM-0002", data2["code"])
	}
}

// TestInventoryItem_Validation — CHECK constraint mapping: drug without KFA
// and without non-KFA reason → 400 exact message; drug_class on material →
// 400; duplicate code → 409.
func TestInventoryItem_Validation(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "valid", "081234610002")
	tablet := invUnitID(t, ctx, pool, "tablet")
	// Kategori wajib untuk item baru (fondasi A): tanpa category_id create
	// ditolak category_required sebelum constraint yang diuji di sini tercapai.
	catID := invSeedCategory(t, router, token, companyID, merchantID, "Kat Val")

	// Drug, no KFA code, non_kfa false → chk_item_kfa.
	status, out, _ := invCreateItem(t, router, token, companyID, merchantID, "INV-VAL-1", map[string]any{
		"base_unit_id": tablet, "category_id": catID,
	})
	if status != http.StatusBadRequest {
		t.Fatalf("no-KFA create expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "drugs, vaccines and medical devices need a KFA code or a non-KFA reason" {
		t.Fatalf("error = %q", msg)
	}

	// drug_class set on a material kind → chk_item_drug_class (KFA not needed).
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-VAL-2", map[string]any{
		"base_unit_id": tablet, "item_kind": "material", "drug_class": "keras", "category_id": catID,
	})
	if status != http.StatusBadRequest {
		t.Fatalf("material+drug_class expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "drug_class is required for drugs and vaccines only" {
		t.Fatalf("error = %q", msg)
	}

	// Valid item, then the same code again → unique violation.
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-VAL-3", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000002", "category_id": catID,
	})
	if status != http.StatusCreated {
		t.Fatalf("valid create expected 201, got %d: %v", status, out)
	}
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-VAL-3", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000003", "category_id": catID,
	})
	if status != http.StatusConflict {
		t.Fatalf("duplicate create expected 409, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "item code already exists" {
		t.Fatalf("error = %q", msg)
	}
}

// TestInventoryItem_Units — packaging: adding a box with factor 100 as the
// purchase default moves the default off the base unit; a second active box
// row collides; deactivating the base unit packaging is rejected by the
// trigger; factors with more than 3 fraction digits are invalid.
func TestInventoryItem_Units(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "units", "081234610003")
	tablet := invUnitID(t, ctx, pool, "tablet")
	box := invUnitID(t, ctx, pool, "box")
	// Kategori wajib untuk item baru (fondasi A).
	catID := invSeedCategory(t, router, token, companyID, merchantID, "Kat Units")

	_, _, itemID := invCreateItem(t, router, token, companyID, merchantID, "INV-UN-1", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000004", "category_id": catID,
	})
	status, out := invGet(t, router, token, companyID, merchantID, itemID)
	data := invDetail(t, status, out, http.StatusOK)
	units, _ := data["units"].([]any)
	baseRow := units[0].(map[string]any)
	baseRowID := baseRow["id"].(string)

	// Add box factor 100 as purchase default.
	raw, _ := json.Marshal(map[string]any{"unit_id": box, "factor": "100", "is_default_purchase": true})
	rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/items/"+itemID+"/units", token, companyID, merchantID, raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add box expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	boxOut := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &boxOut)
	boxData := invDetail(t, http.StatusCreated, boxOut, http.StatusCreated)
	boxUnits, _ := boxData["units"].([]any)
	if len(boxUnits) != 2 {
		t.Fatalf("units = %v, want 2", boxUnits)
	}
	var boxRow map[string]any
	for _, u := range boxUnits {
		row := u.(map[string]any)
		unitRef := row["unit"].(map[string]any)
		if unitRef["code"] == "box" {
			boxRow = row
		}
	}
	if boxRow == nil || boxRow["factor"] != "100.000" || boxRow["is_default_purchase"] != true {
		t.Fatalf("box row = %v", boxRow)
	}
	// The base unit row inside the SAME response lost the purchase default.
	var baseAfter map[string]any
	for _, u := range boxUnits {
		row := u.(map[string]any)
		if row["id"] == baseRowID {
			baseAfter = row
		}
	}
	if baseAfter == nil || baseAfter["is_default_purchase"] != false {
		t.Fatalf("base unit after box add = %v, want is_default_purchase false", baseAfter)
	}

	// Same active unit again → unique.
	raw, _ = json.Marshal(map[string]any{"unit_id": box, "factor": "100"})
	rec = accountRequest(router, http.MethodPost, "/api/v1/inventory/items/"+itemID+"/units", token, companyID, merchantID, raw)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate box expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	dup := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &dup)
	if msg := invErr(dup); msg != "packaging unit already exists" {
		t.Fatalf("error = %q", msg)
	}

	// Deactivate the base unit packaging → trigger.
	raw, _ = json.Marshal(map[string]any{"is_active": false})
	rec = accountRequest(router, http.MethodPatch, "/api/v1/inventory/item-units/"+baseRowID, token, companyID, merchantID, raw)
	if rec.Code != http.StatusConflict {
		t.Fatalf("deactivate base unit expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	deact := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &deact)
	if msg := invErr(deact); msg != "base unit packaging cannot be deactivated" {
		t.Fatalf("error = %q", msg)
	}

	// factor with 4 fraction digits → 400 invalid factor.
	raw, _ = json.Marshal(map[string]any{"unit_id": box, "factor": "1.2345"})
	rec = accountRequest(router, http.MethodPost, "/api/v1/inventory/items/"+itemID+"/units", token, companyID, merchantID, raw)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("factor 1.2345 expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	bad := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &bad)
	if msg := invErr(bad); msg != "invalid factor" {
		t.Fatalf("error = %q", msg)
	}
}

// TestInventoryItem_PatchVersion — optimistic locking: a stale row_version →
// 409; changing base_unit_id → 400.
func TestInventoryItem_PatchVersion(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "patch", "081234610004")
	tablet := invUnitID(t, ctx, pool, "tablet")
	box := invUnitID(t, ctx, pool, "box")
	// Kategori wajib untuk item baru (fondasi A).
	catID := invSeedCategory(t, router, token, companyID, merchantID, "Kat Patch")

	_, _, itemID := invCreateItem(t, router, token, companyID, merchantID, "INV-PV-1", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000005", "category_id": catID,
	})

	// Stale row_version.
	raw, _ := json.Marshal(map[string]any{"name": "Nama Baru", "row_version": 99})
	rec := accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+itemID, token, companyID, merchantID, raw)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale patch expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	stale := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &stale)
	if msg := invErr(stale); msg != "item changed, reload" {
		t.Fatalf("error = %q", msg)
	}

	// Current row_version but a base_unit_id change.
	raw, _ = json.Marshal(map[string]any{"row_version": 1, "base_unit_id": box})
	rec = accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+itemID, token, companyID, merchantID, raw)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("base unit change expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	base := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &base)
	if msg := invErr(base); msg != "base unit cannot be changed" {
		t.Fatalf("error = %q", msg)
	}

	// A good patch succeeds and bumps row_version.
	raw, _ = json.Marshal(map[string]any{"name": "Nama Baru", "row_version": 1})
	rec = accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+itemID, token, companyID, merchantID, raw)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid patch expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	okOut := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &okOut)
	data := invDetail(t, http.StatusOK, okOut, http.StatusOK)
	if data["name"] != "Nama Baru" || data["row_version"].(float64) != 2 {
		t.Fatalf("patched detail = %v", data)
	}
}

// TestInventoryItem_RequiresPermission — a user without inventory.item.manage
// gets 403 on the list endpoint.
func TestInventoryItem_RequiresPermission(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "perm", "081234610005")

	// Revoke the Owner role's inventory.item.manage grant for this company's
	// system Owner role.
	if _, err := pool.Exec(ctx, `DELETE FROM core.role_permission rp
		USING core.role r, core.permission p
		WHERE rp.role_id = r.id AND rp.permission_id = p.id
		  AND r.name = 'Owner' AND r.is_system AND p.code = 'inventory.item.manage'`); err != nil {
		t.Fatalf("revoke permission: %v", err)
	}

	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/items", token, companyID, merchantID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET without permission expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestInventoryItem_GateBackfill — D-BO-05b defaults: the migration backfill
// only touches pre-existing rows, so this test proves the new-item path —
// every item_kind is created with is_prescribable/is_consumable DEFAULT false
// (000120:97-98) and PATCH accepts true for both flags per kind.
func TestInventoryItem_GateBackfill(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "backfill", "081234610013")
	tablet := invUnitID(t, ctx, pool, "tablet")

	status, out, catID := func() (int, map[string]any, string) {
		raw, _ := json.Marshal(map[string]any{"name": "Kat Backfill"})
		rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/categories", token, companyID, merchantID, raw)
		m := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		id := ""
		if data, ok := m["data"].(map[string]any); ok {
			id, _ = data["id"].(string)
		}
		return rec.Code, m, id
	}()
	if status != http.StatusCreated || catID == "" {
		t.Fatalf("seed category expected 201, got %d: %v", status, out)
	}

	// Per-kind create payloads that satisfy chk_item_kfa/chk_item_drug_class
	// (000067:58-59, 94-96): drug/vaccine/medical_device need kfa_code,
	// drug/vaccine need drug_class.
	kinds := []struct {
		kind  string
		extra map[string]any
	}{
		{"drug", map[string]any{"item_kind": "drug", "pricing_category": "generic", "drug_class": "keras", "kfa_code": "930000051"}},
		{"vaccine", map[string]any{"item_kind": "vaccine", "pricing_category": "vaccine", "drug_class": "keras", "kfa_code": "930000052"}},
		{"medical_device", map[string]any{"item_kind": "medical_device", "pricing_category": "medical_device", "drug_class": "", "kfa_code": "930000053"}},
		{"material", map[string]any{"item_kind": "material", "pricing_category": "bmhp", "drug_class": ""}},
		{"reagent", map[string]any{"item_kind": "reagent", "pricing_category": "other", "drug_class": ""}},
		{"general", map[string]any{"item_kind": "general", "pricing_category": "other", "drug_class": ""}},
	}
	for _, k := range kinds {
		extra := map[string]any{"base_unit_id": tablet, "category_id": catID}
		for key, val := range k.extra {
			extra[key] = val
		}
		code := "INV-BF-" + k.kind
		status, out, itemID := invCreateItem(t, router, token, companyID, merchantID, code, extra)
		if status != http.StatusCreated {
			t.Fatalf("%s create expected 201, got %d: %v", k.kind, status, out)
		}
		status, out = invGet(t, router, token, companyID, merchantID, itemID)
		data := invDetail(t, status, out, http.StatusOK)
		if data["is_prescribable"] != false || data["is_consumable"] != false {
			t.Fatalf("%s defaults = prescribable %v / consumable %v, want false/false", k.kind, data["is_prescribable"], data["is_consumable"])
		}
		// PATCH accepts true for both flags (row_version is 1 after create).
		raw, _ := json.Marshal(map[string]any{"is_prescribable": true, "is_consumable": true, "row_version": 1})
		rec := accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+itemID, token, companyID, merchantID, raw)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s patch expected 200, got %d: %s", k.kind, rec.Code, rec.Body.String())
		}
		patched := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &patched)
		pd := invDetail(t, http.StatusOK, patched, http.StatusOK)
		if pd["is_prescribable"] != true || pd["is_consumable"] != true {
			t.Fatalf("%s after patch = prescribable %v / consumable %v, want true/true", k.kind, pd["is_prescribable"], pd["is_consumable"])
		}
	}
}

// TestInventoryItem_FiltersAndTotal — category_id expands to descendants
// (root filter returns items in the child), meta.total matches, prescribable
// filter keeps Rx items only, category_id is mandatory on create, and the
// detail renders category_path "Root › Anak".
func TestInventoryItem_FiltersAndTotal(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "filters", "081234610014")
	tablet := invUnitID(t, ctx, pool, "tablet")

	catPost := func(body map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(body)
		rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/categories", token, companyID, merchantID, raw)
		m := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		if rec.Code != http.StatusCreated {
			t.Fatalf("seed category = %d: %s", rec.Code, rec.Body.String())
		}
		return m["data"].(map[string]any)["id"].(string)
	}
	rootID := catPost(map[string]any{"name": "Root Fil"})
	childID := catPost(map[string]any{"name": "Anak Fil", "parent_id": rootID})

	// Rx item in the child category + a non-prescribable material in the child.
	// fornas flag on so the list row carries is_fornas.
	status, out, drugID := invCreateItem(t, router, token, companyID, merchantID, "INV-FLT-1", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000061", "category_id": childID,
		"is_prescribable": true, "is_fornas": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("drug create expected 201, got %d: %v", status, out)
	}
	// Add a box (factor 100) so the list row's kemasan_chain has 2 levels.
	box := invUnitID(t, ctx, pool, "box")
	rawUnits, _ := json.Marshal(map[string]any{"unit_id": box, "factor": "100"})
	recUnits := accountRequest(router, http.MethodPost, "/api/v1/inventory/items/"+drugID+"/units", token, companyID, merchantID, rawUnits)
	if recUnits.Code != http.StatusCreated {
		t.Fatalf("add box expected 201, got %d: %s", recUnits.Code, recUnits.Body.String())
	}
	status, out, matID := invCreateItem(t, router, token, companyID, merchantID, "INV-FLT-2", map[string]any{
		"item_kind": "material", "pricing_category": "bmhp", "drug_class": "", "base_unit_id": tablet, "category_id": childID,
	})
	if status != http.StatusCreated {
		t.Fatalf("material create expected 201, got %d: %v", status, out)
	}

	// ?category_id=<root> includes the child's items; meta.total = 2.
	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/items?category_id="+rootID, token, companyID, merchantID, nil)
	list := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %v", rec.Code, list)
	}
	meta, _ := list["meta"].(map[string]any)
	if meta["total"] != float64(2) {
		t.Fatalf("meta.total = %v, want 2 (list %v)", meta["total"], list["data"])
	}
	seen := map[string]map[string]any{}
	rows, _ := list["data"].([]any)
	for _, r := range rows {
		row := r.(map[string]any)
		seen[row["id"].(string)] = row
	}
	_, okDrug := seen[drugID]
	_, okMat := seen[matID]
	if !okDrug || !okMat || len(seen) != 2 {
		t.Fatalf("list ids = %v, want both child items", seen)
	}
	// List row of the drug: enriched category_path, kemasan_chain (factor
	// DESC → "box › tablet") and the fornas flag.
	drug := seen[drugID]
	if drug["category_path"] != "Root Fil › Anak Fil" {
		t.Fatalf("list category_path = %v, want %q", drug["category_path"], "Root Fil › Anak Fil")
	}
	if drug["kemasan_chain"] != "box › tablet" {
		t.Fatalf("list kemasan_chain = %v, want %q", drug["kemasan_chain"], "box › tablet")
	}
	if drug["is_fornas"] != true {
		t.Fatalf("list is_fornas = %v, want true", drug["is_fornas"])
	}
	// Gate flags (Rx/BHP chips, OOT badge), category_id and row_version travel
	// on the list row — the katalog table reads them straight from the list.
	if drug["is_prescribable"] != true || drug["is_consumable"] != false || drug["is_oot"] != false {
		t.Fatalf("list gates = %v / %v / %v, want true / false / false", drug["is_prescribable"], drug["is_consumable"], drug["is_oot"])
	}
	if drug["row_version"] != float64(1) {
		t.Fatalf("list row_version = %v, want 1", drug["row_version"])
	}
	if drug["category_id"] != childID || drug["manufacturer_id"] != nil {
		t.Fatalf("list category_id / manufacturer_id = %v / %v, want %s / null", drug["category_id"], drug["manufacturer_id"], childID)
	}

	// ?prescribable=true keeps only the Rx item.
	rec = accountRequest(router, http.MethodGet, "/api/v1/inventory/items?prescribable=true", token, companyID, merchantID, nil)
	list = map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	meta, _ = list["meta"].(map[string]any)
	if meta["total"] != float64(1) {
		t.Fatalf("prescribable total = %v, want 1", meta["total"])
	}
	if row, _ := list["data"].([]any); len(row) != 1 || row[0].(map[string]any)["id"] != drugID {
		t.Fatalf("prescribable rows = %v, want only the drug", list["data"])
	}

	// ?uncategorized=true keeps only items without category_id. The API
	// rejects category-less creates (category_required), so seed one row
	// directly (same pattern as other server tests).
	var noCatID string
	if err := pool.QueryRow(ctx, `INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id) VALUES ($1, 'INV-FLT-NC', 'Tanpa Kategori', 'material', 'bmhp', $2) RETURNING id`, companyID, tablet).Scan(&noCatID); err != nil {
		t.Fatalf("seed uncategorized item: %v", err)
	}
	rec = accountRequest(router, http.MethodGet, "/api/v1/inventory/items?uncategorized=true", token, companyID, merchantID, nil)
	list = map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK {
		t.Fatalf("uncategorized expected 200, got %d: %v", rec.Code, list)
	}
	meta, _ = list["meta"].(map[string]any)
	if meta["total"] != float64(1) {
		t.Fatalf("uncategorized meta.total = %v, want 1", meta["total"])
	}
	if row, _ := list["data"].([]any); len(row) != 1 || row[0].(map[string]any)["id"] != noCatID {
		t.Fatalf("uncategorized rows = %v, want only %s", list["data"], noCatID)
	}
	// Plain item (no category, no extra packaging): path + chain null.
	uncatRows, _ := list["data"].([]any)
	plain := uncatRows[0].(map[string]any)
	if plain["category_path"] != nil || plain["kemasan_chain"] != nil {
		t.Fatalf("plain row path/chain = %v / %v, want null", plain["category_path"], plain["kemasan_chain"])
	}

	// Create without category_id → 400 category_required ("category_id": nil
	// eksplisit — invCreateItem mengisi kategori otomatis bila kunci absen).
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-FLT-3", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000062", "category_id": nil,
	})
	if status != http.StatusBadRequest {
		t.Fatalf("no-category create expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "category_required" {
		t.Fatalf("error = %q, want category_required", msg)
	}

	// category_path in the detail joins the ancestor names with " › ".
	status, out = invGet(t, router, token, companyID, merchantID, drugID)
	data := invDetail(t, status, out, http.StatusOK)
	if data["category_path"] != "Root Fil › Anak Fil" {
		t.Fatalf("category_path = %v, want %q", data["category_path"], "Root Fil › Anak Fil")
	}

	// The katalog row action "Nonaktifkan" PATCHes {is_active, row_version} with
	// the token read from the list row, so the list must carry row_version.
	rawToggle, _ := json.Marshal(map[string]any{"is_active": false, "row_version": drug["row_version"]})
	recToggle := accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+drugID, token, companyID, merchantID, rawToggle)
	if recToggle.Code != http.StatusOK {
		t.Fatalf("toggle with list row_version = %d: %s", recToggle.Code, recToggle.Body.String())
	}
	recNoVer := accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+drugID, token, companyID, merchantID, []byte(`{"is_active": true}`))
	if recNoVer.Code != http.StatusBadRequest {
		t.Fatalf("toggle without row_version = %d, want 400", recNoVer.Code)
	}
}

// TestInventoryItem_Duplicates — pg_trgm duplicate candidates: the created
// item is returned with similarity >= 0.45 (spec D-BO-17), and q shorter
// than 3 characters → 400.
func TestInventoryItem_Duplicates(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "dup", "081234610015")
	tablet := invUnitID(t, ctx, pool, "tablet")

	rawCat, _ := json.Marshal(map[string]any{"name": "Kat Dup"})
	recCat := accountRequest(router, http.MethodPost, "/api/v1/inventory/categories", token, companyID, merchantID, rawCat)
	catOut := map[string]any{}
	_ = json.Unmarshal(recCat.Body.Bytes(), &catOut)
	catID := catOut["data"].(map[string]any)["id"].(string)

	status, out, itemID := invCreateItem(t, router, token, companyID, merchantID, "INV-DUP-1", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000071", "name": "Paracetamol 500 mg Tablet", "category_id": catID,
	})
	if status != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", status, out)
	}

	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/duplicates?q=Paracetamol%20500", token, companyID, merchantID, nil)
	list := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicates expected 200, got %d: %v", rec.Code, list)
	}
	rows, _ := list["data"].([]any)
	var found bool
	for _, r := range rows {
		row := r.(map[string]any)
		if row["id"] == itemID {
			if sim, _ := row["similarity"].(float64); sim >= 0.45 {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("item %s not in duplicates with similarity >= 0.45: %v", itemID, list["data"])
	}

	// 2-character q → 400 invalid_request.
	rec = accountRequest(router, http.MethodGet, "/api/v1/inventory/duplicates?q=ab", token, companyID, merchantID, nil)
	short := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &short)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("q=ab expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if msg := invErr(short); msg != "invalid_request" {
		t.Fatalf("error = %q, want invalid_request", msg)
	}
}

// seedManufacturer creates a company manufacturer via the API and returns its id.
func seedManufacturer(t *testing.T, router *gin.Engine, token, companyID, merchantID, name string) string {
	t.Helper()
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID,
		map[string]any{"name": name})
	data := mfrData(t, status, http.StatusCreated, out)
	return data["id"].(string)
}

// patchManufacturer flips is_active on a manufacturer (row_version tracked).
func patchManufacturer(t *testing.T, router *gin.Engine, token, companyID, merchantID, id string, active bool, rowVersion int) {
	t.Helper()
	status, out := mfrReq(t, router, http.MethodPatch, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID,
		map[string]any{"is_active": active, "row_version": rowVersion})
	mfrData(t, status, http.StatusOK, out)
}

// @AC-6 TestInventoryItem_ManufacturerFilter — list filter manufacturer_id
// membatasi baris ke pabrik tsb, meta.total konsisten, tiap baris membawa
// manufacturer_name (null bila tanpa pabrik), dan manufacturer_id bukan UUID
// → 400 validation_failed.
func TestInventoryItem_ManufacturerFilter(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "mfrfilter", "081234610021")
	tablet := invUnitID(t, ctx, pool, "tablet")

	mfrA := seedManufacturer(t, router, token, companyID, merchantID, "Pabrik A")
	mfrB := seedManufacturer(t, router, token, companyID, merchantID, "Pabrik B")

	// 4 item: 2 ber-pabrik A, 1 ber-pabrik B, 1 tanpa pabrik.
	for _, tc := range []struct {
		code string
		mfr  string
	}{{"INV-MF-1", mfrA}, {"INV-MF-2", mfrA}, {"INV-MF-3", mfrB}, {"INV-MF-4", ""}} {
		extra := map[string]any{"base_unit_id": tablet, "kfa_code": "9300000" + tc.code[len(tc.code)-1:]}
		if tc.mfr != "" {
			extra["manufacturer_id"] = tc.mfr
		}
		status, out, _ := invCreateItem(t, router, token, companyID, merchantID, tc.code, extra)
		if status != http.StatusCreated {
			t.Fatalf("%s create expected 201, got %d: %v", tc.code, status, out)
		}
	}

	// (a) tanpa filter → 4 baris, semua punya key manufacturer_name, total 4.
	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/items", token, companyID, merchantID, nil)
	list := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %v", rec.Code, list)
	}
	meta, _ := list["meta"].(map[string]any)
	if meta["total"] != float64(4) {
		t.Fatalf("meta.total = %v, want 4 (data %v)", meta["total"], list["data"])
	}
	rows, _ := list["data"].([]any)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	wantNames := map[string]any{"INV-MF-1 name": "Pabrik A", "INV-MF-2 name": "Pabrik A", "INV-MF-3 name": "Pabrik B", "INV-MF-4 name": nil}
	for _, r := range rows {
		row := r.(map[string]any)
		name, ok := row["manufacturer_name"]
		if !ok {
			t.Fatalf("row %v missing manufacturer_name key", row["id"])
		}
		want, okWant := wantNames[row["name"].(string)]
		if !okWant || name != want {
			t.Fatalf("item %q manufacturer_name = %v, want %v", row["name"], name, want)
		}
	}

	// (b) ?manufacturer_id=<A> → hanya 2 baris pabrik A, total 2.
	rec = accountRequest(router, http.MethodGet, "/api/v1/inventory/items?manufacturer_id="+mfrA, token, companyID, merchantID, nil)
	list = map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK {
		t.Fatalf("filter list expected 200, got %d: %v", rec.Code, list)
	}
	meta, _ = list["meta"].(map[string]any)
	if meta["total"] != float64(2) {
		t.Fatalf("filter meta.total = %v, want 2 (data %v)", meta["total"], list["data"])
	}
	rows, _ = list["data"].([]any)
	if len(rows) != 2 {
		t.Fatalf("filter rows = %d, want 2", len(rows))
	}
	for _, r := range rows {
		row := r.(map[string]any)
		if row["manufacturer_name"] != "Pabrik A" {
			t.Fatalf("filtered row manufacturer_name = %v, want Pabrik A", row["manufacturer_name"])
		}
	}

	// (c) manufacturer_id bukan UUID → 400 validation_failed.
	rec = accountRequest(router, http.MethodGet, "/api/v1/inventory/items?manufacturer_id=bukan-uuid", token, companyID, merchantID, nil)
	bad := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &bad)
	if rec.Code != http.StatusBadRequest || invErr(bad) != "validation_failed" {
		t.Fatalf("bukan-uuid expected 400 validation_failed, got %d: %v", rec.Code, bad)
	}
}

// @AC-6 TestInventoryItem_ManufacturerInactive — D-MM-17: create item dengan
// pabrik nonaktif → 400 manufacturer_inactive; PATCH yang mengirim ulang
// pabrik item itu sendiri tetap 200; pindah ke pabrik nonaktif → 400;
// pabrik diaktifkan lagi → create 201.
func TestInventoryItem_ManufacturerInactive(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "mfrinact", "081234610022")
	tablet := invUnitID(t, ctx, pool, "tablet")

	mfrX := seedManufacturer(t, router, token, companyID, merchantID, "Pabrik X")
	mfrY := seedManufacturer(t, router, token, companyID, merchantID, "Pabrik Y")

	// Item1 sudah terpasang pabrik X (saat X masih aktif).
	status, out, item1 := invCreateItem(t, router, token, companyID, merchantID, "INV-MI-1", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000091", "manufacturer_id": mfrX,
	})
	if status != http.StatusCreated {
		t.Fatalf("item1 create expected 201, got %d: %v", status, out)
	}
	patchManufacturer(t, router, token, companyID, merchantID, mfrX, false, 1)

	// (d1) create item dengan pabrik X nonaktif → 400 manufacturer_inactive.
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-MI-2", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000092", "manufacturer_id": mfrX,
	})
	if status != http.StatusBadRequest || invErr(out) != "manufacturer_inactive" {
		t.Fatalf("d1 create expected 400 manufacturer_inactive, got %d: %v", status, out)
	}

	// (d2) PATCH item1 (field lain) dengan manufacturer_id X dikirim ulang → 200.
	raw, _ := json.Marshal(map[string]any{"name": "INV-MI-1 renamed", "manufacturer_id": mfrX, "row_version": 1})
	rec := accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+item1, token, companyID, merchantID, raw)
	if rec.Code != http.StatusOK {
		t.Fatalf("d2 patch expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// (d3) item ber-pabrik Y pindah ke X nonaktif → 400 manufacturer_inactive.
	status, out, item3 := invCreateItem(t, router, token, companyID, merchantID, "INV-MI-3", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000093", "manufacturer_id": mfrY,
	})
	if status != http.StatusCreated {
		t.Fatalf("item3 create expected 201, got %d: %v", status, out)
	}
	raw, _ = json.Marshal(map[string]any{"manufacturer_id": mfrX, "row_version": 1})
	rec = accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+item3, token, companyID, merchantID, raw)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("d3 patch expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	bad := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &bad)
	if invErr(bad) != "manufacturer_inactive" {
		t.Fatalf("d3 error = %q, want manufacturer_inactive", invErr(bad))
	}

	// (d4) X diaktifkan lagi → create item dengan X → 201.
	patchManufacturer(t, router, token, companyID, merchantID, mfrX, true, 2)
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-MI-4", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000094", "manufacturer_id": mfrX,
	})
	if status != http.StatusCreated {
		t.Fatalf("d4 create expected 201, got %d: %v", status, out)
	}
}

// @AC-6 TestInventoryItems_ImportInactiveManufacturer — impor item CSV:
// baris dengan nama pabrik nonaktif masuk daftar gagal (pesan mengandung
// "nonaktif"), baris ber-pabrik aktif tetap tersimpan.
func TestInventoryItems_ImportInactiveManufacturer(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "imfrinact", "081234620011")
	_ = invCreateCategory(t, router, token, companyID, merchantID, "", "Obat")

	mfrOff := seedManufacturer(t, router, token, companyID, merchantID, "Pabrik Nonaktif Imp")
	patchManufacturer(t, router, token, companyID, merchantID, mfrOff, false, 1)
	seedManufacturer(t, router, token, companyID, merchantID, "Pabrik Aktif Imp")

	csvBytes := invCSV(t, [][]string{
		{"code", "name", "item_kind", "category_path", "base_unit", "packages",
			"is_prescribable", "is_consumable", "manufacturer", "kfa_code",
			"kfa_pov_code", "nie", "drug_class", "storage_temp", "min_fraction", "het_amount"},
		{"IMP-MI-1", "Obat MI 1", "drug", "Obat", "tablet", "tablet:1",
			"true", "false", "Pabrik Nonaktif Imp", "930000101", "", "", "keras", "room", "1", "10000"},
		{"IMP-MI-2", "Obat MI 2", "drug", "Obat", "tablet", "tablet:1",
			"true", "false", "Pabrik Aktif Imp", "930000102", "", "", "keras", "room", "1", "10000"},
	})

	status, out := invUpload(t, router, http.MethodPost, "/api/v1/inventory/items-import",
		token, companyID, merchantID, csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("import expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["imported"] != float64(1) {
		t.Fatalf("imported = %v, want 1: %v", data["imported"], data["errors"])
	}
	errs, _ := data["errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("errors = %d, want 1: %v", len(errs), errs)
	}
	er, _ := errs[0].(map[string]any)
	if row, _ := er["row"].(float64); row != 2 {
		t.Fatalf("error row = %v, want 2", er["row"])
	}
	msg, _ := er["message"].(string)
	if !strings.Contains(msg, "nonaktif") {
		t.Fatalf("error message = %q, want contains nonaktif", msg)
	}

	// Baris pabrik aktif tersimpan; baris pabrik nonaktif tidak.
	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/items?q=IMP-MI-2", token, companyID, merchantID, nil)
	list := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	meta, _ := list["meta"].(map[string]any)
	if meta["total"] != float64(1) {
		t.Fatalf("IMP-MI-2 total = %v, want 1", meta["total"])
	}
	rec = accountRequest(router, http.MethodGet, "/api/v1/inventory/items?q=IMP-MI-1", token, companyID, merchantID, nil)
	list = map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	meta, _ = list["meta"].(map[string]any)
	if meta["total"] != float64(0) {
		t.Fatalf("IMP-MI-1 total = %v, want 0", meta["total"])
	}
}

// invPatchItem PATCHes the item with the given body and returns status + body.
func invPatchItem(t *testing.T, router *gin.Engine, token, companyID, merchantID, itemID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+itemID, token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// @AC TestInventoryItem_PatchClearNullable — PATCH /inventory/items/:id:
// field nullable (manufacturer_id, fornas_start, fornas_end,
// het_effective_from) kirim "" → SQL NULL; omit → nilai lama tetap.
func TestInventoryItem_PatchClearNullable(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "clearnl", "081234610005")
	tablet := invUnitID(t, ctx, pool, "tablet")

	// Seed satu pabrik aktif.
	mfrRaw, _ := json.Marshal(map[string]any{"name": "Pabrik ClearNL"})
	mfrRec := accountRequest(router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID, mfrRaw)
	mfrOut := map[string]any{}
	_ = json.Unmarshal(mfrRec.Body.Bytes(), &mfrOut)
	mfrData, _ := mfrOut["data"].(map[string]any)
	mfrID, _ := mfrData["id"].(string)
	if mfrRec.Code != http.StatusCreated || mfrID == "" {
		t.Fatalf("seed manufacturer expected 201, got %d: %v", mfrRec.Code, mfrOut)
	}

	_, _, itemID := invCreateItem(t, router, token, companyID, merchantID, "INV-CL-1", map[string]any{
		"base_unit_id":       tablet,
		"kfa_code":           "930000093",
		"manufacturer_id":    mfrID,
		"fornas_start":       "2023-01-01",
		"fornas_end":         "2026-12-31",
		"het_amount":         "15000.00",
		"het_effective_from": "2026-01-01",
	})
	if itemID == "" {
		t.Fatalf("missing item id")
	}

	// (a) PATCH set nilai (ubah fornas_end + het_effective_from) → 200, detail memuat nilai baru.
	st, out := invPatchItem(t, router, token, companyID, merchantID, itemID, map[string]any{
		"row_version":        1,
		"fornas_end":         "2027-06-30",
		"het_effective_from": "2026-02-01",
	})
	data := invDetail(t, st, out, http.StatusOK)
	if data["fornas_end"] != "2027-06-30" || data["het_effective_from"] != "2026-02-01" {
		t.Fatalf("set values = %v / %v, want 2027-06-30 / 2026-02-01", data["fornas_end"], data["het_effective_from"])
	}
	if data["manufacturer_id"] == nil {
		t.Fatalf("manufacturer_id should still be set: %v", data["manufacturer_id"])
	}
	rv := int(data["row_version"].(float64))

	// (c) OMIT keempat field → nilai lama TETAP (regresi partial update).
	st, out = invPatchItem(t, router, token, companyID, merchantID, itemID, map[string]any{
		"row_version": rv,
		"name":        "Nama Omit",
	})
	data = invDetail(t, st, out, http.StatusOK)
	if data["fornas_start"] != "2023-01-01" || data["fornas_end"] != "2027-06-30" {
		t.Fatalf("omitted fornas = %v / %v, want keep 2023-01-01 / 2027-06-30", data["fornas_start"], data["fornas_end"])
	}
	if data["het_effective_from"] != "2026-02-01" {
		t.Fatalf("omitted het_effective_from = %v, want keep 2026-02-01", data["het_effective_from"])
	}
	if data["manufacturer_id"] == nil || data["manufacturer_id"] == "" {
		t.Fatalf("omitted manufacturer_id should keep value, got %v", data["manufacturer_id"])
	}
	rv = int(data["row_version"].(float64))

	// (b) PATCH "" keempat field → CLEAR (null di detail).
	st, out = invPatchItem(t, router, token, companyID, merchantID, itemID, map[string]any{
		"row_version":        rv,
		"manufacturer_id":    "",
		"fornas_start":       "",
		"fornas_end":         "",
		"het_effective_from": "",
	})
	data = invDetail(t, st, out, http.StatusOK)
	if v, ok := data["fornas_start"]; ok && v != nil {
		t.Fatalf("cleared fornas_start = %v, want null", v)
	}
	if v, ok := data["fornas_end"]; ok && v != nil {
		t.Fatalf("cleared fornas_end = %v, want null", v)
	}
	if v, ok := data["het_effective_from"]; ok && v != nil {
		t.Fatalf("cleared het_effective_from = %v, want null", v)
	}
	if v, ok := data["manufacturer_id"]; ok && v != nil {
		t.Fatalf("cleared manufacturer_id = %v, want null", v)
	}
}
