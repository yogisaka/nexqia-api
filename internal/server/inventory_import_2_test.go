//go:build integration

package server_test

import (
	"net/http"
	"testing"
)

// Impor min/max, lemari/ruang, komposisi troli, item pusat (plan
// 2026-12-05-gudang-p2-api-ekspor-impor Task 5). Harness memakai helper
// impor saldo awal T4: obSetup/obUpload/obCreateItem/obScalar,
// invCSV/invDataMap.

var slHeader = []string{"item_code", "location_code", "min_qty", "max_qty"}
var frHeader = []string{"name", "location_code", "kind", "temp_min", "temp_max"}
var ktHeader = []string{"kit_code", "item_code", "standard_qty"}
var ciHeader = []string{"item_code"}

// impFailed maps the failed list to code per line.
func impFailed(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	data := invDataMap(t, out)
	failed, _ := data["failed"].([]any)
	out2 := make([]map[string]any, 0, len(failed))
	for _, f := range failed {
		m, _ := f.(map[string]any)
		out2 = append(out2, m)
	}
	return out2
}

// TestImportStockLevel — 2 baris valid tersimpan (min/max persis), replay
// batch_key sama → applied:0 skipped_existing:2, baris max<min → 422 tanpa
// perubahan.
func TestImportStockLevel(t *testing.T) {
	e := obSetup(t, "sl", "081234650001", "GUD-SL")
	itemID := obCreateItem(t, e, "OB-SL-1")
	obCreateItem(t, e, "OB-SL-2")

	csvBytes := invCSV(t, [][]string{slHeader,
		{"OB-SL-1", "GUD-SL", "10", "50"},
		{"OB-SL-2", "GUD-SL", "0", "0"}})

	status, out := obUpload(t, e, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/stock-levels/import-validate", csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("validate expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["valid"] != float64(2) || data["total"] != float64(2) {
		t.Fatalf("validate valid/total = %v/%v, want 2/2: %v", data["valid"], data["total"], data["failed"])
	}

	path := "/api/v1/merchants/" + e.merchantID + "/stock-levels/import-apply"
	status, out = obUpload(t, e, http.MethodPost, path, csvBytes, "sl-1")
	if status != http.StatusOK {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["applied"] != float64(2) || data["skipped_existing"] != float64(0) {
		t.Fatalf("apply applied/skipped = %v/%v, want 2/0", data["applied"], data["skipped_existing"])
	}
	batchID := data["batch_id"].(string)
	if got := obScalar(t, e, `SELECT min_qty::text FROM inventory.stock_level WHERE item_id = $1`, itemID); got != "10.000" {
		t.Fatalf("min_qty = %s, want 10.000", got)
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.stock_level WHERE merchant_id = $1`, e.merchantID); got != "2" {
		t.Fatalf("stock_level rows = %s, want 2", got)
	}

	// Replay batch_key sama → applied:0 skipped_existing:2 batch_id lama.
	status, out = obUpload(t, e, http.MethodPost, path, csvBytes, "sl-1")
	if status != http.StatusOK {
		t.Fatalf("replay expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["applied"] != float64(0) || data["skipped_existing"] != float64(2) || data["batch_id"] != batchID {
		t.Fatalf("replay = %v, want applied:0 skipped:2 batch_id sama", data)
	}

	// max < min → 422 VALIDATION_FAILED, tidak ada perubahan.
	bad := invCSV(t, [][]string{slHeader, {"OB-SL-1", "GUD-SL", "50", "10"}})
	status, out = obUpload(t, e, http.MethodPost, path, bad, "sl-2")
	if status != http.StatusUnprocessableEntity || out["error"] != "VALIDATION_FAILED" {
		t.Fatalf("invalid apply = %d %v, want 422 VALIDATION_FAILED", status, out)
	}
	f := impFailed(t, out)
	if len(f) != 1 || f[0]["column"] != "max_qty" || f[0]["code"] != "INVALID_VALUE" {
		t.Fatalf("failed = %v", f)
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.stock_level WHERE merchant_id = $1`, e.merchantID); got != "2" {
		t.Fatalf("rows setelah 422 = %s, want 2", got)
	}
}

// TestImportFridge — 3 baris (fridge eksplisit, room, kind kosong = fridge
// default temp per kind) tersimpan dengan kind/temp persis.
func TestImportFridge(t *testing.T) {
	e := obSetup(t, "fr", "081234650002", "GUD-FR")

	csvBytes := invCSV(t, [][]string{frHeader,
		{"KULKAS A", "GUD-FR", "fridge", "2", "8"},
		{"RUANG B", "", "room", "15", "25"},
		{"KULKAS C", "GUD-FR", "", "3", "9"}})

	status, out := obUpload(t, e, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/fridges/import-validate", csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("validate expected 200, got %d: %v", status, out)
	}
	if data := invDataMap(t, out); data["valid"] != float64(3) {
		t.Fatalf("validate valid = %v, want 3: %v", data["valid"], data["failed"])
	}

	status, out = obUpload(t, e, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/fridges/import-apply", csvBytes, "fr-1")
	if status != http.StatusOK {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	if data := invDataMap(t, out); data["applied"] != float64(3) {
		t.Fatalf("apply applied = %v, want 3", data["applied"])
	}
	// Baris room tersimpan dengan kind=room dan 15..25 (numeric(4,1)).
	if got := obScalar(t, e, `SELECT kind || '|' || temp_min::text || '|' || temp_max::text
		FROM inventory.fridge WHERE merchant_id = $1 AND name = 'RUANG B'`, e.merchantID); got != "room|15.0|25.0" {
		t.Fatalf("room row = %s, want room|15.0|25.0", got)
	}
	if got := obScalar(t, e, `SELECT kind FROM inventory.fridge
		WHERE merchant_id = $1 AND name = 'KULKAS C'`, e.merchantID); got != "fridge" {
		t.Fatalf("kind kosong = %s, want fridge", got)
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.fridge WHERE merchant_id = $1`, e.merchantID); got != "3" {
		t.Fatalf("fridge rows = %s, want 3", got)
	}

	// kind tak sah → 422 tanpa baris baru.
	bad := invCSV(t, [][]string{frHeader, {"KULKAS X", "GUD-FR", "freezer", "2", "8"}})
	status, out = obUpload(t, e, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/fridges/import-apply", bad, "fr-2")
	if status != http.StatusUnprocessableEntity || out["error"] != "VALIDATION_FAILED" {
		t.Fatalf("invalid apply = %d %v, want 422 VALIDATION_FAILED", status, out)
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.fridge WHERE merchant_id = $1`, e.merchantID); got != "3" {
		t.Fatalf("rows setelah 422 = %s, want 3", got)
	}
}

// TestImportKit — komposisi troli 2 baris tersimpan; replay batch →
// skipped (komposisi dipertahankan); kit tak dikenal → 422 tanpa tulis.
func TestImportKit(t *testing.T) {
	e := obSetup(t, "kit", "081234650003", "GUD-KT")
	itemID := obCreateItem(t, e, "OB-KT-1")
	obCreateItem(t, e, "OB-KT-2")

	// Troli aktif lewat API (name + lokasi wajib).
	rec := accountRequest(e.router, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/emergency-kits",
		e.token, e.companyID, e.merchantID,
		[]byte(`{"name":"TROLI A","location_id":"`+e.warehouseID+`"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create kit expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	csvBytes := invCSV(t, [][]string{ktHeader,
		{"TROLI A", "OB-KT-1", "5"},
		{"TROLI A", "OB-KT-2", "2"}})

	status, out := obUpload(t, e, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/emergency-kits/import-validate", csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("validate expected 200, got %d: %v", status, out)
	}
	if data := invDataMap(t, out); data["valid"] != float64(2) {
		t.Fatalf("validate valid = %v, want 2: %v", data["valid"], data["failed"])
	}

	path := "/api/v1/merchants/" + e.merchantID + "/emergency-kits/import-apply"
	status, out = obUpload(t, e, http.MethodPost, path, csvBytes, "kt-1")
	if status != http.StatusOK {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["applied"] != float64(2) || data["skipped_existing"] != float64(0) {
		t.Fatalf("apply applied/skipped = %v/%v, want 2/0", data["applied"], data["skipped_existing"])
	}
	if got := obScalar(t, e, `SELECT base_qty::text FROM inventory.emergency_kit_item WHERE item_id = $1`, itemID); got != "5.000" {
		t.Fatalf("base_qty = %s, want 5.000", got)
	}

	// Replay batch_key sama → applied:0 skipped_existing:2.
	status, out = obUpload(t, e, http.MethodPost, path, csvBytes, "kt-1")
	if status != http.StatusOK {
		t.Fatalf("replay expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["applied"] != float64(0) || data["skipped_existing"] != float64(2) {
		t.Fatalf("replay applied/skipped = %v/%v, want 0/2", data["applied"], data["skipped_existing"])
	}

	// Kit tak dikenal → 422, tidak ada baris komposisi baru.
	bad := invCSV(t, [][]string{ktHeader, {"TROLI HANTU", "OB-KT-1", "1"}})
	status, out = obUpload(t, e, http.MethodPost, path, bad, "kt-2")
	if status != http.StatusUnprocessableEntity || out["error"] != "VALIDATION_FAILED" {
		t.Fatalf("invalid apply = %d %v, want 422 VALIDATION_FAILED", status, out)
	}
	f := impFailed(t, out)
	if len(f) != 1 || f[0]["column"] != "kit_code" || f[0]["code"] != "UNKNOWN_ITEM" {
		t.Fatalf("failed = %v", f)
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.emergency_kit_item`); got != "2" {
		t.Fatalf("kit item rows setelah 422 = %s, want 2", got)
	}
}

// TestImportCentralItem — apply 2 baris valid tersimpan; 1 baris invalid →
// 0 tersimpan; file sama batch lain → upsert skip (applied:0 skipped:2).
func TestImportCentralItem(t *testing.T) {
	e := obSetup(t, "ci", "081234650004", "GUD-CI")
	obCreateItem(t, e, "OB-CI-1")
	obCreateItem(t, e, "OB-CI-2")

	csvBytes := invCSV(t, [][]string{ciHeader, {"OB-CI-1"}, {"OB-CI-2"}})

	status, out := obUpload(t, e, http.MethodPost,
		"/api/v1/companies/"+e.companyID+"/procurement-central-items/import-validate", csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("validate expected 200, got %d: %v", status, out)
	}
	if data := invDataMap(t, out); data["valid"] != float64(2) {
		t.Fatalf("validate valid = %v, want 2: %v", data["valid"], data["failed"])
	}

	path := "/api/v1/companies/" + e.companyID + "/procurement-central-items/import-apply"
	status, out = obUpload(t, e, http.MethodPost, path, csvBytes, "ci-1")
	if status != http.StatusOK {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["applied"] != float64(2) || data["skipped_existing"] != float64(0) {
		t.Fatalf("apply applied/skipped = %v/%v, want 2/0", data["applied"], data["skipped_existing"])
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.procurement_central_item WHERE company_id = $1`, e.companyID); got != "2" {
		t.Fatalf("central rows = %s, want 2", got)
	}

	// File yang sama, batch lain → applied:0 skipped_existing:2 (upsert).
	status, out = obUpload(t, e, http.MethodPost, path, csvBytes, "ci-2")
	if status != http.StatusOK {
		t.Fatalf("upsert apply expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["applied"] != float64(0) || data["skipped_existing"] != float64(2) {
		t.Fatalf("upsert applied/skipped = %v/%v, want 0/2", data["applied"], data["skipped_existing"])
	}

	// 1 baris invalid → 422 dan 0 tersimpan.
	bad := invCSV(t, [][]string{ciHeader, {"OB-NOPE"}})
	status, out = obUpload(t, e, http.MethodPost, path, bad, "ci-3")
	if status != http.StatusUnprocessableEntity || out["error"] != "VALIDATION_FAILED" {
		t.Fatalf("invalid apply = %d %v, want 422 VALIDATION_FAILED", status, out)
	}
	f := impFailed(t, out)
	if len(f) != 1 || f[0]["column"] != "item_code" || f[0]["code"] != "UNKNOWN_ITEM" {
		t.Fatalf("failed = %v", f)
	}
	if got := obScalar(t, e, `SELECT COUNT(*)::text FROM inventory.procurement_central_item WHERE company_id = $1`, e.companyID); got != "2" {
		t.Fatalf("central rows setelah 422 = %s, want 2", got)
	}
}
