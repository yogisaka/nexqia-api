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
	"regexp"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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
// is_consumable=true: the material-request/kit flows gate on BHP
// (item_not_consumable), so seeded items must be consumable to exercise
// request logic instead of the gate.
func mreqSeedItem(t *testing.T, ctx context.Context, tx pgx.Tx, e *mreqEnv, kind, suffix, unitID string) string {
	t.Helper()
	var id string
	var err error
	if kind == "drug" {
		err = tx.QueryRow(ctx, `
			INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class, is_consumable)
			VALUES ($1,$2,$3,'drug','generic',$4,'93100090','keras',true) RETURNING id::text`,
			e.companyID, "ITM-"+kind+suffix, "Obat Uji "+suffix, unitID).Scan(&id)
	} else {
		err = tx.QueryRow(ctx, `
			INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, is_consumable)
			VALUES ($1,$2,$3,$4,'bmhp',$5,true) RETURNING id::text`,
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

// ── Task 4: request lifecycle (plan 2026-12-04 Task 4) ──────────────────

// mreqSeedLot plants a lot for one item (stockSeedLot needs only companyStr
// + item on the stockWorld).
func mreqSeedLot(t *testing.T, ctx context.Context, e *mreqEnv, itemID, batch string, expiry time.Time) pgtype.UUID {
	t.Helper()
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	w := &stockWorld{pool: e.pool, companyStr: e.companyID, item: pgtypeUUID(itemID)}
	lot := stockSeedLot(t, ctx, tx, w, batch, &expiry, false)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit lot: %v", err)
	}
	return lot
}

// mreqSeedBalance adds qty (milli) of one lot at the pharmacy via the ledger
// (production receipt path).
func mreqSeedBalance(t *testing.T, ctx context.Context, e *mreqEnv, itemID string, lotID pgtype.UUID, qtyMilli int64) {
	t.Helper()
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	q := sqlcgen.New(tx)
	if _, err := applyStockMove(ctx, q, pgtypeUUID(e.merchantID), pgtypeUUID(e.companyID), pgtypeUUID(e.userID), stockMoveInput{
		Key:      stockKey{LocationID: pgtypeUUID(e.pharmacyID), LotID: lotID, Source: "purchase", Status: "available"},
		ItemID:   pgtypeUUID(itemID),
		Qty:      numericFromMilli(qtyMilli),
		UnitCost: pgtype.Numeric{Valid: true},
		MoveType: "receipt",
		MoveDate: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit balance: %v", err)
	}
}

// mreqBalanceQty reads the available purchase balance of one lot at one
// location ("" when the balance row does not exist).
func mreqBalanceQty(t *testing.T, ctx context.Context, e *mreqEnv, locID string, lotID pgtype.UUID) string {
	t.Helper()
	var qty *string
	err := e.pool.QueryRow(ctx, `
		SELECT quantity::text FROM inventory.stock_balance
		WHERE merchant_id = $1::uuid AND location_id = $2::uuid AND lot_id = $3
		  AND source = 'purchase' AND status = 'available'`,
		e.merchantID, locID, lotID).Scan(&qty)
	if err != nil && err.Error() != "no rows in result set" {
		t.Fatalf("read balance: %v", err)
	}
	if qty == nil {
		return ""
	}
	return *qty
}

// mreqRequestStatus reads the live status of one request.
func mreqRequestStatus(t *testing.T, ctx context.Context, e *mreqEnv, id string) string {
	t.Helper()
	var s string
	if err := e.pool.QueryRow(ctx, `SELECT status FROM inventory.material_request WHERE id = $1::uuid`, id).Scan(&s); err != nil {
		t.Fatalf("read request status: %v", err)
	}
	return s
}

// mreqNotifRead reports whether the gudang notification of one request is
// read (fails when no notification exists).
func mreqNotifRead(t *testing.T, ctx context.Context, e *mreqEnv, id string) bool {
	t.Helper()
	var isRead bool
	if err := e.pool.QueryRow(ctx, `
		SELECT is_read FROM core.notification
		WHERE reference_table = 'inventory.material_request' AND reference_id = $1::uuid`,
		id).Scan(&isRead); err != nil {
		t.Fatalf("read notification: %v", err)
	}
	return isRead
}

// mreqSeedPackUnit adds a packaging item_unit with the given factor for one
// item, reusing a SEEDED unit (inventory.unit tidak bisa di-INSERT dari
// sesi runtime test — permission denied) — qty_base = quantity × factor.
func mreqSeedPackUnit(t *testing.T, ctx context.Context, e *mreqEnv, itemID, code, factor string) string {
	t.Helper()
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	var unitID, itemUnitID string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM inventory.unit WHERE code = $1`, code).Scan(&unitID); err != nil {
		t.Fatalf("resolve unit %s: %v", code, err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO inventory.item_unit (company_id, item_id, unit_id, factor)
		VALUES ($1,$2,$3,$4::numeric) RETURNING id::text`,
		e.companyID, itemID, unitID, factor).Scan(&itemUnitID); err != nil {
		t.Fatalf("insert pack item_unit: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit pack unit: %v", err)
	}
	return itemUnitID
}

// mreqSeedProcedure inserts person → department → admission →
// procedure_taken (status default requested). The procedure's location is
// the WAREHOUSE so the request transfers pharmacy → warehouse.
func mreqSeedProcedure(t *testing.T, ctx context.Context, e *mreqEnv, siID, visit string) (admissionID, procID string) {
	t.Helper()
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	var personID, departmentID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.person (company_id, full_name, gender, medical_record_no)
		VALUES ($1,'Pasien Uji Request','male',$2) RETURNING id::text`,
		e.companyID, "RM-"+visit).Scan(&personID); err != nil {
		t.Fatalf("insert person: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.department (company_id, merchant_id, code, name)
		VALUES ($1,$2,$3,'Dept Uji') RETURNING id::text`,
		e.companyID, e.merchantID, "DP-"+visit).Scan(&departmentID); err != nil {
		t.Fatalf("insert department: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO operations.admission (company_id, merchant_id, visit_no, person_id, admission_type, department_id, status)
		VALUES ($1,$2,$3,$4,'inpatient',$5,'admitted') RETURNING id::text`,
		e.companyID, e.merchantID, visit, personID, departmentID).Scan(&admissionID); err != nil {
		t.Fatalf("insert admission: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO clinical.procedure_taken (company_id, merchant_id, admission_id, service_item_id, requested_by, assigned_to, assigned_at, assigned_by, location_id)
		VALUES ($1,$2,$3,$4,$5,$5,now(),$5,$6) RETURNING id::text`,
		e.companyID, e.merchantID, admissionID, siID, e.userID, e.warehouseID).Scan(&procID); err != nil {
		t.Fatalf("insert procedure_taken: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit procedure seed: %v", err)
	}
	return admissionID, procID
}

// mreqCreateRequest POSTs a manual material request (one drug line).
func mreqCreateRequest(t *testing.T, e *mreqEnv, procID, itemID, unitID, qty string) (int, map[string]any) {
	t.Helper()
	base := "/api/v1/merchants/" + e.merchantID + "/material-requests"
	rec, out := mreqDo(t, e.router, http.MethodPost, base, e.token, e.companyID, e.merchantID, map[string]any{
		"procedure_taken_id": procID,
		"lines": []map[string]string{
			{"item_id": itemID, "quantity": qty, "unit_id": unitID},
		},
	})
	return rec.Code, out
}

func mreqFirstID(t *testing.T, out map[string]any) string {
	t.Helper()
	data, _ := out["data"].([]any)
	if len(data) == 0 {
		t.Fatalf("no created request in response: %v", out)
	}
	first, _ := data[0].(map[string]any)
	id, _ := first["id"].(string)
	if id == "" {
		t.Fatalf("missing id: %v", first)
	}
	return id
}

// mreqSigJSON — fixture tanda tangan digital (literal plan-01 Task 4, bentuk
// PERSIS SignatureValue komponen CPPT).
const mreqSigJSON = `{"strokes":[{"points":[{"x":0.12,"y":0.40},{"x":0.13,"y":0.41}],"color":"#1769aa","width":2,"label":null}],"name":"Penerima Uji","at":"2026-12-16T10:00:00+07:00"}`

// mreqIssueBody — body issue wajib (plan-02 Task 1, R-08): nama penerima +
// tanda tangan digital penerima.
func mreqIssueBody() map[string]any {
	return map[string]any{
		"receiver_name": "Sari Wulandari",
		"signature":     json.RawMessage(mreqSigJSON),
	}
}

// mreqAction POSTs one lifecycle action on a request.
func mreqAction(t *testing.T, e *mreqEnv, token, id, action string, body map[string]any) (int, map[string]any) {
	t.Helper()
	path := "/api/v1/merchants/" + e.merchantID + "/material-requests/" + id + "/" + action
	rec, out := mreqDo(t, e.router, http.MethodPost, path, token, e.companyID, e.merchantID, body)
	return rec.Code, out
}

// mreqToReady drives one request to the ready state.
func mreqToReady(t *testing.T, ctx context.Context, e *mreqEnv, reqID string) {
	t.Helper()
	for _, action := range []string{"prepare", "ready"} {
		code, out := mreqAction(t, e, e.token, reqID, action, nil)
		if code != http.StatusOK {
			t.Fatalf("%s expected 200, got %d: %v", action, code, out)
		}
	}
}

// mreqCancelProcedure flips the procedure to cancelled (prasyarat return).
func mreqCancelProcedure(t *testing.T, ctx context.Context, e *mreqEnv, procID string) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		UPDATE clinical.procedure_taken
		SET status = 'cancelled', cancel_reason = 'order dibatalkan',
		    cancelled_by = $2::uuid, cancelled_at = now()
		WHERE id = $1::uuid`, procID, e.userID); err != nil {
		t.Fatalf("cancel procedure: %v", err)
	}
}

// TestMaterialRequest_Lifecycle — requested→preparing→ready→issue: FEFO
// transfer origin→target, qty kemasan × factor (2 pak × 10 = 20 base),
// saldo origin turun & target naik TEPAT SEKALI per lot, status issued,
// notifikasi is_read (G5).
func TestMaterialRequest_Lifecycle(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "life")
	si, itemDrug, _, _, _ := mreqSeedKit(t, ctx, e, "drug", "material")
	packUnit := mreqSeedPackUnit(t, ctx, e, itemDrug, "kaplet", "10")
	_, procID := mreqSeedProcedure(t, ctx, e, si, "MRQ-L1")
	edNear, edFar := opsED(30), opsED(90)
	lotNear := mreqSeedLot(t, ctx, e, itemDrug, "L-NEAR", edNear)
	lotFar := mreqSeedLot(t, ctx, e, itemDrug, "L-FAR", edFar)
	mreqSeedBalance(t, ctx, e, itemDrug, lotNear, 15_000)
	mreqSeedBalance(t, ctx, e, itemDrug, lotFar, 15_000)

	code, out := mreqCreateRequest(t, e, procID, itemDrug, packUnit, "2")
	if code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", code, out)
	}
	reqID := mreqFirstID(t, out)

	// prepare: requested → preparing + notification read (G5).
	code, out = mreqAction(t, e, e.token, reqID, "prepare", nil)
	if code != http.StatusOK || mreqRequestStatus(t, ctx, e, reqID) != "preparing" {
		t.Fatalf("prepare expected 200 preparing, got %d: %v", code, out)
	}
	if !mreqNotifRead(t, ctx, e, reqID) {
		t.Fatal("notification not read after prepare")
	}

	code, out = mreqAction(t, e, e.token, reqID, "ready", nil)
	if code != http.StatusOK || mreqRequestStatus(t, ctx, e, reqID) != "ready" {
		t.Fatalf("ready expected 200 ready, got %d: %v", code, out)
	}

	// issue: qty_base = 2 × 10 = 20 → FEFO near lot 15 lalu far lot 5.
	code, out = mreqAction(t, e, e.token, reqID, "issue", mreqIssueBody())
	if code != http.StatusOK {
		t.Fatalf("issue expected 200, got %d: %v", code, out)
	}
	if s := mreqRequestStatus(t, ctx, e, reqID); s != "issued" {
		t.Fatalf("status = %s, want issued", s)
	}
	// Origin (pharmacy): near 15.000 → 0.000, far 15.000 → 10.000 — TEPAT
	// SEKALI per lot.
	if got := mreqBalanceQty(t, ctx, e, e.pharmacyID, lotNear); got != "0.000" {
		t.Fatalf("origin near = %s, want 0.000", got)
	}
	if got := mreqBalanceQty(t, ctx, e, e.pharmacyID, lotFar); got != "10.000" {
		t.Fatalf("origin far = %s, want 10.000", got)
	}
	// Target (warehouse): near 0 → 15.000, far 0 → 5.000.
	if got := mreqBalanceQty(t, ctx, e, e.warehouseID, lotNear); got != "15.000" {
		t.Fatalf("target near = %s, want 15.000", got)
	}
	if got := mreqBalanceQty(t, ctx, e, e.warehouseID, lotFar); got != "5.000" {
		t.Fatalf("target far = %s, want 5.000", got)
	}
	if !mreqNotifRead(t, ctx, e, reqID) {
		t.Fatal("notification not read after issue")
	}
}

// TestMaterialRequest_IssueInsufficient — stok kurang → 409
// insufficient_stock (shortage per baris), saldo TIDAK berubah, status
// tetap ready.
func TestMaterialRequest_IssueInsufficient(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "insuf")
	si, itemDrug, _, unitDrug, _ := mreqSeedKit(t, ctx, e, "drug", "material")
	_, procID := mreqSeedProcedure(t, ctx, e, si, "MRQ-I1")
	lot := mreqSeedLot(t, ctx, e, itemDrug, "L-INS", opsED(60))
	mreqSeedBalance(t, ctx, e, itemDrug, lot, 5_000)

	code, out := mreqCreateRequest(t, e, procID, itemDrug, unitDrug, "10")
	if code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", code, out)
	}
	reqID := mreqFirstID(t, out)
	mreqToReady(t, ctx, e, reqID)

	code, out = mreqAction(t, e, e.token, reqID, "issue", mreqIssueBody())
	if code != http.StatusConflict {
		t.Fatalf("issue expected 409, got %d: %v", code, out)
	}
	if errCode, _ := out["error"].(string); errCode != "insufficient_stock" {
		t.Fatalf("error = %v, want insufficient_stock", out)
	}
	data, _ := out["data"].(map[string]any)
	lines, _ := data["lines"].([]any)
	if len(lines) != 1 {
		t.Fatalf("expected 1 shortage line, got %v", data)
	}
	line, _ := lines[0].(map[string]any)
	if line["shortage"] != "5.000" {
		t.Fatalf("shortage = %v, want 5.000 (10 requested − 5 available)", line)
	}
	// Saldo TIDAK berubah, status tetap ready.
	if got := mreqBalanceQty(t, ctx, e, e.pharmacyID, lot); got != "5.000" {
		t.Fatalf("balance changed after failed issue: %s", got)
	}
	if s := mreqRequestStatus(t, ctx, e, reqID); s != "ready" {
		t.Fatalf("status = %s, want ready", s)
	}
}

// TestMaterialRequest_ReceiveThenReturn — receive dari issued → received
// (received_by terisi); receive dari preparing → 409; return bila prosedur
// cancelled → returned + saldo kembali ke origin.
func TestMaterialRequest_ReceiveThenReturn(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "recv")
	si, itemDrug, _, unitDrug, _ := mreqSeedKit(t, ctx, e, "drug", "material")
	_, procID := mreqSeedProcedure(t, ctx, e, si, "MRQ-R1")
	lot := mreqSeedLot(t, ctx, e, itemDrug, "L-RCV", opsED(60))
	mreqSeedBalance(t, ctx, e, itemDrug, lot, 10_000)

	code, out := mreqCreateRequest(t, e, procID, itemDrug, unitDrug, "3")
	if code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", code, out)
	}
	reqID := mreqFirstID(t, out)
	mreqToReady(t, ctx, e, reqID)
	code, out = mreqAction(t, e, e.token, reqID, "issue", mreqIssueBody())
	if code != http.StatusOK {
		t.Fatalf("issue expected 200, got %d: %v", code, out)
	}

	// receive dari issued → received + received_by.
	code, out = mreqAction(t, e, e.token, reqID, "receive", nil)
	if code != http.StatusOK || mreqRequestStatus(t, ctx, e, reqID) != "received" {
		t.Fatalf("receive expected 200 received, got %d: %v", code, out)
	}
	var receivedBy *string
	if err := e.pool.QueryRow(ctx, `SELECT received_by::text FROM inventory.material_request WHERE id = $1::uuid`, reqID).Scan(&receivedBy); err != nil {
		t.Fatalf("read received_by: %v", err)
	}
	if receivedBy == nil || *receivedBy != e.userID {
		t.Fatalf("received_by = %v, want %s", receivedBy, e.userID)
	}
	// receive lagi (dari received) → 409.
	code, _ = mreqAction(t, e, e.token, reqID, "receive", nil)
	if code != http.StatusConflict {
		t.Fatalf("re-receive expected 409, got %d", code)
	}

	// receive dari preparing (request kedua) → 409 invalid_transition.
	code, out = mreqCreateRequest(t, e, procID, itemDrug, unitDrug, "1")
	if code != http.StatusCreated {
		t.Fatalf("create 2 expected 201, got %d: %v", code, out)
	}
	req2 := mreqFirstID(t, out)
	if code, _ := mreqAction(t, e, e.token, req2, "prepare", nil); code != http.StatusOK {
		t.Fatalf("prepare 2 failed")
	}
	if code, out := mreqAction(t, e, e.token, req2, "receive", nil); code != http.StatusConflict {
		t.Fatalf("receive from preparing expected 409, got %d: %v", code, out)
	}
	_, _ = mreqAction(t, e, e.token, req2, "cancel", map[string]any{"reason": "uji"})

	// return: prosedur belum cancelled → 409.
	code, _ = mreqAction(t, e, e.token, reqID, "return", map[string]any{"reason": "order batal"})
	if code != http.StatusConflict {
		t.Fatalf("return before procedure cancel expected 409, got %d", code)
	}

	// prosedur cancelled → return: saldo target balik ke origin.
	mreqCancelProcedure(t, ctx, e, procID)
	code, out = mreqAction(t, e, e.token, reqID, "return", map[string]any{"reason": "order batal"})
	if code != http.StatusOK || mreqRequestStatus(t, ctx, e, reqID) != "returned" {
		t.Fatalf("return expected 200 returned, got %d: %v", code, out)
	}
	if got := mreqBalanceQty(t, ctx, e, e.warehouseID, lot); got != "0.000" {
		t.Fatalf("target after return = %s, want 0.000", got)
	}
	if got := mreqBalanceQty(t, ctx, e, e.pharmacyID, lot); got != "10.000" {
		t.Fatalf("origin after return = %s, want 10.000", got)
	}
	if !mreqNotifRead(t, ctx, e, reqID) {
		t.Fatal("notification not read after return")
	}
}

// TestMaterialRequest_CancelAndReturn — cancel tanpa alasan → 400; cancel
// dari ready → 200 cancelled; issue dari cancelled → 409; return tanpa
// prosedur cancelled → 409.
func TestMaterialRequest_CancelAndReturn(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "canc")
	si, itemDrug, _, unitDrug, _ := mreqSeedKit(t, ctx, e, "drug", "material")
	_, procID := mreqSeedProcedure(t, ctx, e, si, "MRQ-C1")
	lot := mreqSeedLot(t, ctx, e, itemDrug, "L-CAN", opsED(60))
	mreqSeedBalance(t, ctx, e, itemDrug, lot, 10_000)

	code, out := mreqCreateRequest(t, e, procID, itemDrug, unitDrug, "2")
	if code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", code, out)
	}
	reqID := mreqFirstID(t, out)
	mreqToReady(t, ctx, e, reqID)

	// alasan kosong → 400 cancel_reason_required.
	code, out = mreqAction(t, e, e.token, reqID, "cancel", map[string]any{"reason": "  "})
	if code != http.StatusBadRequest {
		t.Fatalf("cancel empty reason expected 400, got %d: %v", code, out)
	}
	if errCode, _ := out["error"].(string); errCode != "cancel_reason_required" {
		t.Fatalf("error = %v, want cancel_reason_required", out)
	}
	// cancel dari ready → 200 cancelled.
	code, out = mreqAction(t, e, e.token, reqID, "cancel", map[string]any{"reason": "stok habis"})
	if code != http.StatusOK || mreqRequestStatus(t, ctx, e, reqID) != "cancelled" {
		t.Fatalf("cancel expected 200 cancelled, got %d: %v", code, out)
	}
	var reason *string
	if err := e.pool.QueryRow(ctx, `SELECT cancelled_reason FROM inventory.material_request WHERE id = $1::uuid`, reqID).Scan(&reason); err != nil {
		t.Fatalf("read cancelled_reason: %v", err)
	}
	if reason == nil || *reason != "stok habis" {
		t.Fatalf("cancelled_reason = %v, want stok habis", reason)
	}
	// issue dari cancelled → 409; saldo tak berubah.
	code, _ = mreqAction(t, e, e.token, reqID, "issue", mreqIssueBody())
	if code != http.StatusConflict {
		t.Fatalf("issue from cancelled expected 409, got %d", code)
	}
	if got := mreqBalanceQty(t, ctx, e, e.pharmacyID, lot); got != "10.000" {
		t.Fatalf("balance changed by cancelled request: %s", got)
	}
	if !mreqNotifRead(t, ctx, e, reqID) {
		t.Fatal("notification not read after cancel")
	}

	// issued + prosedur belum cancelled → return 409.
	code, out = mreqCreateRequest(t, e, procID, itemDrug, unitDrug, "1")
	if code != http.StatusCreated {
		t.Fatalf("create 2 expected 201, got %d: %v", code, out)
	}
	req2 := mreqFirstID(t, out)
	mreqToReady(t, ctx, e, req2)
	code, out = mreqAction(t, e, e.token, req2, "issue", mreqIssueBody())
	if code != http.StatusOK {
		t.Fatalf("issue 2 expected 200, got %d: %v", code, out)
	}
	code, _ = mreqAction(t, e, e.token, req2, "return", map[string]any{"reason": "batal"})
	if code != http.StatusConflict {
		t.Fatalf("return without cancelled procedure expected 409, got %d", code)
	}
}

// TestMaterialRequest_InvalidTransitions — ready dari requested → 409
// invalid_transition.
func TestMaterialRequest_InvalidTransitions(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "inv")
	si, itemDrug, _, unitDrug, _ := mreqSeedKit(t, ctx, e, "drug", "material")
	_, procID := mreqSeedProcedure(t, ctx, e, si, "MRQ-V1")

	code, out := mreqCreateRequest(t, e, procID, itemDrug, unitDrug, "1")
	if code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", code, out)
	}
	reqID := mreqFirstID(t, out)

	code, out = mreqAction(t, e, e.token, reqID, "ready", nil)
	if code != http.StatusConflict {
		t.Fatalf("ready from requested expected 409, got %d: %v", code, out)
	}
	if errCode, _ := out["error"].(string); errCode != "invalid_transition" {
		t.Fatalf("error = %v, want invalid_transition", out)
	}
	// issue dari requested juga 409.
	code, _ = mreqAction(t, e, e.token, reqID, "issue", mreqIssueBody())
	if code != http.StatusConflict {
		t.Fatalf("issue from requested expected 409, got %d", code)
	}
}

// TestMaterialRequest_RoutesRequirePermission — tanpa `inventory.stock.prepare`
// → 403 di prepare/ready/issue/return/cancel.
func TestMaterialRequest_RoutesRequirePermission(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "perm4")
	si, itemDrug, _, unitDrug, _ := mreqSeedKit(t, ctx, e, "drug", "material")
	_, procID := mreqSeedProcedure(t, ctx, e, si, "MRQ-P1")

	code, out := mreqCreateRequest(t, e, procID, itemDrug, unitDrug, "1")
	if code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", code, out)
	}
	reqID := mreqFirstID(t, out)

	restrictedUserID := mreqSeedNoPermUser(t, ctx, e.pool, e.companyID, e.merchantID, "mr.perm4.none")
	restrictedToken, err := auth.GenerateToken(stockTestConfig().JWTSecret, restrictedUserID, e.companyID, e.merchantID, "", "mr.perm4.none", "mr-perm4-device", time.Hour)
	if err != nil {
		t.Fatalf("generate restricted token: %v", err)
	}

	cases := []struct {
		action string
		body   map[string]any
	}{
		{"prepare", nil},
		{"ready", nil},
		{"issue", mreqIssueBody()},
		{"cancel", map[string]any{"reason": "x"}},
		{"return", map[string]any{"reason": "x"}},
	}
	for _, tc := range cases {
		code, out := mreqAction(t, e, restrictedToken, reqID, tc.action, tc.body)
		if code != http.StatusForbidden {
			t.Fatalf("%s without .prepare expected 403, got %d: %v", tc.action, code, out)
		}
	}
}

// TestMaterialRequest_IssueRequiresReceiverSignature @AC-1 (plan-02 Task 1,
// R-08): issue tanpa body / tanpa signature → 400, status tetap ready dan
// ops-history tanpa gerak baru; issue lengkap → 200 dengan handover.doc_no
// SBBK-<hari merchant>, receiver_name tercatat, issued_by_name terisi dan
// issued_lots ≥ 1; issue kedua → 409 (perilaku lama).
func TestMaterialRequest_IssueRequiresReceiverSignature(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "sig")
	si, itemDrug, _, unitDrug, _ := mreqSeedKit(t, ctx, e, "drug", "material")
	_, procID := mreqSeedProcedure(t, ctx, e, si, "MRQ-S1")
	lot := mreqSeedLot(t, ctx, e, itemDrug, "L-SIG", opsED(60))
	mreqSeedBalance(t, ctx, e, itemDrug, lot, 5_000)

	code, out := mreqCreateRequest(t, e, procID, itemDrug, unitDrug, "1")
	if code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", code, out)
	}
	reqID := mreqFirstID(t, out)
	mreqToReady(t, ctx, e, reqID)

	// ops-history: jumlah baris sebelum percobaan issue gagal.
	opsPath := "/api/v1/merchants/" + e.merchantID + "/stock/ops-history"
	opsCount := func() int {
		t.Helper()
		rec, outH := mreqDo(t, e.router, http.MethodGet, opsPath, e.token, e.companyID, e.merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET ops-history: %d %v", rec.Code, outH)
		}
		rows, _ := outH["data"].([]any)
		return len(rows)
	}
	baseOps := opsCount()

	// (1) tanpa body → 400 receiver_name_required; status tetap ready.
	code, out = mreqAction(t, e, e.token, reqID, "issue", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("issue without body expected 400, got %d: %v", code, out)
	}
	if errCode, _ := out["error"].(string); errCode != "receiver_name_required" {
		t.Fatalf("error = %v, want receiver_name_required", out)
	}
	if s := mreqRequestStatus(t, ctx, e, reqID); s != "ready" {
		t.Fatalf("status = %s, want ready", s)
	}

	// (2) receiver_name tanpa signature → 400 signature_required; status
	// tetap ready; ops-history tanpa gerak baru.
	code, out = mreqAction(t, e, e.token, reqID, "issue", map[string]any{"receiver_name": "Sari Wulandari"})
	if code != http.StatusBadRequest {
		t.Fatalf("issue without signature expected 400, got %d: %v", code, out)
	}
	if errCode, _ := out["error"].(string); errCode != "signature_required" {
		t.Fatalf("error = %v, want signature_required", out)
	}
	if s := mreqRequestStatus(t, ctx, e, reqID); s != "ready" {
		t.Fatalf("status = %s, want ready", s)
	}
	if got := opsCount(); got != baseOps {
		t.Fatalf("ops-history rows = %d, want %d (no move after 400)", got, baseOps)
	}
	if got := mreqBalanceQty(t, ctx, e, e.pharmacyID, lot); got != "5.000" {
		t.Fatalf("balance changed after failed issue: %s", got)
	}

	// (3) lengkap → 200; handover.doc_no = SBBK-<YYYYMMDD hari merchant>.
	code, out = mreqAction(t, e, e.token, reqID, "issue", mreqIssueBody())
	if code != http.StatusOK {
		t.Fatalf("issue expected 200, got %d: %v", code, out)
	}
	data, _ := out["data"].(map[string]any)
	handover, _ := data["handover"].(map[string]any)
	if handover == nil {
		t.Fatalf("handover = %v, want object", data)
	}
	docNo, _ := handover["doc_no"].(string)
	// Hari = txDayStart zona merchant (pola consignment_settlement_test).
	var tz *string
	if err := e.pool.QueryRow(ctx,
		"SELECT timezone FROM core.merchant WHERE id = $1::uuid", e.merchantID).Scan(&tz); err != nil {
		t.Fatalf("read merchant timezone: %v", err)
	}
	loc := time.UTC
	if tz != nil && *tz != "" {
		if l, errL := time.LoadLocation(*tz); errL == nil {
			loc = l
		}
	}
	wantDay := time.Now().In(loc).Format("20060102")
	if !regexp.MustCompile(`^SBBK-` + wantDay + `-\d{4}$`).MatchString(docNo) {
		t.Fatalf("doc_no = %s, want SBBK-%s-NNNN", docNo, wantDay)
	}
	if handover["receiver_name"] != "Sari Wulandari" {
		t.Fatalf("receiver_name = %v, want Sari Wulandari", handover["receiver_name"])
	}
	if name, _ := data["issued_by_name"].(string); name == "" {
		t.Fatalf("issued_by_name = %v, want terisi", data["issued_by_name"])
	}
	lots, _ := data["issued_lots"].([]any)
	if len(lots) < 1 {
		t.Fatalf("issued_lots = %v, want >= 1 element", data["issued_lots"])
	}

	// (4) issue kedua → 409 (perilaku lama).
	code, _ = mreqAction(t, e, e.token, reqID, "issue", mreqIssueBody())
	if code != http.StatusConflict {
		t.Fatalf("re-issue expected 409, got %d", code)
	}
}
