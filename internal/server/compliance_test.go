//go:build integration

package server_test

import (
	"net/http"
	"testing"
)

// P3b Task 5 compliance tests (plan 2026-12-06-gudang-p3b-api-kepatuhan
// Task 5, kontrak (a)–(f)): the PO narcotics one-kind rule, destruction
// witnesses in object form (legacy strings still accepted), the document
// print fields on the PO/destruction details and the Merge Patch note on
// the destruction PATCH.

// cmpAssertKeys fails when m misses any of the contract keys (19a #9: the
// test asserts key presence, ⊇ kontrak).
func cmpAssertKeys(t *testing.T, label string, m map[string]any, want ...string) {
	t.Helper()
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Fatalf("%s missing key %q in %v", label, k, m)
		}
	}
}

// cmpReceiptLot receives a one-line draft and returns the created lot id
// (data setup only).
func cmpReceiptLot(t *testing.T, e *grEnv, supplierID, itemID, unitRowID string) string {
	t.Helper()
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	return receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)
}

// TestPurchaseOrderNarcoticsOneKind — two distinct narkotika items on one
// PO → 400 fields.lines (exact message); one narkotika + a plain item → 201
// (kontrak (a), spec §5.5-G).
func TestPurchaseOrderNarcoticsOneKind(t *testing.T) {
	e := grSetup(t, "ponarko", "081234640001")
	supplierID := grCreateSupplier(t, e, "SUP-PO-NK")
	narko1, unit1 := grItem(t, e, "PO-NK-A", map[string]any{"drug_class": "narkotika"})
	narko2, unit2 := grItem(t, e, "PO-NK-B", map[string]any{"drug_class": "narkotika"})
	plain, unit3 := grItem(t, e, "PO-NK-C", nil)

	twoKinds := poBody(supplierID, e.locationID,
		[]map[string]any{poLineIn(narko1, unit1, nil), poLineIn(narko2, unit2, nil)}, nil)
	status, out := poRequest(t, e, e.merchantID, e.token, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/purchase-orders", twoKinds)
	if status != http.StatusBadRequest {
		t.Fatalf("two narkotika kinds expected 400, got %d: %v", status, out)
	}
	fields, _ := out["fields"].(map[string]any)
	if got, _ := fields["lines"].(string); got != "Narkotika: satu jenis per Surat Pesanan" {
		t.Fatalf("fields.lines = %v, want exact message", fields["lines"])
	}

	oneKind := poBody(supplierID, e.locationID,
		[]map[string]any{poLineIn(narko1, unit1, nil), poLineIn(plain, unit3, nil)}, nil)
	status, out = poRequest(t, e, e.merchantID, e.token, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/purchase-orders", oneKind)
	if status != http.StatusCreated {
		t.Fatalf("one narkotika + plain expected 201, got %d: %v", status, out)
	}
}

// TestPurchaseOrderDetailComplianceFields — GET /purchase-orders/:id carries
// the Surat Pesanan print keys (kontrak (e)): root + lines[0] ⊇ kontrak.
func TestPurchaseOrderDetailComplianceFields(t *testing.T) {
	e := grSetup(t, "podet", "081234640002")
	supplierID := grCreateSupplier(t, e, "SUP-PO-DT")
	itemID, unitID := grItem(t, e, "PO-DT-1", nil)
	po := poCreateAndAssert(t, e, e.merchantID, e.token,
		poBody(supplierID, e.locationID, []map[string]any{poLineIn(itemID, unitID, nil)}, nil),
		http.StatusCreated)

	status, out := grRequest(t, e, http.MethodGet, "/api/v1/purchase-orders/"+po["id"].(string), nil)
	if status != http.StatusOK {
		t.Fatalf("detail expected 200, got %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	cmpAssertKeys(t, "po root", data,
		"created_by_name", "creator_license", "location_name",
		"supplier_name", "supplier_address", "has_controlled")
	if _, ok := data["has_controlled"].(bool); !ok {
		t.Fatalf("has_controlled not boolean: %v", data["has_controlled"])
	}
	lines, _ := data["lines"].([]any)
	if len(lines) == 0 {
		t.Fatalf("no lines: %v", data)
	}
	line0, _ := lines[0].(map[string]any)
	cmpAssertKeys(t, "po lines[0]", line0,
		"item_code", "item_name", "unit_label", "line_total", "received_base_qty")
}

// TestDestructionWitnessObjects — object witnesses are accepted and echoed as
// objects; legacy name strings are still accepted (echoed as objects); an
// object witness without institution on a narkotika line → 400
// fields.witnesses.<i>.institution (kontrak (b), user decision 2026-12-07
// strict spec §5.5).
func TestDestructionWitnessObjects(t *testing.T) {
	e := grSetup(t, "dstrwit", "081234640003")
	supplierID := grCreateSupplier(t, e, "SUP-DW-1")
	narkoID, narkoUnit := grItem(t, e, "DW-NK-1", map[string]any{"drug_class": "narkotika"})
	plainID, plainUnit := grItem(t, e, "DW-PL-1", nil)
	lotNarko := cmpReceiptLot(t, e, supplierID, narkoID, narkoUnit)
	lotPlain := cmpReceiptLot(t, e, supplierID, plainID, plainUnit)

	// 1) New object form (plain item — institution optional).
	objBody := soDestructionDraft(e, plainID, lotPlain, map[string]any{
		"witnesses": []map[string]any{
			{"name": "dr. Andi Wijaya", "role": "Apoteker", "institution": "Dinas Kesehatan", "license_no": "SIPA-1"},
			{"name": "Siti Rahayu", "institution": "Balai POM"},
		},
	})
	status, out, _ := soCreateDestruction(t, e, objBody)
	if status != http.StatusCreated {
		t.Fatalf("object witnesses expected 201, got %d: %v", status, out)
	}
	wits, _ := out["data"].(map[string]any)["witnesses"].([]any)
	w0, _ := wits[0].(map[string]any)
	if w0["name"] != "dr. Andi Wijaya" || w0["role"] != "Apoteker" || w0["institution"] != "Dinas Kesehatan" {
		t.Fatalf("witness[0] = %v, want object with role/institution", w0)
	}

	// 2) Legacy string form still accepted; response renders objects.
	status, out, _ = soCreateDestruction(t, e, soDestructionDraft(e, plainID, lotPlain, nil))
	if status != http.StatusCreated {
		t.Fatalf("legacy string witnesses expected 201, got %d: %v", status, out)
	}
	wits, _ = out["data"].(map[string]any)["witnesses"].([]any)
	w0, _ = wits[0].(map[string]any)
	if w0["name"] != "dr. Andi Wijaya" {
		t.Fatalf("legacy witness[0] = %v, want object with name", w0)
	}

	// 3) Object witness without institution on narkotika → 400 field errors
	// (exact contract messages; name rule too).
	bad := soDestructionDraft(e, narkoID, lotNarko, map[string]any{
		"witnesses": []map[string]any{
			{"name": "Tanpa Instansi"},
			{"name": "Lengkap", "institution": "Balai POM"},
			{"institution": "Tanpa Nama"},
		},
	})
	status, out = grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/destructions", bad)
	if status != http.StatusBadRequest {
		t.Fatalf("missing institution on narkotika expected 400, got %d: %v", status, out)
	}
	fields, _ := out["fields"].(map[string]any)
	if got, _ := fields["witnesses.0.institution"].(string); got != "Instansi saksi wajib diisi untuk narkotika, psikotropika, dan prekursor" {
		t.Fatalf("fields.witnesses.0.institution = %v, want exact message", fields["witnesses.0.institution"])
	}
	if got, _ := fields["witnesses.2.name"].(string); got != "Nama saksi wajib diisi" {
		t.Fatalf("fields.witnesses.2.name = %v, want exact message", fields["witnesses.2.name"])
	}
}

// TestDestructionDetailComplianceFields — GET /destructions/:id (posted) and
// the paged list carry the berita acara print keys (kontrak (c)).
func TestDestructionDetailComplianceFields(t *testing.T) {
	e := grSetup(t, "dstrdet", "081234640004")
	supplierID := grCreateSupplier(t, e, "SUP-DD-1")
	itemID, unitID := grItem(t, e, "DD-1", nil)
	lotID := cmpReceiptLot(t, e, supplierID, itemID, unitID)
	_, _, id := soCreateDestruction(t, e, soDestructionDraft(e, itemID, lotID, nil))
	if status, out := grRequest(t, e, http.MethodPost, "/api/v1/destructions/"+id+"/post", nil); status != http.StatusCreated {
		t.Fatalf("post expected 201, got %d: %v", status, out)
	}

	status, out := grRequest(t, e, http.MethodGet, "/api/v1/destructions/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("detail expected 200, got %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	cmpAssertKeys(t, "destruction root", data,
		"location_name", "created_by_name", "posted_by_name", "executor_license")
	lines, _ := data["lines"].([]any)
	if len(lines) == 0 {
		t.Fatalf("no lines: %v", data)
	}
	line0, _ := lines[0].(map[string]any)
	cmpAssertKeys(t, "destruction lines[0]", line0,
		"item_code", "item_name", "unit_code", "batch_no", "expiry_date", "unit_cost")

	// Paged list rows carry the root keys too.
	status, out = grRequest(t, e, http.MethodGet,
		"/api/v1/merchants/"+e.merchantID+"/destructions?limit=5&offset=0", nil)
	if status != http.StatusOK {
		t.Fatalf("paged list expected 200, got %d: %v", status, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) == 0 {
		t.Fatalf("no rows: %v", out)
	}
	cmpAssertKeys(t, "destruction list row", rows[0].(map[string]any),
		"location_name", "created_by_name", "posted_by_name", "executor_license")
}

// TestDestructionPatchMergePatch — Merge Patch (D15, kontrak (d)): omitting
// note keeps the stored value; note:null clears it (kontrak (d)).
func TestDestructionPatchMergePatch(t *testing.T) {
	e := grSetup(t, "dstrpatch", "081234640005")
	supplierID := grCreateSupplier(t, e, "SUP-DP-1")
	itemID, unitID := grItem(t, e, "DP-1", nil)
	lotID := cmpReceiptLot(t, e, supplierID, itemID, unitID)

	create := soDestructionDraft(e, itemID, lotID, map[string]any{"note": "catatan awal"})
	status, out, id := soCreateDestruction(t, e, create)
	if status != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %v", status, out)
	}

	// Omit note → stored note survives the full-replace PATCH.
	omit := soDestructionDraft(e, itemID, lotID, nil)
	omit["row_version"] = 1
	status, out = grRequest(t, e, http.MethodPatch, "/api/v1/destructions/"+id, omit)
	if status != http.StatusOK {
		t.Fatalf("patch omit note expected 200, got %d: %v", status, out)
	}
	if got := out["data"].(map[string]any)["note"]; got != "catatan awal" {
		t.Fatalf("note after omit = %v, want catatan awal", got)
	}
	rv := out["data"].(map[string]any)["row_version"].(float64)

	// note:null → NULL.
	clear := soDestructionDraft(e, itemID, lotID, nil)
	clear["note"] = nil
	clear["row_version"] = rv
	status, out = grRequest(t, e, http.MethodPatch, "/api/v1/destructions/"+id, clear)
	if status != http.StatusOK {
		t.Fatalf("patch note null expected 200, got %d: %v", status, out)
	}
	if got := out["data"].(map[string]any)["note"]; got != nil {
		t.Fatalf("note after null = %v, want nil", got)
	}
}

// P3b Task 6 compliance tests (plan 2026-12-06-gudang-p3b-api-kepatuhan
// Task 6, kontrak (a)–(f)): the new inventory-settings thresholds, the idle
// bucket on /stock, doc_no on the stock card, and the recall-report lot
// print keys.

// TestInventorySettingsComplianceFields — GET carries the 3 new setting
// keys; PATCH idle_days:0 → 400 fields.idle_days; PATCH stock_locked_until
// set then null clears the lock (Merge Patch D15, kontrak (a)).
func TestInventorySettingsComplianceFields(t *testing.T) {
	e := grSetup(t, "invset", "081234640006")
	settingsPath := "/api/v1/merchants/" + e.merchantID + "/inventory-settings"

	status, out := grRequest(t, e, http.MethodGet, settingsPath, nil)
	if status != http.StatusOK {
		t.Fatalf("get settings expected 200, got %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	cmpAssertKeys(t, "settings", data,
		"idle_days", "fridge_validation_months", "opname_interval_days")

	// idle_days:0 → 400 fields.idle_days "Harus lebih dari 0".
	status, out = grRequest(t, e, http.MethodPatch, settingsPath, map[string]any{"idle_days": 0})
	if status != http.StatusBadRequest {
		t.Fatalf("patch idle_days 0 expected 400, got %d: %v", status, out)
	}
	fields, _ := out["fields"].(map[string]any)
	if got, _ := fields["idle_days"].(string); got != "Harus lebih dari 0" {
		t.Fatalf("fields.idle_days = %v, want Harus lebih dari 0", fields["idle_days"])
	}

	// stock_locked_until set → stored; null → cleared (lock opened).
	status, out = grRequest(t, e, http.MethodPatch, settingsPath,
		map[string]any{"stock_locked_until": "2027-01-31"})
	if status != http.StatusOK {
		t.Fatalf("patch stock_locked_until expected 200, got %d: %v", status, out)
	}
	if got := out["data"].(map[string]any)["stock_locked_until"]; got != "2027-01-31" {
		t.Fatalf("stock_locked_after_set = %v, want 2027-01-31", got)
	}
	status, out = grRequest(t, e, http.MethodPatch, settingsPath,
		map[string]any{"stock_locked_until": nil})
	if status != http.StatusOK {
		t.Fatalf("patch stock_locked_until null expected 200, got %d: %v", status, out)
	}
	if got := out["data"].(map[string]any)["stock_locked_until"]; got != nil {
		t.Fatalf("stock_locked_until after null = %v, want nil", got)
	}
}

// TestInventoryListStockCountsIdle — the paged saldo envelope carries
// meta.counts.idle and chip=idle is a valid filter (kontrak (b)).
func TestInventoryListStockCountsIdle(t *testing.T) {
	e := grSetup(t, "idlecnt", "081234640007")
	supplierID := grCreateSupplier(t, e, "SUP-IDLE-1")
	itemID, unitID := grItem(t, e, "IDLE-1", nil)
	grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitID, nil))

	stockPath := "/api/v1/merchants/" + e.merchantID + "/stock"
	status, out := grRequest(t, e, http.MethodGet, stockPath+"?limit=5&offset=0", nil)
	if status != http.StatusOK {
		t.Fatalf("paged stock expected 200, got %d: %v", status, out)
	}
	counts, _ := out["meta"].(map[string]any)["counts"].(map[string]any)
	if _, ok := counts["idle"]; !ok {
		t.Fatalf("meta.counts.idle missing: %v", out["meta"])
	}

	status, out = grRequest(t, e, http.MethodGet, stockPath+"?chip=idle&limit=5&offset=0", nil)
	if status != http.StatusOK {
		t.Fatalf("chip=idle expected 200, got %d: %v", status, out)
	}
}

// TestInventoryListStockCardDocNo — GR moves carry doc_no = receipt_no in
// both card shapes (kontrak (c)).
func TestInventoryListStockCardDocNo(t *testing.T) {
	e := grSetup(t, "docno", "081234640008")
	supplierID := grCreateSupplier(t, e, "SUP-DN-1")
	itemID, unitID := grItem(t, e, "DN-1", nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitID, nil))
	receiptNo := receipt["receipt_no"].(string)

	cardPath := "/api/v1/merchants/" + e.merchantID + "/stock-card?item_id=" + itemID
	status, out := grRequest(t, e, http.MethodGet, cardPath, nil)
	if status != http.StatusOK {
		t.Fatalf("legacy card expected 200, got %d: %v", status, out)
	}
	moves, _ := out["data"].(map[string]any)["moves"].([]any)
	if len(moves) == 0 {
		t.Fatalf("no legacy moves: %v", out)
	}
	if got := moves[0].(map[string]any)["doc_no"]; got != receiptNo {
		t.Fatalf("legacy doc_no = %v, want %s", got, receiptNo)
	}

	status, out = grRequest(t, e, http.MethodGet, cardPath+"&limit=10&offset=0", nil)
	if status != http.StatusOK {
		t.Fatalf("paged card expected 200, got %d: %v", status, out)
	}
	pagedMoves, _ := out["data"].(map[string]any)["moves"].([]any)
	if len(pagedMoves) == 0 {
		t.Fatalf("no paged moves: %v", out)
	}
	if got := pagedMoves[0].(map[string]any)["doc_no"]; got != receiptNo {
		t.Fatalf("paged doc_no = %v, want %s", got, receiptNo)
	}
}

// TestRecallReportComplianceFields — after recalling a lot, the recall
// report lot carries the print keys (kontrak (f)).
func TestRecallReportComplianceFields(t *testing.T) {
	e := grSetup(t, "recall", "081234640009")
	supplierID := grCreateSupplier(t, e, "SUP-RC-1")
	itemID, unitID := grItem(t, e, "RC-1", nil)
	lotID := cmpReceiptLot(t, e, supplierID, itemID, unitID)

	status, out := grRequest(t, e, http.MethodPatch, "/api/v1/lots/"+lotID+"/recall",
		map[string]any{"is_recalled": true, "recall_note": "uji tarik"})
	if status != http.StatusOK {
		t.Fatalf("recall expected 200, got %d: %v", status, out)
	}

	status, out = grRequest(t, e, http.MethodGet, "/api/v1/lots/"+lotID+"/recall-report", nil)
	if status != http.StatusOK {
		t.Fatalf("recall report expected 200, got %d: %v", status, out)
	}
	lot, _ := out["data"].(map[string]any)["lot"].(map[string]any)
	cmpAssertKeys(t, "recall lot", lot,
		"item_code", "item_name", "unit_code", "recalled_at", "recall_note")
	if lot["item_name"] == nil || lot["item_name"] == "" {
		t.Fatalf("item_name empty: %v", lot)
	}
	if lot["recall_note"] != "uji tarik" {
		t.Fatalf("recall_note = %v, want uji tarik", lot["recall_note"])
	}
}
