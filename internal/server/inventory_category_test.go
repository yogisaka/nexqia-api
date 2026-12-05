//go:build integration

package server_test

// Guards for the inventory category tree and the inline manufacturer create
// (plan 2026-12-05-barang-obat-fondasi-a-api-fondasi Task 6, spec fondasi
// barang §5.2/§5.7): cross-company parent, cycle prevention, delete-in-use,
// optimistic locking and item_count_total rollup.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// catCreate posts a category and returns (status, body, id).
func catCreate(t *testing.T, router *gin.Engine, token, companyID, merchantID string, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/categories", token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	id := ""
	if data, ok := out["data"].(map[string]any); ok {
		id, _ = data["id"].(string)
	}
	return rec.Code, out, id
}

// catPatch PATCHes one category and returns (status, body).
func catPatch(t *testing.T, router *gin.Engine, token, companyID, merchantID, id string, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := accountRequest(router, http.MethodPatch, "/api/v1/inventory/categories/"+id, token, companyID, merchantID, raw)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// catList fetches the category list.
func catList(t *testing.T, router *gin.Engine, token, companyID, merchantID string) (int, []any) {
	t.Helper()
	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/categories", token, companyID, merchantID, nil)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	rows, _ := out["data"].([]any)
	return rec.Code, rows
}

// TestInventoryCategory_Guards — parent rules, cycle prevention, delete
// guards, optimistic locking and the item count rollup.
func TestInventoryCategory_Guards(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "catguard", "081234610016")
	otherCompany, otherMerchant, otherToken := invSeed(t, ctx, pool, router, "catguard2", "081234610017")
	tablet := invUnitID(t, ctx, pool, "tablet")

	// (1) Root + child create.
	status, out, rootID := catCreate(t, router, token, companyID, merchantID, map[string]any{"name": "Obat"})
	if status != http.StatusCreated {
		t.Fatalf("create root expected 201, got %d: %v", status, out)
	}
	status, out, childID := catCreate(t, router, token, companyID, merchantID, map[string]any{"name": "Antibiotik", "parent_id": rootID})
	if status != http.StatusCreated {
		t.Fatalf("create child expected 201, got %d: %v", status, out)
	}

	// (2) Child with a parent from another company → 404 (RLS-scoped lookup).
	status, out, _ = catCreate(t, router, token, companyID, merchantID, map[string]any{"name": "Silang", "parent_id": mustOtherCategory(t, router, otherToken, otherCompany, otherMerchant)})
	if status != http.StatusNotFound {
		t.Fatalf("cross-company parent expected 404, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "parent_not_found" {
		t.Fatalf("error = %q, want parent_not_found", msg)
	}

	// (3) parent = itself → 400 category_cycle.
	status, out = catPatch(t, router, token, companyID, merchantID, rootID, map[string]any{"parent_id": rootID, "row_version": 1})
	if status != http.StatusBadRequest {
		t.Fatalf("self parent expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "category_cycle" {
		t.Fatalf("error = %q, want category_cycle", msg)
	}

	// (4) parent = own descendant → 400 category_cycle.
	status, out = catPatch(t, router, token, companyID, merchantID, rootID, map[string]any{"parent_id": childID, "row_version": 1})
	if status != http.StatusBadRequest {
		t.Fatalf("descendant parent expected 400, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "category_cycle" {
		t.Fatalf("error = %q, want category_cycle", msg)
	}

	// (5) Delete a category that still has an active child → 409.
	rec := accountRequest(router, http.MethodDelete, "/api/v1/inventory/categories/"+rootID, token, companyID, merchantID, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete with child expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	inUse := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &inUse)
	if msg := invErr(inUse); msg != "category_in_use" {
		t.Fatalf("error = %q, want category_in_use", msg)
	}

	// (6) A category with an attached item is also in use → 409.
	status, out, leafID := catCreate(t, router, token, companyID, merchantID, map[string]any{"name": "Daun Pakai"})
	if status != http.StatusCreated {
		t.Fatalf("create leaf expected 201, got %d: %v", status, out)
	}
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-CAT-1", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000021", "category_id": leafID,
	})
	if status != http.StatusCreated {
		t.Fatalf("item create expected 201, got %d: %v", status, out)
	}
	rec = accountRequest(router, http.MethodDelete, "/api/v1/inventory/categories/"+leafID, token, companyID, merchantID, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete with item expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	itemInUse := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &itemInUse)
	if msg := invErr(itemInUse); msg != "category_in_use" {
		t.Fatalf("error = %q, want category_in_use", msg)
	}

	// (7) PATCH with a stale row_version → 409.
	status, out = catPatch(t, router, token, companyID, merchantID, rootID, map[string]any{"name": "Obat Baru", "row_version": 99})
	if status != http.StatusConflict {
		t.Fatalf("stale patch expected 409, got %d: %v", status, out)
	}

	// (8) item_count_total of the root = items under its subtree. One item
	// was attached to the leaf (outside the tree); attach one more to the
	// child and expect the root rollup = 1, child direct = 1.
	status, out, _ = invCreateItem(t, router, token, companyID, merchantID, "INV-CAT-2", map[string]any{
		"base_unit_id": tablet, "kfa_code": "930000022", "category_id": childID,
	})
	if status != http.StatusCreated {
		t.Fatalf("item create expected 201, got %d: %v", status, out)
	}
	status, rows := catList(t, router, token, companyID, merchantID)
	if status != http.StatusOK {
		t.Fatalf("list categories expected 200, got %d", status)
	}
	var rootRow map[string]any
	var childRow map[string]any
	for _, r := range rows {
		row := r.(map[string]any)
		switch row["id"] {
		case rootID:
			rootRow = row
		case childID:
			childRow = row
		}
	}
	if rootRow == nil || childRow == nil {
		t.Fatalf("missing category rows in list: %v", rows)
	}
	if rootRow["item_count_direct"] != float64(0) || rootRow["item_count_total"] != float64(1) {
		t.Fatalf("root counts = %v/%v, want 0/1", rootRow["item_count_direct"], rootRow["item_count_total"])
	}
	if childRow["item_count_direct"] != float64(1) || childRow["item_count_total"] != float64(1) {
		t.Fatalf("child counts = %v/%v, want 1/1", childRow["item_count_direct"], childRow["item_count_total"])
	}
}

// mustOtherCategory creates a category inside the second company and returns
// its id (used as a cross-company parent candidate).
func mustOtherCategory(t *testing.T, router *gin.Engine, token, companyID, merchantID string) string {
	t.Helper()
	status, out, id := catCreate(t, router, token, companyID, merchantID, map[string]any{"name": "Kategori Perusahaan Lain"})
	if status != http.StatusCreated || id == "" {
		t.Fatalf("seed other-company category = %d: %v", status, out)
	}
	return id
}

// TestInventoryManufacturer_Inline — inline pabrik create, duplicate name →
// 409, list filter q ILIKE.
func TestInventoryManufacturer_Inline(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "mfr", "081234610018")

	mfrCreate := func(name string) (int, map[string]any, string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"name": name})
		rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID, raw)
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		id := ""
		if data, ok := out["data"].(map[string]any); ok {
			id, _ = data["id"].(string)
		}
		return rec.Code, out, id
	}

	status, out, id := mfrCreate("Pabrik Uji Satu")
	if status != http.StatusCreated || id == "" {
		t.Fatalf("create manufacturer expected 201, got %d: %v", status, out)
	}

	// Same name → 409 manufacturer_exists.
	status, out, _ = mfrCreate("Pabrik Uji Satu")
	if status != http.StatusConflict {
		t.Fatalf("duplicate manufacturer expected 409, got %d: %v", status, out)
	}
	if msg := invErr(out); msg != "manufacturer_exists" {
		t.Fatalf("error = %q, want manufacturer_exists", msg)
	}

	status, out, _ = mfrCreate("Pabrik Lain Dua")
	if status != http.StatusCreated {
		t.Fatalf("second manufacturer expected 201, got %d: %v", status, out)
	}

	// List ?q= filters ILIKE (case-insensitive substring).
	rec := accountRequest(router, http.MethodGet, "/api/v1/inventory/manufacturers?q=lain", token, companyID, merchantID, nil)
	list := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK {
		t.Fatalf("list manufacturers expected 200, got %d: %v", rec.Code, list)
	}
	rows, _ := list["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("q=lain rows = %v, want 1", rows)
	}
	if rows[0].(map[string]any)["name"] != "Pabrik Lain Dua" {
		t.Fatalf("filtered row = %v", rows[0])
	}
}
