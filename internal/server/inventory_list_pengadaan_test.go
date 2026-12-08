//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/yogisaka/nexqia-api/internal/server"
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
	// Task 3: material-requests keeps the legacy shape and stays status-only.
	unit := pengadaanMreqUnit(t, e, "legmr")
	pengadaanSeedMreq(t, e, "legmr", "requested", e.locationID, unit)
	t.Run("material-requests", func(t *testing.T) {
		assertLegacy(t, "material-requests")
	})
}

// assertLegacyPath is assertLegacyPath for company-level endpoints that do
// not live under /merchants/{id} (contract-prices, procurement-central-items).
func assertLegacyPath(t *testing.T, e *grEnv, path string) {
	t.Helper()
	status, legacy := grRequest(t, e, http.MethodGet, path, nil)
	if status != http.StatusOK {
		t.Fatalf("legacy %s expected 200, got %d: %v", path, status, legacy)
	}
	meta, ok := legacy["meta"].(map[string]any)
	if !ok || len(meta) != 0 {
		t.Fatalf("legacy %s meta = %v, want empty {}", path, legacy["meta"])
	}
	if _, ok := legacy["data"].([]any); !ok {
		t.Fatalf("legacy %s data missing: %v", path, legacy)
	}
	legacyKeys := pengadaanRowKeys(t, legacy)
	status, paged := grRequest(t, e, http.MethodGet, path+"?limit=20&offset=0", nil)
	if status != http.StatusOK {
		t.Fatalf("paged %s expected 200, got %d: %v", path, status, paged)
	}
	pagedKeys := pengadaanRowKeys(t, paged)
	for k := range legacyKeys {
		if !pagedKeys[k] {
			t.Fatalf("paged %s row missing legacy key %q (legacy=%v paged=%v)",
				path, k, legacyKeys, pagedKeys)
		}
	}
}

// pengadaanSeedContract creates one contract price via PUT /contract-prices.
// validUntil empty = contract still active; past range = expired.
func pengadaanSeedContract(t *testing.T, e *grEnv, itemID, unitID, supplierID, validFrom, validUntil string) map[string]any {
	t.Helper()
	body := map[string]any{
		"supplier_id": supplierID, "item_id": itemID, "item_unit_id": unitID,
		"kind": "purchase", "pack_price": "15000.00", "valid_from": validFrom,
	}
	if validUntil != "" {
		body["valid_until"] = validUntil
	}
	status, out := grRequest(t, e, http.MethodPut, "/api/v1/contract-prices", body)
	if status != http.StatusCreated {
		t.Fatalf("create contract price expected 201, got %d: %v", status, out)
	}
	return out["data"].(map[string]any)
}

// pengadaanSeedCentral replaces the company central-item list with the ids.
func pengadaanSeedCentral(t *testing.T, e *grEnv, itemIDs []string) {
	t.Helper()
	status, out := grRequest(t, e, http.MethodPut,
		"/api/v1/companies/"+e.companyID+"/procurement-central-items",
		map[string]any{"item_ids": itemIDs})
	if status != http.StatusOK {
		t.Fatalf("put central items expected 200, got %d: %v", status, out)
	}
}

// pengadaanSeedInactiveItem inserts an inactive item straight via SQL
// (kind general — no kfa CHECK) and returns its id.
func pengadaanSeedInactiveItem(t *testing.T, e *grEnv, code string) string {
	t.Helper()
	tablet := invUnitID(t, e.ctx, e.pool, "tablet")
	tx := runtimeTenantTx(t, e.ctx, e.pool, e.companyID, e.merchantID)
	var id string
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO inventory.item
			(company_id, code, name, item_kind, pricing_category, base_unit_id, is_active)
		VALUES ($1, $2, $3, 'general', 'other', $4, false)
		RETURNING id::text`,
		e.companyID, code, code+" name", tablet).Scan(&id); err != nil {
		t.Fatalf("insert inactive item: %v", err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatalf("commit inactive item: %v", err)
	}
	return id
}

// TestPengadaanListContractAndCentral — the paged contract-price and central
// item lists: active=false only returns expired contracts (valid_until <
// today), meta.total counts the filtered rows, and the derived flags/
// enrichment keys (supplier_name, item_code, item_name, active) are present.
func TestPengadaanListContractAndCentral(t *testing.T) {
	e := grSetup(t, "pgcc", "081234640005")
	itemID, unitID := grItem(t, e, "PG-CC-1", nil)
	sup := grCreateSupplier(t, e, "PG-CC")
	// Dates must come from the DB's CURRENT_DATE (query filter timezone),
	// not time.Now() — when local time is ahead of the Postgres session
	// timezone (e.g. WIB vs UTC), "yesterday" local == CURRENT_DATE UTC and
	// the expired contract no longer satisfies valid_until < CURRENT_DATE.
	var dbToday time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT CURRENT_DATE`).Scan(&dbToday); err != nil {
		t.Fatalf("read CURRENT_DATE: %v", err)
	}
	today := dbToday.Format("2006-01-02")
	past := dbToday.AddDate(0, 0, -10).Format("2006-01-02")
	yesterday := dbToday.AddDate(0, 0, -1).Format("2006-01-02")
	activeC := pengadaanSeedContract(t, e, itemID, unitID, sup, today, "")
	expiredC := pengadaanSeedContract(t, e, itemID, unitID, sup, past, yesterday)

	// active=false → only the expired contract survives.
	status, out := grRequest(t, e, http.MethodGet, "/api/v1/contract-prices?limit=20&offset=0&active=false", nil)
	if status != http.StatusOK {
		t.Fatalf("contract list active=false expected 200, got %d: %v", status, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != expiredC["id"] {
		t.Fatalf("active=false rows = %v, want only %s", rows, expiredC["id"])
	}
	if out["meta"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("meta.total = %v, want 1", out["meta"])
	}

	// active=true → only the contract in force today.
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/contract-prices?limit=20&offset=0&active=true", nil)
	if status != http.StatusOK {
		t.Fatalf("contract list active=true expected 200, got %d: %v", status, out)
	}
	rows, _ = out["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != activeC["id"] {
		t.Fatalf("active=true rows = %v, want only %s", rows, activeC["id"])
	}

	// Unfiltered paged form returns both, with the enriched keys.
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/contract-prices?limit=20&offset=0", nil)
	if status != http.StatusOK {
		t.Fatalf("contract paged list expected 200, got %d: %v", status, out)
	}
	rows, _ = out["data"].([]any)
	if len(rows) != 2 || out["meta"].(map[string]any)["total"].(float64) != 2 {
		t.Fatalf("paged contract rows/meta = %v", out)
	}
	row := rows[0].(map[string]any)
	for _, k := range []string{"id", "supplier_id", "item_id", "item_unit_id", "kind",
		"pack_price", "valid_from", "valid_until", "note", "created_at"} {
		if _, ok := row[k]; !ok {
			t.Fatalf("paged contract row missing legacy key %q: %v", k, row)
		}
	}
	for _, k := range []string{"supplier_name", "item_code", "item_name", "active"} {
		if _, ok := row[k]; !ok {
			t.Fatalf("paged contract row missing new key %q: %v", k, row)
		}
	}
	if row["supplier_name"] != "Supplier PG-CC" || row["active"] != true {
		t.Fatalf("row enrichment wrong: %v", row)
	}

	// Central items: seeded list, paged form carries item_code/item_name and
	// active = inventory.item.is_active (an inactive item lists as active=false).
	inactiveID := pengadaanSeedInactiveItem(t, e, "PG-CC-INA")
	pengadaanSeedCentral(t, e, []string{itemID, inactiveID})
	status, out = grRequest(t, e, http.MethodGet,
		"/api/v1/companies/"+e.companyID+"/procurement-central-items?limit=20&offset=0&active=false", nil)
	if status != http.StatusOK {
		t.Fatalf("central list active=false expected 200, got %d: %v", status, out)
	}
	rows, _ = out["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["item_id"] != inactiveID {
		t.Fatalf("central active=false rows = %v, want only item %s", rows, inactiveID)
	}
	if rows[0].(map[string]any)["active"] != false {
		t.Fatalf("central inactive row active flag wrong: %v", rows[0])
	}
	if out["meta"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("central meta.total = %v, want 1", out["meta"])
	}
	status, out = grRequest(t, e, http.MethodGet,
		"/api/v1/companies/"+e.companyID+"/procurement-central-items?limit=20&offset=0&q=PG-CC-1", nil)
	if status != http.StatusOK {
		t.Fatalf("central q list expected 200, got %d: %v", status, out)
	}
	rows, _ = out["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["item_id"] != itemID {
		t.Fatalf("central q=PG-CC-1 rows = %v", rows)
	}
	if rows[0].(map[string]any)["item_code"] != "PG-CC-1" {
		t.Fatalf("central item_code = %v, want PG-CC-1", rows[0].(map[string]any)["item_code"])
	}
}

// Task 2 legacy-shape subtests: without limit/offset /contract-prices and
// /companies/{id}/procurement-central-items keep the {"data":[…],"meta":{}}
// shape and the paged row keys stay a superset of the legacy keys.
func TestPengadaanListLegacyShapeCompanyLevel(t *testing.T) {
	e := grSetup(t, "pgleg2", "081234640006")

	t.Run("contract-prices", func(t *testing.T) {
		itemID, unitID := grItem(t, e, "PG-L-CP", nil)
		sup := grCreateSupplier(t, e, "PG-LCP")
		pengadaanSeedContract(t, e, itemID, unitID, sup, time.Now().Format("2006-01-02"), "")
		assertLegacyPath(t, e, "/api/v1/contract-prices")
	})
	t.Run("procurement-central-items", func(t *testing.T) {
		itemID, _ := grItem(t, e, "PG-L-CI", nil)
		pengadaanSeedCentral(t, e, []string{itemID})
		assertLegacyPath(t, e, "/api/v1/companies/"+e.companyID+"/procurement-central-items")
	})
}

// ─── Task 3: material requests ──────────────────────────────────────────────
// Status enum = CHECK tabel inventory.material_request (migration 000117:65-66):
// requested|preparing|ready|issued|received|cancelled|returned.

// pengadaanMreqUnit inserts the requesting-unit location (target of requests)
// and returns its id.
func pengadaanMreqUnit(t *testing.T, e *grEnv, label string) string {
	t.Helper()
	tx := runtimeTenantTx(t, e.ctx, e.pool, e.companyID, e.merchantID)
	var id string
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO core.location (company_id, merchant_id, parent_id, kind, code, name, functions)
		VALUES ($1,$2,NULL,'room',$3,'Unit Uji',ARRAY['pharmacy']::text[])
		RETURNING id::text`,
		e.companyID, e.merchantID, "LOC-MRU-"+label).Scan(&id); err != nil {
		t.Fatalf("insert unit location: %v", err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatalf("commit unit location: %v", err)
	}
	return id
}

// pengadaanSeedMreq seeds one material request straight via SQL: service_item
// → person → department → admission → procedure_taken → material_request with
// the given status. Actor columns (issued/received/cancelled) are always
// filled so every CHECK variant (000117:77-79) is satisfied for any status.
func pengadaanSeedMreq(t *testing.T, e *grEnv, label, status, originID, targetID string) string {
	t.Helper()
	tx := runtimeTenantTx(t, e.ctx, e.pool, e.companyID, e.merchantID)
	var siID, personID, deptID, admissionID, procID, id string
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO core.service_item (company_id, merchant_id, code, name, item_type)
		VALUES ($1,$2,$3,'Tindakan Uji MR','procedure') RETURNING id::text`,
		e.companyID, e.merchantID, "SI-MR-"+label).Scan(&siID); err != nil {
		t.Fatalf("insert service_item: %v", err)
	}
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO core.person (company_id, full_name, gender, medical_record_no)
		VALUES ($1,'Pasien Uji MR','male',$2) RETURNING id::text`,
		e.companyID, "RM-"+label).Scan(&personID); err != nil {
		t.Fatalf("insert person: %v", err)
	}
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO core.department (company_id, merchant_id, code, name)
		VALUES ($1,$2,$3,'Dept Uji MR') RETURNING id::text`,
		e.companyID, e.merchantID, "DP-"+label).Scan(&deptID); err != nil {
		t.Fatalf("insert department: %v", err)
	}
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO operations.admission (company_id, merchant_id, visit_no, person_id, admission_type, department_id, status)
		VALUES ($1,$2,$3,$4,'inpatient',$5,'admitted') RETURNING id::text`,
		e.companyID, e.merchantID, label, personID, deptID).Scan(&admissionID); err != nil {
		t.Fatalf("insert admission: %v", err)
	}
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO clinical.procedure_taken (company_id, merchant_id, admission_id, service_item_id, requested_by, assigned_to, assigned_at, assigned_by, location_id)
		VALUES ($1,$2,$3,$4,uuid_generate_v7(),uuid_generate_v7(),now(),uuid_generate_v7(),$5)
		RETURNING id::text`,
		e.companyID, e.merchantID, admissionID, siID, e.locationID).Scan(&procID); err != nil {
		t.Fatalf("insert procedure_taken: %v", err)
	}
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO inventory.material_request
			(company_id, merchant_id, procedure_taken_id, admission_id,
			 origin_location_id, target_location_id, status,
			 requested_by, requested_at,
			 issued_by, issued_at, received_by, received_at,
			 cancelled_by, cancelled_at, cancelled_reason)
		VALUES ($1,$2,$3,$4,$5,$6,$7,
			uuid_generate_v7(), now(),
			uuid_generate_v7(), now(), uuid_generate_v7(), now(),
			uuid_generate_v7(), now(), 'alasan uji')
		RETURNING id::text`,
		e.companyID, e.merchantID, procID, admissionID, originID, targetID, status).Scan(&id); err != nil {
		t.Fatalf("insert material_request (%s): %v", status, err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatalf("commit material_request seed: %v", err)
	}
	return id
}

// TestPengadaanListMaterialRequests — the paged material-request list honours
// status/unit_location_id/q, meta.total counts the filtered rows and
// limit=500 falls back to the default 20 (fallback, not clamp).
func TestPengadaanListMaterialRequests(t *testing.T) {
	e := grSetup(t, "pgmr1", "081234640007")
	unit := pengadaanMreqUnit(t, e, "mr1")
	pengadaanSeedMreq(t, e, "mr1a", "requested", e.locationID, unit)
	pengadaanSeedMreq(t, e, "mr1b", "requested", e.locationID, unit)
	cancelled := pengadaanSeedMreq(t, e, "mr1c", "cancelled", e.locationID, unit)

	// Paged envelope, unfiltered: total = 3 seeded rows.
	status, out := pengadaanList(t, e, "material-requests", "?limit=20&offset=0")
	if status != http.StatusOK {
		t.Fatalf("paged list expected 200, got %d: %v", status, out)
	}
	meta := out["meta"].(map[string]any)
	if meta["limit"].(float64) != 20 || meta["offset"].(float64) != 0 || meta["total"].(float64) != 3 {
		t.Fatalf("meta = %v, want limit 20 offset 0 total 3", meta)
	}

	// status filter: only the cancelled row survives (paged-only semantics).
	status, out = pengadaanList(t, e, "material-requests", "?limit=20&offset=0&status=cancelled")
	if status != http.StatusOK {
		t.Fatalf("status list expected 200, got %d: %v", status, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != cancelled {
		t.Fatalf("status=cancelled rows = %v, want only %s", rows, cancelled)
	}
	if out["meta"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("meta.total after status filter = %v, want 1", out["meta"])
	}

	// limit=500 falls back to 20, total stays the filtered set size.
	status, out = pengadaanList(t, e, "material-requests", "?limit=500&offset=0&status=cancelled")
	if status != http.StatusOK {
		t.Fatalf("limit=500 list expected 200, got %d: %v", status, out)
	}
	meta = out["meta"].(map[string]any)
	if meta["limit"].(float64) != 20 || meta["total"].(float64) != 1 {
		t.Fatalf("meta = %v, want limit 20 (fallback) total 1", meta)
	}

	// unit_location_id filter (requesting unit = target location).
	status, out = pengadaanList(t, e, "material-requests", "?limit=20&offset=0&unit_location_id="+unit)
	if status != http.StatusOK {
		t.Fatalf("unit filter expected 200, got %d: %v", status, out)
	}
	if out["meta"].(map[string]any)["total"].(float64) != 3 {
		t.Fatalf("unit filter meta = %v, want total 3", out["meta"])
	}
	foreign := "00000000-0000-0000-0000-0000000000ff"
	status, out = pengadaanList(t, e, "material-requests", "?limit=20&offset=0&unit_location_id="+foreign)
	if status != http.StatusOK {
		t.Fatalf("foreign unit filter expected 200, got %d: %v", status, out)
	}
	if out["meta"].(map[string]any)["total"].(float64) != 0 {
		t.Fatalf("foreign unit meta = %v, want total 0", out["meta"])
	}

	// q filter matches the patient medical record no.
	status, out = pengadaanList(t, e, "material-requests", "?limit=20&offset=0&q=RM-mr1b")
	if status != http.StatusOK {
		t.Fatalf("q list expected 200, got %d: %v", status, out)
	}
	rows, _ = out["data"].([]any)
	if len(rows) != 1 || out["meta"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("q=RM-mr1b rows/meta = %v", out)
	}
}

// TestPengadaanListMaterialRequestCounts — meta.counts carries EVERY status
// CHECK value of inventory.material_request (000117:65-66), matches the
// per-filter-status totals, does NOT follow the active status filter but DOES
// follow q/unit_location_id.
func TestPengadaanListMaterialRequestCounts(t *testing.T) {
	e := grSetup(t, "pgmr2", "081234640008")
	unit := pengadaanMreqUnit(t, e, "mr2")
	pengadaanSeedMreq(t, e, "mr2a", "requested", e.locationID, unit)
	pengadaanSeedMreq(t, e, "mr2b", "ready", e.locationID, unit)
	pengadaanSeedMreq(t, e, "mr2c", "cancelled", e.locationID, unit)

	status, out := pengadaanList(t, e, "material-requests", "?limit=20&offset=0")
	if status != http.StatusOK {
		t.Fatalf("paged list expected 200, got %d: %v", status, out)
	}
	counts, _ := out["meta"].(map[string]any)["counts"].(map[string]any)
	if counts == nil {
		t.Fatalf("meta.counts missing: %v", out["meta"])
	}
	// Expected computed from the CHECK enum: each key present, seeded per
	// status (requested 1, ready 1, cancelled 1; the rest zero).
	want := map[string]float64{
		"requested": 1, "preparing": 0, "ready": 1, "issued": 0,
		"received": 0, "cancelled": 1, "returned": 0,
	}
	if len(counts) != len(want) {
		t.Fatalf("counts keys = %v, want exactly %v", counts, want)
	}
	for k, w := range want {
		if counts[k] != w {
			t.Fatalf("counts.%s = %v, want %v (all: %v)", k, counts[k], w, counts)
		}
	}

	// The active status filter narrows the rows but NOT the counts.
	status, out = pengadaanList(t, e, "material-requests", "?limit=20&offset=0&status=cancelled")
	if status != http.StatusOK {
		t.Fatalf("status-filtered list expected 200, got %d: %v", status, out)
	}
	if out["meta"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("status-filtered total = %v, want 1", out["meta"])
	}
	countsFiltered, _ := out["meta"].(map[string]any)["counts"].(map[string]any)
	for k, w := range want {
		if countsFiltered[k] != w {
			t.Fatalf("filtered counts.%s = %v, want %v (counts must ignore the status chip)", k, countsFiltered[k], w)
		}
	}

	// Counts DO follow unit_location_id: an unknown unit zeroes every status.
	foreign := "00000000-0000-0000-0000-0000000000ff"
	status, out = pengadaanList(t, e, "material-requests", "?limit=20&offset=0&unit_location_id="+foreign)
	if status != http.StatusOK {
		t.Fatalf("foreign unit list expected 200, got %d: %v", status, out)
	}
	countsForeign, _ := out["meta"].(map[string]any)["counts"].(map[string]any)
	if countsForeign["requested"].(float64) != 0 || countsForeign["cancelled"].(float64) != 0 {
		t.Fatalf("foreign unit counts = %v, want all zero", countsForeign)
	}
}

// pengadaanListAs fetches a merchant list endpoint with a custom token.
func pengadaanListAs(t *testing.T, e *grEnv, token, endpoint string) (int, map[string]any) {
	t.Helper()
	var raw []byte
	rec := accountRequest(e.router, http.MethodGet,
		"/api/v1/merchants/"+e.merchantID+"/"+endpoint+"?limit=20&offset=0",
		token, e.companyID, e.merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestPengadaanListPermission — each list endpoint denies a staff account
// that lacks its own permission (poStaffToken fixture, purchase_test.go:67):
// PR needs purchase.request, PO purchase.manage, material-requests stock.view.
// ONE env per subtest: seedMerchantStaff uses fixed role/user UUIDs, so it
// cannot seed two staff accounts in one company (role_pkey collision).
func TestPengadaanListPermission(t *testing.T) {
	t.Run("purchase-requests", func(t *testing.T) {
		e := grSetup(t, "pgpermpr", "081234640009")
		token := poStaffToken(t, e, e.merchantID, "permpr", server.PermStockView)
		if st, out := pengadaanListAs(t, e, token, "purchase-requests"); st != http.StatusForbidden {
			t.Fatalf("PR without purchase.request expected 403, got %d: %v", st, out)
		}
	})
	t.Run("purchase-orders", func(t *testing.T) {
		e := grSetup(t, "pgpermpo", "081234640010")
		sup := grCreateSupplier(t, e, "PG-PERM")
		pengadaanSeedPO(t, e, "perm", sup)
		token := poStaffToken(t, e, e.merchantID, "permpo", server.PermPurchaseRequest)
		if st, out := pengadaanListAs(t, e, token, "purchase-orders"); st != http.StatusForbidden {
			t.Fatalf("PO without purchase.manage expected 403, got %d: %v", st, out)
		}
	})
	t.Run("material-requests", func(t *testing.T) {
		e := grSetup(t, "pgpermmr", "081234640011")
		unit := pengadaanMreqUnit(t, e, "perm")
		pengadaanSeedMreq(t, e, "perm", "requested", e.locationID, unit)
		token := poStaffToken(t, e, e.merchantID, "permmr", server.PermPurchaseRequest)
		if st, out := pengadaanListAs(t, e, token, "material-requests"); st != http.StatusForbidden {
			t.Fatalf("material-request without stock.view expected 403, got %d: %v", st, out)
		}
	})
}
