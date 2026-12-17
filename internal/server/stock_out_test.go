//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
	"github.com/yogisaka/nexqia-api/internal/server"
)

// sigJSON — fixture tanda tangan digital (spec §T D-A, bentuk SignatureValue
// CPPT): strokes >= 1, name, at RFC3339. Taxed ke semua POST /receive lama.
const sigJSON = `{"strokes":[{"points":[{"x":0.12,"y":0.40},{"x":0.13,"y":0.41}],"color":"#1769aa","width":2,"label":null}],"name":"Penerima Uji","at":"2026-12-16T10:00:00+07:00"}`

// TestStockOut_* covers the P2 outbound value flows (plan
// 2026-10-20-inventory-17b-p2 Task 2, spec §5): supplier returns reverse the
// moving-average HPP exactly (consignment never touches it) and voids restore
// stock + HPP; destructions enforce the narcotics four-eyes report and never
// move HPP; inter-merchant transfers ship the sender's avg cost and restore
// both stock and HPP on cancel; daily numbers stay per-merchant (SRET-/DSTR-)
// and per-company (IMT-).

// soRequestAs sends a request with an explicit token and active merchant
// (X-Merchant-ID).
func soRequestAs(t *testing.T, e *grEnv, token, merchantID, method, path string, body map[string]any) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	rec := accountRequest(e.router, method, path, token, e.companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// soTokenFor mints an access token whose active merchant is merchantID
// (switch-merchant, pola mfa_test) — AuthMerchantID comes from the token's
// "mid" claim, so receiver-side guards need a switched session.
func soTokenFor(t *testing.T, e *grEnv, refreshCookie *http.Cookie, merchantID string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/switch-merchant",
		bytes.NewReader([]byte(`{"merchant_id":"`+merchantID+`"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("X-Company-ID", e.companyID)
	req.Header.Set("X-Merchant-ID", e.merchantID)
	req.AddCookie(refreshCookie)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch-merchant expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	token, _ := out["data"].(map[string]any)["token"].(string)
	if token == "" {
		t.Fatalf("switch-merchant returned no token: %s", rec.Body.String())
	}
	return token
}

// soBalanceQty reads the summed available quantity of a source at an
// arbitrary merchant ("" when no row exists).
func soBalanceQty(t *testing.T, e *grEnv, merchantID, itemID, source string) string {
	t.Helper()
	var qty *string
	if err := e.pool.QueryRow(e.ctx, `
		SELECT SUM(quantity)::text FROM inventory.stock_balance
		WHERE merchant_id = $1 AND item_id = $2 AND source = $3 AND status = 'available'`,
		merchantID, itemID, source).Scan(&qty); err != nil && err.Error() != "no rows in result set" {
		t.Fatalf("read balance: %v", err)
	}
	if qty == nil {
		return ""
	}
	return *qty
}

// soAvgCost reads an arbitrary merchant's stored avg cost ("" when absent).
func soAvgCost(t *testing.T, e *grEnv, merchantID, itemID string) string {
	t.Helper()
	var avg *string
	if err := e.pool.QueryRow(e.ctx, `
		SELECT avg_cost::text FROM inventory.item_cost
		WHERE merchant_id = $1 AND item_id = $2`, merchantID, itemID).Scan(&avg); err != nil && err.Error() != "no rows in result set" {
		t.Fatalf("read item_cost: %v", err)
	}
	if avg == nil {
		return ""
	}
	return *avg
}

// soTwoLotReceipts receives 10 @ 100 (lot B-SR-1) then 10 @ 200 (lot B-SR-2);
// contract math: avg = (10×100 + 10×200) / 20 = 150. Returns the second lot's id.
func soTwoLotReceipts(t *testing.T, e *grEnv, supplierID, itemID, unitRowID string) string {
	t.Helper()
	first := grDraftBody(e, supplierID, itemID, unitRowID, map[string]any{
		"lines": []map[string]any{{
			"item_id": itemID, "item_unit_id": unitRowID,
			"pack_qty": "10", "pack_price": "100",
			"batch_no": "B-SR-1", "expiry_date": grToday(700),
		}},
	})
	grPostAndAssert(t, e, first)
	second := grDraftBody(e, supplierID, itemID, unitRowID, map[string]any{
		"lines": []map[string]any{{
			"item_id": itemID, "item_unit_id": unitRowID,
			"pack_qty": "10", "pack_price": "200",
			"batch_no": "B-SR-2", "expiry_date": grToday(700),
		}},
	})
	receipt2 := grPostAndAssert(t, e, second)
	return receipt2["lines"].([]any)[0].(map[string]any)["lot_id"].(string)
}

// soCreateReturn creates a supplier-return draft; returns (status, body, id).
func soCreateReturn(t *testing.T, e *grEnv, supplierID, itemID, lotID, baseQty string, extra map[string]any) (int, map[string]any, string) {
	t.Helper()
	body := map[string]any{
		"supplier_id": supplierID, "reason": "barang rusak dikirim supplier",
		"lines": []map[string]any{{
			"item_id": itemID, "lot_id": lotID, "source": "purchase", "base_qty": baseQty,
		}},
	}
	for k, v := range extra {
		body[k] = v
	}
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/supplier-returns", body)
	id := ""
	if data, ok := out["data"].(map[string]any); ok {
		id, _ = data["id"].(string)
	}
	return status, out, id
}

// TestSupplierReturnReversesCost — receiving 10@100 then 10@200 gives avg 150;
// returning 4 from the second lot @200 moves the average to the exact
// (20×150 − 4×200)/16 = 137.5 and writes one negative supplier_return move.
func TestSupplierReturnReversesCost(t *testing.T) {
	e := grSetup(t, "sretcost", "081234620101")
	supplierID := grCreateSupplier(t, e, "SUP-SR-1")
	itemID, unitRowID := grItem(t, e, "SR-TC-1", nil)
	lot2 := soTwoLotReceipts(t, e, supplierID, itemID, unitRowID)
	if got := grAvgCost(t, e, itemID); got != "150.000000" {
		t.Fatalf("avg before return = %q, want 150.000000", got)
	}

	status, out, id := soCreateReturn(t, e, supplierID, itemID, lot2, "4", nil)
	if status != http.StatusCreated || id == "" {
		t.Fatalf("create return expected 201, got %d: %v", status, out)
	}
	data := out["data"].(map[string]any)
	if !strings.HasPrefix(data["return_no"].(string), "SRET-") {
		t.Fatalf("return_no = %v", data["return_no"])
	}
	// Prefill: the second lot's last receipt move cost.
	line := data["lines"].([]any)[0].(map[string]any)
	if line["unit_cost"] != "200.000000" {
		t.Fatalf("prefilled unit_cost = %v, want 200.000000", line["unit_cost"])
	}
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/supplier-returns/"+id+"/post", nil)
	if status != http.StatusOK || out["data"].(map[string]any)["status"] != "posted" {
		t.Fatalf("post expected 200 posted, got %d: %v", status, out)
	}
	// Contract math: (20×150 − 4×200)/16 = 2200/16 = 137.5.
	if got := grAvgCost(t, e, itemID); got != "137.500000" {
		t.Fatalf("avg after return = %q, want 137.500000", got)
	}
	if got := soBalanceQty(t, e, e.merchantID, itemID, "purchase"); got != "16.000" {
		t.Fatalf("balance after return = %q, want 16.000", got)
	}
	var qty, moveType string
	if err := e.pool.QueryRow(e.ctx, `
		SELECT quantity::text, move_type FROM inventory.stock_move
		WHERE ref_type = 'supplier_return' AND ref_id = $1`, id).Scan(&qty, &moveType); err != nil {
		t.Fatalf("read return move: %v", err)
	}
	if qty != "-4.000" || moveType != "supplier_return" {
		t.Fatalf("move = %s %s", qty, moveType)
	}
}

// TestSupplierReturnNoSupplierBalance — a purchase balance WITHOUT a supplier
// (hasil repack/import) tidak boleh diretur: posting = 409 dengan pesan
// kontrak, bukan 500 (bug E2E dev 2026-12-10: saldo selotip repack semua
// supplier_id NULL → posting 500 diam-diam).
func TestSupplierReturnNoSupplierBalance(t *testing.T) {
	e := grSetup(t, "sretnosup", "081234620104")
	supplierID := grCreateSupplier(t, e, "SUP-SR-4")
	itemID, _ := grItem(t, e, "SR-NS-1", nil)

	// Saldo purchase tanpa supplier (lot repack) — INSERT langsung, meniru
	// hasil repack di dev.
	lotID := uuid.NewString()
	tx := runtimeTenantTx(t, e.ctx, e.pool, e.companyID, e.merchantID)
	if _, err := tx.Exec(e.ctx, `
		INSERT INTO inventory.lot (id, company_id, item_id, batch_no, expiry_date)
		VALUES ($1, $2, $3, 'RP-NS-1', now() + interval '300 days')`,
		lotID, e.companyID, itemID); err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	if _, err := tx.Exec(e.ctx, `
		INSERT INTO inventory.stock_balance
			(company_id, merchant_id, location_id, item_id, lot_id, source, status, quantity)
		VALUES ($1, $2, $3, $4, $5, 'purchase', 'available', 10)`,
		e.companyID, e.merchantID, e.locationID, itemID, lotID); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatalf("commit seed: %v", err)
	}

	createStatus, createOut, id := soCreateReturn(t, e, supplierID, itemID, lotID, "2", nil)
	if createStatus != http.StatusCreated || id == "" {
		t.Fatalf("create return expected 201, got %d: %v", createStatus, createOut)
	}
	// Kontrak 2026-12-11: saldo tanpa supplier tetap bisa diretur (supplier
	// dimensi opsional) — posting sukses + move supplier_return tertulis.
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/supplier-returns/"+id+"/post", nil)
	if status != http.StatusOK || out["data"].(map[string]any)["status"] != "posted" {
		t.Fatalf("post expected 200 posted, got %d: %v", status, out)
	}
	var qty string
	if err := e.pool.QueryRow(e.ctx, `
		SELECT quantity::text FROM inventory.stock_move
		WHERE ref_type = 'supplier_return' AND ref_id = $1`, id).Scan(&qty); err != nil {
		t.Fatalf("read move: %v", err)
	}
	if qty != "-2.000" {
		t.Fatalf("move qty = %q, want -2.000", qty)
	}
}

// TestSupplierReturnZeroBalanceAllocation — lot dengan saldo kosong (0) di
// lokasi lain ikut ter-lock (LockAvailableByLot tanpa filter qty): posting
// tetap sukses dan TIDAK menulis move 0-unit (CHECK quantity <> 0 — bug E2E
// dev 2026-12-10: retur lot dengan saldo 0.000 tersebar → 500).
func TestSupplierReturnZeroBalanceAllocation(t *testing.T) {
	e := grSetup(t, "sretzero", "081234620105")
	supplierID := grCreateSupplier(t, e, "SUP-SR-5")
	itemID, _ := grItem(t, e, "SR-ZB-1", nil)

	// Lot satu, dua saldo: lokasi A = 0 (sisa mutasi lama), lokasi B = 3.
	lotID := uuid.NewString()
	tx := runtimeTenantTx(t, e.ctx, e.pool, e.companyID, e.merchantID)
	if _, err := tx.Exec(e.ctx, `
		INSERT INTO inventory.lot (id, company_id, item_id, batch_no, expiry_date)
		VALUES ($1, $2, $3, 'RP-ZB-1', now() + interval '300 days')`,
		lotID, e.companyID, itemID); err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	// Lokasi kedua (selain warehouse default e.locationID) — kind 'room'.
	var locB string
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name)
		VALUES ($1, $2, 'room', 'GDU-ZB', 'Gudang ZB') RETURNING id`,
		e.companyID, e.merchantID).Scan(&locB); err != nil {
		t.Fatalf("seed locB: %v", err)
	}
	if _, err := tx.Exec(e.ctx, `
		INSERT INTO inventory.stock_balance
			(company_id, merchant_id, location_id, item_id, lot_id, source, status, quantity)
		VALUES ($1, $2, $3, $4, $5, 'purchase', 'available', 0)`,
		e.companyID, e.merchantID, e.locationID, itemID, lotID); err != nil {
		t.Fatalf("seed zero balance: %v", err)
	}
	if _, err := tx.Exec(e.ctx, `
		INSERT INTO inventory.stock_balance
			(company_id, merchant_id, location_id, item_id, lot_id, source, status, quantity)
		VALUES ($1, $2, $3, $4, $5, 'purchase', 'available', 3)`,
		e.companyID, e.merchantID, locB, itemID, lotID); err != nil {
		t.Fatalf("seed real balance: %v", err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatalf("commit seed: %v", err)
	}

	_, _, id := soCreateReturn(t, e, supplierID, itemID, lotID, "2", nil)
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/supplier-returns/"+id+"/post", nil)
	if status != http.StatusOK || out["data"].(map[string]any)["status"] != "posted" {
		t.Fatalf("post expected 200 posted, got %d: %v", status, out)
	}
	// HANYA SATU move (−2 dari lokasi B); tidak ada move 0-unit.
	var moves int
	if err := e.pool.QueryRow(e.ctx, `
		SELECT COUNT(*) FROM inventory.stock_move
		WHERE ref_type = 'supplier_return' AND ref_id = $1`, id).Scan(&moves); err != nil {
		t.Fatalf("count moves: %v", err)
	}
	if moves != 1 {
		t.Fatalf("moves = %d, want exactly 1 (no zero-qty move)", moves)
	}
}

// TestSupplierReturnConsignmentNoCost — a consignment return decreases the
// consignment balance but never creates/touches item_cost.
func TestSupplierReturnConsignmentNoCost(t *testing.T) {
	e := grSetup(t, "sretcons", "081234620102")
	supplierID := grCreateSupplier(t, e, "SUP-SR-2")
	itemID, unitRowID := grItem(t, e, "SR-CC-1", nil)
	body := grDraftBody(e, supplierID, itemID, unitRowID, map[string]any{"source": "consignment"})
	// Consignment receipts need a per-line supplier (spec 17b §6.2 #1,
	// amendment 2026-10-21).
	body["lines"].([]map[string]any)[0]["supplier_id"] = supplierID
	receipt := grPostAndAssert(t, e, body)
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)
	if got := grAvgCost(t, e, itemID); got != "" {
		t.Fatalf("consignment receipt created item_cost %q", got)
	}

	status, out, id := soCreateReturn(t, e, supplierID, itemID, lotID, "4", map[string]any{
		"lines": []map[string]any{{
			"item_id": itemID, "lot_id": lotID, "source": "consignment", "base_qty": "4",
		}},
	})
	if status != http.StatusCreated {
		t.Fatalf("create consignment return expected 201, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/supplier-returns/"+id+"/post", nil)
	if status != http.StatusOK {
		t.Fatalf("post expected 200, got %d: %v", status, out)
	}
	if got := grAvgCost(t, e, itemID); got != "" {
		t.Fatalf("consignment return touched item_cost: %q", got)
	}
	if got := grBalanceQty(t, e, itemID, "consignment"); got != "6.000" {
		t.Fatalf("consignment balance = %q, want 6.000", got)
	}
}

// TestSupplierReturnVoid — voiding a posted return restores the stock and
// re-applies the HPP (back to 150.000000); posted_at survives as NOT NULL
// (chk_supplier_return_posted is draft-only).
func TestSupplierReturnVoid(t *testing.T) {
	e := grSetup(t, "sretvoid", "081234620103")
	supplierID := grCreateSupplier(t, e, "SUP-SR-3")
	itemID, unitRowID := grItem(t, e, "SR-VW-1", nil)
	lot2 := soTwoLotReceipts(t, e, supplierID, itemID, unitRowID)
	_, _, id := soCreateReturn(t, e, supplierID, itemID, lot2, "4", nil)
	if _, out := grRequest(t, e, http.MethodPost, "/api/v1/supplier-returns/"+id+"/post", nil); out["data"].(map[string]any)["status"] != "posted" {
		t.Fatalf("post expected posted, got %v", out)
	}

	// Void without a reason is 400 with the exact contract message.
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/supplier-returns/"+id+"/void", map[string]any{})
	if status != http.StatusBadRequest || grErr(out) != "void reason required" {
		t.Fatalf("void without reason expected 400 void reason required, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/supplier-returns/"+id+"/void",
		map[string]any{"reason": "salah lot"})
	if status != http.StatusOK || out["data"].(map[string]any)["status"] != "void" {
		t.Fatalf("void expected 200 void, got %d: %v", status, out)
	}
	voided := out["data"].(map[string]any)
	// posted_at stays set: the posted check is draft-only.
	if voided["posted_at"] == nil {
		t.Fatalf("posted_at lost on void: %v", voided)
	}
	// Contract math: void re-applies 4 @ 200 on the 16-basis → back to 150.
	if got := grAvgCost(t, e, itemID); got != "150.000000" {
		t.Fatalf("avg after void = %q, want 150.000000", got)
	}
	if got := soBalanceQty(t, e, e.merchantID, itemID, "purchase"); got != "20.000" {
		t.Fatalf("balance after void = %q, want 20.000", got)
	}
}

// TestSupplierReturnForbidden — without inventory.stock.return creation is 403.
func TestSupplierReturnForbidden(t *testing.T) {
	e := grSetup(t, "sretperm", "081234620104")
	supplierID := grCreateSupplier(t, e, "SUP-SR-4")
	itemID, unitRowID := grItem(t, e, "SR-PM-1", nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)

	if _, err := e.pool.Exec(e.ctx, `DELETE FROM core.role_permission rp
		USING core.role r, core.permission p
		WHERE rp.role_id = r.id AND rp.permission_id = p.id
		  AND r.name = 'Owner' AND r.is_system AND p.code = 'inventory.stock.return'`); err != nil {
		t.Fatalf("revoke permission: %v", err)
	}
	status, out, _ := soCreateReturn(t, e, supplierID, itemID, lotID, "1", nil)
	if status != http.StatusForbidden {
		t.Fatalf("create return expected 403, got %d: %v", status, out)
	}
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO core.role_permission (role_id, permission_id)
		SELECT r.id, p.id FROM core.role r, core.permission p
		WHERE r.name = 'Owner' AND r.is_system AND p.code = 'inventory.stock.return'
		ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("restore permission: %v", err)
	}
}

// TestSupplierReturnInsufficient — returning more than the available total is
// 409 and writes nothing.
func TestSupplierReturnInsufficient(t *testing.T) {
	e := grSetup(t, "sretshort", "081234620105")
	supplierID := grCreateSupplier(t, e, "SUP-SR-5")
	itemID, unitRowID := grItem(t, e, "SR-IS-1", nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)

	status, out, id := soCreateReturn(t, e, supplierID, itemID, lotID, "100", nil)
	if status != http.StatusCreated {
		t.Fatalf("draft expected 201, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/supplier-returns/"+id+"/post", nil)
	if status != http.StatusConflict || grErr(out) != "insufficient stock" {
		t.Fatalf("post expected 409 insufficient stock, got %d: %v", status, out)
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "10.000" {
		t.Fatalf("balance = %q, want untouched 10.000", got)
	}
}

// soDestructionDraft is a valid one-line destruction draft (2 witnesses).
func soDestructionDraft(e *grEnv, itemID, lotID string, extra map[string]any) map[string]any {
	body := map[string]any{
		"location_id": e.locationID, "occurred_on": grToday(0), "method": "insinerasi",
		"witnesses": []string{"dr. Andi Wijaya", "Siti Rahayu, S.Farm"},
		"lines": []map[string]any{{
			"item_id": itemID, "lot_id": lotID, "source": "purchase",
			"from_status": "available", "base_qty": "2",
		}},
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// soCreateDestruction creates a destruction draft; returns (status, body, id).
func soCreateDestruction(t *testing.T, e *grEnv, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/destructions", body)
	id := ""
	if data, ok := out["data"].(map[string]any); ok {
		id, _ = data["id"].(string)
	}
	return status, out, id
}

// TestDestructionNarcoticsWitnessRequired — a narkotika item without the
// two-witness report 400s on post; with 2 witnesses + method it posts and the
// from_status balance decreases.
func TestDestructionNarcoticsWitnessRequired(t *testing.T) {
	e := grSetup(t, "dstrnarko", "081234620106")
	supplierID := grCreateSupplier(t, e, "SUP-DS-1")
	itemID, unitRowID := grItem(t, e, "SR-NK-1", map[string]any{"drug_class": "narkotika"})
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)

	status, out, id := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, map[string]any{
		"witnesses": []string{},
	}))
	if status != http.StatusCreated {
		t.Fatalf("draft expected 201, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/destructions/"+id+"/post", nil)
	if status != http.StatusBadRequest || grErr(out) != "destruction report required" {
		t.Fatalf("post expected 400 destruction report required, got %d: %v", status, out)
	}
	// Fix the report on the same draft (full replace). P3b T5 (b), keputusan
	// user 2026-12-07 (strict spec §5.5): saksi narkotika kini wajib ber-
	// institusi — fixture dilengkapi, INTENSI asersi tidak berubah.
	patch := soDestructionDraft(e, itemID, lotID, nil)
	patch["witnesses"] = []map[string]any{
		{"name": "dr. Andi Wijaya", "role": "Apoteker", "institution": "Dinas Kesehatan Kab/Kota", "license_no": "SIPA-001"},
		{"name": "Siti Rahayu, S.Farm", "role": "Saksi", "institution": "Balai POM", "license_no": "SIPA-002"},
	}
	patch["row_version"] = 1
	status, out = grRequest(t, e, http.MethodPatch, "/api/v1/destructions/"+id, patch)
	if status != http.StatusOK {
		t.Fatalf("patch expected 200, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/destructions/"+id+"/post", nil)
	if status != http.StatusCreated || out["data"].(map[string]any)["status"] != "posted" {
		t.Fatalf("post expected 201 posted, got %d: %v", status, out)
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "8.000" {
		t.Fatalf("available balance = %q, want 8.000", got)
	}
}

// TestDestructionCostNotChanged — a destruction move values the stock at
// avg_cost but never rewrites item_cost (spec §9.3).
func TestDestructionCostNotChanged(t *testing.T) {
	e := grSetup(t, "dstrcost", "081234620107")
	supplierID := grCreateSupplier(t, e, "SUP-DS-2")
	itemID, unitRowID := grItem(t, e, "SR-DC-1", nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)
	before := grAvgCost(t, e, itemID)

	status, out, id := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, nil))
	if status != http.StatusCreated {
		t.Fatalf("draft expected 201, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/destructions/"+id+"/post", nil)
	if status != http.StatusCreated {
		t.Fatalf("post expected 201, got %d: %v", status, out)
	}
	if got := grAvgCost(t, e, itemID); got != before {
		t.Fatalf("avg_cost changed %q → %q", before, got)
	}
}

// TestDestructionVoid — voiding restores the balance, keeps the HPP untouched
// and preserves posted_at (NOT NULL also after void).
func TestDestructionVoid(t *testing.T) {
	e := grSetup(t, "dstrvoid", "081234620108")
	supplierID := grCreateSupplier(t, e, "SUP-DS-3")
	itemID, unitRowID := grItem(t, e, "SR-DV-1", nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)
	before := grAvgCost(t, e, itemID)
	_, _, id := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, nil))
	if status, out := grRequest(t, e, http.MethodPost, "/api/v1/destructions/"+id+"/post", nil); status != http.StatusCreated {
		t.Fatalf("post expected 201, got %d: %v", status, out)
	}
	// Void without a reason is 400 with the exact contract message.
	statusNoReason, outNoReason := grRequest(t, e, http.MethodPost, "/api/v1/destructions/"+id+"/void", map[string]any{})
	if statusNoReason != http.StatusBadRequest || grErr(outNoReason) != "void reason required" {
		t.Fatalf("void without reason expected 400 void reason required, got %d: %v", statusNoReason, outNoReason)
	}
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/destructions/"+id+"/void",
		map[string]any{"reason": "salah input"})
	if status != http.StatusOK || out["data"].(map[string]any)["status"] != "void" {
		t.Fatalf("void expected 200 void, got %d: %v", status, out)
	}
	if out["data"].(map[string]any)["posted_at"] == nil {
		t.Fatalf("posted_at lost on void: %v", out["data"])
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "10.000" {
		t.Fatalf("balance after void = %q, want 10.000", got)
	}
	if got := grAvgCost(t, e, itemID); got != before {
		t.Fatalf("avg_cost changed on void: %q → %q", before, got)
	}
}

// TestDestructionForbidden — without inventory.stock.destroy creation is 403.
func TestDestructionForbidden(t *testing.T) {
	e := grSetup(t, "dstrperm", "081234620109")
	supplierID := grCreateSupplier(t, e, "SUP-DS-4")
	itemID, unitRowID := grItem(t, e, "SR-DP-1", nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)

	if _, err := e.pool.Exec(e.ctx, `DELETE FROM core.role_permission rp
		USING core.role r, core.permission p
		WHERE rp.role_id = r.id AND rp.permission_id = p.id
		  AND r.name = 'Owner' AND r.is_system AND p.code = 'inventory.stock.destroy'`); err != nil {
		t.Fatalf("revoke permission: %v", err)
	}
	status, out, _ := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, nil))
	if status != http.StatusForbidden {
		t.Fatalf("create destruction expected 403, got %d: %v", status, out)
	}
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO core.role_permission (role_id, permission_id)
		SELECT r.id, p.id FROM core.role r, core.permission p
		WHERE r.name = 'Owner' AND r.is_system AND p.code = 'inventory.stock.destroy'
		ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("restore permission: %v", err)
	}
}

// soIMTSeed seeds company + two merchants (A sender, B receiver), warehouse
// rooms in both, one item and a 10 @ 100 purchase receipt at A. Returns the
// shared grEnv (active merchant A), merchant B, both locations, one item+lot
// and the owner's refresh cookie (for creating further merchants).
func soIMTSeed(t *testing.T, label, phone string) (*grEnv, string, string, string, string, *http.Cookie) {
	t.Helper()
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())
	companyID, merchantA, _, token, cookie := seedAccountOwner(t, ctx, pool, router, "sr."+label, phone)
	merchantB := createTenantMerchant(t, ctx, pool, router, token, cookie, companyID, "Cabang SR "+label)
	e := &grEnv{pool: pool, router: router, ctx: ctx, companyID: companyID,
		merchantID: merchantA, token: token}

	tx := runtimeTenantTx(t, ctx, pool, companyID, merchantA)
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, parent_id, kind, code, name, functions)
		VALUES ($1,$2,NULL,'room',$3,'Gudang A',ARRAY['warehouse']::text[])
		RETURNING id::text`, companyID, merchantA, "LOC-IMT-A-"+label).Scan(&e.locationID); err != nil {
		t.Fatalf("insert location A: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit location A: %v", err)
	}
	var locB string
	tx = runtimeTenantTx(t, ctx, pool, companyID, merchantB)
	if err := tx.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, parent_id, kind, code, name, functions)
		VALUES ($1,$2,NULL,'room',$3,'Gudang B',ARRAY['warehouse']::text[])
		RETURNING id::text`, companyID, merchantB, "LOC-IMT-B-"+label).Scan(&locB); err != nil {
		t.Fatalf("insert location B: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit location B: %v", err)
	}

	supplierID := grCreateSupplier(t, e, "SUP-IMT-"+label)
	itemID, unitRowID := grItem(t, e, "SR-IMT-"+label, nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)
	return e, merchantB, locB, itemID, lotID, cookie
}

// soSendIMT ships qty base units of the lot from A to B: creates the draft
// (201, no stock movement) then posts /send (review-ready 2026-12-08
// draft→sent lifecycle). Returns the send response.
func soSendIMT(t *testing.T, e *grEnv, merchantB, locB, itemID, lotID, qty string) (int, map[string]any, string) {
	t.Helper()
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers",
		map[string]any{
			"to_merchant_id": merchantB, "from_location_id": e.locationID, "to_location_id": locB,
			"lines": []map[string]any{{
				"item_id": itemID, "lot_id": lotID, "source": "purchase",
				"status": "available", "base_qty": qty,
			}},
		})
	if status != http.StatusCreated {
		return status, out, ""
	}
	doc := out["data"].(map[string]any)
	if doc["status"] != "draft" {
		t.Fatalf("create expected draft, got %v", doc)
	}
	id := doc["id"].(string)
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/inter-merchant-transfers/"+id+"/send", nil)
	return status, out, id
}

// TestInterMerchantTransferLifecycle — send 5 (sender −5, doc sent, receiver
// 0), receive (receiver +5, receiver avg = shipped cost, status received).
func TestInterMerchantTransferLifecycle(t *testing.T) {
	e, merchantB, locB, itemID, lotID, cookie := soIMTSeed(t, "life", "081234620110")
	tokenB := soTokenFor(t, e, cookie, merchantB)

	status, out, id := soSendIMT(t, e, merchantB, locB, itemID, lotID, "5")
	if status != http.StatusOK || id == "" {
		t.Fatalf("send expected 200, got %d: %v", status, out)
	}
	doc := out["data"].(map[string]any)
	if doc["status"] != "sent" || !strings.HasPrefix(doc["imt_no"].(string), "IMT-") {
		t.Fatalf("sent doc = %v", doc)
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "5.000" {
		t.Fatalf("sender balance = %q, want 5.000", got)
	}
	if got := soBalanceQty(t, e, merchantB, itemID, "purchase"); got != "" {
		t.Fatalf("receiver balance before receive = %q, want absent", got)
	}

	// Receiver reads the document under merchant B.
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodGet, "/api/v1/inter-merchant-transfers/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get as receiver expected 200, got %d: %v", status, out)
	}
	// Receive under merchant B.
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodPost, "/api/v1/inter-merchant-transfers/"+id+"/receive", map[string]any{"signature": json.RawMessage(sigJSON)})
	if status != http.StatusOK {
		t.Fatalf("receive expected 200, got %d: %v", status, out)
	}
	received := out["data"].(map[string]any)
	if received["status"] != "received" || received["received_on"] == nil || received["received_at"] == nil {
		t.Fatalf("received doc = %v", received)
	}
	// R-02: bukti serah terima muncul di response receive.
	hv := received["handover"].(map[string]any)
	if hv["doc_no"] != received["imt_no"] || hv["receiver_name"] == nil || hv["receiver_name"] == "" {
		t.Fatalf("handover = %v, want doc_no=%v + receiver_name", hv, received["imt_no"])
	}
	if sig, okSig := hv["signature"].(map[string]any); !okSig || sig["name"] != "Penerima Uji" {
		t.Fatalf("handover.signature = %v, want name Penerima Uji", hv["signature"])
	}
	if got := soBalanceQty(t, e, merchantB, itemID, "purchase"); got != "5.000" {
		t.Fatalf("receiver balance = %q, want 5.000", got)
	}
	// Receiver's avg cost = the shipped unit cost for purchase stock; the
	// seed receipt is 10 packs @ 10000 → unit_cost kirim = 10000.000000.
	if got := soAvgCost(t, e, merchantB, itemID); got != "10000.000000" {
		t.Fatalf("receiver avg = %q, want 10000.000000", got)
	}
	// In-transit report: the document no longer lists as sent.
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers?status=sent", nil)
	if status != http.StatusOK || len(out["data"].([]any)) != 0 {
		t.Fatalf("in-transit list = %d %v", status, out["data"])
	}

	// List paged (limit param) — mockup V10b kolom: nama merchant asal/tujuan,
	// pengirim, line_count. Bug dev 2026-12-11: subquery line_count memakai
	// kolom `transfer_id` yang tidak ada → 500; tak tertangkap test karena
	// hanya jalur legacy yang diuji.
	status, out = grRequest(t, e, http.MethodGet,
		"/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers?limit=20&offset=0", nil)
	if status != http.StatusOK {
		t.Fatalf("paged list expected 200, got %d: %v", status, out)
	}
	rows, _ := out["data"].([]any)
	var paged map[string]any
	for _, r := range rows {
		m := r.(map[string]any)
		if m["id"] == id {
			paged = m
		}
	}
	if paged == nil {
		t.Fatalf("document %s missing from paged list: %v", id, out)
	}
	if paged["from_merchant_name"] == "" || paged["to_merchant_name"] == "" {
		t.Fatalf("paged row missing merchant names: %v", paged)
	}
	if paged["line_count"].(float64) != 1 {
		t.Fatalf("line_count = %v, want 1", paged["line_count"])
	}
	if sent := paged["sent_by_name"]; sent == nil || sent == "" {
		t.Fatalf("sent_by_name empty: %v", paged)
	}
}

// TestInterMerchantTransferSerialCrossMerchant — IMT of a track_serial item
// moves the serials to the receiving merchant at send time (status stays
// in_stock, location = target). The cross-merchant UPDATE passes
// serial_isolation only because the handler flips the RLS merchant GUC to the
// receiver inside the request tx; without the flip it fails with 42501.
func TestInterMerchantTransferSerialCrossMerchant(t *testing.T) {
	ctx := context.Background()
	e, merchantB, locB, itemID, lotID, _ := soIMTSeed(t, "snimt", "081234620117")

	// Switch the seeded item to track_serial and register 2 serials at the
	// sender's location (tx under merchant A's GUC).
	tx := runtimeTenantTx(t, ctx, e.pool, e.companyID, e.merchantID)
	if _, err := tx.Exec(ctx,
		`UPDATE inventory.item SET track_serial = true, row_version = row_version + 1 WHERE id = $1`,
		mustParseUUID(t, itemID)); err != nil {
		t.Fatalf("set track_serial: %v", err)
	}
	var userID pgtype.UUID
	if err := tx.QueryRow(ctx,
		`SELECT id FROM core.app_user WHERE username = $1`, "sr.snimt").Scan(&userID); err != nil {
		t.Fatalf("find seed user: %v", err)
	}
	q := sqlcgen.New(tx)
	for _, sn := range []string{"SN-IMT-1", "SN-IMT-2"} {
		if _, err := q.InsertSerial(ctx, sqlcgen.InsertSerialParams{
			CompanyID: mustParseUUID(t, e.companyID), MerchantID: mustParseUUID(t, e.merchantID),
			ItemID: mustParseUUID(t, itemID), SerialNo: sn,
			LocationID: mustParseUUID(t, e.locationID), CreatedBy: userID,
		}); err != nil {
			t.Fatalf("insert serial %s: %v", sn, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit serial seed: %v", err)
	}

	status, out := grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers",
		map[string]any{
			"to_merchant_id": merchantB, "from_location_id": e.locationID, "to_location_id": locB,
			"lines": []map[string]any{{
				"item_id": itemID, "lot_id": lotID, "source": "purchase",
				"status": "available", "base_qty": "2",
				"serial_ids": []string{"SN-IMT-1", "SN-IMT-2"},
			}},
		})
	if status != http.StatusCreated {
		t.Fatalf("create draft expected 201, got %d: %v", status, out)
	}
	id := out["data"].(map[string]any)["id"].(string)

	// Send the draft: serials move only now (draft→sent).
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/inter-merchant-transfers/"+id+"/send", nil)
	if status != http.StatusOK {
		t.Fatalf("send expected 200, got %d: %v", status, out)
	}

	// Serials now belong to merchant B, in_stock at the target location;
	// query under B's GUC — RLS hides them from the sender.
	tx = runtimeTenantTx(t, ctx, e.pool, e.companyID, merchantB)
	for _, sn := range []string{"SN-IMT-1", "SN-IMT-2"} {
		var merchantNow, locNow, statusNow string
		if err := tx.QueryRow(ctx, `
			SELECT merchant_id::text, location_id::text, status
			FROM inventory.serial WHERE item_id = $1 AND serial_no = $2`,
			mustParseUUID(t, itemID), sn).Scan(&merchantNow, &locNow, &statusNow); err != nil {
			t.Fatalf("read serial %s as receiver: %v", sn, err)
		}
		if merchantNow != merchantB {
			t.Fatalf("%s merchant_id = %s, want receiver %s", sn, merchantNow, merchantB)
		}
		if locNow != locB || statusNow != "in_stock" {
			t.Fatalf("%s = location %s status %s, want %s in_stock", sn, locNow, statusNow, locB)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback read tx: %v", err)
	}

	// Sender GUC: RLS hides the receiver's serials entirely.
	tx = runtimeTenantTx(t, ctx, e.pool, e.companyID, e.merchantID)
	var nSender int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM inventory.serial WHERE item_id = $1`,
		mustParseUUID(t, itemID)).Scan(&nSender); err != nil {
		t.Fatalf("count serials as sender: %v", err)
	}
	if nSender != 0 {
		t.Fatalf("sender still sees %d serials, want 0", nSender)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback sender read tx: %v", err)
	}
}

// TestInterMerchantTransferCancel — cancelling an in-transit shipment returns
// the stock and re-applies the sender's HPP.
func TestInterMerchantTransferCancel(t *testing.T) {
	e, merchantB, locB, itemID, lotID, cookie := soIMTSeed(t, "cancel", "081234620111")
	tokenB := soTokenFor(t, e, cookie, merchantB)
	before := grAvgCost(t, e, itemID)

	status, out, id := soSendIMT(t, e, merchantB, locB, itemID, lotID, "5")
	if status != http.StatusOK {
		t.Fatalf("send expected 200, got %d: %v", status, out)
	}
	// Cancel runs under a sender session whose token carries mid = merchant A
	// (the guard checks the active merchant, not just the role).
	tokenA := soTokenFor(t, e, cookie, e.merchantID)
	status, out = soRequestAs(t, e, tokenA, e.merchantID, http.MethodPost, "/api/v1/inter-merchant-transfers/"+id+"/cancel", nil)
	if status != http.StatusOK || out["data"].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("cancel expected 200 cancelled, got %d: %v", status, out)
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "10.000" {
		t.Fatalf("sender balance after cancel = %q, want 10.000", got)
	}
	if got := grAvgCost(t, e, itemID); got != before {
		t.Fatalf("sender avg changed %q → %q", before, got)
	}
	// Cancel is only for the sender: the receiver cannot cancel.
	status, out2, id2 := soSendIMT(t, e, merchantB, locB, itemID, lotID, "1")
	if status != http.StatusOK {
		t.Fatalf("send 2 expected 200, got %d: %v", status, out2)
	}
	status, out2 = soRequestAs(t, e, tokenB, merchantB, http.MethodPost, "/api/v1/inter-merchant-transfers/"+id2+"/cancel", nil)
	if status != http.StatusForbidden {
		t.Fatalf("receiver cancel expected 403, got %d: %v", status, out2)
	}
}

// TestInterMerchantTransferReceiverGuard — receiving under a merchant that is
// not to_merchant_id is 403 "wrong receiving merchant".
func TestInterMerchantTransferReceiverGuard(t *testing.T) {
	e, merchantB, locB, itemID, lotID, cookie := soIMTSeed(t, "guard", "081234620112")
	merchantC := createTenantMerchant(t, e.ctx, e.pool, e.router, e.token, cookie, e.companyID, "Cabang SR C")
	tokenC := soTokenFor(t, e, cookie, merchantC)

	status, out, id := soSendIMT(t, e, merchantB, locB, itemID, lotID, "5")
	if status != http.StatusOK {
		t.Fatalf("send expected 200, got %d: %v", status, out)
	}
	status, out = soRequestAs(t, e, tokenC, merchantC, http.MethodPost, "/api/v1/inter-merchant-transfers/"+id+"/receive", map[string]any{"signature": json.RawMessage(sigJSON)})
	if status != http.StatusForbidden || grErr(out) != "wrong receiving merchant" {
		t.Fatalf("receive as C expected 403 wrong receiving merchant, got %d: %v", status, out)
	}
}

// TestInterMerchantTransferReceiveRequiresSignature — @AC-E3 (spec R-02):
// receive TANPA signature → 400 signature_required dan status tetap `sent`
// (tidak ada tulis apa pun); dengan signature → 200 + handover (doc_no =
// imt_no, receiver_name, signature mentah); receive kedua → 409;
// receive_temp_c pada kiriman non-rantai-dingin / bukan angka → 400
// INVALID_PARAM; detail dibaca PENGIRIM (merchant from) tetap membawa
// handover (RLS company-level — salinan "Rangkap" pengirim).
func TestInterMerchantTransferReceiveRequiresSignature(t *testing.T) {
	e, merchantB, locB, itemID, lotID, cookie := soIMTSeed(t, "sigimt", "081234620118")
	tokenB := soTokenFor(t, e, cookie, merchantB)

	status, out, id := soSendIMT(t, e, merchantB, locB, itemID, lotID, "5")
	if status != http.StatusOK || id == "" {
		t.Fatalf("send expected 200, got %d: %v", status, out)
	}

	// (1) Tanpa signature → 400 signature_required; dokumen tetap sent.
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodPost, "/api/v1/inter-merchant-transfers/"+id+"/receive", nil)
	if status != http.StatusBadRequest || grErr(out) != "signature_required" {
		t.Fatalf("receive without signature expected 400 signature_required, got %d: %v", status, out)
	}
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodGet, "/api/v1/inter-merchant-transfers/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get after rejected receive expected 200, got %d: %v", status, out)
	}
	if doc := out["data"].(map[string]any); doc["status"] != "sent" {
		t.Fatalf("status after rejected receive = %v, want sent", doc["status"])
	}

	// (2) Dengan signature → 200; handover.doc_no == imt_no, receiver_name
	// terisi, signature mentah memuat name fixture.
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodPost,
		"/api/v1/inter-merchant-transfers/"+id+"/receive", map[string]any{"signature": json.RawMessage(sigJSON)})
	if status != http.StatusOK {
		t.Fatalf("receive with signature expected 200, got %d: %v", status, out)
	}
	rec := out["data"].(map[string]any)
	hv, okHv := rec["handover"].(map[string]any)
	if !okHv || hv["doc_no"] != rec["imt_no"] || hv["receiver_name"] == nil || hv["receiver_name"] == "" {
		t.Fatalf("handover = %v, want doc_no=%v + receiver_name", rec["handover"], rec["imt_no"])
	}
	if sig, okSig := hv["signature"].(map[string]any); !okSig || sig["name"] != "Penerima Uji" {
		t.Fatalf("handover.signature = %v, want name Penerima Uji", hv["signature"])
	}

	// (3) Receive kedua → 409 (pola lama "transfer is not sent").
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodPost,
		"/api/v1/inter-merchant-transfers/"+id+"/receive", map[string]any{"signature": json.RawMessage(sigJSON)})
	if status != http.StatusConflict {
		t.Fatalf("second receive expected 409, got %d: %v", status, out)
	}

	// Kirim kedua (sisa stok seed) untuk uji receive_temp_c.
	status, out, id2 := soSendIMT(t, e, merchantB, locB, itemID, lotID, "1")
	if status != http.StatusOK || id2 == "" {
		t.Fatalf("send #2 expected 200, got %d: %v", status, out)
	}

	// (4) receive_temp_c pada kiriman non-rantai-dingin → 400 INVALID_PARAM.
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodPost,
		"/api/v1/inter-merchant-transfers/"+id2+"/receive",
		map[string]any{"signature": json.RawMessage(sigJSON), "receive_temp_c": 4})
	if status != http.StatusBadRequest || grErr(out) != "INVALID_PARAM" {
		t.Fatalf("receive_temp_c on non-cold expected 400 INVALID_PARAM, got %d: %v", status, out)
	}

	// (5) receive_temp_c "panas" (bukan angka) → 400 INVALID_PARAM.
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodPost,
		"/api/v1/inter-merchant-transfers/"+id2+"/receive",
		map[string]any{"signature": json.RawMessage(sigJSON), "receive_temp_c": "panas"})
	if status != http.StatusBadRequest || grErr(out) != "INVALID_PARAM" {
		t.Fatalf(`receive_temp_c "panas" expected 400 INVALID_PARAM, got %d: %v`, status, out)
	}

	// (6) Detail dibaca sebagai PENGIRIM (sesi merchant A) → handover TERISI
	// bukan null (RLS company-level; pengirim mencetak salinan).
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/inter-merchant-transfers/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("detail as sender expected 200, got %d: %v", status, out)
	}
	doc := out["data"].(map[string]any)
	hv2, okHv2 := doc["handover"].(map[string]any)
	if !okHv2 || hv2["doc_no"] == nil || hv2["doc_no"] == "" {
		t.Fatalf("sender detail handover = %v, want populated", doc["handover"])
	}
}

// TestInterMerchantTransferForeignCompanyTarget — to_merchant_id of another
// company is rejected with 403 "target merchant outside your company" (IMT is
// an intra-company document; the sender's session is company A).
func TestInterMerchantTransferForeignCompanyTarget(t *testing.T) {
	e, _, _, itemID, lotID, _ := soIMTSeed(t, "xcomp", "081234620114")
	_, merchantX, _, _, _ := seedAccountOwner(t, e.ctx, e.pool, e.router, "stock.outxcomp", "081234620115")

	status, out := grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers",
		map[string]any{
			"to_merchant_id": merchantX, "from_location_id": e.locationID, "to_location_id": e.locationID,
			"lines": []map[string]any{{
				"item_id": itemID, "lot_id": lotID, "source": "purchase",
				"status": "available", "base_qty": "1",
			}},
		})
	if status != http.StatusForbidden || grErr(out) != "target merchant outside your company" {
		t.Fatalf("foreign-company target expected 403 target merchant outside your company, got %d: %v", status, out)
	}
	// Sender's stock is untouched by the rejected send.
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "10.000" {
		t.Fatalf("sender balance after rejected send = %q, want 10.000", got)
	}
}

// TestInterMerchantTransferDraftAndDelete — the draft creation leaves stock
// untouched; /send moves it; delete only works on drafts (delete non-draft →
// 409 INVALID_STATE; deleted draft is gone).
func TestInterMerchantTransferDraftAndDelete(t *testing.T) {
	e, merchantB, locB, itemID, lotID, _ := soIMTSeed(t, "draftdel", "081234620118")

	status, out := grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers",
		map[string]any{
			"to_merchant_id": merchantB, "from_location_id": e.locationID, "to_location_id": locB,
			"lines": []map[string]any{{
				"item_id": itemID, "lot_id": lotID, "source": "purchase",
				"status": "available", "base_qty": "4",
			}},
		})
	if status != http.StatusCreated {
		t.Fatalf("create draft expected 201, got %d: %v", status, out)
	}
	doc := out["data"].(map[string]any)
	if doc["status"] != "draft" {
		t.Fatalf("created doc = %v, want draft", doc)
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "10.000" {
		t.Fatalf("sender balance after draft = %q, want untouched 10.000", got)
	}
	id := doc["id"].(string)

	// Send moves the stock and flips the status.
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/inter-merchant-transfers/"+id+"/send", nil)
	if status != http.StatusOK || out["data"].(map[string]any)["status"] != "sent" {
		t.Fatalf("send expected 200 sent, got %d: %v", status, out)
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "6.000" {
		t.Fatalf("sender balance after send = %q, want 6.000", got)
	}

	// Delete a sent document → 409 INVALID_STATE.
	status, out = grRequest(t, e, http.MethodDelete, "/api/v1/inter-merchant-transfers/"+id, nil)
	if status != http.StatusConflict || grErr(out) != "INVALID_STATE" {
		t.Fatalf("delete sent expected 409 INVALID_STATE, got %d: %v", status, out)
	}

	// A second draft is deletable; the stock stays untouched and the
	// document disappears.
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers",
		map[string]any{
			"to_merchant_id": merchantB, "from_location_id": e.locationID, "to_location_id": locB,
			"lines": []map[string]any{{
				"item_id": itemID, "lot_id": lotID, "source": "purchase",
				"status": "available", "base_qty": "1",
			}},
		})
	if status != http.StatusCreated {
		t.Fatalf("create draft 2 expected 201, got %d: %v", status, out)
	}
	id2 := out["data"].(map[string]any)["id"].(string)
	status, out = grRequest(t, e, http.MethodDelete, "/api/v1/inter-merchant-transfers/"+id2, nil)
	if status != http.StatusOK {
		t.Fatalf("delete draft expected 200, got %d: %v", status, out)
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "6.000" {
		t.Fatalf("sender balance after delete = %q, want 6.000", got)
	}
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/inter-merchant-transfers/"+id2, nil)
	if status != http.StatusNotFound {
		t.Fatalf("get deleted draft expected 404, got %d: %v", status, out)
	}
}

// TestDeleteDestructionDraft — a destruction draft deletes with 200; a
// posted destruction refuses with 409 INVALID_STATE.
func TestDeleteDestructionDraft(t *testing.T) {
	e := grSetup(t, "dstrdel", "081234620119")
	supplierID := grCreateSupplier(t, e, "SUP-DS-DEL")
	itemID, unitRowID := grItem(t, e, "SR-DD-1", nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)

	_, _, id := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, nil))
	status, out := grRequest(t, e, http.MethodDelete, "/api/v1/destructions/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("delete draft expected 200, got %d: %v", status, out)
	}

	// A posted destruction is no longer deletable.
	_, _, id2 := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, nil))
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/destructions/"+id2+"/post", nil)
	if status != http.StatusCreated {
		t.Fatalf("post expected 201, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodDelete, "/api/v1/destructions/"+id2, nil)
	if status != http.StatusConflict || grErr(out) != "INVALID_STATE" {
		t.Fatalf("delete posted expected 409 INVALID_STATE, got %d: %v", status, out)
	}
	if got := grBalanceQty(t, e, itemID, "purchase"); got != "8.000" {
		t.Fatalf("balance after post+delete attempt = %q, want 8.000", got)
	}
}

// TestOutboundDailyNumbers — SRET-/DSTR- are unique per merchant per day and
// IMT- per company (two shipments from the same company share one sequence).
func TestOutboundDailyNumbers(t *testing.T) {
	e, merchantB, locB, itemID, lotID, _ := soIMTSeed(t, "numbers", "081234620113")
	supplierID := grCreateSupplier(t, e, "SUP-SR-NUM")

	_, out1, _ := soCreateReturn(t, e, supplierID, itemID, lotID, "1", nil)
	_, out2, _ := soCreateReturn(t, e, supplierID, itemID, lotID, "1", nil)
	no1 := out1["data"].(map[string]any)["return_no"].(string)
	no2 := out2["data"].(map[string]any)["return_no"].(string)
	if !strings.HasPrefix(no1, "SRET-") || !strings.HasSuffix(no1, "-0001") ||
		!strings.HasSuffix(no2, "-0002") {
		t.Fatalf("return numbers = %s, %s", no1, no2)
	}

	_, out3, _ := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, map[string]any{
		"lines": []map[string]any{{
			"item_id": itemID, "lot_id": lotID, "source": "purchase",
			"from_status": "available", "base_qty": "1",
		}},
	}))
	_, out4, _ := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, map[string]any{
		"lines": []map[string]any{{
			"item_id": itemID, "lot_id": lotID, "source": "purchase",
			"from_status": "available", "base_qty": "1",
		}},
	}))
	no3 := out3["data"].(map[string]any)["destruction_no"].(string)
	no4 := out4["data"].(map[string]any)["destruction_no"].(string)
	if !strings.HasPrefix(no3, "DSTR-") || !strings.HasSuffix(no3, "-0001") ||
		!strings.HasSuffix(no4, "-0002") {
		t.Fatalf("destruction numbers = %s, %s", no3, no4)
	}

	// IMT numbering is company-scoped: two sends from merchant A get 0001/0002.
	_, out5, _ := soSendIMT(t, e, merchantB, locB, itemID, lotID, "1")
	_, out6, _ := soSendIMT(t, e, merchantB, locB, itemID, lotID, "1")
	if out5["data"] == nil || out6["data"] == nil {
		t.Fatalf("send failed: %v %v", out5, out6)
	}
	no5 := out5["data"].(map[string]any)["imt_no"].(string)
	no6 := out6["data"].(map[string]any)["imt_no"].(string)
	if !strings.HasPrefix(no5, "IMT-") || !strings.HasSuffix(no5, "-0001") ||
		!strings.HasSuffix(no6, "-0002") || no5 == no6 {
		t.Fatalf("imt numbers = %s, %s", no5, no6)
	}
}

// TestInterMerchantTransferShippingFields @AC-1..7 — field pengiriman IMT
// (000134, spec §T D-E/D-F): (a) create carrier_name/to_address; (b) default
// alamat dari master merchant; (c) gate cold-chain dispatch_temp_c;
// (d) PATCH shipping draft/sent; (e) PATCH setelah receive → 409;
// (f) suhu 51 / "panas" → 400 INVALID_PARAM; (g) sent_by_name detail.
func TestInterMerchantTransferShippingFields(t *testing.T) {
	ctx := context.Background()
	e, merchantB, locB, itemID, lotID, cookie := soIMTSeed(t, "shipf", "081234620120")
	tokenB := soTokenFor(t, e, cookie, merchantB)
	// Test ini menembak >20 request dalam satu menit — naikkan limit rate
	// (pola daily_numbering_test dnNewEnv).
	cfg := testConfig()
	cfg.RateLimitAPITokensPerMinute = 6000
	cfg.RateLimitAPIBurst = 1000
	e.router = server.NewRouter(e.pool, newTestRedisClient(t, ctx), cfg)

	createIMT := func(body map[string]any) (int, map[string]any) {
		return grRequest(t, e, http.MethodPost,
			"/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers", body)
	}
	imtBody := func(item, lot string, extra map[string]any) map[string]any {
		b := map[string]any{
			"to_merchant_id": merchantB, "from_location_id": e.locationID, "to_location_id": locB,
			"lines": []map[string]any{{
				"item_id": item, "lot_id": lot, "source": "purchase",
				"status": "available", "base_qty": "1",
			}},
		}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	getDetail := func(id string) map[string]any {
		st, out := grRequest(t, e, http.MethodGet, "/api/v1/inter-merchant-transfers/"+id, nil)
		if st != http.StatusOK {
			t.Fatalf("get detail expected 200, got %d: %v", st, out)
		}
		return out["data"].(map[string]any)
	}

	// @AC-1 (a): create dengan carrier_name + to_address → detail memuat nilai itu.
	status, out := createIMT(imtBody(itemID, lotID, map[string]any{
		"carrier_name": "Kurir Jaya", "to_address": "Jl. Tujuan 1",
	}))
	if status != http.StatusCreated {
		t.Fatalf("create with shipping fields expected 201, got %d: %v", status, out)
	}
	doc := out["data"].(map[string]any)
	if doc["carrier_name"] != "Kurir Jaya" || doc["to_address"] != "Jl. Tujuan 1" {
		t.Fatalf("shipping fields not echoed: %v", doc)
	}

	// @AC-2 (b): create tanpa alamat → from_/to_address dari master merchant
	// asal & tujuan (seed alamat lewat core.merchant).
	addrA, phoneA := "Jl. Asal 10", "081234620120"
	addrB, phoneB := "Jl. Cabang 20", "081234620220"
	tx := runtimeTenantTx(t, ctx, e.pool, e.companyID, e.merchantID)
	if _, err := tx.Exec(ctx, `UPDATE core.merchant SET address = $1, phone = $2 WHERE id = $3`,
		addrA, phoneA, mustParseUUID(t, e.merchantID)); err != nil {
		t.Fatalf("seed merchant A address: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit merchant A: %v", err)
	}
	tx = runtimeTenantTx(t, ctx, e.pool, e.companyID, merchantB)
	if _, err := tx.Exec(ctx, `UPDATE core.merchant SET address = $1, phone = $2 WHERE id = $3`,
		addrB, phoneB, mustParseUUID(t, merchantB)); err != nil {
		t.Fatalf("seed merchant B address: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit merchant B: %v", err)
	}
	status, out = createIMT(imtBody(itemID, lotID, nil))
	if status != http.StatusCreated {
		t.Fatalf("create without addresses expected 201, got %d: %v", status, out)
	}
	doc = out["data"].(map[string]any)
	if doc["from_address"] != addrA || doc["from_phone"] != phoneA {
		t.Fatalf("from address/phone = %v/%v, want %s/%s", doc["from_address"], doc["from_phone"], addrA, phoneA)
	}
	if doc["to_address"] != addrB || doc["to_phone"] != phoneB {
		t.Fatalf("to address/phone = %v/%v, want %s/%s", doc["to_address"], doc["to_phone"], addrB, phoneB)
	}

	// Barang cold-chain + lot untuk (c)/(d)/(e).
	coldItemID, coldUnit := grItem(t, e, "SR-IMT-COLD", map[string]any{"storage_temp": "cold"})
	supplierID := grCreateSupplier(t, e, "SUP-IMT-COLD")
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, coldItemID, coldUnit, nil))
	coldLotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)

	// @AC-3 (c) positif: cold item + dispatch_temp_c 4 → 201, detail 4 dan
	// has_cold_chain true.
	status, out = createIMT(imtBody(coldItemID, coldLotID, map[string]any{"dispatch_temp_c": 4}))
	if status != http.StatusCreated {
		t.Fatalf("cold create with dispatch_temp_c expected 201, got %d: %v", status, out)
	}
	doc = out["data"].(map[string]any)
	if doc["dispatch_temp_c"] != float64(4) {
		t.Fatalf("dispatch_temp_c = %v, want 4", doc["dispatch_temp_c"])
	}
	if doc["has_cold_chain"] != true {
		t.Fatalf("has_cold_chain = %v, want true", doc["has_cold_chain"])
	}
	coldID := doc["id"].(string)

	// @AC-3 (c) negatif: room item + dispatch_temp_c → 400 INVALID_PARAM.
	status, out = createIMT(imtBody(itemID, lotID, map[string]any{"dispatch_temp_c": 4}))
	if status != http.StatusBadRequest || grErr(out) != "INVALID_PARAM" {
		t.Fatalf("room item with dispatch_temp_c expected 400 INVALID_PARAM, got %d: %v", status, out)
	}

	// @AC-6 (f): di luar rentang (51) dan bukan angka ("panas") → 400.
	status, out = createIMT(imtBody(coldItemID, coldLotID, map[string]any{"dispatch_temp_c": 51}))
	if status != http.StatusBadRequest || grErr(out) != "INVALID_PARAM" {
		t.Fatalf("dispatch_temp_c 51 expected 400 INVALID_PARAM, got %d: %v", status, out)
	}
	status, out = createIMT(imtBody(coldItemID, coldLotID, map[string]any{"dispatch_temp_c": "panas"}))
	if status != http.StatusBadRequest || grErr(out) != "INVALID_PARAM" {
		t.Fatalf(`dispatch_temp_c "panas" expected 400 INVALID_PARAM, got %d: %v`, status, out)
	}

	// @AC-4 (d): PATCH shipping saat draft → 200 (termasuk dispatch_temp_c).
	status, out = grRequest(t, e, http.MethodPatch,
		"/api/v1/inter-merchant-transfers/"+coldID+"/shipping",
		map[string]any{"dispatch_temp_c": 6, "carrier_name": "Kurir Dua"})
	if status != http.StatusOK {
		t.Fatalf("patch shipping draft expected 200, got %d: %v", status, out)
	}
	doc = getDetail(coldID)
	if doc["dispatch_temp_c"] != float64(6) || doc["carrier_name"] != "Kurir Dua" {
		t.Fatalf("draft patch not persisted: %v", doc)
	}

	// Kirim draf.
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/inter-merchant-transfers/"+coldID+"/send", nil)
	if status != http.StatusOK {
		t.Fatalf("send expected 200, got %d: %v", status, out)
	}
	// @AC-4 (d): PATCH saat sent → 200 + nilai baru di detail.
	status, out = grRequest(t, e, http.MethodPatch,
		"/api/v1/inter-merchant-transfers/"+coldID+"/shipping",
		map[string]any{"dispatch_temp_c": 8, "to_phone": phoneB})
	if status != http.StatusOK {
		t.Fatalf("patch shipping sent expected 200, got %d: %v", status, out)
	}
	doc = getDetail(coldID)
	if doc["dispatch_temp_c"] != float64(8) {
		t.Fatalf("sent patch dispatch_temp_c = %v, want 8", doc["dispatch_temp_c"])
	}

	// @AC-5 (e): setelah receive → PATCH → 409 invalid_transition.
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodPost,
		"/api/v1/inter-merchant-transfers/"+coldID+"/receive", map[string]any{"signature": json.RawMessage(sigJSON)})
	if status != http.StatusOK {
		t.Fatalf("receive expected 200, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodPatch,
		"/api/v1/inter-merchant-transfers/"+coldID+"/shipping",
		map[string]any{"carrier_name": "Kurir Telat"})
	if status != http.StatusConflict || grErr(out) != "invalid_transition" {
		t.Fatalf("patch after receive expected 409 invalid_transition, got %d: %v", status, out)
	}

	// @AC-7 (g): detail sent_by_name terisi nama lengkap pembuat kirim.
	if doc["sent_by_name"] == nil || doc["sent_by_name"] == "" {
		t.Fatalf("sent_by_name empty: %v", doc)
	}
	// Detail baris memuat kolom barang (D-F): item_name/batch_no/unit_name.
	lines := doc["lines"].([]any)
	line0 := lines[0].(map[string]any)
	if line0["item_name"] == nil || line0["batch_no"] == nil || line0["unit_name"] == nil ||
		line0["storage_temp"] != "cold" {
		t.Fatalf("line detail incomplete: %v", line0)
	}
}

// TestSupplierReturnRefInvoice — R-04a (plan-02 Task 7): acuan faktur asal
// (no + tanggal YYYY-MM-DD) bisa diisi saat create draf dan diubah lewat
// PATCH; tanggal tak valid → 400; detail memuat nama supplier, petugas dan
// SIPA aktif (null untuk user tanpa SIPA) serta kolom cetak per baris.
func TestSupplierReturnRefInvoice(t *testing.T) {
	e := grSetup(t, "sretref", "081234620118")
	supplierID := grCreateSupplier(t, e, "SUP-SR-REF")
	itemID, unitRowID := grItem(t, e, "SR-REF-1", nil)
	lotID := cmpReceiptLot(t, e, supplierID, itemID, unitRowID)

	// @AC-1 (a): create dengan ref_invoice_no + ref_invoice_date → detail
	// memuat keduanya.
	status, out, id := soCreateReturn(t, e, supplierID, itemID, lotID, "2", map[string]any{
		"ref_invoice_no":   "FK-20261108-0231",
		"ref_invoice_date": "2026-11-08",
	})
	if status != http.StatusCreated || id == "" {
		t.Fatalf("create expected 201, got %d: %v", status, out)
	}
	data := out["data"].(map[string]any)
	if data["ref_invoice_no"] != "FK-20261108-0231" || data["ref_invoice_date"] != "2026-11-08" {
		t.Fatalf("create ref = %v/%v, want FK-20261108-0231/2026-11-08",
			data["ref_invoice_no"], data["ref_invoice_date"])
	}

	// @AC-4 (d): detail memuat supplier_name + created_by_name terisi dan
	// created_by_license null (user uji tanpa SIPA aktif).
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/supplier-returns/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("detail expected 200, got %d: %v", status, out)
	}
	data = out["data"].(map[string]any)
	if data["supplier_name"] == nil || data["supplier_name"] == "" {
		t.Fatalf("supplier_name empty: %v", data)
	}
	if data["created_by_name"] == nil || data["created_by_name"] == "" {
		t.Fatalf("created_by_name empty: %v", data)
	}
	if data["created_by_license"] != nil {
		t.Fatalf("created_by_license = %v, want null (tanpa SIPA)", data["created_by_license"])
	}
	// Kolom cetak per baris (R-04a): item_name/batch_no/expiry_date/unit_name.
	line0 := data["lines"].([]any)[0].(map[string]any)
	if line0["item_name"] == nil || line0["batch_no"] == nil || line0["unit_name"] == nil {
		t.Fatalf("line print keys missing: %v", line0)
	}

	// @AC-2 (b): PATCH mengubah ref_invoice_no → detail memuat nilai baru;
	// field lain (tanggal) tak diubah karena omit.
	rv := data["row_version"].(float64)
	patch := map[string]any{
		"supplier_id": supplierID, "reason": "barang rusak dikirim supplier",
		"ref_invoice_no": "FK-20261108-0232", "row_version": rv,
		"lines": []map[string]any{{
			"item_id": itemID, "lot_id": lotID, "source": "purchase", "base_qty": "2",
		}},
	}
	status, out = grRequest(t, e, http.MethodPatch, "/api/v1/supplier-returns/"+id, patch)
	if status != http.StatusOK {
		t.Fatalf("patch expected 200, got %d: %v", status, out)
	}
	data = out["data"].(map[string]any)
	if data["ref_invoice_no"] != "FK-20261108-0232" {
		t.Fatalf("ref after patch = %v, want FK-20261108-0232", data["ref_invoice_no"])
	}
	if data["ref_invoice_date"] != "2026-11-08" {
		t.Fatalf("ref date after omit = %v, want 2026-11-08 (pertahankan)", data["ref_invoice_date"])
	}

	// @AC-3 (c): ref_invoice_date bukan YYYY-MM-DD → 400 kontrak.
	rv = data["row_version"].(float64)
	bad := map[string]any{
		"supplier_id": supplierID, "reason": "barang rusak dikirim supplier",
		"ref_invoice_date": "8/11/2026", "row_version": rv,
		"lines": []map[string]any{{
			"item_id": itemID, "lot_id": lotID, "source": "purchase", "base_qty": "2",
		}},
	}
	status, out = grRequest(t, e, http.MethodPatch, "/api/v1/supplier-returns/"+id, bad)
	if status != http.StatusBadRequest || grErr(out) != "ref_invoice_date harus YYYY-MM-DD" {
		t.Fatalf("bad date expected 400 ref_invoice_date harus YYYY-MM-DD, got %d: %v", status, out)
	}
}
