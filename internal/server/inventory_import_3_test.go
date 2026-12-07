//go:build integration

package server_test

import (
	"net/http"
	"testing"
)

// Impor barcode (plan 2026-12-05-gudang-p2-api-ekspor-impor Task 6).
// Harness reuse helper impor saldo awal T4: obSetup/obUpload/obCreateItem/
// obScalar, invCSV/invDataMap, impFailed (inventory_import_2_test.go).

var bcHeader = []string{"barcode", "item_code", "kind"}

// TestImportBarcode — impor 2 baris valid tersimpan; replay batch_key sama
// → applied:0 skipped_existing:2; barcode duplikat dalam file → 422
// VALIDATION_FAILED dengan code DUPLICATE_IN_FILE tanpa baris baru.
func TestImportBarcode(t *testing.T) {
	e := obSetup(t, "bc", "081234660001", "GUD-BC")
	itemID := obCreateItem(t, e, "OB-BC-1")
	obCreateItem(t, e, "OB-BC-2")

	csvBytes := invCSV(t, [][]string{bcHeader,
		{"8991002101234", "OB-BC-1", "gs1"},
		{"INT-BC-002", "OB-BC-2", "internal"}})

	status, out := obUpload(t, e, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/item-barcodes/import-validate", csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("validate expected 200, got %d: %v", status, out)
	}
	if data := invDataMap(t, out); data["valid"] != float64(2) {
		t.Fatalf("validate valid = %v, want 2: %v", data["valid"], data["failed"])
	}

	path := "/api/v1/merchants/" + e.merchantID + "/item-barcodes/import-apply"
	status, out = obUpload(t, e, http.MethodPost, path, csvBytes, "bc-1")
	if status != http.StatusOK {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["applied"] != float64(2) || data["skipped_existing"] != float64(0) {
		t.Fatalf("apply applied/skipped = %v/%v, want 2/0", data["applied"], data["skipped_existing"])
	}
	batchID := data["batch_id"].(string)
	if got := obScalar(t, e, `SELECT kind || '|' || item_id::text
		FROM inventory.item_barcode WHERE merchant_id = $1 AND barcode = '8991002101234'`,
		e.merchantID); got != "gs1|"+itemID {
		t.Fatalf("gs1 row = %s, want gs1|<item OB-BC-1>", got)
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.item_barcode WHERE merchant_id = $1`, e.merchantID); got != "2" {
		t.Fatalf("barcode rows = %s, want 2", got)
	}

	// Replay batch_key sama → applied:0 skipped_existing:2 batch_id lama.
	status, out = obUpload(t, e, http.MethodPost, path, csvBytes, "bc-1")
	if status != http.StatusOK {
		t.Fatalf("replay expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["applied"] != float64(0) || data["skipped_existing"] != float64(2) || data["batch_id"] != batchID {
		t.Fatalf("replay = %v, want applied:0 skipped:2 batch_id sama", data)
	}

	// Barcode duplikat dalam file → 422 VALIDATION_FAILED (DUPLICATE_IN_FILE),
	// tidak ada baris baru.
	dup := invCSV(t, [][]string{bcHeader,
		{"8999990000001", "OB-BC-1", "gs1"},
		{"8999990000001", "OB-BC-2", "gs1"}})
	status, out = obUpload(t, e, http.MethodPost, path, dup, "bc-2")
	if status != http.StatusUnprocessableEntity || out["error"] != "VALIDATION_FAILED" {
		t.Fatalf("duplicate apply = %d %v, want 422 VALIDATION_FAILED", status, out)
	}
	f := impFailed(t, out)
	if len(f) != 1 || f[0]["column"] != "barcode" || f[0]["code"] != "DUPLICATE_IN_FILE" {
		t.Fatalf("failed = %v", f)
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.item_barcode WHERE merchant_id = $1`, e.merchantID); got != "2" {
		t.Fatalf("rows setelah 422 = %s, want 2", got)
	}

	// File berisi barcode yang SUDAH ada di DB (batch baru) → applied:0
	// skipped_existing:2 (baris sudah ada → skip, bukan error).
	existing := invCSV(t, [][]string{bcHeader,
		{"8991002101234", "OB-BC-1", "gs1"},
		{"INT-BC-002", "OB-BC-2", "internal"}})
	status, out = obUpload(t, e, http.MethodPost, path, existing, "bc-3")
	if status != http.StatusOK {
		t.Fatalf("existing apply expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["applied"] != float64(0) || data["skipped_existing"] != float64(2) {
		t.Fatalf("existing applied/skipped = %v/%v, want 0/2", data["applied"], data["skipped_existing"])
	}
}
