//go:build integration

package server

// Integration tests for the kit bahan standar endpoints and the auto
// material-request helper (plan 2026-12-04-cppt-tindakan-revisi-api Task 2,
// spec 2026-12-04-cppt-tindakan-revisi-design §4.2–4.3). The helper
// createMaterialRequestsForProcedure is unexported, so this file sits in
// package server; container/tenant seeding mirrors stock_ledger_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/auth"
	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

type mreqEnv struct {
	pool                    *pgxpool.Pool
	router                  *gin.Engine
	companyID, merchantID   string
	userID, token           string
	pharmacyID, warehouseID string
}

// mreqEnvSeed registers a tenant via the real endpoints and seeds one
// pharmacy + one warehouse location. The seed tx is committed so the pool
// connection is free for the test.
func mreqEnvSeed(t *testing.T, ctx context.Context, label string) *mreqEnv {
	t.Helper()
	pool := newStockTestPool(t, ctx)
	router := NewRouter(pool, newStockTestRedis(t, ctx), stockTestConfig())
	companyID, userID, token, _ := stockRegisterOwner(t, ctx, pool, router, "mr."+label, "081237910001")
	merchantID := stockMerchantID(t, ctx, pool, companyID)

	tx := stockRuntimeTx(t, ctx, pool, companyID, merchantID)
	var pharmacyID, warehouseID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','FRM-1','Farmasi Utama', ARRAY['pharmacy']::text[]) RETURNING id::text`,
		companyID, merchantID).Scan(&pharmacyID); err != nil {
		t.Fatalf("insert pharmacy location: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','GUD-1','Gudang Utama', ARRAY['warehouse']::text[]) RETURNING id::text`,
		companyID, merchantID).Scan(&warehouseID); err != nil {
		t.Fatalf("insert warehouse location: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit mreq seed: %v", err)
	}
	return &mreqEnv{pool: pool, router: router, companyID: companyID, merchantID: merchantID,
		userID: userID, token: token, pharmacyID: pharmacyID, warehouseID: warehouseID}
}

// mreqSeedKit inserts one procedure service item plus two inventory items of
// the given kinds with tablet units (committed).
func mreqSeedKit(t *testing.T, ctx context.Context, e *mreqEnv, kindA, kindB string) (siID, itemA, itemB, unitA, unitB string) {
	t.Helper()
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.service_item (company_id, merchant_id, code, name, item_type)
		VALUES ($1,$2,$3,$4,'procedure') RETURNING id::text`,
		e.companyID, e.merchantID, "SI-"+kindA+kindB, "Tindakan Kit Uji").Scan(&siID); err != nil {
		t.Fatalf("insert service_item: %v", err)
	}
	tablet := stockUnitID(t, ctx, tx, "tablet")
	itemA = mreqSeedItem(t, ctx, tx, e, kindA, "A", tablet)
	itemB = mreqSeedItem(t, ctx, tx, e, kindB, "B", tablet)
	// unit_id kolom core.service_item_material merujuk inventory.item_unit(id)
	// (FK service_item_material_unit_id_fkey; handler PUT memvalidasi via
	// GetInventoryItemUnitByID) — kembalikan id item_unit, bukan id unit tablet.
	items := []string{itemA, itemB}
	units := []*string{&unitA, &unitB}
	for i, item := range items {
		if err := tx.QueryRow(ctx, `
			INSERT INTO inventory.item_unit (company_id, item_id, unit_id, factor, is_default_purchase, is_default_issue)
			VALUES ($1,$2,$3,1,false,false) RETURNING id::text`, e.companyID, item, tablet).Scan(units[i]); err != nil {
			t.Fatalf("insert item_unit: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit kit seed: %v", err)
	}
	return siID, itemA, itemB, unitA, unitB
}

// mreqSeedItem inserts one inventory item of the given kind (drug needs
// kfa_code + drug_class per chk_item_kfa; other kinds keep drug_class NULL).
func mreqSeedItem(t *testing.T, ctx context.Context, tx pgx.Tx, e *mreqEnv, kind, suffix, unitID string) string {
	t.Helper()
	var id string
	var err error
	if kind == "drug" {
		err = tx.QueryRow(ctx, `
			INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class)
			VALUES ($1,$2,$3,'drug','generic',$4,'93100090','keras') RETURNING id::text`,
			e.companyID, "ITM-"+kind+suffix, "Obat Uji "+suffix, unitID).Scan(&id)
	} else {
		err = tx.QueryRow(ctx, `
			INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id)
			VALUES ($1,$2,$3,$4,'bmhp',$5) RETURNING id::text`,
			e.companyID, "ITM-"+kind+suffix, "Bahan Uji "+suffix, kind, unitID).Scan(&id)
	}
	if err != nil {
		t.Fatalf("insert %s item: %v", kind, err)
	}
	return id
}

// mreqDo performs an authenticated tenant request and decodes the JSON body.
func mreqDo(t *testing.T, router *gin.Engine, method, path, token, companyID, merchantID string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func mreqLines(t *testing.T, out map[string]any) []any {
	t.Helper()
	data, _ := out["data"].(map[string]any)
	lines, _ := data["lines"].([]any)
	return lines
}

// TestServiceItemMaterial_PutReplacesLines — PUT replaces the whole kit: 2 →
// 2, then PUT with item A only → GET 1 and row B soft-deleted.
func TestServiceItemMaterial_PutReplacesLines(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "put")
	si, itemA, itemB, unitA, unitB := mreqSeedKit(t, ctx, e, "material", "material")

	path := "/api/v1/merchants/" + e.merchantID + "/service-items/" + si + "/kit"
	rec, out := mreqDo(t, e.router, http.MethodPut, path, e.token, e.companyID, e.merchantID, map[string]any{
		"items": []map[string]string{
			{"item_id": itemA, "quantity": "2", "unit_id": unitA},
			{"item_id": itemB, "quantity": "3", "unit_id": unitB},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT 2 items expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := len(mreqLines(t, out)); got != 2 {
		t.Fatalf("expected 2 kit lines, got %d: %s", got, rec.Body.String())
	}

	rec, out = mreqDo(t, e.router, http.MethodPut, path, e.token, e.companyID, e.merchantID, map[string]any{
		"items": []map[string]string{{"item_id": itemA, "quantity": "5", "unit_id": unitA}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT 1 item expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	lines := mreqLines(t, out)
	if got := len(lines); got != 1 {
		t.Fatalf("expected 1 kit line after replace, got %d: %s", got, rec.Body.String())
	}

	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	var deletedCount int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM core.service_item_material
		WHERE service_item_id = $1::uuid AND item_id = $2::uuid AND deleted_at IS NOT NULL`,
		si, itemB).Scan(&deletedCount); err != nil {
		t.Fatalf("count soft-deleted row: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit verify tx: %v", err)
	}
	if deletedCount != 1 {
		t.Fatalf("expected item B soft-deleted exactly once, got %d", deletedCount)
	}
}

// mreqSeedNoPermUser inserts a tenant user whose merchant role has no
// permission grants (pola seedRestrictedAuditUser, audit_test.go — package
// server_test tidak terlihat dari sini). Returns the fixed user id.
func mreqSeedNoPermUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID, merchantID, username string) string {
	t.Helper()
	userID := "6c6c6c6c-6c6c-6c6c-6c6c-6c6c6c6c6c6c"
	roleID := "6d6d6d6d-6d6d-6d6d-6d6d-6d6d6d6d6d6d"
	if _, err := pool.Exec(ctx, "INSERT INTO core.role (id, company_id, name) VALUES ($1, $2, 'No Kit Access')", roleID, companyID); err != nil {
		t.Fatalf("seed no-perm role: %v", err)
	}
	// Token is minted directly via auth.GenerateToken (no login), so a dummy
	// hash satisfies the NOT NULL column.
	if _, err := pool.Exec(ctx, "INSERT INTO core.app_user (id, company_id, username, password_hash, is_active) VALUES ($1, $2, $3, 'integration-no-login', true)", userID, companyID, username); err != nil {
		t.Fatalf("seed no-perm user: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO core.user_merchant_role (user_id, merchant_id, role_id) VALUES ($1, $2, $3)", userID, merchantID, roleID); err != nil {
		t.Fatalf("seed user_merchant_role: %v", err)
	}
	return userID
}

// TestServiceItemMaterial_RoutesRequirePermission — a user whose role carries
// no permissions (seedRestrictedAuditUser) lacks core.tariff.manage; PUT kit
// must be 403 (the owner role granted at registration has every permission).
func TestServiceItemMaterial_RoutesRequirePermission(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "perm")
	si, itemA, _, unitA, _ := mreqSeedKit(t, ctx, e, "material", "material")

	restrictedUserID := mreqSeedNoPermUser(t, ctx, e.pool, e.companyID, e.merchantID, "mr.perm.nomanage")
	restrictedToken, err := auth.GenerateToken(stockTestConfig().JWTSecret, restrictedUserID, e.companyID, e.merchantID, "", "mr.perm.nomanage", "mr-perm-device", time.Hour)
	if err != nil {
		t.Fatalf("generate restricted token: %v", err)
	}

	path := "/api/v1/merchants/" + e.merchantID + "/service-items/" + si + "/kit"
	rec, _ := mreqDo(t, e.router, http.MethodPut, path, restrictedToken, e.companyID, e.merchantID, map[string]any{
		"items": []map[string]string{{"item_id": itemA, "quantity": "1", "unit_id": unitA}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PUT kit without core.tariff.manage expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestMaterialRequest_AutoCreatedPerOrigin — a kit with one drug item and one
// material item produces TWO material requests (pharmacy vs warehouse origin)
// plus two gudang notifications.
func TestMaterialRequest_AutoCreatedPerOrigin(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "auto")
	si, drugItem, matItem, unitDrug, unitMat := mreqSeedKit(t, ctx, e, "drug", "material")

	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	q := sqlcgen.New(tx)
	var kitDrug, kitMat string
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.service_item_material
			(company_id, merchant_id, service_item_id, item_id, quantity, unit_id, created_by)
		VALUES ($1,$2,$3,$4,1,$5,$6) RETURNING id::text`,
		e.companyID, e.merchantID, si, drugItem, unitDrug, e.userID).Scan(&kitDrug); err != nil {
		t.Fatalf("insert drug kit row: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.service_item_material
			(company_id, merchant_id, service_item_id, item_id, quantity, unit_id, created_by)
		VALUES ($1,$2,$3,$4,2,$5,$6) RETURNING id::text`,
		e.companyID, e.merchantID, si, matItem, unitMat, e.userID).Scan(&kitMat); err != nil {
		t.Fatalf("insert material kit row: %v", err)
	}

	// Real procedure row (FK from inventory.material_request) via
	// person → department → admission → procedure_taken.
	var personID, departmentID, admissionID, procID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.person (company_id, full_name, gender) VALUES ($1,'Pasien Kit Uji','male') RETURNING id::text`,
		e.companyID).Scan(&personID); err != nil {
		t.Fatalf("insert person: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.department (company_id, merchant_id, code, name) VALUES ($1,$2,'MRQD','Dept Kit Uji') RETURNING id::text`,
		e.companyID, e.merchantID).Scan(&departmentID); err != nil {
		t.Fatalf("insert department: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO operations.admission (company_id, merchant_id, visit_no, person_id, admission_type, department_id, status)
		VALUES ($1,$2,$3,$4,'inpatient',$5,'admitted') RETURNING id::text`,
		e.companyID, e.merchantID, "MRQ-001", personID, departmentID).Scan(&admissionID); err != nil {
		t.Fatalf("insert admission: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO clinical.procedure_taken (company_id, merchant_id, admission_id, service_item_id, requested_by, assigned_to, assigned_at, assigned_by)
		VALUES ($1,$2,$3,$4,$5,$5,now(),$5) RETURNING id::text`,
		e.companyID, e.merchantID, admissionID, si, e.userID).Scan(&procID); err != nil {
		t.Fatalf("insert procedure_taken: %v", err)
	}

	qtyDrug, err := parseNumeric("1.000")
	if err != nil {
		t.Fatalf("parse qty drug: %v", err)
	}
	qtyMat, err := parseNumeric("2.000")
	if err != nil {
		t.Fatalf("parse qty material: %v", err)
	}
	p := procedureTakenRow{
		ID:            stockMustUUID(t, ctx, tx, procID),
		CompanyID:     stockMustUUID(t, ctx, tx, e.companyID),
		MerchantID:    stockMustUUID(t, ctx, tx, e.merchantID),
		AdmissionID:   stockMustUUID(t, ctx, tx, admissionID),
		LocationID:    stockMustUUID(t, ctx, tx, e.pharmacyID),
		ProcedureName: "Tindakan Kit Uji",
	}
	kitLines := []kitLineRow{
		{KitLineID: stockMustUUID(t, ctx, tx, kitDrug), ItemID: stockMustUUID(t, ctx, tx, drugItem),
			UnitID: stockMustUUID(t, ctx, tx, unitDrug), Quantity: qtyDrug, ItemKind: "drug"},
		{KitLineID: stockMustUUID(t, ctx, tx, kitMat), ItemID: stockMustUUID(t, ctx, tx, matItem),
			UnitID: stockMustUUID(t, ctx, tx, unitMat), Quantity: qtyMat, ItemKind: "material"},
	}
	ids, skipped, err := createMaterialRequestsForProcedure(ctx, q, p, kitLines, stockMustUUID(t, ctx, tx, e.userID))
	if err != nil {
		t.Fatalf("createMaterialRequestsForProcedure: %v", err)
	}
	if skipped {
		t.Fatal("expected skipped=false when both origin locations exist")
	}
	if len(ids) != 2 {
		t.Fatalf("expected 2 material requests, got %d", len(ids))
	}

	// One request per origin: drug → pharmacy, material → warehouse.
	var originDrug, originMat string
	if err := tx.QueryRow(ctx, `
		SELECT l.functions[1] FROM inventory.material_request r
		JOIN core.location l ON l.id = r.origin_location_id
		JOIN inventory.material_request_line rl ON rl.material_request_id = r.id
		WHERE rl.item_id = $1::uuid`, drugItem).Scan(&originDrug); err != nil {
		t.Fatalf("read drug request origin: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT l.functions[1] FROM inventory.material_request r
		JOIN core.location l ON l.id = r.origin_location_id
		JOIN inventory.material_request_line rl ON rl.material_request_id = r.id
		WHERE rl.item_id = $1::uuid`, matItem).Scan(&originMat); err != nil {
		t.Fatalf("read material request origin: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit auto test tx: %v", err)
	}
	if originDrug != "pharmacy" || originMat != "warehouse" {
		t.Fatalf("expected origins pharmacy/warehouse, got %s/%s", originDrug, originMat)
	}

	// Two gudang notifications, one per request.
	tx = stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	var notifCount int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM core.notification
		WHERE merchant_id = $1::uuid AND channel = 'gudang' AND reference_table = 'inventory.material_request'`,
		e.merchantID).Scan(&notifCount); err != nil {
		t.Fatalf("count gudang notifications: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit notif verify tx: %v", err)
	}
	if notifCount != 2 {
		t.Fatalf("expected 2 gudang notifications, got %d", notifCount)
	}
}
