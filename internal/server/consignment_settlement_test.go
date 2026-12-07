//go:build integration

package server

// Integration tests setoran konsinyasi (plan 2026-12-05-gudang-p3-api-alur-baru
// Task 5, spec 2026-12-05-gudang-menu-review-design §4.2, §5.4). Fixture reuse:
// mreqEnv* helpers (material_request_test.go, package server). Route wiring
// per Task 6 belum ada di server.go, so the tests mount the new registrar on
// a dedicated engine (pattern: setupOutageEnv in stock_outage_test.go).
//
// Ekspektasi nilai dihitung dari definisi kontrak, bukan dari output handler:
// qty 2.5 × 1500.75 = 3751.875 → numeric(18,2) = "3751.88"; PATCH qty 5 × 100
// = "500.00"; nomor harian per merchant ST-YYYYMMDD-0001, -0002, -0003.

import (
	"context"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yogisaka/nexqia-api/internal/auth"
	"net/http/httptest"
)

type csEnv struct {
	*mreqEnv
	router *gin.Engine
}

func setupConsignmentEnv(t *testing.T, ctx context.Context, label string) *csEnv {
	t.Helper()
	e := mreqEnvSeed(t, ctx, label)
	router := gin.New()
	v1 := router.Group("/api/v1")
	protected := v1.Group("", TenantMiddleware(e.pool), AuthMiddleware(stockTestConfig().JWTSecret))
	RegisterConsignmentSettlementRoutes(protected)
	return &csEnv{mreqEnv: e, router: router}
}

// csSeedSupplier plants one merchant-scoped supplier and returns its id.
func csSeedSupplier(t *testing.T, ctx context.Context, e *csEnv, code, name string) string {
	t.Helper()
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.supplier (company_id, merchant_id, code, name)
		VALUES ($1,$2,$3,$4) RETURNING id::text`,
		e.companyID, e.merchantID, code, name).Scan(&id); err != nil {
		t.Fatalf("insert supplier %s: %v", code, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit supplier seed: %v", err)
	}
	return id
}

func csPath(e *csEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/consignment-settlements"
}

// csCreate performs an authenticated POST create with the given body.
func csCreate(t *testing.T, e *csEnv, body map[string]any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return mreqDo(t, e.router, http.MethodPost, csPath(e), e.token, e.companyID, e.merchantID, body)
}

// csBody builds the shared POST/PATCH body (kontrak Task 5: body SAMA).
func csBody(supplierID, itemID, qty, price string) map[string]any {
	return map[string]any{
		"supplier_id":  supplierID,
		"period_start": "2026-12-01",
		"period_end":   "2026-12-07",
		"line": []map[string]any{
			{"item_id": itemID, "qty": qty, "unit_price": price},
		},
		"note": "Setoran uji",
	}
}

// csRequireKeys asserts every listed key exists (19a #9: kunci JSON ⊇ kontrak).
func csRequireKeys(t *testing.T, m map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing key %q in %v", k, m)
		}
	}
}

// csMerchantLoc resolves the seeded merchant's timezone (fallback: default).
func csMerchantLoc(t *testing.T, ctx context.Context, e *csEnv) *time.Location {
	t.Helper()
	var tz *string
	if err := e.pool.QueryRow(ctx,
		"SELECT timezone FROM core.merchant WHERE id = $1::uuid", e.merchantID).Scan(&tz); err != nil {
		t.Fatalf("read merchant timezone: %v", err)
	}
	if tz != nil && *tz != "" {
		loc, errL := time.LoadLocation(*tz)
		if errL == nil {
			return loc
		}
	}
	loc, errL := time.LoadLocation(defaultMerchantTimezone)
	if errL != nil {
		t.Fatalf("load default timezone: %v", errL)
	}
	return loc
}

// TestConsignmentSettlementLifecycle — draft→submitted→paid penuh, nomor
// harian ST-YYYYMMDD-0001, kunci LIST/DETAIL ⊇ kontrak, DELETE posted → 409.
func TestConsignmentSettlementLifecycle(t *testing.T) {
	ctx := context.Background()
	e := setupConsignmentEnv(t, ctx, "cs.life")
	_, itemA, _, _, _ := mreqSeedKit(t, ctx, e.mreqEnv, "drug", "material")
	supplier := csSeedSupplier(t, ctx, e, "SUP-CS1", "Supplier Cs1")

	rec, out := csCreate(t, e, csBody(supplier, itemA, "2.5", "1500.75"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", rec.Code, out)
	}
	data, _ := out["data"].(map[string]any)
	csRequireKeys(t, data, "id", "settlement_no")
	settlementID, _ := data["id"].(string)
	no, _ := data["settlement_no"].(string)
	// Kontrak: ST-YYYYMMDD-0001, hari dari txDayStart zona merchant.
	wantDay := time.Now().In(csMerchantLoc(t, ctx, e)).Format("20060102")
	if !regexp.MustCompile(`^ST-` + wantDay + `-0001$`).MatchString(no) {
		t.Fatalf("expected ST-%s-0001, got %s", wantDay, no)
	}

	detailPath := csPath(e) + "/" + settlementID
	recRes, out := mreqDo(t, e.router, http.MethodGet, detailPath, e.token, e.companyID, e.merchantID, nil)
	if recRes.Code != http.StatusOK {
		t.Fatalf("detail expected 200, got %d: %v", recRes.Code, out)
	}
	data, _ = out["data"].(map[string]any)
	// Kunci DETAIL ⊇ kunci LIST + note/void_reason/created_by_name/lines.
	csRequireKeys(t, data, "id", "settlement_no", "supplier_id", "supplier_name",
		"period_start", "period_end", "total_qty", "total_amount", "status",
		"submitted_at", "paid_at", "created_at", "note", "void_reason", "created_by_name", "lines")
	if data["supplier_name"] != "Supplier Cs1" {
		t.Fatalf("supplier_name = %v", data["supplier_name"])
	}
	if data["note"] != "Setoran uji" {
		t.Fatalf("note = %v", data["note"])
	}
	if name, _ := data["created_by_name"].(string); name == "" {
		t.Fatalf("created_by_name empty: %v", data)
	}
	// Kontrak: 2.5 × 1500.75 = 3751.875 → numeric(18,2) "3751.88".
	if data["total_qty"] != "2.500" || data["total_amount"] != "3751.88" {
		t.Fatalf("totals = %v / %v", data["total_qty"], data["total_amount"])
	}
	lines, _ := data["lines"].([]any)
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d: %v", len(lines), data)
	}
	line, _ := lines[0].(map[string]any)
	csRequireKeys(t, line, "item_id", "item_code", "item_name", "unit_code",
		"lot_id", "batch_no", "qty", "unit_price", "amount")
	if line["item_id"] != itemA || line["qty"] != "2.500" ||
		line["unit_price"] != "1500.75" || line["amount"] != "3751.88" {
		t.Fatalf("unexpected line: %v", line)
	}
	if line["unit_code"] != "tablet" {
		t.Fatalf("unit_code = %v, want tablet (satuan dasar)", line["unit_code"])
	}

	// LIST: kunci baris DIPIN — kolom tabel P6b T4.
	recRes, out = mreqDo(t, e.router, http.MethodGet, csPath(e), e.token, e.companyID, e.merchantID, nil)
	if recRes.Code != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %v", recRes.Code, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("expected 1 list row, got %d: %v", len(rows), out)
	}
	row, _ := rows[0].(map[string]any)
	csRequireKeys(t, row, "id", "settlement_no", "supplier_id", "supplier_name",
		"period_start", "period_end", "total_qty", "total_amount", "status",
		"submitted_at", "paid_at", "created_at")
	if row["settlement_no"] != no || row["status"] != "draft" || row["supplier_name"] != "Supplier Cs1" {
		t.Fatalf("unexpected list row: %v", row)
	}

	submitPath := detailPath + "/submit"
	recRes, out = mreqDo(t, e.router, http.MethodPost, submitPath, e.token, e.companyID, e.merchantID, nil)
	if recRes.Code != http.StatusOK {
		t.Fatalf("submit expected 200, got %d: %v", recRes.Code, out)
	}
	data, _ = out["data"].(map[string]any)
	if data["status"] != "submitted" {
		t.Fatalf("expected status submitted, got %v", out)
	}
	// Submit dua kali → 409 INVALID_STATE (Review focus 1).
	recRes, out = mreqDo(t, e.router, http.MethodPost, submitPath, e.token, e.companyID, e.merchantID, nil)
	if recRes.Code != http.StatusConflict {
		t.Fatalf("second submit expected 409, got %d: %v", recRes.Code, out)
	}
	if out["error"] != "INVALID_STATE" {
		t.Fatalf("expected INVALID_STATE, got %v", out)
	}

	recRes, out = mreqDo(t, e.router, http.MethodPost, detailPath+"/paid", e.token, e.companyID, e.merchantID,
		map[string]any{"paid_at": "2026-12-07"})
	if recRes.Code != http.StatusOK {
		t.Fatalf("paid expected 200, got %d: %v", recRes.Code, out)
	}
	data, _ = out["data"].(map[string]any)
	if data["status"] != "paid" {
		t.Fatalf("expected status paid, got %v", out)
	}
	recRes, _ = mreqDo(t, e.router, http.MethodDelete, detailPath, e.token, e.companyID, e.merchantID, nil)
	if recRes.Code != http.StatusConflict {
		t.Fatalf("DELETE paid expected 409, got %d", recRes.Code)
	}
}

// TestConsignmentSettlementValidationAndDuplicate — D9 field errors, 409
// DUPLICATE_PERIOD, supplier asing → 404 NOT_FOUND, 403 tanpa izin
// inventory.consignment.settle.
func TestConsignmentSettlementValidationAndDuplicate(t *testing.T) {
	ctx := context.Background()
	e := setupConsignmentEnv(t, ctx, "cs.val")
	_, itemA, _, _, _ := mreqSeedKit(t, ctx, e.mreqEnv, "drug", "material")
	supplier := csSeedSupplier(t, ctx, e, "SUP-CS2", "Supplier Cs2")

	rec, out := csCreate(t, e, map[string]any{
		"supplier_id": supplier, "period_start": "2026-12-01", "period_end": "2026-12-07",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("no lines expected 400, got %d: %v", rec.Code, out)
	}
	fields, _ := out["fields"].(map[string]any)
	if fields["lines"] != "Minimal satu baris wajib diisi" {
		t.Fatalf("expected fields.lines message, got %v", out)
	}

	body := csBody(supplier, itemA, "0", "100")
	rec, out = csCreate(t, e, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("qty 0 expected 400, got %d: %v", rec.Code, out)
	}
	fields, _ = out["fields"].(map[string]any)
	if fields["lines.0.qty"] != "Jumlah harus lebih dari 0" {
		t.Fatalf("expected fields['lines.0.qty'], got %v", out)
	}

	badPeriod := csBody(supplier, itemA, "1", "100")
	badPeriod["period_start"] = "2026-12-07"
	badPeriod["period_end"] = "2026-12-01"
	rec, out = csCreate(t, e, badPeriod)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reversed period expected 400, got %d: %v", rec.Code, out)
	}
	fields, _ = out["fields"].(map[string]any)
	if fields["period_end"] != "Tanggal akhir tidak boleh sebelum tanggal mulai" {
		t.Fatalf("expected fields.period_end message, got %v", out)
	}

	// Create #1 → ST-…-0001; duplikat supplier+periode aktif → 409.
	rec, out = csCreate(t, e, csBody(supplier, itemA, "1", "100"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create #1 expected 201, got %d: %v", rec.Code, out)
	}
	rec, out = csCreate(t, e, csBody(supplier, itemA, "2", "100"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate period expected 409, got %d: %v", rec.Code, out)
	}
	if out["error"] != "DUPLICATE_PERIOD" {
		t.Fatalf("expected DUPLICATE_PERIOD, got %v", out)
	}

	// Supplier bukan milik merchant (uuid tak dikenal) → 404 NOT_FOUND.
	rec, out = csCreate(t, e, csBody("00000000-0000-0000-0000-0000000000aa", itemA, "1", "100"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign supplier expected 404, got %d: %v", rec.Code, out)
	}
	if out["error"] != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND, got %v", out)
	}

	// 403 tanpa izin inventory.consignment.settle.
	restrictedUserID := mreqSeedNoPermUser(t, ctx, e.pool, e.companyID, e.merchantID, "cs.noperm")
	restrictedToken, err := auth.GenerateToken(stockTestConfig().JWTSecret, restrictedUserID, e.companyID, e.merchantID, "", "cs.noperm", "cs-device", time.Hour)
	if err != nil {
		t.Fatalf("generate restricted token: %v", err)
	}
	recA, out := mreqDo(t, e.router, http.MethodPost, csPath(e), restrictedToken, e.companyID, e.merchantID, csBody(supplier, itemA, "1", "100"))
	if recA.Code != http.StatusForbidden {
		t.Fatalf("without inventory.consignment.settle expected 403, got %d: %v", recA.Code, out)
	}
}

// TestConsignmentSettlementPatchStatesNumbering — PATCH draf full-replace
// (settlement_no tetap, total berubah, self-exclusion periode), PATCH
// submitted → 409, void reason wajib, numbering 0001/0002/0003, DELETE
// draf 200.
func TestConsignmentSettlementPatchStatesNumbering(t *testing.T) {
	ctx := context.Background()
	e := setupConsignmentEnv(t, ctx, "cs.patch")
	_, itemA, _, _, _ := mreqSeedKit(t, ctx, e.mreqEnv, "drug", "material")
	supplierA := csSeedSupplier(t, ctx, e, "SUP-CSA", "Supplier A")
	supplierB := csSeedSupplier(t, ctx, e, "SUP-CSB", "Supplier B")

	rec, out := csCreate(t, e, csBody(supplierA, itemA, "1", "100"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create #1 expected 201, got %d: %v", rec.Code, out)
	}
	id1, _ := out["data"].(map[string]any)["id"].(string)
	no1, _ := out["data"].(map[string]any)["settlement_no"].(string)

	// Supplier berbeda, periode sama → sah (unique per merchant+supplier+periode).
	rec, out = csCreate(t, e, csBody(supplierB, itemA, "2", "100"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create #2 expected 201, got %d: %v", rec.Code, out)
	}
	data2, _ := out["data"].(map[string]any)
	id2, _ := data2["id"].(string)
	no2, _ := data2["settlement_no"].(string)
	// Dua setoran hari sama → ST-…-0001 dan ST-…-0002 (Review focus/plan test).
	if !regexp.MustCompile(`-0001$`).MatchString(no1) || !regexp.MustCompile(`-0002$`).MatchString(no2) {
		t.Fatalf("expected -0001 / -0002 suffixes, got %s / %s", no1, no2)
	}

	// PATCH #2 dengan periode sama (baris sendiri dikecualikan) → 200,
	// qty 5 × 100 → total_amount "500.00", settlement_no tetap.
	patchPath := csPath(e) + "/" + id2
	rec, out = mreqDo(t, e.router, http.MethodPatch, patchPath, e.token, e.companyID, e.merchantID, csBody(supplierB, itemA, "5", "100"))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH self-period expected 200, got %d: %v", rec.Code, out)
	}
	data, _ := out["data"].(map[string]any)
	if data["settlement_no"] != no2 || data["total_amount"] != "500.00" || data["total_qty"] != "5.000" {
		t.Fatalf("unexpected PATCH result: %v", data)
	}

	// PATCH #2 ke supplierA + periode yang sama dengan #1 → 409.
	rec, out = mreqDo(t, e.router, http.MethodPatch, patchPath, e.token, e.companyID, e.merchantID, csBody(supplierA, itemA, "5", "100"))
	if rec.Code != http.StatusConflict || out["error"] != "DUPLICATE_PERIOD" {
		t.Fatalf("clashing supplier+period expected 409 DUPLICATE_PERIOD, got %d: %v", rec.Code, out)
	}

	// Create #3 → 0003 (create yang gagal validasi/duplikat tidak menghabiskan nomor).
	rec, out = csCreate(t, e, map[string]any{
		"supplier_id": supplierA, "period_start": "2026-11-01", "period_end": "2026-11-30",
		"line": []map[string]any{{"item_id": itemA, "qty": "1", "unit_price": "100"}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create #3 expected 201, got %d: %v", rec.Code, out)
	}
	data3, _ := out["data"].(map[string]any)
	id3, _ := data3["id"].(string)
	if !regexp.MustCompile(`-0003$`).MatchString(data3["settlement_no"].(string)) {
		t.Fatalf("expected -0003 suffix, got %v", data3["settlement_no"])
	}

	// Submit #3 lalu PATCH → 409 INVALID_STATE (kontrak PATCH: hanya draft).
	rec, _ = mreqDo(t, e.router, http.MethodPost, csPath(e)+"/"+id3+"/submit", e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("submit #3 expected 200, got %d", rec.Code)
	}
	rec, out = mreqDo(t, e.router, http.MethodPatch, csPath(e)+"/"+id3, e.token, e.companyID, e.merchantID, csBody(supplierA, itemA, "1", "100"))
	if rec.Code != http.StatusConflict || out["error"] != "INVALID_STATE" {
		t.Fatalf("PATCH submitted expected 409 INVALID_STATE, got %d: %v", rec.Code, out)
	}

	// Void tanpa reason → 400 fields.reason; dengan reason → void.
	rec, out = mreqDo(t, e.router, http.MethodPost, csPath(e)+"/"+id3+"/void", e.token, e.companyID, e.merchantID, map[string]any{"reason": ""})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("void without reason expected 400, got %d: %v", rec.Code, out)
	}
	fields, _ := out["fields"].(map[string]any)
	if fields["reason"] != "Alasan wajib diisi" {
		t.Fatalf("expected fields.reason message, got %v", out)
	}
	rec, out = mreqDo(t, e.router, http.MethodPost, csPath(e)+"/"+id3+"/void", e.token, e.companyID, e.merchantID, map[string]any{"reason": "Salah periode"})
	if rec.Code != http.StatusOK {
		t.Fatalf("void expected 200, got %d: %v", rec.Code, out)
	}
	rec, _ = mreqDo(t, e.router, http.MethodDelete, csPath(e)+"/"+id3, e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("DELETE voided expected 409, got %d", rec.Code)
	}

	// DELETE draf → 200 (record void tetap sebagai jejak; draf boleh dihapus).
	rec, _ = mreqDo(t, e.router, http.MethodDelete, csPath(e)+"/"+id1, e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE draft expected 200, got %d", rec.Code)
	}
}
