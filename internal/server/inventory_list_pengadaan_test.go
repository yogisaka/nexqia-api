//go:build integration

package server_test

import (
	"net/http"
	"testing"
)

// Tests for the dual-shape procurement list endpoints (plan
// 2026-12-05-gudang-p1b-api-list-pengadaan Task 1): without limit/offset the
// legacy {"data":[…],"meta":{}} shape is returned unchanged and unfiltered;
// with limit/offset meta carries {limit,offset,total} and the status/q/
// supplier_id filters apply. Status enums follow
// migrations/000080_procurement_core.up.sql:
// PR: draft|submitted|approved|rejected|cancelled|converted
// PO: draft|sent|partial|received|closed|cancelled

// pengadaanSeedPR creates one PR draft and optionally submits it, returning
// the created row map (status field kept current).
func pengadaanSeedPR(t *testing.T, e *grEnv, label, itemID, unitID string, submit bool) map[string]any {
	t.Helper()
	_ = label
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/purchase-requests", map[string]any{
		"location_id": e.locationID,
		"lines":       []map[string]any{{"item_id": itemID, "item_unit_id": unitID, "pack_qty": "10"}},
	})
	if status != http.StatusCreated {
		t.Fatalf("create PR expected 201, got %d: %v", status, out)
	}
	pr := out["data"].(map[string]any)
	if submit {
		st, o := grRequest(t, e, http.MethodPost, "/api/v1/purchase-requests/"+pr["id"].(string)+"/submit", nil)
		if st != http.StatusOK {
			t.Fatalf("submit PR expected 200, got %d: %v", st, o)
		}
		pr["status"] = "submitted"
	}
	return pr
}

// pengadaanSeedPO creates one draft PO for the supplier.
func pengadaanSeedPO(t *testing.T, e *grEnv, label, supplierID string) map[string]any {
	t.Helper()
	itemID, unitID := grItem(t, e, "PO-"+label, nil)
	body := poBody(supplierID, e.locationID, []map[string]any{poLineIn(itemID, unitID, nil)}, nil)
	return poCreateAndAssert(t, e, e.merchantID, e.token, body, http.StatusCreated)
}

// pengadaanList fetches the merchant list endpoint with the given query.
func pengadaanList(t *testing.T, e *grEnv, endpoint, query string) (int, map[string]any) {
	t.Helper()
	return grRequest(t, e, http.MethodGet, "/api/v1/merchants/"+e.merchantID+"/"+endpoint+query, nil)
}

// pengadaanRowKeys returns the key set of the first data row.
func pengadaanRowKeys(t *testing.T, out map[string]any) map[string]bool {
	t.Helper()
	rows, _ := out["data"].([]any)
	if len(rows) == 0 {
		t.Fatalf("no rows in %v", out)
	}
	keys := map[string]bool{}
	for k := range rows[0].(map[string]any) {
		keys[k] = true
	}
	return keys
}

// TestPengadaanListPR — the paged PR list honours status and q filters.
func TestPengadaanListPR(t *testing.T) {
	e := grSetup(t, "pgpr", "081234640001")
	itemID, unitID := grItem(t, e, "PG-PR-1", nil)
	draft := pengadaanSeedPR(t, e, "d", itemID, unitID, false)
	submitted := pengadaanSeedPR(t, e, "s", itemID, unitID, true)

	// status filter: only the draft row survives.
	status, out := pengadaanList(t, e, "purchase-requests", "?limit=20&offset=0&status=draft")
	if status != http.StatusOK {
		t.Fatalf("paged list PR expected 200, got %d: %v", status, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("status=draft rows = %d, want 1: %v", len(rows), out)
	}
	if rows[0].(map[string]any)["id"] != draft["id"] {
		t.Fatalf("status=draft returned %v, want %s", rows[0], draft["id"])
	}
	meta := out["meta"].(map[string]any)
	if meta["total"].(float64) != 1 {
		t.Fatalf("meta.total = %v, want 1", meta["total"])
	}

	// q filter on the document number matches the submitted PR.
	status, out = pengadaanList(t, e, "purchase-requests", "?limit=20&offset=0&q="+submitted["pr_no"].(string))
	if status != http.StatusOK {
		t.Fatalf("q list PR expected 200, got %d: %v", status, out)
	}
	rows, _ = out["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != submitted["id"] {
		t.Fatalf("q=%s rows = %v", submitted["pr_no"], rows)
	}
}

// TestPengadaanListPO — the paged PO list honours the supplier_id filter.
func TestPengadaanListPO(t *testing.T) {
	e := grSetup(t, "pgpo", "081234640002")
	supA := grCreateSupplier(t, e, "PG-A")
	supB := grCreateSupplier(t, e, "PG-B")
	poA := pengadaanSeedPO(t, e, "a", supA)
	pengadaanSeedPO(t, e, "b", supB)

	status, out := pengadaanList(t, e, "purchase-orders", "?limit=20&offset=0&supplier_id="+supA)
	if status != http.StatusOK {
		t.Fatalf("paged list PO expected 200, got %d: %v", status, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != poA["id"] {
		t.Fatalf("supplier_id=%s rows = %v", supA, rows)
	}
	if out["meta"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("meta.total = %v, want 1", out["meta"])
	}
}

// TestPengadaanListPaginationMeta — meta.total counts the FILTERED rows and
// limit=500 falls back to the default 20 (fallback, not clamp).
func TestPengadaanListPaginationMeta(t *testing.T) {
	e := grSetup(t, "pgmeta", "081234640003")
	itemID, unitID := grItem(t, e, "PG-M-1", nil)
	pengadaanSeedPR(t, e, "d", itemID, unitID, false)
	pengadaanSeedPR(t, e, "s", itemID, unitID, true)

	status, out := pengadaanList(t, e, "purchase-requests", "?limit=500&offset=0&status=draft")
	if status != http.StatusOK {
		t.Fatalf("paged list expected 200, got %d: %v", status, out)
	}
	meta := out["meta"].(map[string]any)
	if meta["limit"].(float64) != 20 {
		t.Fatalf("meta.limit = %v, want 20 (fallback)", meta["limit"])
	}
	if meta["offset"].(float64) != 0 {
		t.Fatalf("meta.offset = %v, want 0", meta["offset"])
	}
	if meta["total"].(float64) != 1 {
		t.Fatalf("meta.total = %v, want 1 (filtered)", meta["total"])
	}

	// Without a status filter both rows count.
	status, out = pengadaanList(t, e, "purchase-requests", "?limit=1&offset=0")
	if status != http.StatusOK {
		t.Fatalf("paged list expected 200, got %d: %v", status, out)
	}
	meta = out["meta"].(map[string]any)
	if meta["limit"].(float64) != 1 || meta["total"].(float64) != 2 {
		t.Fatalf("meta = %v, want limit 1 total 2", meta)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("limit=1 rows = %d, want 1", len(rows))
	}
}

// TestPengadaanListLegacyShape — without limit/offset every endpoint keeps
// its legacy shape ({"data":[…],"meta":{}} with an EMPTY meta) and the legacy
// row keys remain a subset of the paged row keys. One subtest per endpoint;
// Tasks 2–3 append their endpoints here.
func TestPengadaanListLegacyShape(t *testing.T) {
	e := grSetup(t, "pglegacy", "081234640004")
	itemID, unitID := grItem(t, e, "PG-L-1", nil)
	pengadaanSeedPR(t, e, "d", itemID, unitID, false)
	sup := grCreateSupplier(t, e, "PG-L")
	pengadaanSeedPO(t, e, "d", sup)

	assertLegacy := func(t *testing.T, endpoint string) {
		t.Helper()
		status, legacy := pengadaanList(t, e, endpoint, "")
		if status != http.StatusOK {
			t.Fatalf("legacy %s expected 200, got %d: %v", endpoint, status, legacy)
		}
		meta, ok := legacy["meta"].(map[string]any)
		if !ok || len(meta) != 0 {
			t.Fatalf("legacy %s meta = %v, want empty {}", endpoint, legacy["meta"])
		}
		if _, ok := legacy["data"].([]any); !ok {
			t.Fatalf("legacy %s data missing: %v", endpoint, legacy)
		}
		legacyKeys := pengadaanRowKeys(t, legacy)
		status, paged := pengadaanList(t, e, endpoint, "?limit=20&offset=0")
		if status != http.StatusOK {
			t.Fatalf("paged %s expected 200, got %d: %v", endpoint, status, paged)
		}
		pagedKeys := pengadaanRowKeys(t, paged)
		for k := range legacyKeys {
			if !pagedKeys[k] {
				t.Fatalf("paged %s row missing legacy key %q (legacy=%v paged=%v)",
					endpoint, k, legacyKeys, pagedKeys)
			}
		}
	}

	t.Run("purchase-requests", func(t *testing.T) {
		assertLegacy(t, "purchase-requests")
	})
	t.Run("purchase-orders", func(t *testing.T) {
		assertLegacy(t, "purchase-orders")
	})
}
