//go:build integration

package server

// Cold chain compliance tests (plan 2026-12-06-gudang-p3b-api-kepatuhan T4):
// fridge kinds with per-row temperature limits, validation-overdue flag,
// temp-log acknowledged + created_by_name, and Merge Patch on
// PATCH /fridges/:id. HTTP-level over NewRouter via the shared ccHTTPWorld
// fixtures (coldchain_emergency_test.go).

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// ccCreateFridge posts one fridge and returns the created entity.
func ccCreateFridge(t *testing.T, h *ccHTTPWorld, body map[string]any) map[string]any {
	t.Helper()
	rec := ccHTTPReq(t, h, http.MethodPost, "/api/v1/merchants/"+h.w.merchantStr+"/fridges", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create fridge expected 201, got %d %s", rec.Code, rec.Body.String())
	}
	return ccDecodeData(t, rec)
}

// ccFridgeRows fetches the fridge list in the given query mode.
func ccFridgeRows(t *testing.T, h *ccHTTPWorld, query string) []map[string]any {
	t.Helper()
	rec := ccHTTPReq(t, h, http.MethodGet, "/api/v1/merchants/"+h.w.merchantStr+"/fridges"+query, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("fridge list expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode fridge list: %v", err)
	}
	return resp.Data
}

// ccPostTempLog records one temperature reading (expects 201).
func ccPostTempLog(t *testing.T, h *ccHTTPWorld, fridgeID, temperature string) {
	t.Helper()
	rec := ccHTTPReq(t, h, http.MethodPost, "/api/v1/merchants/"+h.w.merchantStr+"/fridge-temp-logs", map[string]any{
		"fridge_id": fridgeID, "temperature": temperature,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("temp log expected 201, got %d %s", rec.Code, rec.Body.String())
	}
}

// ccTempLogRows fetches the temperature log list in the given query mode.
func ccTempLogRows(t *testing.T, h *ccHTTPWorld, query string) []map[string]any {
	t.Helper()
	rec := ccHTTPReq(t, h, http.MethodGet, "/api/v1/merchants/"+h.w.merchantStr+"/fridge-temp-logs"+query, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("temp log list expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode temp log list: %v", err)
	}
	return resp.Data
}

// TestFridgeKindAndLimits — kind=room defaults 15..25 and kind=fridge
// defaults 2..8; out_of_range follows the ROW limits (T4a/T4c).
func TestFridgeKindAndLimits(t *testing.T) {
	ctx := context.Background()
	h := ccSeedHTTPWorld(t, ctx, "ccroom", "081234574101", "Klinik Ruang")
	w := h.w

	room := ccCreateFridge(t, h, map[string]any{"name": "Ruang Simpan A", "kind": "room"})
	if room["kind"] != "room" {
		t.Fatalf("kind = %v, want room", room["kind"])
	}
	if temp, errF := room["temp_min"].(string); errF && temp != "15.0" {
		t.Fatalf("room temp_min = %v, want 15.0", room["temp_min"])
	}
	if temp, errF := room["temp_max"].(string); errF && temp != "25.0" {
		t.Fatalf("room temp_max = %v, want 25.0", room["temp_max"])
	}

	// 24.1 is inside 15..25 → false; 26 is outside → true.
	ccPostTempLog(t, h, room["id"].(string), "24.1")
	ccPostTempLog(t, h, room["id"].(string), "26.0")
	rows := ccTempLogRows(t, h, "")
	if len(rows) != 2 {
		t.Fatalf("room log rows = %d, want 2", len(rows))
	}
	// Newest first: 26.0 out of range, 24.1 in range.
	if rows[0]["temperature"] != "26.0" || rows[0]["out_of_range"] != true {
		t.Fatalf("row0 = %v %v, want 26.0 out_of_range true", rows[0]["temperature"], rows[0]["out_of_range"])
	}
	if rows[1]["temperature"] != "24.1" || rows[1]["out_of_range"] != false {
		t.Fatalf("row1 = %v %v, want 24.1 out_of_range false", rows[1]["temperature"], rows[1]["out_of_range"])
	}

	// Default kind = fridge with 2..8; 7.9 stays in range.
	fridge := ccCreateFridge(t, h, map[string]any{"name": "Lemari Vaksin A"})
	if fridge["kind"] != "fridge" {
		t.Fatalf("default kind = %v, want fridge", fridge["kind"])
	}
	if temp, errF := fridge["temp_min"].(string); errF && temp != "2.0" {
		t.Fatalf("fridge temp_min = %v, want 2.0", fridge["temp_min"])
	}
	if temp, errF := fridge["temp_max"].(string); errF && temp != "8.0" {
		t.Fatalf("fridge temp_max = %v, want 8.0", fridge["temp_max"])
	}
	ccPostTempLog(t, h, fridge["id"].(string), "7.9")
	rows = ccTempLogRows(t, h, "?limit=10&offset=0&fridge_id="+fridge["id"].(string))
	if len(rows) != 1 || rows[0]["out_of_range"] != false {
		t.Fatalf("fridge 7.9 rows = %v, want one row out_of_range false", rows)
	}

	// temp_min >= temp_max is rejected with a per-field error (T4a).
	rec := ccHTTPReq(t, h, http.MethodPost, "/api/v1/merchants/"+w.merchantStr+"/fridges", map[string]any{
		"name": "Lemari Terbalik", "temp_min": 8, "temp_max": 2,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("inverted range expected 400, got %d %s", rec.Code, rec.Body.String())
	}
	var ferr struct {
		Fields map[string]string `json:"fields"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ferr); err != nil {
		t.Fatalf("decode field errors: %v", err)
	}
	if ferr.Fields["temp_max"] != "Batas atas harus lebih besar dari batas bawah" {
		t.Fatalf("fields.temp_max = %v", ferr.Fields)
	}
	// Unknown kind is rejected per field.
	rec = ccHTTPReq(t, h, http.MethodPost, "/api/v1/merchants/"+w.merchantStr+"/fridges", map[string]any{
		"name": "Lemari Ajaib", "kind": "freezer",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad kind expected 400, got %d %s", rec.Code, rec.Body.String())
	}
	ferr.Fields = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &ferr); err != nil {
		t.Fatalf("decode kind error: %v", err)
	}
	if _, ok := ferr.Fields["kind"]; !ok {
		t.Fatalf("fields.kind missing: %v", ferr.Fields)
	}
}

// TestFridgeValidationOverdue — validation_overdue = validated_at IS NULL OR
// older than today − fridge_validation_months (default 12; T4d).
func TestFridgeValidationOverdue(t *testing.T) {
	ctx := context.Background()
	h := ccSeedHTTPWorld(t, ctx, "ccvalid", "081234574102", "Klinik Validasi")

	ccCreateFridge(t, h, map[string]any{"name": "Lemari Tanpa Validasi"})
	// Two months ago is inside the 12-month window → not overdue.
	validated := time.Now().UTC().AddDate(0, -2, 0).Format("2006-01-02")
	ccCreateFridge(t, h, map[string]any{"name": "Lemari Tervalidasi", "validated_at": validated})

	rows := ccFridgeRows(t, h, "")
	if len(rows) != 2 {
		t.Fatalf("fridge rows = %d, want 2", len(rows))
	}
	for _, r := range rows {
		want := r["name"] == "Lemari Tanpa Validasi"
		if r["validation_overdue"] != want {
			t.Fatalf("%v validation_overdue = %v, want %v (validated_at %v)",
				r["name"], r["validation_overdue"], want, r["validated_at"])
		}
	}
	if rows[0]["validated_at"] != nil {
		t.Fatalf("validated_at = %v, want null", rows[0]["validated_at"])
	}
}

// TestFridgeTempLogAcknowledged — both list shapes carry acknowledged (from
// inventory.fridge_temp_log_ack) and created_by_name (join app_user/person);
// additive: the legacy shape (no limit/offset) keeps the columns (T4d2).
func TestFridgeTempLogAcknowledged(t *testing.T) {
	ctx := context.Background()
	h := ccSeedHTTPWorld(t, ctx, "ccack", "081234574103", "Klinik Ack")
	w := h.w

	fridge := ccCreateFridge(t, h, map[string]any{"name": "Lemari Ack"})
	fridgeID := fridge["id"].(string)
	ccPostTempLog(t, h, fridgeID, "9.5")

	rows := ccTempLogRows(t, h, "")
	if len(rows) != 1 {
		t.Fatalf("log rows = %d, want 1", len(rows))
	}
	if rows[0]["acknowledged"] != false {
		t.Fatalf("acknowledged = %v, want false before ack", rows[0]["acknowledged"])
	}
	if name, _ := rows[0]["created_by_name"].(string); name == "" {
		t.Fatalf("created_by_name = %v, want non-empty", rows[0]["created_by_name"])
	}

	// Mark the excursion handled (ack table is insert-only, 000123).
	tx := stockRuntimeTx(t, ctx, w.pool, w.companyStr, w.merchantStr)
	logID := rows[0]["id"].(string)
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.fridge_temp_log_ack (log_id, handled_by) VALUES ($1, $2)`,
		logID, w.user); err != nil {
		t.Fatalf("insert ack: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit ack: %v", err)
	}

	// Legacy shape (no limit/offset) still carries the columns.
	rows = ccTempLogRows(t, h, "")
	if len(rows) != 1 || rows[0]["acknowledged"] != true {
		t.Fatalf("legacy acknowledged = %v, want true", rows[0]["acknowledged"])
	}
	// Paged shape too.
	rows = ccTempLogRows(t, h, "?limit=10&offset=0")
	if len(rows) != 1 || rows[0]["acknowledged"] != true {
		t.Fatalf("paged acknowledged = %v, want true", rows[0]["acknowledged"])
	}
}

// TestFridgePatchMergePatch — RFC 7396 on PATCH /fridges/:id: absent field =
// unchanged; null = cleared only for location_id / note / validated_at; null
// on a non-clearable field → 400 fields.<f> "Tidak dapat dikosongkan" (T4b).
func TestFridgePatchMergePatch(t *testing.T) {
	ctx := context.Background()
	h := ccSeedHTTPWorld(t, ctx, "ccpatch", "081234574104", "Klinik Patch")
	w := h.w

	fridge := ccCreateFridge(t, h, map[string]any{
		"name": "Lemari Patch", "note": "catatan awal", "location_id": w.location.String(),
	})
	fridgeID := fridge["id"].(string)
	patchPath := "/api/v1/fridges/" + fridgeID

	patch := func(t *testing.T, body map[string]any) (int, map[string]any, map[string]string) {
		t.Helper()
		rec := ccHTTPReq(t, h, http.MethodPatch, patchPath, body)
		var resp map[string]any
		var fields map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if f, ok := resp["fields"].(map[string]any); ok {
			fields = map[string]string{}
			for k, v := range f {
				fields[k], _ = v.(string)
			}
		}
		return rec.Code, resp, fields
	}

	// Omit note → unchanged; kind switch moves the defaults to room limits.
	code, resp, _ := patch(t, map[string]any{"kind": "room"})
	if code != http.StatusOK {
		t.Fatalf("patch kind expected 200, got %d", code)
	}
	data := resp["data"].(map[string]any)
	if data["note"] != "catatan awal" {
		t.Fatalf("note = %v, want unchanged catatan awal", data["note"])
	}
	if data["kind"] != "room" {
		t.Fatalf("kind = %v, want room", data["kind"])
	}

	// note:null → NULL; location_id:null → NULL (clearable fields).
	code, resp, _ = patch(t, map[string]any{"note": nil})
	if code != http.StatusOK {
		t.Fatalf("patch note null expected 200, got %d", code)
	}
	data = resp["data"].(map[string]any)
	if data["note"] != nil {
		t.Fatalf("note = %v, want null", data["note"])
	}
	code, resp, _ = patch(t, map[string]any{"location_id": nil})
	if code != http.StatusOK {
		t.Fatalf("patch location null expected 200, got %d", code)
	}
	data = resp["data"].(map[string]any)
	if data["location_id"] != nil {
		t.Fatalf("location_id = %v, want null", data["location_id"])
	}

	// name:null → 400 fields.name (not clearable).
	code, _, fields := patch(t, map[string]any{"name": nil})
	if code != http.StatusBadRequest || fields["name"] != "Tidak dapat dikosongkan" {
		t.Fatalf("name null = %d %v, want 400 fields.name Tidak dapat dikosongkan", code, fields)
	}

	// validated_at:null clears; validated_at value sets the date.
	code, resp, _ = patch(t, map[string]any{"validated_at": "2026-12-01"})
	if code != http.StatusOK {
		t.Fatalf("patch validated_at expected 200, got %d", code)
	}
	data = resp["data"].(map[string]any)
	if data["validated_at"] != "2026-12-01" {
		t.Fatalf("validated_at = %v, want 2026-12-01", data["validated_at"])
	}
	code, resp, _ = patch(t, map[string]any{"validated_at": nil})
	if code != http.StatusOK {
		t.Fatalf("patch validated_at null expected 200, got %d", code)
	}
	if data = resp["data"].(map[string]any); data["validated_at"] != nil {
		t.Fatalf("validated_at = %v, want null", data["validated_at"])
	}
}
