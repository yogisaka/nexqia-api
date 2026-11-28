//go:build integration

package server_test

import (
	"net/http"
	"testing"
)

// TestDuplicatePriceList_* and TestPreviewAdjustment cover the duplicate and
// adjustment-preview endpoints (plan 2026-11-27-tariff-redesign-api Task 4,
// spec 2026-11-27-tariff-redesign-design §4.3/§4.4).

// dupDuplicate posts the duplicate endpoint and returns (status, body).
func dupDuplicate(t *testing.T, env *qeEnv, listID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, env, http.MethodPost, "/api/v1/price-lists/"+listID+"/duplicate", body)
}

// dupPreview posts the preview-adjustment endpoint.
func dupPreview(t *testing.T, env *qeEnv, listID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, env, http.MethodPost, "/api/v1/price-lists/"+listID+"/preview-adjustment", body)
}

// dupData asserts status==201 and returns data as a map.
func dupData(t *testing.T, status int, out map[string]any) map[string]any {
	t.Helper()
	if status != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	return data
}

// TestDuplicatePriceListManual — a manual duplicate creates a standalone
// list and copies the source's live prices (copied_items = distinct items).
func TestDuplicatePriceListManual(t *testing.T) {
	env := plNewEnv(t, "dupman")
	baseID, itemID, _, _ := plSeedPricedBase(t, env, "dupm")
	// Second priced item in the same list (total 20000.00).
	item2ID := plCreateItem(t, env, "dupm-item2", "consultation")
	comp2ID := plCreateComponent(t, env, "dupm-C2")
	if status, out := plSetPrice(t, env, baseID, item2ID, plToday(env, 0), map[string]string{comp2ID: "20000.00"}); status != http.StatusOK {
		t.Fatalf("set price 2: %d %v", status, out)
	}

	status, out := dupDuplicate(t, env, baseID, map[string]any{
		"code": "dupm-copy", "name": "Salinan Manual", "mode": "manual",
	})
	data := dupData(t, status, out)
	list, _ := data["price_list"].(map[string]any)
	if list == nil {
		t.Fatalf("missing price_list: %v", out)
	}
	if list["kind"] != "standalone" || list["base_price_list_id"] != nil {
		t.Fatalf("kind/base = %v/%v, want standalone/null", list["kind"], list["base_price_list_id"])
	}
	// 2 distinct priced items were copied.
	if data["copied_items"].(float64) != 2 {
		t.Fatalf("copied_items = %v, want 2", data["copied_items"])
	}
	newID, _ := list["id"].(string)
	// Copied values: 100000.00 and 20000.00 resolve as manual in the copy.
	res := plResolveData(t, env, newID, itemID, plToday(env, 0))
	if res["source"] != "manual" || res["total"] != "100000.00" {
		t.Fatalf("copy resolve item1 = %v, want manual 100000.00", res)
	}
	res = plResolveData(t, env, newID, item2ID, plToday(env, 0))
	if res["source"] != "manual" || res["total"] != "20000.00" {
		t.Fatalf("copy resolve item2 = %v, want manual 20000.00", res)
	}
}

// TestDuplicatePriceListDerived — a derived duplicate creates a derived list
// pointing at the source with the given percent, without copying rows.
func TestDuplicatePriceListDerived(t *testing.T) {
	env := plNewEnv(t, "dupder")
	baseID, itemID, _, _ := plSeedPricedBase(t, env, "dupd")

	status, out := dupDuplicate(t, env, baseID, map[string]any{
		"code": "dupd-copy", "name": "Salinan Turunan", "mode": "derived",
		"adjustment_percent": "-10.00", "rounding_unit": "500.00",
	})
	data := dupData(t, status, out)
	list, _ := data["price_list"].(map[string]any)
	if list == nil {
		t.Fatalf("missing price_list: %v", out)
	}
	if list["kind"] != "derived" {
		t.Fatalf("kind = %v, want derived", list["kind"])
	}
	if list["base_price_list_id"] != baseID {
		t.Fatalf("base = %v, want %s", list["base_price_list_id"], baseID)
	}
	if list["adjustment_percent"] != "-10.00" {
		t.Fatalf("adjustment = %v, want -10.00", list["adjustment_percent"])
	}
	newID, _ := list["id"].(string)
	// 100000 * 0.90 = 90000.00 — derived, so no rows were copied.
	res := plResolveData(t, env, newID, itemID, plToday(env, 0))
	if res["source"] != "derived" || res["total"] != "90000.00" {
		t.Fatalf("resolve = %v, want derived 90000.00", res)
	}
}

// TestDuplicatePriceListConflicts — duplicate code, invalid mode, derived
// without a percent and derived-from-derived all fail with the exact
// contract messages.
func TestDuplicatePriceListConflicts(t *testing.T) {
	env := plNewEnv(t, "dupconf")
	baseID, _, _, _ := plSeedPricedBase(t, env, "dupc")
	derivedID := plCreateList(t, env, "dupc-vip", baseID, "10.00", "")

	// Duplicate code → 409 with the exact contract message.
	status, out := dupDuplicate(t, env, baseID, map[string]any{
		"code": "dupc", "name": "x", "mode": "manual",
	})
	if status != http.StatusConflict || plErrorMsg(out) != "kode daftar sudah dipakai" {
		t.Fatalf("code dup = %d %v, want 409 kode daftar sudah dipakai", status, out)
	}
	// Invalid mode → 400.
	status, out = dupDuplicate(t, env, baseID, map[string]any{
		"code": "dupc-x", "name": "x", "mode": "salin",
	})
	if status != http.StatusBadRequest || plErrorMsg(out) != "mode harus manual atau derived" {
		t.Fatalf("mode = %d %v, want 400 mode harus manual atau derived", status, out)
	}
	// Derived without a percent → 400.
	status, out = dupDuplicate(t, env, baseID, map[string]any{
		"code": "dupc-y", "name": "x", "mode": "derived",
	})
	if status != http.StatusBadRequest || plErrorMsg(out) != "persen penyesuaian wajib untuk daftar turunan" {
		t.Fatalf("no percent = %d %v, want 400 persen penyesuaian wajib untuk daftar turunan", status, out)
	}
	// Derived source with mode derived → 400 (one level only).
	status, out = dupDuplicate(t, env, derivedID, map[string]any{
		"code": "dupc-z", "name": "x", "mode": "derived", "adjustment_percent": "5.00",
	})
	if status != http.StatusBadRequest || plErrorMsg(out) != "daftar turunan tidak bisa punya turunan lagi (satu tingkat)" {
		t.Fatalf("derived-of-derived = %d %v, want 400 satu tingkat", status, out)
	}
}

// TestPreviewAdjustment — preview is 409 for non-derived lists; for a derived
// list the samples carry the exact fixture numbers and manual items are
// excluded from the count.
func TestPreviewAdjustment(t *testing.T) {
	env := plNewEnv(t, "preview")
	baseID, _, _, _ := plSeedPricedBase(t, env, "pvw")
	derivedID := plCreateList(t, env, "pvw-vip", baseID, "30.00", "")
	// A manual price inside the derived list: not affected by the percent.
	manualItem := plCreateItem(t, env, "pvw-manual", "consultation")
	manualComp := plCreateComponent(t, env, "pvw-MC")
	if status, out := plSetPrice(t, env, derivedID, manualItem, plToday(env, 0), map[string]string{manualComp: "15000.00"}); status != http.StatusOK {
		t.Fatalf("set manual price: %d %v", status, out)
	}

	// Non-derived source → 409 with the exact message.
	status, out := dupPreview(t, env, baseID, map[string]any{"adjustment_percent": "-12.00"})
	if status != http.StatusConflict || plErrorMsg(out) != "pratinjau hanya untuk daftar turunan" {
		t.Fatalf("non-derived = %d %v, want 409 pratinjau hanya untuk daftar turunan", status, out)
	}

	// Derived fixture: current = 100000 * 1.30 = 130000.00;
	// new = 100000 * 0.88 = 88000.00; delta = 88000 - 130000 = -42000.00.
	// The manual item is excluded → affected = 1.
	status, out = dupPreview(t, env, derivedID, map[string]any{"adjustment_percent": "-12.00"})
	if status != http.StatusOK {
		t.Fatalf("preview status = %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	if data["affected"].(float64) != 1 {
		t.Fatalf("affected = %v, want 1", data["affected"])
	}
	samples, _ := data["samples"].([]any)
	if len(samples) != 1 {
		t.Fatalf("samples = %v, want 1 entry", data["samples"])
	}
	s := samples[0].(map[string]any)
	if s["code"] != "pvw-item" {
		t.Fatalf("sample code = %v, want pvw-item", s["code"])
	}
	if s["current_total"] != "130000.00" || s["new_total"] != "88000.00" || s["delta"] != "-42000.00" {
		t.Fatalf("sample numbers = %v, want 130000.00/88000.00/-42000.00", s)
	}
	if _, ok := s["service_item_id"].(string); !ok {
		t.Fatalf("missing service_item_id: %v", s)
	}
}
