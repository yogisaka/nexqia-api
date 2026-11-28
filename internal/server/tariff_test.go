//go:build integration

package server_test

import (
	"fmt"
	"net/http"
	"testing"
)

// TestListServiceItemsPaged and TestListPriceListItemsTotal cover Task 2 of
// plan 2026-11-27-tariff-redesign-api (spec §4.1): optional q/item_type/is_active
// filters on GET /merchants/:id/service-items with meta.total, and meta.total on
// the price grid endpoint with the same filters.

// tfCreateItem creates a service item and returns its id (raw sqlc JSON: data.ID).
func tfCreateItem(t *testing.T, env *qeEnv, code, itemType string) string {
	t.Helper()
	status, out := qeRequest(t, env, http.MethodPost, "/api/v1/service-items", map[string]any{
		"merchant_id": env.merchantID, "code": code, "name": code + " name", "item_type": itemType,
	})
	return plDataID(t, status, out, http.StatusCreated)
}

// tfDeactivateItem marks an item inactive via PATCH /service-items/:id.
func tfDeactivateItem(t *testing.T, env *qeEnv, itemID string) {
	t.Helper()
	status, out := qeRequest(t, env, http.MethodPatch, "/api/v1/service-items/"+itemID, map[string]any{
		"name": "whatever", "item_type": "consultation", "is_active": false,
	})
	if status != http.StatusOK {
		t.Fatalf("patch status = %d, want 200: %v", status, out)
	}
}

// tfListItems GETs the merchant service-items list with the given query string.
func tfListItems(t *testing.T, env *qeEnv, query string) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, env, http.MethodGet, "/api/v1/merchants/"+env.merchantID+"/service-items"+query, nil)
}

// tfMetaTotal extracts meta.total from a list response.
func tfMetaTotal(t *testing.T, status int, out map[string]any, wantStatus int) int {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d, want %d: %v", status, wantStatus, out)
	}
	meta, _ := out["meta"].(map[string]any)
	if meta == nil {
		t.Fatalf("missing meta: %v", out)
	}
	total, _ := meta["total"].(float64)
	return int(total)
}

func TestListServiceItemsPaged(t *testing.T) {
	env := qeNewEnv(t, "paged")
	kons1 := tfCreateItem(t, env, "KONS-01", "consultation")
	tfCreateItem(t, env, "KONS-02", "consultation")
	tfCreateItem(t, env, "LAB-01", "procedure")
	inactive := tfCreateItem(t, env, "KONS-03", "consultation")
	tfDeactivateItem(t, env, inactive)
	_ = kons1

	// No filters: all 4 items (incl. inactive), limit/offset honored.
	status, out := tfListItems(t, env, "")
	if total := tfMetaTotal(t, status, out, http.StatusOK); total != 4 {
		t.Fatalf("unfiltered total = %d, want 4: %v", total, out)
	}

	// q=KONS: 3 items (2 active + 1 inactive) < unfiltered 4.
	status, out = tfListItems(t, env, "?q=KONS")
	if total := tfMetaTotal(t, status, out, http.StatusOK); total != 3 || total >= 4 {
		t.Fatalf("q=KONS total = %d, want 3: %v", total, out)
	}

	// is_active=false: only the deactivated item.
	status, out = tfListItems(t, env, "?is_active=false")
	if total := tfMetaTotal(t, status, out, http.StatusOK); total != 1 {
		t.Fatalf("is_active=false total = %d, want 1: %v", total, out)
	}
	data, _ := out["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("is_active=false rows = %d, want 1: %v", len(data), out)
	}
	if row, _ := data[0].(map[string]any); row["ID"] != inactive && row["id"] != inactive {
		t.Fatalf("is_active=false returned %v, want %s", row, inactive)
	}

	// meta.total = whole result set; a small page returns fewer rows.
	status, out = tfListItems(t, env, "?limit=2&offset=0")
	if total := tfMetaTotal(t, status, out, http.StatusOK); total != 4 {
		t.Fatalf("limit=2 total = %d, want 4: %v", total, out)
	}
	data, _ = out["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("limit=2 rows = %d, want 2: %v", len(data), out)
	}

	// invalid is_active → 400 with the contract message.
	status, out = tfListItems(t, env, "?is_active=bukan")
	if status != http.StatusBadRequest || plErrorMsg(out) != "is_active harus true atau false" {
		t.Fatalf("is_active=bukan status = %d, out = %v", status, out)
	}
	// ParseBool-style variants must also be rejected.
	status, out = tfListItems(t, env, "?is_active=1")
	if status != http.StatusBadRequest || plErrorMsg(out) != "is_active harus true atau false" {
		t.Fatalf("is_active=1 status = %d, out = %v", status, out)
	}
}

func TestListPriceListItemsTotal(t *testing.T) {
	env := plNewEnv(t, "total")
	tfCreateItem(t, env, "KONS-A", "consultation")
	tfCreateItem(t, env, "KONS-B", "consultation")
	tfCreateItem(t, env, "LAB-A", "procedure")
	listID := plCreateList(t, env, "TL", "", "", "")

	// item_type filter: total matches the number of KONSUL items (grid lists
	// only active items; all fixtures are active).
	status, out := qeRequest(t, env, http.MethodGet,
		fmt.Sprintf("/api/v1/price-lists/%s/items?item_type=consultation", listID), nil)
	total := tfMetaTotal(t, status, out, http.StatusOK)
	data, _ := out["data"].([]any)
	if total != 2 {
		t.Fatalf("item_type=consultation total = %d, want 2: %v", total, out)
	}
	if len(data) > total {
		t.Fatalf("page rows %d exceed total %d", len(data), total)
	}

	// q filter: total stays consistent with the same filter used by the query.
	status, out = qeRequest(t, env, http.MethodGet,
		fmt.Sprintf("/api/v1/price-lists/%s/items?q=KONS", listID), nil)
	total = tfMetaTotal(t, status, out, http.StatusOK)
	if total != 2 {
		t.Fatalf("q=KONS total = %d, want 2: %v", total, out)
	}

	// Unfiltered: 3 active items.
	status, out = qeRequest(t, env, http.MethodGet,
		fmt.Sprintf("/api/v1/price-lists/%s/items", listID), nil)
	if total := tfMetaTotal(t, status, out, http.StatusOK); total != 3 {
		t.Fatalf("unfiltered total = %d, want 3: %v", total, out)
	}
}

// TestServiceItemsGridSourceFilter covers plan 2026-11-28-tariff-redesign-
// review-fixes T3 (spec §4.1): optional source=priced|missing filter on the
// price grid with meta.total parity, the additive effective_from field
// (ISO date of the newest live version, null when never priced), and the
// exact 400 message for an invalid value.
func TestServiceItemsGridSourceFilter(t *testing.T) {
	env := plNewEnv(t, "src")
	pricedID := tfCreateItem(t, env, "SRC-A", "consultation")  // will be priced
	missingID := tfCreateItem(t, env, "SRC-B", "consultation") // never priced
	listID := plCreateList(t, env, "SRC", "", "", "")
	comp := plCreateComponent(t, env, "SRC-COMP")
	today := plToday(env, 0)
	if status, out := plSetPrice(t, env, listID, pricedID, today, map[string]string{comp: "10000.00"}); status != http.StatusOK {
		t.Fatalf("set price status = %d, want 200: %v", status, out)
	}

	grid := func(query string) (int, map[string]any) {
		return qeRequest(t, env, http.MethodGet, fmt.Sprintf("/api/v1/price-lists/%s/items%s", listID, query), nil)
	}
	gridRows := func(out map[string]any) []map[string]any {
		raw, _ := out["data"].([]any)
		rows := make([]map[string]any, 0, len(raw))
		for _, r := range raw {
			row, _ := r.(map[string]any)
			rows = append(rows, row)
		}
		return rows
	}
	wantEF := func(row map[string]any, want any, label string) {
		t.Helper()
		if ef, ok := row["effective_from"]; !ok || ef != want {
			t.Fatalf("%s effective_from = %v (present=%v), want %v", label, ef, ok, want)
		}
	}

	// source=missing → only the unpriced item; total = rows = 1; effective_from null.
	status, out := grid("?source=missing")
	total := tfMetaTotal(t, status, out, http.StatusOK)
	rows := gridRows(out)
	if total != 1 || len(rows) != 1 {
		t.Fatalf("source=missing total=%d rows=%d, want 1: %v", total, len(rows), out)
	}
	if rows[0]["item_id"] != missingID {
		t.Fatalf("source=missing returned %v, want item %s", rows[0]["item_id"], missingID)
	}
	wantEF(rows[0], nil, "missing")

	// source=priced → the complement (parity: 1 + 1 = unfiltered 2); effective_from = set date.
	status, out = grid("?source=priced")
	total = tfMetaTotal(t, status, out, http.StatusOK)
	rows = gridRows(out)
	if total != 1 || len(rows) != 1 {
		t.Fatalf("source=priced total=%d rows=%d, want 1: %v", total, len(rows), out)
	}
	if rows[0]["item_id"] != pricedID {
		t.Fatalf("source=priced returned %v, want item %s", rows[0]["item_id"], pricedID)
	}
	wantEF(rows[0], today, "priced")

	// Parity: missing + priced totals cover the unfiltered set exactly, and
	// source=all equals the default (no param).
	status, out = grid("")
	allTotal := tfMetaTotal(t, status, out, http.StatusOK)
	status, out = grid("?source=all")
	if got := tfMetaTotal(t, status, out, http.StatusOK); got != allTotal {
		t.Fatalf("source=all total = %d, want %d (parity with unfiltered)", got, allTotal)
	}
	if allTotal != 2 { // priced(1) + missing(1)
		t.Fatalf("unfiltered total = %d, want 2", allTotal)
	}

	// Invalid source → 400 with the exact contract message.
	status, out = grid("?source=ngaco")
	if status != http.StatusBadRequest || plErrorMsg(out) != "source harus all, priced, atau missing" {
		t.Fatalf("source=ngaco status = %d, out = %v", status, out)
	}
}
