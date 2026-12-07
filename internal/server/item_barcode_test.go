//go:build integration

package server

// Integration test for the item barcode CRUD endpoints (plan
// 2026-12-05-gudang-p3-api-alur-baru Task 6, migrasi 000125). Fixture reuse:
// mreqEnvSeed + mreqSeedItem (material_request_test.go, package server).
// Route wiring live in server.go (RegisterItemBarcodeRoutes) — tests hit the
// real NewRouter engine (e.router).

import (
	"context"
	"net/http"
	"testing"
)

// TestItemBarcodeCreateDuplicateList — create 201; duplikat
// (merchant_id, barcode) → 409 DUPLICATE_BARCODE; list = envelope paginasi
// berisi baris yang dibuat (kontrak Task 6).
func TestItemBarcodeCreateDuplicateList(t *testing.T) {
	ctx := context.Background()
	e := mreqEnvSeed(t, ctx, "barcode")
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	itemID := mreqSeedItem(t, ctx, tx, e, "drug", "BC", stockUnitID(t, ctx, tx, "tablet"))
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit item seed: %v", err)
	}

	// CREATE → 201 {"data":{"id":…}}.
	path := "/api/v1/merchants/" + e.merchantID + "/item-barcodes"
	rec, out := mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{
		"item_id": itemID, "barcode": "8801234567890", "kind": "gs1",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	data, _ := out["data"].(map[string]any)
	createdID, _ := data["id"].(string)
	if createdID == "" {
		t.Fatalf("missing barcode id: %v", out)
	}

	// DUPLICATE (merchant sama, barcode sama) → 409 {"error":"DUPLICATE_BARCODE"}.
	rec, out = mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{
		"item_id": itemID, "barcode": "8801234567890", "kind": "gs1",
	})
	if rec.Code != http.StatusConflict || out["error"] != "DUPLICATE_BARCODE" {
		t.Fatalf("duplicate expected 409 DUPLICATE_BARCODE, got %d: %v", rec.Code, out)
	}

	// LIST envelope: satu baris milik merchant, kolom utama terisi.
	rec, out = mreqDo(t, e.router, http.MethodGet, path+"?q=88012345", e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("expected 1 barcode row, got %d: %s", len(rows), rec.Body.String())
	}
	meta, _ := out["meta"].(map[string]any)
	if total, _ := meta["total"].(float64); total != 1 {
		t.Fatalf("expected meta.total=1, got %v", meta)
	}
	row, _ := rows[0].(map[string]any)
	if row["barcode"] != "8801234567890" || row["kind"] != "gs1" || row["item_id"] != itemID {
		t.Fatalf("row mismatch: %v", row)
	}
	if active, _ := row["active"].(bool); !active {
		t.Fatalf("expected active=true: %v", row)
	}
	if _, ok := row["item_code"].(string); !ok || row["item_code"] == "" {
		t.Fatalf("missing item_code: %v", row)
	}
}
