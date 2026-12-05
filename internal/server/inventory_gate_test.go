//go:build integration

package server_test

// is_consumable gate + completeness counters (plan
// 2026-12-05-barang-obat-fondasi-a-api-fondasi Task 6, spec fondasi barang
// §5.3/§5.7): the gate rejects kit PUT, manual material request and procedure
// material issue for non-BHP items (400 item_not_consumable) and passes after
// the item is patched to is_consumable; GET /inventory/completeness counts.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// gateUserID resolves the tenant owner's user id (seedAccountOwner creates
// exactly one active user per company).
func gateUserID(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx,
		"SELECT id::text FROM core.app_user WHERE company_id = $1 AND is_active LIMIT 1", companyID).Scan(&id); err != nil {
		t.Fatalf("lookup owner user: %v", err)
	}
	return id
}

// gateSeedWorld seeds the merchant locations (pharmacy + warehouse), one
// procedure service item and the admission → procedure_taken chain
// (in_progress: performed_by + started_at per chk_procedure_in_progress,
// 000116:34-35) using the direct-SQL pattern of material_request_test.go.
func gateSeedWorld(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID, merchantID, userID string) (siID, procID, pharmacyID string) {
	t.Helper()
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','GATE-FRM','Farmasi Uji', ARRAY['pharmacy']::text[]) RETURNING id::text`,
		companyID, merchantID).Scan(&pharmacyID); err != nil {
		t.Fatalf("insert pharmacy: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','GATE-GUD','Gudang Uji', ARRAY['warehouse']::text[])`,
		companyID, merchantID); err != nil {
		t.Fatalf("insert warehouse: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.service_item (company_id, merchant_id, code, name, item_type)
		VALUES ($1,$2,'SI-GATE','Tindakan Gate Uji','procedure') RETURNING id::text`,
		companyID, merchantID).Scan(&siID); err != nil {
		t.Fatalf("insert service_item: %v", err)
	}
	var personID, departmentID, admissionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.person (company_id, full_name, gender) VALUES ($1,'Pasien Gate Uji','male') RETURNING id::text`,
		companyID).Scan(&personID); err != nil {
		t.Fatalf("insert person: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.department (company_id, merchant_id, code, name) VALUES ($1,$2,'GATED','Dept Gate Uji') RETURNING id::text`,
		companyID, merchantID).Scan(&departmentID); err != nil {
		t.Fatalf("insert department: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO operations.admission (company_id, merchant_id, visit_no, person_id, admission_type, department_id, status)
		VALUES ($1,$2,'GATE-001',$3,'inpatient',$4,'admitted') RETURNING id::text`,
		companyID, merchantID, personID, departmentID).Scan(&admissionID); err != nil {
		t.Fatalf("insert admission: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO clinical.procedure_taken
			(company_id, merchant_id, admission_id, service_item_id, requested_by, assigned_to, assigned_at, assigned_by, status, performed_by, started_at, location_id)
		VALUES ($1,$2,$3,$4,$5,$5,now(),$5,'in_progress',$5,now(),$6) RETURNING id::text`,
		companyID, merchantID, admissionID, siID, userID, pharmacyID).Scan(&procID); err != nil {
		t.Fatalf("insert procedure_taken: %v", err)
	}
	return siID, procID, pharmacyID
}

// gateSeedLotBalance plants one available lot (10.000) at the pharmacy for
// the 2xx material issue after the gate passes (pattern procSeedLot /
// procSeedBalance, procedure_test.go).
func gateSeedLotBalance(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID, merchantID, itemID, locationID string) {
	t.Helper()
	var lotID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.lot (company_id, item_id, batch_no, expiry_date)
		VALUES ($1,$2,'BATCH-GATE','2027-06-01') RETURNING id::text`,
		companyID, itemID).Scan(&lotID); err != nil {
		t.Fatalf("insert lot: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.stock_balance (company_id, merchant_id, location_id, item_id, lot_id, source, status, quantity)
		VALUES ($1, $2, $3, $4, $5, 'purchase', 'available', '10.000')`,
		companyID, merchantID, locationID, itemID, lotID); err != nil {
		t.Fatalf("insert stock_balance: %v", err)
	}
}

// gatePutKit PUTs the kit with one line (item + its base item_unit).
func gatePutKit(t *testing.T, router *gin.Engine, token, companyID, merchantID, siID, itemID, unitID string) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"items": []map[string]string{{"item_id": itemID, "quantity": "2", "unit_id": unitID}},
	})
	rec := accountRequest(router, http.MethodPut, "/api/v1/merchants/"+merchantID+"/service-items/"+siID+"/kit", token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// gatePostMaterialRequest creates a manual material request for the procedure.
func gatePostMaterialRequest(t *testing.T, router *gin.Engine, token, companyID, merchantID, procID, itemID, unitID string) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"procedure_taken_id": procID,
		"lines":              []map[string]string{{"item_id": itemID, "quantity": "1", "unit_id": unitID}},
	})
	rec := accountRequest(router, http.MethodPost, "/api/v1/merchants/"+merchantID+"/material-requests", token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// gatePostProcedureMaterial issues material directly on the procedure.
func gatePostProcedureMaterial(t *testing.T, router *gin.Engine, token, companyID, merchantID, procID, itemID, locationID string) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"item_id": itemID, "qty": "1", "location_id": locationID})
	rec := accountRequest(router, http.MethodPost, "/api/v1/procedures/"+procID+"/materials", token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestInventoryItem_GateConsumable — kit PUT, manual material request and
// procedure material issue all reject a non-BHP item with 400
// item_not_consumable; after PATCH is_consumable=true the same three flows
// succeed (kit 200, request 201, issue 201 against seeded stock).
func TestInventoryItem_GateConsumable(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "gate", "081234610011")
	userID := gateUserID(t, ctx, pool, companyID)
	tablet := invUnitID(t, ctx, pool, "tablet")
	siID, procID, pharmacyID := gateSeedWorld(t, ctx, pool, companyID, merchantID, userID)

	// A material-kind item: is_consumable defaults to false (000120:98).
	// Category is mandatory for new items (create guard).
	rawCat, _ := json.Marshal(map[string]any{"name": "Kat Gate"})
	recCat := accountRequest(router, http.MethodPost, "/api/v1/inventory/categories", token, companyID, merchantID, rawCat)
	catOut := map[string]any{}
	_ = json.Unmarshal(recCat.Body.Bytes(), &catOut)
	catID := catOut["data"].(map[string]any)["id"].(string)
	status, out, itemID := invCreateItem(t, router, token, companyID, merchantID, "INV-GATE-1", map[string]any{
		"base_unit_id": tablet, "item_kind": "material", "pricing_category": "bmhp", "drug_class": "", "category_id": catID,
	})
	if status != http.StatusCreated {
		t.Fatalf("item create expected 201, got %d: %v", status, out)
	}
	status, out = invGet(t, router, token, companyID, merchantID, itemID)
	data := invDetail(t, status, out, http.StatusOK)
	if data["is_consumable"] != false {
		t.Fatalf("is_consumable default = %v, want false", data["is_consumable"])
	}
	units, _ := data["units"].([]any)
	unitID := units[0].(map[string]any)["id"].(string)

	gateSeedLotBalance(t, ctx, pool, companyID, merchantID, itemID, pharmacyID)

	// Gate rejects all three flows while is_consumable = false.
	status, out = gatePutKit(t, router, token, companyID, merchantID, siID, itemID, unitID)
	if status != http.StatusBadRequest {
		t.Fatalf("kit PUT expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "item_not_consumable" {
		t.Fatalf("kit error = %q, want item_not_consumable", msg)
	}
	status, out = gatePostMaterialRequest(t, router, token, companyID, merchantID, procID, itemID, unitID)
	if status != http.StatusBadRequest {
		t.Fatalf("material request expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "item_not_consumable" {
		t.Fatalf("request error = %q, want item_not_consumable", msg)
	}
	status, out = gatePostProcedureMaterial(t, router, token, companyID, merchantID, procID, itemID, pharmacyID)
	if status != http.StatusBadRequest {
		t.Fatalf("procedure material expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "item_not_consumable" {
		t.Fatalf("procedure error = %q, want item_not_consumable", msg)
	}

	// PATCH is_consumable=true → the same flows pass.
	raw, _ := json.Marshal(map[string]any{"is_consumable": true, "row_version": 1})
	rec := accountRequest(router, http.MethodPatch, "/api/v1/inventory/items/"+itemID, token, companyID, merchantID, raw)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch is_consumable expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	status, out = gatePutKit(t, router, token, companyID, merchantID, siID, itemID, unitID)
	if status != http.StatusOK {
		t.Fatalf("kit PUT after patch expected 200, got %d: %v", status, out)
	}
	status, out = gatePostMaterialRequest(t, router, token, companyID, merchantID, procID, itemID, unitID)
	if status != http.StatusCreated {
		t.Fatalf("material request after patch expected 201, got %d: %v", status, out)
	}
	status, out = gatePostProcedureMaterial(t, router, token, companyID, merchantID, procID, itemID, pharmacyID)
	if status != http.StatusCreated {
		t.Fatalf("procedure material after patch expected 201, got %d: %v", status, out)
	}
}

// TestInventoryCompleteness_Counts — the four counter fixtures (item without
// category, formulary/merchant_item without reference price, item without a
// default location, drug without active ingredients) each count ≥ 1; no_kfa
// stays 0 (FR-BO-11: drug without KFA is already blocked by
// chk_item_kfa 000067:94-95, so a violating fixture is impossible via the API
// — asserted here as verification only).
func TestInventoryCompleteness_Counts(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "comp", "081234610012")
	tablet := invUnitID(t, ctx, pool, "tablet")

	// Drug (kfa OK per chk_item_kfa) and a general item, both WITHOUT a
	// category and without any merchant_item → no_category, no_location and
	// no_ingredient (drug has no item_ingredient rows) each ≥ 1.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class)
		VALUES ($1,'ITM-COMP-D','Obat Comp Uji','drug','generic',$2,'930000041','keras')`,
		companyID, tablet); err != nil {
		t.Fatalf("seed drug item: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id)
		VALUES ($1,'ITM-COMP-G','Alat Comp Uji','general','other',$2)`,
		companyID, tablet); err != nil {
		t.Fatalf("seed general item: %v", err)
	}
	// merchant_item (formularium) WITHOUT a reference price → no_reference ≥ 1.
	var siID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.service_item (company_id, merchant_id, code, name, item_type)
		VALUES ($1,$2,'SI-COMP','Layanan Comp Uji','procedure') RETURNING id::text`,
		companyID, merchantID).Scan(&siID); err != nil {
		t.Fatalf("seed service_item: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.merchant_item (company_id, merchant_id, item_id, service_item_id)
		VALUES ($1,$2,(SELECT id FROM inventory.item WHERE code = 'ITM-COMP-D'),$3)`,
		companyID, merchantID, siID); err != nil {
		t.Fatalf("seed merchant_item: %v", err)
	}

	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/completeness", token, companyID, merchantID, nil)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK {
		t.Fatalf("completeness expected 200, got %d: %v", rec.Code, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	for _, key := range []string{"no_category", "no_reference", "no_location", "no_ingredient"} {
		if v, _ := data[key].(float64); v < 1 {
			t.Fatalf("%s = %v, want >= 1 (data %v)", key, data[key], data)
		}
	}
	// FR-BO-11 verification: chk_item_kfa makes drug-without-KFA impossible,
	// so the no_kfa counter is always 0.
	if v, _ := data["no_kfa"].(float64); v != 0 {
		t.Fatalf("no_kfa = %v, want 0 (chk_item_kfa memblokir drug tanpa KFA)", data["no_kfa"])
	}
}
