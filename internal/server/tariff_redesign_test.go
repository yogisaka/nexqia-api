//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/yogisaka/nexqia-api/internal/auth"
)

// TestTariffSummary, TestTariffComparison and TestPriceHistory cover Task 3 of
// plan 2026-11-27-tariff-redesign-api (spec §4.2/§4.5/§4.6): the tariff setup
// summary, the 2-6 list comparison grid (cells via resolvePrice) and the
// price version history of one item in one list.

func TestTariffSummary(t *testing.T) {
	ctx := context.Background()
	env := plNewEnv(t, "summary")

	// Fresh merchant: no default list → null + zeros.
	status, out := qeRequest(t, env, http.MethodGet, "/api/v1/merchants/"+env.merchantID+"/tariff-summary", nil)
	if status != http.StatusOK {
		t.Fatalf("summary = %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	if data["default_price_list_id"] != nil || data["priced_in_default"] != float64(0) || data["missing_in_default"] != float64(0) {
		t.Fatalf("empty summary = %v, want null default + zeros", data)
	}

	// Fixture: 3 items (1 inactive), 2 components, 1 priced list as default.
	itemA := plCreateItem(t, env, "SUM-A", "consultation")
	plCreateItem(t, env, "SUM-B", "procedure")
	inactive := plCreateItem(t, env, "SUM-C", "consultation")
	tfDeactivateItem(t, env, inactive)
	sarana := plCreateComponent(t, env, "SUM-SAR")
	medis := plCreateComponent(t, env, "SUM-MED")
	listID := plCreateList(t, env, "sum-l", "", "", "")
	if status, out := plSetPrice(t, env, listID, itemA, plToday(env, 0), map[string]string{
		sarana: "60000.00", medis: "40000.00",
	}); status != http.StatusOK {
		t.Fatalf("set price = %d %v", status, out)
	}
	if status, out := qeRequest(t, env, http.MethodPatch, "/api/v1/merchants/"+env.merchantID+"/billing-profile",
		map[string]any{"default_price_list_id": listID}); status != http.StatusOK {
		t.Fatalf("set default list = %d %v", status, out)
	}

	// Second active item priced: priced 2, missing 1 (SUM-B stays unpriced).
	itemD := plCreateItem(t, env, "SUM-D", "procedure")
	if status, out := plSetPrice(t, env, listID, itemD, plToday(env, 0), map[string]string{
		sarana: "70000.00", medis: "30000.00",
	}); status != http.StatusOK {
		t.Fatalf("set price D = %d %v", status, out)
	}
	status, out = qeRequest(t, env, http.MethodGet, "/api/v1/merchants/"+env.merchantID+"/tariff-summary", nil)
	if status != http.StatusOK {
		t.Fatalf("summary two priced = %d: %v", status, out)
	}
	data = out["data"].(map[string]any)
	if data["active_items"] != float64(3) || data["priced_in_default"] != float64(2) || data["missing_in_default"] != float64(1) {
		t.Fatalf("two priced = %v, want active 3 priced 2 missing 1", data)
	}

	// Deactivate one PRICED item (keeps its rate rows): priced turun 1, missing naik 1, tidak negatif.
	tfDeactivateItem(t, env, itemD)
	status, out = qeRequest(t, env, http.MethodGet, "/api/v1/merchants/"+env.merchantID+"/tariff-summary", nil)
	if status != http.StatusOK {
		t.Fatalf("summary after deactivate = %d: %v", status, out)
	}
	data = out["data"].(map[string]any)
	if data["priced_in_default"] != float64(1) || data["missing_in_default"] != float64(1) {
		t.Fatalf("after deactivate priced item = %v, want priced 1 missing 1", data)
	}

	// 403 without core.tariff.manage (pola TestPriceList_RequiresPermission).
	restrictedUserID := "7a7a7a7a-7a7a-7a7a-7a7a-7a7a7a7a7a7a"
	roleID := "7b7b7b7b-7b7b-7b7b-7b7b-7b7b7b7b7b7b"
	if _, err := env.pool.Exec(ctx, "INSERT INTO core.role (id, company_id, name) VALUES ($1, $2, 'No Tariff Sum')", roleID, env.companyID); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	passwordHash, err := testHasher().Hash(ctx, "correct-horse")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if _, err := env.pool.Exec(ctx, "INSERT INTO core.app_user (id, company_id, username, password_hash, is_active) VALUES ($1, $2, 'tr.noperm', $3, true)", restrictedUserID, env.companyID, passwordHash); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := env.pool.Exec(ctx, "INSERT INTO core.user_merchant_role (user_id, merchant_id, role_id) VALUES ($1, $2, $3)", restrictedUserID, env.merchantID, roleID); err != nil {
		t.Fatalf("seed user_merchant_role: %v", err)
	}
	restrictedToken, err := auth.GenerateToken(testJWTSecret, restrictedUserID, env.companyID, env.merchantID, "", "tr-noperm", "tr-noperm-device", time.Hour)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	status, out = qeRequestToken(t, env.router, http.MethodGet, "/api/v1/merchants/"+env.merchantID+"/tariff-summary",
		restrictedToken, env.companyID, env.merchantID, nil)
	if status != http.StatusForbidden {
		t.Fatalf("summary without permission = %d, want 403: %v", status, out)
	}

	// RLS: another merchant (invisible under RLS) → 404.
	other := plNewEnv(t, "summary.other")
	status, out = qeRequest(t, env, http.MethodGet, "/api/v1/merchants/"+other.merchantID+"/tariff-summary", nil)
	if status != http.StatusNotFound {
		t.Fatalf("summary other merchant = %d, want 404: %v", status, out)
	}

	// Numbers from the fixture: 2 active, 2 components, 1 list, 1 priced, 1 missing.
	status, out = qeRequest(t, env, http.MethodGet, "/api/v1/merchants/"+env.merchantID+"/tariff-summary", nil)
	if status != http.StatusOK {
		t.Fatalf("summary = %d: %v", status, out)
	}
	data = out["data"].(map[string]any)
	if data["active_items"] != float64(2) || data["rate_components"] != float64(2) || data["price_lists"] != float64(1) {
		t.Fatalf("counts = %v, want active 2, comps 2, lists 1", data)
	}
	if data["default_price_list_id"] != listID || data["priced_in_default"] != float64(1) || data["missing_in_default"] != float64(1) {
		t.Fatalf("default numbers = %v, want %s priced 1 missing 1", data, listID)
	}
}

func TestTariffComparison(t *testing.T) {
	env := plNewEnv(t, "cmp")
	listA, itemA, _, _ := plSeedPricedBase(t, env, "cmpa") // total 100000.00 manual
	plCreateItem(t, env, "cmpb-item", "consultation")      // unpriced in both
	listD := plCreateList(t, env, "cmpd", listA, "-10.00", "")

	get := func(query string) (int, map[string]any) {
		t.Helper()
		return qeRequest(t, env, http.MethodGet, "/api/v1/merchants/"+env.merchantID+"/tariff-comparison"+query, nil)
	}

	// 1 list → 400.
	status, out := get("?list_ids=" + listA + "&baseline_id=" + listA)
	if status != http.StatusBadRequest || plErrorMsg(out) != "pilih 2 sampai 6 daftar harga" {
		t.Fatalf("1 list = %d %v", status, out)
	}

	// 7 lists → 400 (same UUID repeated is still 7 entries).
	seven := listA
	for i := 0; i < 6; i++ {
		seven += "," + listA
	}
	status, out = get("?list_ids=" + seven + "&baseline_id=" + listA)
	if status != http.StatusBadRequest || plErrorMsg(out) != "pilih 2 sampai 6 daftar harga" {
		t.Fatalf("7 lists = %d %v", status, out)
	}

	// baseline not a member of list_ids → 400.
	status, out = get("?list_ids=" + listA + "," + listD + "&baseline_id=00000000-0000-0000-0000-0000000000ba")
	if status != http.StatusBadRequest || plErrorMsg(out) != "daftar acuan harus salah satu daftar yang dibandingkan" {
		t.Fatalf("foreign baseline = %d %v", status, out)
	}

	// list_ids of another merchant → 404 (RLS hides the list).
	other := plNewEnv(t, "cmp.other")
	otherList := plCreateList(t, other, "cmp-other-l", "", "", "")
	status, out = get("?list_ids=" + listA + "," + otherList + "&baseline_id=" + listA)
	if status != http.StatusNotFound {
		t.Fatalf("other merchant list = %d, want 404: %v", status, out)
	}

	// Cells: itemA manual 100000.00 in listA, derived -10% → 90000.00 in listD;
	// itemB missing in both (source missing, total null). Today = merchant zone.
	status, out = get("?list_ids=" + listA + "," + listD + "&baseline_id=" + listA)
	if status != http.StatusOK {
		t.Fatalf("comparison = %d: %v", status, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2: %v", len(rows), out)
	}
	byItem := map[string][]any{}
	for _, raw := range rows {
		row := raw.(map[string]any)
		byItem[row["service_item_id"].(string)] = row["prices"].([]any)
	}
	pricesA := byItem[itemA]
	if len(pricesA) != 2 {
		t.Fatalf("itemA prices = %v, want 2 columns", pricesA)
	}
	p0 := pricesA[0].(map[string]any)
	p1 := pricesA[1].(map[string]any)
	// listA first (query order): manual 60000+40000 = 100000.00.
	if p0["price_list_id"] != listA || p0["source"] != "manual" || p0["total"] != "100000.00" {
		t.Fatalf("listA cell = %v, want manual 100000.00", p0)
	}
	// listD derived −10%: 54000.00 + 36000.00 = 90000.00.
	if p1["price_list_id"] != listD || p1["source"] != "derived" || p1["total"] != "90000.00" {
		t.Fatalf("listD cell = %v, want derived 90000.00", p1)
	}
	itemB := ""
	for id := range byItem {
		if id != itemA {
			itemB = id
		}
	}
	for _, raw := range byItem[itemB] {
		cell := raw.(map[string]any)
		if cell["source"] != "missing" || cell["total"] != nil {
			t.Fatalf("missing cell = %v, want source missing + null total", cell)
		}
	}
	meta, _ := out["meta"].(map[string]any)
	if meta["total"] != float64(2) {
		t.Fatalf("meta.total = %v, want 2", meta)
	}

	// date absent = date=today (merchant timezone): same numbers.
	today := plToday(env, 0)
	status, out = get("?list_ids=" + listA + "," + listD + "&baseline_id=" + listA + "&date=" + today)
	if status != http.StatusOK {
		t.Fatalf("comparison with date = %d: %v", status, out)
	}
	rowsToday, _ := out["data"].([]any)
	for _, raw := range rowsToday {
		row := raw.(map[string]any)
		want := byItem[row["service_item_id"].(string)]
		for i, pr := range row["prices"].([]any) {
			if pr.(map[string]any)["total"] != want[i].(map[string]any)["total"] {
				t.Fatalf("date mismatch for %s col %d: %v vs %v", row["service_item_id"], i, pr, want[i])
			}
		}
	}
}

func TestPriceHistory(t *testing.T) {
	env := plNewEnv(t, "hist")
	listID, itemID, sarana, medis := plSeedPricedBase(t, env, "hist") // 60000 + 40000 today
	// Second version effective tomorrow closes today's version at today.
	tomorrow := plToday(env, 1)
	if status, out := plSetPrice(t, env, listID, itemID, tomorrow, map[string]string{
		sarana: "65000.00", medis: "45000.00",
	}); status != http.StatusOK {
		t.Fatalf("set v2 = %d %v", status, out)
	}

	getHist := func(env *qeEnv, list, item string) (int, map[string]any) {
		t.Helper()
		return qeRequest(t, env, http.MethodGet, "/api/v1/price-lists/"+list+"/items/"+item+"/history", nil)
	}
	status, out := getHist(env, listID, itemID)
	if status != http.StatusOK {
		t.Fatalf("history = %d: %v", status, out)
	}
	versions, _ := out["data"].([]any)
	if len(versions) != 2 {
		t.Fatalf("versions = %d, want 2: %v", len(versions), out)
	}
	// Ordered effective_from DESC: newest (tomorrow, open) first.
	v0 := versions[0].(map[string]any)
	v1 := versions[1].(map[string]any)
	if v0["effective_from"] != tomorrow || v0["effective_to"] != nil {
		t.Fatalf("newest version = %v, want from %s to null", v0, tomorrow)
	}
	today := plToday(env, 0)
	if v1["effective_from"] != today || v1["effective_to"] != today {
		t.Fatalf("old version = %v, want from %s to %s (closed by v2)", v1, today, today)
	}
	// Components sorted by code: hist-MED before hist-SAR.
	comps := v0["components"].([]any)
	if len(comps) != 2 ||
		comps[0].(map[string]any)["code"] != "hist-MED" || comps[0].(map[string]any)["amount"] != "45000.00" ||
		comps[1].(map[string]any)["code"] != "hist-SAR" || comps[1].(map[string]any)["amount"] != "65000.00" {
		t.Fatalf("v0 components = %v", comps)
	}

	// Only rows of that list: a price in another list does not appear here.
	list2 := plCreateList(t, env, "hist2", "", "", "")
	if status, out := plSetPrice(t, env, list2, itemID, today, map[string]string{
		medis: "1000.00",
	}); status != http.StatusOK {
		t.Fatalf("set list2 price = %d %v", status, out)
	}
	status, out = getHist(env, listID, itemID)
	if status != http.StatusOK {
		t.Fatalf("history after list2 = %d: %v", status, out)
	}
	if got := len(out["data"].([]any)); got != 2 {
		t.Fatalf("listID versions = %d, want 2 (list2 rows excluded)", got)
	}
	status, out = getHist(env, list2, itemID)
	if status != http.StatusOK {
		t.Fatalf("list2 history = %d: %v", status, out)
	}
	versions2, _ := out["data"].([]any)
	if len(versions2) != 1 {
		t.Fatalf("list2 versions = %d, want 1: %v", len(versions2), out)
	}
	comps2 := versions2[0].(map[string]any)["components"].([]any)
	if len(comps2) != 1 || comps2[0].(map[string]any)["amount"] != "1000.00" {
		t.Fatalf("list2 components = %v", comps2)
	}

	// RLS: another merchant's list → 404.
	other := plNewEnv(t, "hist.other")
	status, out = getHist(other, listID, itemID)
	if status != http.StatusNotFound {
		t.Fatalf("history other merchant = %d, want 404: %v", status, out)
	}
}
