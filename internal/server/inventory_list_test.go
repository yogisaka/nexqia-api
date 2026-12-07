//go:build integration

package server_test

// Inventory list endpoints, stock on hand group (plan
// 2026-12-05-gudang-p1a-api-list-stok Task 1, spec r4 §4.1/§5.1): the
// envelope mode (?limit=&offset=) with chip/drug-class/flag filters and
// meta.counts, plus the legacy shape kept byte-compatible (additive-only
// rollout). Container/tenant seeding mirrors inventory_gate_test.go
// (newTestPostgresPool + seedAccountOwner + direct-SQL seeds; the pool role
// owns the tables so raw inserts bypass RLS like setupPinLockTestUser).

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// ilstEnv is one tenant + router with the gudang seeds the stock list tests
// share: two warehouse locations, a flagged drug item (OOT + high-alert +
// LASA + NIE + tracking, avg_cost 1000), a plain drug item, three lots /
// balances and min/max levels (one below-min, one out-of-stock).
type ilstEnv struct {
	pool       *pgxpool.Pool
	router     *gin.Engine
	companyID  string
	merchantID string
	userID     string
	token      string
	warehouse  string // location id of "Gudang Uji" (item 1 balances)
	otherLoc   string // location id of "Gudang Cabang Uji" (item 2 balance)
}

// ilstPath is the stock on hand endpoint for the env merchant.
func ilstPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/stock"
}

// ilstGet performs an authenticated tenant GET on the stock endpoint with
// the given query string; returns status + decoded body.
func ilstGet(t *testing.T, e *ilstEnv, query string) (int, map[string]any) {
	t.Helper()
	return ilstGetPath(t, e, ilstPath(e), query)
}

// ilstGetPath is ilstGet for an explicit endpoint path.
func ilstGetPath(t *testing.T, e *ilstEnv, path, query string) (int, map[string]any) {
	t.Helper()
	rec := accountRequest(e.router, http.MethodGet, path+query, e.token, e.companyID, e.merchantID, nil)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// ilstSeedItem inserts one drug item; flagged adds is_oot/is_high_alert/
// is_lasa (+ note, per chk_item_lasa), NIE and tracking flags.
func ilstSeedItem(t *testing.T, ctx context.Context, e *ilstEnv, code, name string, flagged bool) string {
	t.Helper()
	var unitID string
	if err := e.pool.QueryRow(ctx,
		"SELECT id::text FROM inventory.unit WHERE code = 'tablet'").Scan(&unitID); err != nil {
		t.Fatalf("lookup tablet unit: %v", err)
	}
	var id string
	var err error
	if flagged {
		err = e.pool.QueryRow(ctx, `
			INSERT INTO inventory.item
				(company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code,
				 drug_class, is_oot, is_high_alert, is_lasa, lasa_note, nie, track_serial, track_expiry)
			VALUES ($1,$2,$3,'drug','generic',$4,'93100090','keras',true,true,true,'Uji LASA','NIE-IL1',true,true)
			RETURNING id::text`,
			e.companyID, code, name, unitID).Scan(&id)
	} else {
		err = e.pool.QueryRow(ctx, `
			INSERT INTO inventory.item
				(company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class)
			VALUES ($1,$2,$3,'drug','generic',$4,'93100091','bebas')
			RETURNING id::text`,
			e.companyID, code, name, unitID).Scan(&id)
	}
	if err != nil {
		t.Fatalf("insert item %s: %v", code, err)
	}
	return id
}

// ilstSeedLot inserts a lot with the given expiry date and returns its id.
func ilstSeedLot(t *testing.T, ctx context.Context, e *ilstEnv, itemID, batch, expiry string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.lot (company_id, item_id, batch_no, expiry_date)
		VALUES ($1,$2,$3,$4) RETURNING id::text`,
		e.companyID, itemID, batch, expiry).Scan(&id); err != nil {
		t.Fatalf("insert lot %s: %v", batch, err)
	}
	return id
}

// ilstSeedBalance plants one balance row (quantity in milli, numeric text).
func ilstSeedBalance(t *testing.T, ctx context.Context, e *ilstEnv, locationID, itemID, lotID, source, status, qty string) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.stock_balance
			(company_id, merchant_id, location_id, item_id, lot_id, source, status, quantity)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		e.companyID, e.merchantID, locationID, itemID, lotID, source, status, qty); err != nil {
		t.Fatalf("insert stock_balance %s/%s: %v", lotID, status, err)
	}
}

// ilstSetup builds the shared seed world (committed before assertions).
func ilstSetup(t *testing.T, label, phone string) *ilstEnv {
	t.Helper()
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := server.NewRouter(pool, newTestRedisClient(t, ctx), testConfig())
	companyID, merchantID, userID, token, _ := seedAccountOwner(t, ctx, pool, router, "il."+label, phone)
	e := &ilstEnv{pool: pool, router: router, companyID: companyID, merchantID: merchantID, userID: userID, token: token}

	if err := pool.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','GUD-IL','Gudang Uji', ARRAY['warehouse']::text[]) RETURNING id::text`,
		companyID, merchantID).Scan(&e.warehouse); err != nil {
		t.Fatalf("insert warehouse: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','GUD-IL2','Gudang Cabang Uji', ARRAY['warehouse']::text[]) RETURNING id::text`,
		companyID, merchantID).Scan(&e.otherLoc); err != nil {
		t.Fatalf("insert second warehouse: %v", err)
	}
	item1 := ilstSeedItem(t, ctx, e, "ITM-IL-FLAG", "Obat Uji Berflag", true)
	item2 := ilstSeedItem(t, ctx, e, "ITM-IL-PLAIN", "Obat Uji Polos", false)
	// avg_cost = 1000/unit → value 10.000 × 1000 = 10000.00 (item 1 only).
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.item_cost (company_id, merchant_id, item_id, avg_cost)
		VALUES ($1,$2,$3,1000)`, companyID, merchantID, item1); err != nil {
		t.Fatalf("insert item_cost: %v", err)
	}
	// Balances: item 1 (flagged) two lots at the main warehouse (10 + 5);
	// item 2 one lot at the second warehouse, below its min (5 < 100).
	lotA := ilstSeedLot(t, ctx, e, item1, "IL-A", time.Now().UTC().AddDate(0, 0, 10).Format("2006-01-02"))
	lotB := ilstSeedLot(t, ctx, e, item1, "IL-B", time.Now().UTC().AddDate(0, 0, 400).Format("2006-01-02"))
	lotC := ilstSeedLot(t, ctx, e, item2, "IL-C", time.Now().UTC().AddDate(0, 0, 10).Format("2006-01-02"))
	ilstSeedBalance(t, ctx, e, e.warehouse, item1, lotA, "purchase", "available", "10.000")
	ilstSeedBalance(t, ctx, e, e.warehouse, item1, lotB, "purchase", "available", "5.000")
	ilstSeedBalance(t, ctx, e, e.otherLoc, item2, lotC, "grant", "available", "5.000")
	// Levels: item 2 @ other warehouse min 100 → below_min; item 1 @ other
	// warehouse (no balances there) → out-of-stock bucket.
	for _, lv := range []struct{ item, loc, min, max string }{
		{item2, e.otherLoc, "100", "200"},
		{item1, e.otherLoc, "10", "20"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO inventory.stock_level (company_id, merchant_id, location_id, item_id, min_qty, max_qty)
			VALUES ($1,$2,$3,$4,$5,$6)`,
			companyID, merchantID, lv.loc, lv.item, lv.min, lv.max); err != nil {
			t.Fatalf("insert stock_level: %v", err)
		}
	}
	return e
}

// ilstCardPath is the stock card endpoint for the env merchant.
func ilstCardPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/stock-card"
}

// ilstSeedMove plants one stock_move row (quantity in numeric text,
// move_date = CURRENT_DATE, created_by = the seeded owner) and returns its id.
func ilstSeedMove(t *testing.T, ctx context.Context, e *ilstEnv, moveType, locationID, itemID, lotID, qty, refType, refID string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.stock_move
			(company_id, merchant_id, move_date, move_type, location_id, item_id, lot_id,
			 source, status, quantity, ref_type, ref_id, created_by)
		VALUES ($1,$2,CURRENT_DATE,$3,$4,$5,$6,'purchase','available',$7,
		        NULLIF($8,''), NULLIF($9,'')::uuid, $10)
		RETURNING id::text`,
		e.companyID, e.merchantID, moveType, locationID, itemID, lotID, qty,
		refType, refID, e.userID).Scan(&id); err != nil {
		t.Fatalf("insert stock_move %s: %v", moveType, err)
	}
	return id
}

// ilstItemID looks up a seeded item id by code.
func ilstItemID(t *testing.T, ctx context.Context, e *ilstEnv, code string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx,
		"SELECT id::text FROM inventory.item WHERE code = $1", code).Scan(&id); err != nil {
		t.Fatalf("lookup item %s: %v", code, err)
	}
	return id
}

// ilstCardSeedWorld plants one adjustment move and one transfer pair (out at
// the main warehouse, in at the second) on a fresh lot of the flagged item;
// returns the item id.
func ilstCardSeedWorld(t *testing.T, ctx context.Context, e *ilstEnv) string {
	t.Helper()
	itemID := ilstItemID(t, ctx, e, "ITM-IL-FLAG")
	lot := ilstSeedLot(t, ctx, e, itemID, "IL-CARD", time.Now().UTC().AddDate(0, 0, 100).Format("2006-01-02"))
	ilstSeedMove(t, ctx, e, "adjustment", e.warehouse, itemID, lot, "2.500", "adjustment", "")
	var refID string
	if err := e.pool.QueryRow(ctx, "SELECT uuid_generate_v7()::text").Scan(&refID); err != nil {
		t.Fatalf("new transfer ref id: %v", err)
	}
	ilstSeedMove(t, ctx, e, "transfer_out", e.warehouse, itemID, lot, "-1.000", "transfer", refID)
	ilstSeedMove(t, ctx, e, "transfer_in", e.otherLoc, itemID, lot, "1.000", "transfer", refID)
	return itemID
}

// TestInventoryListStockCard — envelope mode (plan Task 2 a): data stays an
// object (opening_balance + moves page) with meta{limit,offset,total}; every
// move carries the r4 columns (created_by_name, location_name, unit_code,
// counterpart_location_name — filled only for the transfer pair), the root
// carries the master-data keys, total follows the date filter and a missing
// item_id is 400 INVALID_PARAM.
func TestInventoryListStockCard(t *testing.T) {
	e := ilstSetup(t, "card", "+62811100305")
	ctx := context.Background()
	itemID := ilstCardSeedWorld(t, ctx, e)

	status, out := ilstGetPath(t, e, ilstCardPath(e), "?item_id="+itemID+"&limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET card paged: %d %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("envelope card: data bukan objek: %v", out["data"])
	}
	meta, _ := out["meta"].(map[string]any)
	if meta["limit"] != float64(10) || meta["offset"] != float64(0) || meta["total"] != float64(3) {
		t.Fatalf("meta: %v", meta)
	}
	// Root master-data keys of the flagged item.
	if data["item_code"] != "ITM-IL-FLAG" || data["drug_class"] != "keras" ||
		data["is_high_alert"] != true || data["is_lasa"] != true || data["unit_code"] != "tablet" {
		t.Fatalf("root kolom: %v", data)
	}
	rawMoves, _ := data["moves"].([]any)
	if len(rawMoves) != 3 {
		t.Fatalf("moves: %d (%v)", len(rawMoves), out)
	}
	byType := map[string]map[string]any{}
	for _, rm := range rawMoves {
		m, _ := rm.(map[string]any)
		ilstAssertKeys(t, "card move", m, []string{
			"id", "move_date", "move_type", "location_id", "location_name", "lot_id",
			"batch_no", "source", "status", "quantity", "unit_code", "balance",
			"created_by_name", "counterpart_location_name",
		})
		byType[m["move_type"].(string)] = m
		if m["location_name"] == "" || m["unit_code"] != "tablet" {
			t.Fatalf("kolom lokasi/unit: %v", m)
		}
		if v, ok := m["created_by_name"].(string); !ok || v == "" {
			t.Fatalf("created_by_name kosong: %v", m["created_by_name"])
		}
	}
	// Counterpart name is filled for the transfer pair, null otherwise.
	if got := byType["transfer_out"]["counterpart_location_name"]; got != "Gudang Cabang Uji" {
		t.Fatalf("counterpart transfer_out: %v", got)
	}
	if got := byType["transfer_in"]["counterpart_location_name"]; got != "Gudang Uji" {
		t.Fatalf("counterpart transfer_in: %v", got)
	}
	if got, ok := byType["adjustment"]["counterpart_location_name"]; ok && got != nil {
		t.Fatalf("counterpart adjustment: %v", got)
	}

	// total follows the filters: a date_from of tomorrow leaves no moves.
	tomorrow := time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")
	status, out = ilstGetPath(t, e, ilstCardPath(e), "?item_id="+itemID+"&date_from="+tomorrow+"&limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET date_from: %d %v", status, out)
	}
	if meta, _ = out["meta"].(map[string]any); meta["total"] != float64(0) {
		t.Fatalf("total date_from: %v", meta["total"])
	}

	// Missing item_id → 400 INVALID_PARAM.
	status, out = ilstGetPath(t, e, ilstCardPath(e), "?limit=10&offset=0")
	if status != http.StatusBadRequest || out["error"] != "INVALID_PARAM" {
		t.Fatalf("tanpa item_id: %d %v", status, out)
	}
}

// ilstCounts extracts meta.counts from an envelope body.
func ilstCounts(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	meta, _ := out["meta"].(map[string]any)
	counts, _ := meta["counts"].(map[string]any)
	if counts == nil {
		t.Fatalf("meta.counts missing: %v", out["meta"])
	}
	return counts
}

// ilstRows extracts data rows from an envelope body.
func ilstRows(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	raw, _ := out["data"].([]any)
	rows := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		m, _ := r.(map[string]any)
		rows = append(rows, m)
	}
	return rows
}

// ilstAssertKeys fails when any of the want keys is missing from row.
func ilstAssertKeys(t *testing.T, label string, row map[string]any, want []string) {
	t.Helper()
	for _, k := range want {
		if _, ok := row[k]; !ok {
			t.Fatalf("%s: kunci %s hilang dari baris: %v", label, k, row)
		}
	}
}

// ilstContractKeys = the row key contract of Task 1 (c).
var ilstContractKeys = []string{
	"id", "item_id", "item_code", "item_name", "item_kind", "drug_class",
	"is_high_alert", "is_lasa", "is_oot", "nie",
	"location_id", "location_code", "location_name",
	"lot_id", "batch_no", "expiry_date", "exp_days",
	"qty_on_hand", "unit_code", "unit_cost", "value",
	"source", "status", "is_recalled", "min_qty", "max_qty",
	"last_move_at", "track_serial", "track_expiry",
}

// ilstLegacyRowKeys = the legacy row subset (subset assertion: new keys may
// be present but the old ones must all be there).
var ilstLegacyRowKeys = []string{"location", "item", "lot", "source", "status", "quantity", "avg_cost", "value"}

// TestInventoryListStockOnHand — envelope mode: data array + meta{limit,
// offset,total,total_value,counts}; limit=500 falls back to the default 20
// (repo semantics, not a clamp); chip=idle and an unknown flag are 400.
func TestInventoryListStockOnHand(t *testing.T) {
	e := ilstSetup(t, "onhand", "+62811100301")

	// limit=2&offset=0 → first 2 rows, total counts every filtered row.
	status, out := ilstGet(t, e, "?limit=2&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET stock paged: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("want 2 rows, got %d: %v", len(rows), out)
	}
	meta, _ := out["meta"].(map[string]any)
	if meta["limit"] != float64(2) || meta["offset"] != float64(0) || meta["total"] != float64(3) {
		t.Fatalf("meta: %v", meta)
	}
	// total_value = 10 × 1000 + 5 × 1000 + 0 = 15000.00 (all rows, not just
	// the page).
	if meta["total_value"] != "15000.00" {
		t.Fatalf("total_value: %v", meta["total_value"])
	}
	if len(ilstCounts(t, out)) != 5 {
		t.Fatalf("counts keys: %v", ilstCounts(t, out))
	}

	// limit=500 → out of the accepted 1..200 range → fallback default 20.
	status, out = ilstGet(t, e, "?limit=500&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET limit=500: %d %v", status, out)
	}
	if meta, _ = out["meta"].(map[string]any); meta["limit"] != float64(20) {
		t.Fatalf("limit=500 must fall back to 20, got %v", meta["limit"])
	}

	// chip=idle is not available yet (bucket arrives with plan P3b) → 400.
	status, out = ilstGet(t, e, "?limit=10&offset=0&chip=idle")
	if status != http.StatusBadRequest || out["error"] != "INVALID_PARAM" {
		t.Fatalf("chip=idle: %d %v", status, out)
	}
	// Unknown flag value → 400.
	status, out = ilstGet(t, e, "?limit=10&offset=0&flags=bogus")
	if status != http.StatusBadRequest || out["error"] != "INVALID_PARAM" {
		t.Fatalf("flags=bogus: %d %v", status, out)
	}
}

// TestInventoryListStockCountsMeta — meta.counts follows the non-chip
// filters (location, source, drug_class, flags) but never the chip itself.
func TestInventoryListStockCountsMeta(t *testing.T) {
	e := ilstSetup(t, "counts", "+62811100302")

	// Baseline counts at the main warehouse: ed_30 = 1 (IL-A), and the five
	// contract keys are present.
	base, out := ilstGet(t, e, "?limit=10&offset=0&location_id="+e.warehouse)
	if base != http.StatusOK {
		t.Fatalf("GET baseline: %d %v", base, out)
	}
	counts := ilstCounts(t, out)
	for _, k := range []string{"ed_30", "ed_m1", "ed_m2", "below_min", "out"} {
		if _, ok := counts[k]; !ok {
			t.Fatalf("counts.%s hilang: %v", k, counts)
		}
	}
	if counts["ed_30"] != float64(1) {
		t.Fatalf("counts.ed_30 (warehouse): %v", counts["ed_30"])
	}

	// The chip filters the rows but the counts stay identical.
	status, chipped := ilstGet(t, e, "?limit=10&offset=0&location_id="+e.warehouse+"&chip=ed_30")
	if status != http.StatusOK {
		t.Fatalf("GET chip=ed_30: %d %v", status, chipped)
	}
	if rows := ilstRows(t, chipped); len(rows) != 1 {
		t.Fatalf("chip=ed_30 rows: %d (%v)", len(rows), chipped)
	}
	chipCounts := ilstCounts(t, chipped)
	for _, k := range []string{"ed_30", "ed_m1", "ed_m2", "below_min", "out"} {
		if chipCounts[k] != counts[k] {
			t.Fatalf("counts.%s berubah saat chip aktif: %v vs %v", k, chipCounts[k], counts[k])
		}
	}

	// Counts follow the location filter (other warehouse: ed_30 = 1 via IL-C,
	// below_min = 1 via its level).
	status, other := ilstGet(t, e, "?limit=10&offset=0&location_id="+e.otherLoc)
	if status != http.StatusOK {
		t.Fatalf("GET other loc: %d %v", status, other)
	}
	otherCounts := ilstCounts(t, other)
	if otherCounts["ed_30"] != float64(1) || otherCounts["below_min"] != float64(1) {
		t.Fatalf("counts (other loc): %v", otherCounts)
	}
	if meta, _ := other["meta"].(map[string]any); meta["total"] != float64(1) {
		t.Fatalf("total (other loc): %v", meta["total"])
	}

	// chip=below_min returns exactly the below-min balance row.
	status, bm := ilstGet(t, e, "?limit=10&offset=0&chip=below_min")
	if status != http.StatusOK {
		t.Fatalf("GET chip=below_min: %d %v", status, bm)
	}
	rows := ilstRows(t, bm)
	if len(rows) != 1 || rows[0]["item_code"] != "ITM-IL-PLAIN" {
		t.Fatalf("chip=below_min rows: %v", bm)
	}

	// Non-chip filters: flags=oot → only the flagged item's rows.
	status, oot := ilstGet(t, e, "?limit=10&offset=0&flags=oot")
	if status != http.StatusOK {
		t.Fatalf("GET flags=oot: %d %v", status, oot)
	}
	for _, r := range ilstRows(t, oot) {
		if r["item_code"] != "ITM-IL-FLAG" {
			t.Fatalf("flags=oot leaked item: %v", r["item_code"])
		}
	}
	if meta, _ := oot["meta"].(map[string]any); meta["total"] != float64(2) {
		t.Fatalf("flags=oot total: %v", meta["total"])
	}
	// drug_class=bebas → only the plain item.
	status, bebas := ilstGet(t, e, "?limit=10&offset=0&drug_class=bebas")
	if status != http.StatusOK {
		t.Fatalf("GET drug_class=bebas: %d %v", status, bebas)
	}
	if rows := ilstRows(t, bebas); len(rows) != 1 || rows[0]["item_code"] != "ITM-IL-PLAIN" {
		t.Fatalf("drug_class=bebas rows: %v", bebas)
	}
	// source=grant → only the grant balance.
	status, grant := ilstGet(t, e, "?limit=10&offset=0&source=grant")
	if status != http.StatusOK {
		t.Fatalf("GET source=grant: %d %v", status, grant)
	}
	if rows := ilstRows(t, grant); len(rows) != 1 || rows[0]["source"] != "grant" {
		t.Fatalf("source=grant rows: %v", grant)
	}
}

// TestInventoryListStockKeys — every envelope row carries the full contract
// key set (19a #9).
func TestInventoryListStockKeys(t *testing.T) {
	e := ilstSetup(t, "keys", "+62811100303")
	status, out := ilstGet(t, e, "?limit=1&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET stock paged: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 1 {
		t.Fatalf("want 1 row, got %d: %v", len(rows), out)
	}
	ilstAssertKeys(t, "stock row", rows[0], ilstContractKeys)
	// exp_days is a number for a lot with an expiry (10 days out).
	if _, ok := rows[0]["exp_days"].(float64); !ok {
		t.Fatalf("exp_days bukan angka: %v", rows[0]["exp_days"])
	}
	// unit_cost keeps the numeric(19,6) scale; value the 2-digit rupiah scale.
	if rows[0]["unit_cost"] != "1000.000000" || rows[0]["value"] != "10000.00" {
		t.Fatalf("cost/value: %v / %v", rows[0]["unit_cost"], rows[0]["value"])
	}
	// Flagged item surfaces its master-data columns.
	if rows[0]["is_oot"] != true || rows[0]["is_high_alert"] != true || rows[0]["is_lasa"] != true {
		t.Fatalf("flag kolom: %v", rows[0])
	}
}

// TestInventoryListLegacyShape — SATU fungsi dengan subtest per endpoint
// (T1–T5 menambah subtest): tanpa limit/offset, /stock tetap menjawab bentuk
// lama {data:{rows,total_value},meta:{}} dengan kunci lama utuh.
func TestInventoryListLegacyShape(t *testing.T) {
	t.Run("stock", func(t *testing.T) {
		e := ilstSetup(t, "legacy", "+62811100304")
		status, out := ilstGet(t, e, "")
		if status != http.StatusOK {
			t.Fatalf("GET stock legacy: %d %v", status, out)
		}
		data, _ := out["data"].(map[string]any)
		if data == nil {
			t.Fatalf("bentuk lama: data bukan objek: %v", out["data"])
		}
		rawRows, _ := data["rows"].([]any)
		if len(rawRows) != 3 {
			t.Fatalf("legacy rows: %d (%v)", len(rawRows), out)
		}
		if _, ok := data["total_value"].(string); !ok {
			t.Fatalf("legacy total_value: %v", data["total_value"])
		}
		if _, ok := out["meta"].(map[string]any); !ok {
			t.Fatalf("legacy meta: %v", out["meta"])
		}
		first, _ := rawRows[0].(map[string]any)
		ilstAssertKeys(t, "legacy row", first, ilstLegacyRowKeys) // subset
	})

	// Kartu stok bentuk lama (Task 2 a): tanpa limit/offset → data objek
	// ber-opening_balance + moves, meta kosong; kolom r4 bersifat aditif.
	t.Run("stock-card", func(t *testing.T) {
		e := ilstSetup(t, "legacycard", "+62811100306")
		ctx := context.Background()
		itemID := ilstCardSeedWorld(t, ctx, e)
		status, out := ilstGetPath(t, e, ilstCardPath(e), "?item_id="+itemID)
		if status != http.StatusOK {
			t.Fatalf("GET card legacy: %d %v", status, out)
		}
		data, _ := out["data"].(map[string]any)
		if data == nil {
			t.Fatalf("bentuk lama: data bukan objek: %v", out["data"])
		}
		if _, ok := data["opening_balance"].(string); !ok {
			t.Fatalf("opening_balance: %v", data["opening_balance"])
		}
		ilstAssertKeys(t, "card root", data, []string{
			"item_id", "item_code", "item_name", "unit_code", "location_name",
			"drug_class", "is_high_alert", "is_lasa", "opening_balance", "moves",
		})
		rawMoves, _ := data["moves"].([]any)
		if len(rawMoves) != 3 {
			t.Fatalf("legacy moves: %d (%v)", len(rawMoves), out)
		}
		meta, _ := out["meta"].(map[string]any)
		if len(meta) != 0 {
			t.Fatalf("legacy meta tidak kosong: %v", meta)
		}
		first, _ := rawMoves[0].(map[string]any)
		ilstAssertKeys(t, "legacy card move", first, []string{
			"id", "move_date", "created_at", "move_type", "location_id", "lot_id",
			"batch_no", "expiry_date", "source", "status", "quantity", "unit_cost",
			"ref_type", "ref_id", "reason", "balance",
			"created_by_name", "location_name", "unit_code", "counterpart_location_name",
		})
	})

	// Penerimaan barang bentuk lama (Task 3 a): tanpa limit/offset →
	// {data:[…],meta:{}} dengan kunci baris lama utuh (subset).
	t.Run("goods-receipts", func(t *testing.T) {
		e := ilstSetup(t, "legacygr", "+62811100308")
		ctx := context.Background()
		ilstSeedReceipt(t, ctx, e, "draft", "program", "2026-01-05")
		status, out := ilstGetPath(t, e, ilstGRPath(e), "")
		if status != http.StatusOK {
			t.Fatalf("GET receipts legacy: %d %v", status, out)
		}
		rawRows, _ := out["data"].([]any)
		if len(rawRows) != 1 {
			t.Fatalf("legacy receipts rows: %d (%v)", len(rawRows), out)
		}
		meta, _ := out["meta"].(map[string]any)
		if len(meta) != 0 {
			t.Fatalf("legacy receipts meta tidak kosong: %v", meta)
		}
		first, _ := rawRows[0].(map[string]any)
		ilstAssertKeys(t, "legacy receipt row", first, ilstGRRowKeys) // subset
	})

	// Lemari dingin bentuk lama (Task 5): tanpa limit/offset → {data:[…],
	// meta:{}} dengan kunci baris lama utuh (subset).
	t.Run("fridges", func(t *testing.T) {
		e := ilstSetup(t, "legacyfridge", "+62811100309")
		ctx := context.Background()
		ilstSeedFridge(t, ctx, e, "Lemari Legacy A")
		status, out := ilstGetPath(t, e, ilstFridgesPath(e), "")
		if status != http.StatusOK {
			t.Fatalf("GET fridges legacy: %d %v", status, out)
		}
		rawRows, _ := out["data"].([]any)
		if len(rawRows) != 1 {
			t.Fatalf("legacy fridges rows: %d (%v)", len(rawRows), out)
		}
		meta, _ := out["meta"].(map[string]any)
		if len(meta) != 0 {
			t.Fatalf("legacy fridges meta tidak kosong: %v", meta)
		}
		first, _ := rawRows[0].(map[string]any)
		ilstAssertKeys(t, "legacy fridge row", first, []string{
			"id", "merchant_id", "name", "location_id", "note", "is_active",
		})
	})

	// Log suhu bentuk lama (Task 5): tanpa limit/offset → {data:[…], meta:{}}.
	t.Run("fridge-temp-logs", func(t *testing.T) {
		e := ilstSetup(t, "legacytemp", "+62811100310")
		ctx := context.Background()
		fridgeID := ilstSeedFridge(t, ctx, e, "Lemari Legacy B")
		ilstSeedFridgeTempLog(t, ctx, e, fridgeID, 4.5)
		status, out := ilstGetPath(t, e, ilstTempLogsPath(e), "")
		if status != http.StatusOK {
			t.Fatalf("GET temp logs legacy: %d %v", status, out)
		}
		rawRows, _ := out["data"].([]any)
		if len(rawRows) != 1 {
			t.Fatalf("legacy temp logs rows: %d (%v)", len(rawRows), out)
		}
		meta, _ := out["meta"].(map[string]any)
		if len(meta) != 0 {
			t.Fatalf("legacy temp logs meta tidak kosong: %v", meta)
		}
		first, _ := rawRows[0].(map[string]any)
		ilstAssertKeys(t, "legacy temp log row", first, []string{
			"id", "merchant_id", "fridge_id", "logged_at", "temperature",
			"taken_by", "note", "out_of_range",
		})
	})
}

// ilstFridgesPath is the fridge list endpoint for the env merchant.
func ilstFridgesPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/fridges"
}

// ilstTempLogsPath is the fridge temperature log list endpoint.
func ilstTempLogsPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/fridge-temp-logs"
}

// ilstSeedFridge inserts one vaccine fridge (schema 000083: name NOT NULL
// CHECK btrim <> ”) and returns its id.
func ilstSeedFridge(t *testing.T, ctx context.Context, e *ilstEnv, name string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.fridge (company_id, merchant_id, name, created_by)
		VALUES ($1,$2,$3,$4) RETURNING id::text`,
		e.companyID, e.merchantID, name, e.userID).Scan(&id); err != nil {
		t.Fatalf("insert fridge %s: %v", name, err)
	}
	return id
}

// ilstSeedFridgeTempLog inserts one temperature reading logged now
// (temperature numeric(4,1), REVOKE UPDATE/DELETE = append-only).
func ilstSeedFridgeTempLog(t *testing.T, ctx context.Context, e *ilstEnv, fridgeID string, temperature float64) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.fridge_temp_log
			(company_id, merchant_id, fridge_id, logged_at, temperature, taken_by)
		VALUES ($1,$2,$3,now(),$4,$5) RETURNING id::text`,
		e.companyID, e.merchantID, fridgeID, temperature, e.userID).Scan(&id); err != nil {
		t.Fatalf("insert fridge_temp_log %s: %v", fridgeID, err)
	}
	return id
}

// TestInventoryListFridges — envelope mode (plan Task 5): both /fridges (q
// search) and /fridge-temp-logs (fridge_id + date_from/date_to in the
// merchant timezone) answer {data:[…],meta:{limit,offset,total}}; bad
// fridge_id / date_from are 400 INVALID_PARAM.
func TestInventoryListFridges(t *testing.T) {
	e := ilstSetup(t, "fridges", "+62811100311")
	ctx := context.Background()
	fridgeA := ilstSeedFridge(t, ctx, e, "Lemari Vaksin A")
	fridgeB := ilstSeedFridge(t, ctx, e, "Lemari Vaksin B")
	// Two readings on fridge A, one on fridge B.
	ilstSeedFridgeTempLog(t, ctx, e, fridgeA, 4.0)
	ilstSeedFridgeTempLog(t, ctx, e, fridgeA, 9.5)
	ilstSeedFridgeTempLog(t, ctx, e, fridgeB, 5.0)

	// /fridges envelope + q filter.
	status, out := ilstGetPath(t, e, ilstFridgesPath(e), "?limit=1&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET fridges paged: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 1 {
		t.Fatalf("fridges rows: %d (%v)", len(rows), out)
	}
	if meta, _ := out["meta"].(map[string]any); meta["limit"] != float64(1) ||
		meta["offset"] != float64(0) || meta["total"] != float64(2) {
		t.Fatalf("fridges meta: %v", meta)
	}
	ilstAssertKeys(t, "fridge row", rows[0], []string{
		"id", "merchant_id", "name", "location_id", "note", "is_active",
	})
	if rows[0]["name"] != "Lemari Vaksin A" {
		t.Fatalf("order by name: %v", rows[0]["name"])
	}
	status, out = ilstGetPath(t, e, ilstFridgesPath(e), "?q=Vaksin+B&limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET fridges q: %d %v", status, out)
	}
	if rows = ilstRows(t, out); len(rows) != 1 || rows[0]["name"] != "Lemari Vaksin B" {
		t.Fatalf("q=Vaksin+B rows: %v", out)
	}
	if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(1) {
		t.Fatalf("q total: %v", meta["total"])
	}

	// /fridge-temp-logs envelope: fridge_id filter + day range that excludes
	// nothing (yesterday..tomorrow, merchant timezone).
	today := time.Now().Format("2006-01-02")
	query := "?fridge_id=" + fridgeA + "&date_from=" + today +
		"&date_to=" + today + "&limit=1&offset=0"
	status, out = ilstGetPath(t, e, ilstTempLogsPath(e), query)
	if status != http.StatusOK {
		t.Fatalf("GET temp logs paged: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 1 {
		t.Fatalf("temp logs rows: %d (%v)", len(rows), out)
	}
	if meta, _ := out["meta"].(map[string]any); meta["limit"] != float64(1) ||
		meta["offset"] != float64(0) || meta["total"] != float64(2) {
		t.Fatalf("temp logs meta: %v", meta)
	}
	ilstAssertKeys(t, "temp log row", rows[0], []string{
		"id", "merchant_id", "fridge_id", "logged_at", "temperature",
		"taken_by", "note", "out_of_range",
	})
	if rows[0]["fridge_id"] != fridgeA || rows[0]["out_of_range"] != true {
		t.Fatalf("newest first + flag: %v (fridgeA %s)", rows[0], fridgeA)
	}

	// Bad fridge_id and bad date_from → 400 INVALID_PARAM.
	status, out = ilstGetPath(t, e, ilstTempLogsPath(e), "?fridge_id=nope&limit=1&offset=0")
	if status != http.StatusBadRequest || out["error"] != "INVALID_PARAM" {
		t.Fatalf("fridge_id=nope: %d %v", status, out)
	}
	status, out = ilstGetPath(t, e, ilstTempLogsPath(e), "?date_from=07-12-2026&limit=1&offset=0")
	if status != http.StatusBadRequest || out["error"] != "INVALID_PARAM" {
		t.Fatalf("date_from salah format: %d %v", status, out)
	}
}

// ilstGRPath is the goods receipts list endpoint for the env merchant.
func ilstGRPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/goods-receipts"
}

// ilstSeedReceipt inserts one goods_receipt header row (source program/grant
// keeps chk_goods_receipt_supplier satisfied without a supplier; a posted row
// carries posted_at per chk_goods_receipt_posted).
func ilstSeedReceipt(t *testing.T, ctx context.Context, e *ilstEnv, status, source, receivedOn string) string {
	t.Helper()
	postedAt := "NULL"
	if status != "draft" {
		postedAt = "now()"
	}
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.goods_receipt
			(company_id, merchant_id, location_id, source, received_on, status, posted_at, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,`+postedAt+`,$7)
		RETURNING id::text`,
		e.companyID, e.merchantID, e.warehouse, source, receivedOn, status, e.userID).Scan(&id); err != nil {
		t.Fatalf("insert goods_receipt %s/%s: %v", status, receivedOn, err)
	}
	return id
}

// ilstGRRowKeys = the legacy goods-receipt row key set (goodsReceiptJSON
// header; subset assertion — new keys may be added additively).
var ilstGRRowKeys = []string{
	"id", "merchant_id", "supplier_id", "location_id", "source",
	"purchase_order_id", "invoice_no", "invoice_date", "received_on",
	"invoice_discount", "freight", "vat_included", "vat_percent", "status",
	"note", "void_reason", "posted_at", "row_version",
}

// TestInventoryListGoodsReceipts — envelope mode (Task 3 a): ?limit&offset →
// {data,meta{limit,offset,total}}, filter status=draft, kunci baris = kunci
// lama + source (source sudah bagian kunci legacy).
func TestInventoryListGoodsReceipts(t *testing.T) {
	e := ilstSetup(t, "grlist", "+62811100309")
	ctx := context.Background()
	dDraft := ilstSeedReceipt(t, ctx, e, "draft", "program", "2026-01-05")
	dPosted := ilstSeedReceipt(t, ctx, e, "posted", "grant", "2026-01-06")
	status, out := ilstGetPath(t, e, ilstGRPath(e), "?limit=10&offset=0&status=draft")
	if status != http.StatusOK {
		t.Fatalf("GET receipts paged: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != dDraft {
		t.Fatalf("status=draft rows: %v (want %s)", out, dDraft)
	}
	if _, ok := rows[0]["source"].(string); !ok {
		t.Fatalf("kunci source hilang: %v", rows[0])
	}
	ilstAssertKeys(t, "receipt row", rows[0], ilstGRRowKeys)
	meta, _ := out["meta"].(map[string]any)
	if meta["limit"] != float64(10) || meta["offset"] != float64(0) || meta["total"] != float64(1) {
		t.Fatalf("meta: %v", meta)
	}
	// Tanpa filter: dua baris (draft + posted).
	status, out = ilstGetPath(t, e, ilstGRPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET receipts unfiltered: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("unfiltered rows: %d (%v)", len(rows), out)
	}
	_ = dPosted
}

// TestInventoryListDateFilterMerchantTZ — filter date_from/date_to
// (YYYY-MM-DD) membatasi received_on (Task 3 a, zona merchant di handler
// riwayat; received_on bertipe date sehingga filter tanggal tetap eksak).
func TestInventoryListDateFilterMerchantTZ(t *testing.T) {
	e := ilstSetup(t, "grdate", "+62811100310")
	ctx := context.Background()
	dOld := ilstSeedReceipt(t, ctx, e, "draft", "program", "2026-01-05")
	dNew := ilstSeedReceipt(t, ctx, e, "draft", "grant", "2026-01-06")
	status, out := ilstGetPath(t, e, ilstGRPath(e), "?limit=10&offset=0&date_from=2026-01-06")
	if status != http.StatusOK {
		t.Fatalf("GET date_from: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != dNew {
		t.Fatalf("date_from rows: %v (want %s)", out, dNew)
	}
	status, out = ilstGetPath(t, e, ilstGRPath(e), "?limit=10&offset=0&date_to=2026-01-05")
	if status != http.StatusOK {
		t.Fatalf("GET date_to: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != dOld {
		t.Fatalf("date_to rows: %v (want %s)", out, dOld)
	}
}
