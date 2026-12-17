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
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/auth"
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
	// The sixth bucket idle arrives with plan P3b Task 6 (b) — the count
	// contract grows from 5 to 6 keys.
	if len(ilstCounts(t, out)) != 6 {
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

	// chip=idle is valid since plan P3b Task 6 (b) → 200 (the P1a rejection
	// branch was removed by that contract).
	status, out = ilstGet(t, e, "?limit=10&offset=0&chip=idle")
	if status != http.StatusOK {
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

	// Retur supplier bentuk lama (Task 4): {data:[…], meta:{}} kunci utuh.
	t.Run("supplier-returns", func(t *testing.T) {
		e := ilstSetup(t, "legacyret", "+62811100312")
		ctx := context.Background()
		sup := ilstSeedSupplier(t, ctx, e, "SUP-LEG", "Supplier Legacy")
		ilstSeedReturn(t, ctx, e, sup, "RET-LEG-1", "barang rusak")
		status, out := ilstGetPath(t, e, ilstReturnsPath(e), "")
		if status != http.StatusOK {
			t.Fatalf("GET returns legacy: %d %v", status, out)
		}
		ilstAssertLegacyListShape(t, "return", out, ilstReturnRowKeys)
	})

	// Pemusnahan bentuk lama (Task 4): {data:[…], meta:{}} kunci utuh.
	t.Run("destructions", func(t *testing.T) {
		e := ilstSetup(t, "legacydes", "+62811100313")
		ctx := context.Background()
		ilstSeedDestruction(t, ctx, e, "DES-LEG-1", "insinerasi")
		status, out := ilstGetPath(t, e, ilstDestructionsPath(e), "")
		if status != http.StatusOK {
			t.Fatalf("GET destructions legacy: %d %v", status, out)
		}
		ilstAssertLegacyListShape(t, "destruction", out, ilstDestructionRowKeys)
	})

	// IMT bentuk lama (Task 4): {data:[…], meta:{}} kunci utuh.
	t.Run("inter-merchant-transfers", func(t *testing.T) {
		e := ilstSetup(t, "legacyimt", "+62811100314")
		ctx := context.Background()
		toMerchant, toLoc := ilstSeedSecondMerchant(t, ctx, e, "LEG")
		ilstSeedIMT(t, ctx, e, toMerchant, toLoc, "IMT-LEG-1")
		status, out := ilstGetPath(t, e, ilstIMTPath(e), "")
		if status != http.StatusOK {
			t.Fatalf("GET IMT legacy: %d %v", status, out)
		}
		ilstAssertLegacyListShape(t, "imt", out, ilstIMTRowKeys)
	})

	// Repack bentuk lama (Task 4): {data:[…], meta:{}} kunci utuh.
	t.Run("repacks", func(t *testing.T) {
		e := ilstSetup(t, "legacyrep", "+62811100315")
		ctx := context.Background()
		ilstSeedRepack(t, ctx, e, "repack legacy")
		status, out := ilstGetPath(t, e, ilstRepacksPath(e), "")
		if status != http.StatusOK {
			t.Fatalf("GET repacks legacy: %d %v", status, out)
		}
		ilstAssertLegacyListShape(t, "repack", out, ilstRepackRowKeys)
	})

	// Konsinyasi bentuk lama (Task 4): data grouped {suppliers:[…]}, meta {}.
	t.Run("consignment-report", func(t *testing.T) {
		e := ilstSetup(t, "legacycons", "+62811100316")
		ctx := context.Background()
		sup := ilstSeedSupplier(t, ctx, e, "SUP-CONS", "Supplier Konsinyasi")
		itemID := ilstItemID(t, ctx, e, "ITM-IL-FLAG")
		lot := ilstSeedLot(t, ctx, e, itemID, "IL-CONS", time.Now().UTC().AddDate(0, 0, 200).Format("2006-01-02"))
		ilstSeedConsignmentUsage(t, ctx, e, sup, itemID, lot)
		today := time.Now().Format("2006-01-02")
		status, out := ilstGetPath(t, e, ilstConsignmentPath(e),
			"?from=2020-01-01&to="+today)
		if status != http.StatusOK {
			t.Fatalf("GET consignment legacy: %d %v", status, out)
		}
		data, _ := out["data"].(map[string]any)
		if data == nil || data["suppliers"] == nil {
			t.Fatalf("bentuk lama konsinyasi: data bukan objek ber-suppliers: %v", out["data"])
		}
		rawSup, _ := data["suppliers"].([]any)
		if len(rawSup) != 1 {
			t.Fatalf("legacy suppliers: %d (%v)", len(rawSup), out)
		}
		meta, _ := out["meta"].(map[string]any)
		if len(meta) != 0 {
			t.Fatalf("legacy konsinyasi meta tidak kosong: %v", meta)
		}
	})

	// Troli emergensi bentuk lama (Task 6 a): {data:[…], meta:{}} kunci lama
	// utuh; kolom r4 (seal_status, items_total, items_ok) boleh hadir.
	t.Run("emergency-kits", func(t *testing.T) {
		e := ilstSetup(t, "legacykit", "+62811100317")
		ctx := context.Background()
		ilstSeedKit(t, ctx, e, "Troli Legacy", e.warehouse)
		status, out := ilstGetPath(t, e, ilstKitsPath(e), "")
		if status != http.StatusOK {
			t.Fatalf("GET kits legacy: %d %v", status, out)
		}
		ilstAssertLegacyListShape(t, "kit", out, ilstKitLegacyRowKeys)
		first := ilstFirstRow(t, out)
		ilstAssertKeys(t, "legacy kit row additive", first, []string{"seal_status"})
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
			(company_id, merchant_id, location_id, source, received_on, status, posted_at, receipt_no, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,`+postedAt+`,$8,$7)
		RETURNING id::text`,
		e.companyID, e.merchantID, e.warehouse, source, receivedOn, status, e.userID,
		"RN-IL-"+receivedOn).Scan(&id); err != nil {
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

// ===== Gudang P1a Task 6: endpoint baru + kits dual-shape + meta =====

// ilstFirstRow decodes the first data row of an envelope body.
func ilstFirstRow(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	rows := ilstRows(t, out)
	if len(rows) == 0 {
		t.Fatalf("data kosong: %v", out["data"])
	}
	return rows[0]
}

// ilstAssertLegacyListShape asserts the legacy list shape {data:[…],
// meta:{}} with a subset row-key assertion.
func ilstAssertLegacyListShape(t *testing.T, label string, out map[string]any, keys []string) {
	t.Helper()
	rawRows, _ := out["data"].([]any)
	if len(rawRows) != 1 {
		t.Fatalf("legacy %s rows: %d (%v)", label, len(rawRows), out)
	}
	meta, _ := out["meta"].(map[string]any)
	if len(meta) != 0 {
		t.Fatalf("legacy %s meta tidak kosong: %v", label, meta)
	}
	first, _ := rawRows[0].(map[string]any)
	ilstAssertKeys(t, "legacy "+label+" row", first, keys)
}

// ilstStaffToken seeds a staff user granted exactly perms and returns a
// token for it (pola poStaffToken, purchase_test.go:67).
func ilstStaffToken(t *testing.T, ctx context.Context, e *ilstEnv, label string, perms ...string) string {
	t.Helper()
	userID := seedMerchantStaff(t, ctx, e.pool, e.companyID, e.merchantID, "staff."+label, "", perms...)
	token, err := auth.GenerateToken(testJWTSecret, userID, e.companyID, e.merchantID, "", "staff."+label, label+"-device", time.Hour)
	if err != nil {
		t.Fatalf("generate staff token: %v", err)
	}
	return token
}

func ilstReturnsPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/supplier-returns"
}

func ilstDestructionsPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/destructions"
}

func ilstIMTPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/inter-merchant-transfers"
}

func ilstRepacksPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/repacks"
}

func ilstConsignmentPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/consignment/report"
}

func ilstKitsPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/emergency-kits"
}

func ilstStockLevelsPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/stock-levels"
}

func ilstOpsHistoryPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/stock/ops-history"
}

func ilstStockCountsPath(e *ilstEnv) string {
	return "/api/v1/merchants/" + e.merchantID + "/stock-counts"
}

// ilstReturnRowKeys = legacy supplier-return row keys (supplierReturnJSON).
var ilstReturnRowKeys = []string{
	"id", "merchant_id", "supplier_id", "return_no", "status", "reason",
	"note", "posted_at", "posted_by", "void_reason", "created_at", "row_version",
}

// ilstDestructionRowKeys = legacy destruction row keys (destructionJSON).
var ilstDestructionRowKeys = []string{
	"id", "merchant_id", "location_id", "occurred_on", "destruction_no",
	"method", "witnesses", "status", "note", "posted_at", "posted_by",
	"void_reason", "created_at", "row_version",
}

// ilstIMTRowKeys = legacy IMT row keys (interMerchantTransferJSON).
var ilstIMTRowKeys = []string{
	"id", "company_id", "from_merchant_id", "to_merchant_id",
	"from_location_id", "to_location_id", "imt_no", "status", "note",
	"sent_at", "sent_by", "received_at", "received_by", "received_on",
	"created_at", "row_version",
}

// ilstRepackRowKeys = legacy repack row keys (repackJSON, tanpa lines).
var ilstRepackRowKeys = []string{
	"id", "merchant_id", "out_location_id", "in_location_id", "status",
	"note", "posted_at", "void_reason", "created_at", "row_version",
}

// ilstKitLegacyRowKeys = legacy kit row keys (kitJSON).
var ilstKitLegacyRowKeys = []string{
	"id", "merchant_id", "name", "location_id", "note", "is_active",
}

// ilstSeedSupplier inserts one supplier and returns its id.
func ilstSeedSupplier(t *testing.T, ctx context.Context, e *ilstEnv, code, name string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO core.supplier (company_id, merchant_id, code, name)
		VALUES ($1,$2,$3,$4) RETURNING id::text`,
		e.companyID, e.merchantID, code, name).Scan(&id); err != nil {
		t.Fatalf("insert supplier %s: %v", code, err)
	}
	return id
}

// ilstSeedReturn inserts one draft supplier_return header and returns its id.
func ilstSeedReturn(t *testing.T, ctx context.Context, e *ilstEnv, supplierID, returnNo, reason string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.supplier_return
			(company_id, merchant_id, supplier_id, return_no, reason)
		VALUES ($1,$2,$3,$4,$5) RETURNING id::text`,
		e.companyID, e.merchantID, supplierID, returnNo, reason).Scan(&id); err != nil {
		t.Fatalf("insert supplier_return %s: %v", returnNo, err)
	}
	return id
}

// ilstSeedReturnLine inserts one supplier_return_line.
func ilstSeedReturnLine(t *testing.T, ctx context.Context, e *ilstEnv, returnID, itemID, lotID, source string) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.supplier_return_line
			(company_id, merchant_id, return_id, item_id, lot_id, source, base_qty)
		VALUES ($1,$2,$3,$4,$5,$6,1)`,
		e.companyID, e.merchantID, returnID, itemID, lotID, source); err != nil {
		t.Fatalf("insert supplier_return_line: %v", err)
	}
}

// ilstSeedDestruction inserts one draft destruction header.
func ilstSeedDestruction(t *testing.T, ctx context.Context, e *ilstEnv, no, method string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.destruction
			(company_id, merchant_id, location_id, occurred_on, destruction_no, method)
		VALUES ($1,$2,$3,CURRENT_DATE,$4,$5) RETURNING id::text`,
		e.companyID, e.merchantID, e.warehouse, no, method).Scan(&id); err != nil {
		t.Fatalf("insert destruction %s: %v", no, err)
	}
	return id
}

// ilstSeedDestructionLine inserts one destruction_line.
func ilstSeedDestructionLine(t *testing.T, ctx context.Context, e *ilstEnv, destructionID, itemID, lotID, source string) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.destruction_line
			(company_id, merchant_id, destruction_id, item_id, lot_id, source, from_status, base_qty)
		VALUES ($1,$2,$3,$4,$5,$6,'available',1)`,
		e.companyID, e.merchantID, destructionID, itemID, lotID, source); err != nil {
		t.Fatalf("insert destruction_line: %v", err)
	}
}

// ilstSeedSecondMerchant inserts one sibling merchant of the same company
// plus a warehouse location, returns (merchantID, locationID).
func ilstSeedSecondMerchant(t *testing.T, ctx context.Context, e *ilstEnv, code string) (string, string) {
	t.Helper()
	var merchantID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO core.merchant (company_id, code, name)
		VALUES ($1,$2,'Merchant Kedua Uji') RETURNING id::text`,
		e.companyID, "MERCH-"+code).Scan(&merchantID); err != nil {
		t.Fatalf("insert second merchant: %v", err)
	}
	var locID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room','GUD-ILX','Gudang Merchant Kedua', ARRAY['warehouse']::text[])
		RETURNING id::text`,
		e.companyID, merchantID).Scan(&locID); err != nil {
		t.Fatalf("insert second merchant location: %v", err)
	}
	return merchantID, locID
}

// ilstSeedIMT inserts one sent inter_merchant_transfer header (status eksplisit
// karena migrasi 000130 mengubah default kolom status menjadi 'draft').
func ilstSeedIMT(t *testing.T, ctx context.Context, e *ilstEnv, toMerchantID, toLocationID, imtNo string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.inter_merchant_transfer
			(company_id, from_merchant_id, to_merchant_id, from_location_id, to_location_id, imt_no, status)
		VALUES ($1,$2,$3,$4,$5,$6,'sent') RETURNING id::text`,
		e.companyID, e.merchantID, toMerchantID, e.warehouse, toLocationID, imtNo).Scan(&id); err != nil {
		t.Fatalf("insert IMT %s: %v", imtNo, err)
	}
	return id
}

// ilstSeedRepack inserts one draft repack header.
func ilstSeedRepack(t *testing.T, ctx context.Context, e *ilstEnv, note string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.repack
			(company_id, merchant_id, out_location_id, in_location_id, note, created_by)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id::text`,
		e.companyID, e.merchantID, e.warehouse, e.otherLoc, note, e.userID).Scan(&id); err != nil {
		t.Fatalf("insert repack: %v", err)
	}
	return id
}

// ilstSeedConsignmentUsage inserts one consignment_usage row.
func ilstSeedConsignmentUsage(t *testing.T, ctx context.Context, e *ilstEnv, supplierID, itemID, lotID string) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.consignment_usage
			(company_id, merchant_id, supplier_id, item_id, lot_id, base_qty, unit_price, used_on)
		VALUES ($1,$2,$3,$4,$5,2,1000,'2026-01-15')`,
		e.companyID, e.merchantID, supplierID, itemID, lotID); err != nil {
		t.Fatalf("insert consignment_usage: %v", err)
	}
}

// ilstSeedKit inserts one emergency kit and returns its id.
func ilstSeedKit(t *testing.T, ctx context.Context, e *ilstEnv, name, locationID string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.emergency_kit
			(company_id, merchant_id, name, location_id, created_by)
		VALUES ($1,$2,$3,$4,$5) RETURNING id::text`,
		e.companyID, e.merchantID, name, locationID, e.userID).Scan(&id); err != nil {
		t.Fatalf("insert kit %s: %v", name, err)
	}
	return id
}

// ilstSeedKitItem inserts one emergency_kit_item.
func ilstSeedKitItem(t *testing.T, ctx context.Context, e *ilstEnv, kitID, itemID, baseQty string) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.emergency_kit_item
			(company_id, merchant_id, kit_id, item_id, base_qty, created_by)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		e.companyID, e.merchantID, kitID, itemID, baseQty, e.userID); err != nil {
		t.Fatalf("insert kit item: %v", err)
	}
}

// ilstSeedKitSeal inserts one seal (broken=true plants a broken seal only).
func ilstSeedKitSeal(t *testing.T, ctx context.Context, e *ilstEnv, kitID, sealNo string, broken bool) {
	t.Helper()
	brokenAt := "NULL"
	if broken {
		brokenAt = "now()"
	}
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.emergency_kit_seal
			(company_id, merchant_id, kit_id, seal_no, sealed_at, sealed_by, broken_at)
		VALUES ($1,$2,$3,$4,now(),$5,`+brokenAt+`)`,
		e.companyID, e.merchantID, kitID, sealNo, e.userID); err != nil {
		t.Fatalf("insert kit seal %s: %v", sealNo, err)
	}
}

// ilstSeedStockCount inserts one stock_count header and returns its id.
func ilstSeedStockCount(t *testing.T, ctx context.Context, e *ilstEnv, status, locationID, countDate, note string) string {
	t.Helper()
	post := "NULL,NULL"
	if status == "posted" {
		post = "now(),$7"
	}
	var id string
	err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.stock_count
			(company_id, merchant_id, location_id, count_date, status, note, created_by, posted_at, posted_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,`+post+`) RETURNING id::text`,
		e.companyID, e.merchantID, locationID, countDate, status, note, e.userID).Scan(&id)
	if err != nil {
		t.Fatalf("insert stock_count %s/%s: %v", status, countDate, err)
	}
	return id
}

// ilstSeedStockCountLine inserts one stock_count_line on a balance.
func ilstSeedStockCountLine(t *testing.T, ctx context.Context, e *ilstEnv, countID, balanceID, systemQty, countedQty string) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.stock_count_line
			(company_id, merchant_id, count_id, balance_id, system_qty, counted_qty)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,'')::numeric)`,
		e.companyID, e.merchantID, countID, balanceID, systemQty, countedQty); err != nil {
		t.Fatalf("insert stock_count_line: %v", err)
	}
}

// ilstBalanceIDByLot looks up the balance id of one lot.
func ilstBalanceIDByLot(t *testing.T, ctx context.Context, e *ilstEnv, lotID string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx,
		"SELECT id::text FROM inventory.stock_balance WHERE lot_id = $1", lotID).Scan(&id); err != nil {
		t.Fatalf("lookup balance by lot %s: %v", lotID, err)
	}
	return id
}

// ilstSeedDatedMove plants one adjustment move with an explicit created_at
// (created_at seed for the DESC-order assertion).
func ilstSeedDatedMove(t *testing.T, ctx context.Context, e *ilstEnv, locationID, itemID, lotID, qty string, createdAt time.Time) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.stock_move
			(company_id, merchant_id, move_date, move_type, location_id, item_id, lot_id,
			 source, status, quantity, created_at, created_by)
		VALUES ($1,$2,CURRENT_DATE,'adjustment',$3,$4,$5,'purchase','available',$6,$7,$8)`,
		e.companyID, e.merchantID, locationID, itemID, lotID, qty, createdAt, e.userID); err != nil {
		t.Fatalf("insert dated move: %v", err)
	}
}

// TestInventoryListStockLevels — envelope stock-levels (Task 2 b): default
// hanya slot bersaldo, meta.counts{below_min,out}, chip=out menampilkan slot
// nol; slot item×lokasi tanpa stock_level menjawab min_qty/max_qty null
// (keputusan ledger T2 #2).
func TestInventoryListStockLevels(t *testing.T) {
	e := ilstSetup(t, "levels", "+62811100318")

	status, out := ilstGetPath(t, e, ilstStockLevelsPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET stock-levels: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("stock-levels rows: %d (%v)", len(rows), out)
	}
	ilstAssertKeys(t, "stock-level row", rows[0], []string{
		"item_id", "item_code", "item_name", "location_id", "location_name",
		"min_qty", "max_qty", "qty_on_hand", "unit_code", "status",
	})
	// Slot item1@warehouse TANPA baris stock_level → min/max null.
	var warehouseRow map[string]any
	for _, r := range rows {
		if r["location_id"] == e.warehouse {
			warehouseRow = r
		}
	}
	if warehouseRow == nil {
		t.Fatalf("baris warehouse hilang: %v", rows)
	}
	if warehouseRow["min_qty"] != nil || warehouseRow["max_qty"] != nil {
		t.Fatalf("min/max tanpa stock_level harus null: %v", warehouseRow)
	}
	if warehouseRow["status"] != "ok" {
		t.Fatalf("status slot tanpa level: %v", warehouseRow["status"])
	}

	counts := ilstCounts(t, out)
	// below_min = slot min>0 dengan saldo < min: item2@other (5<100) DAN
	// item1@other (0<10); out = slot min>0 saldo 0: item1@other.
	if counts["below_min"] != float64(2) || counts["out"] != float64(1) {
		t.Fatalf("counts: %v", counts)
	}

	// chip=out → hanya slot min>0 dengan saldo 0 (item1 @ other warehouse).
	status, out = ilstGetPath(t, e, ilstStockLevelsPath(e), "?limit=10&offset=0&chip=out")
	if status != http.StatusOK {
		t.Fatalf("GET chip=out: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 1 || rows[0]["qty_on_hand"] != "0" || rows[0]["status"] != "below_min" {
		t.Fatalf("chip=out rows: %v", out)
	}

	// below_min=true → semua slot below-min, termasuk slot saldo 0:
	// item2@other (5<100) dan item1@other (0<10).
	status, out = ilstGetPath(t, e, ilstStockLevelsPath(e), "?limit=10&offset=0&below_min=true")
	if status != http.StatusOK {
		t.Fatalf("GET below_min: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("below_min rows: %d (%v)", len(rows), out)
	}
	for _, r := range rows {
		if r["status"] != "below_min" {
			t.Fatalf("below_min row status: %v", r)
		}
	}
}

// TestInventoryListOpsHistory — envelope ops-history (Task 2 c): urutan
// waktu TERBARU dulu (ORDER BY created_at DESC, id DESC — keputusan ledger
// T2 #1 mengikuti spec r4 §5.1 "waktu desc"), filter kind tunggal hanya
// kind itu, filter source membatasi baris.
func TestInventoryListOpsHistory(t *testing.T) {
	e := ilstSetup(t, "ops", "+62811100319")
	ctx := context.Background()
	itemID := ilstItemID(t, ctx, e, "ITM-IL-FLAG")
	lot := ilstSeedLot(t, ctx, e, itemID, "IL-OPS", time.Now().UTC().AddDate(0, 0, 100).Format("2006-01-02"))
	ilstSeedDatedMove(t, ctx, e, e.warehouse, itemID, lot, "2.000", time.Now().UTC().Add(-2*time.Hour))
	ilstSeedDatedMove(t, ctx, e, e.warehouse, itemID, lot, "3.000", time.Now().UTC().Add(-1*time.Hour))

	status, out := ilstGetPath(t, e, ilstOpsHistoryPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET ops-history: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("ops rows: %d (%v)", len(rows), out)
	}
	if rows[0]["qty_delta"] != "3.000" {
		t.Fatalf("urutan bukan terbaru dulu: %v", rows)
	}
	ilstAssertKeys(t, "ops row", rows[0], []string{
		"id", "kind", "item_id", "item_code", "item_name", "location_id",
		"location_name", "lot_id", "batch_no", "qty_delta", "source",
		"reason", "ref_id", "created_at", "created_by_name",
	})

	// kind=repack_out → tidak ada baris (kedua gerakan adjustment).
	status, out = ilstGetPath(t, e, ilstOpsHistoryPath(e), "?limit=10&offset=0&kind=repack_out")
	if status != http.StatusOK {
		t.Fatalf("GET kind=repack_out: %d %v", status, out)
	}
	if rows = ilstRows(t, out); len(rows) != 0 {
		t.Fatalf("kind=repack_out harus kosong: %v", out)
	}
	if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(0) {
		t.Fatalf("kind=repack_out total: %v", meta["total"])
	}

	// source=grant → 0; source=purchase → 2.
	status, out = ilstGetPath(t, e, ilstOpsHistoryPath(e), "?limit=10&offset=0&source=grant")
	if status != http.StatusOK {
		t.Fatalf("GET source=grant: %d %v", status, out)
	}
	if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(0) {
		t.Fatalf("source=grant total: %v", meta["total"])
	}
	status, out = ilstGetPath(t, e, ilstOpsHistoryPath(e), "?limit=10&offset=0&source=purchase")
	if status != http.StatusOK {
		t.Fatalf("GET source=purchase: %d %v", status, out)
	}
	if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(2) {
		t.Fatalf("source=purchase total: %v", meta["total"])
	}

	// Subtest (plan 2026-12-07-gudang-p2b-api-mockup-align): param q —
	// ILIKE kode lot / nama item / alasan; tanpa q perilaku lama (dua baris
	// di atas).
	t.Run("q", func(t *testing.T) {
		status, out := ilstGetPath(t, e, ilstOpsHistoryPath(e), "?limit=10&offset=0&q=IL-OPS")
		if status != http.StatusOK {
			t.Fatalf("GET q=IL-OPS: %d %v", status, out)
		}
		if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(2) {
			t.Fatalf("q=IL-OPS total: %v", meta["total"])
		}
		status, out = ilstGetPath(t, e, ilstOpsHistoryPath(e), "?limit=10&offset=0&q=zzz-tak-ada")
		if status != http.StatusOK {
			t.Fatalf("GET q tanpa hasil: %d %v", status, out)
		}
		if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(0) {
			t.Fatalf("q tanpa hasil total: %v", meta["total"])
		}
	})
}

// TestInventoryListOpsHistoryByRefId — E11 (plan 2026-12-10-inventory-dokumen-bukti
// plan-02 Task 4): param query ref_id memfilter move ber-ref itu; baris list
// memuat expiry_date + unit_name; tanpa ref_id = perilaku lama; ref_id bukan
// uuid → 400 INVALID_PARAM.
func TestInventoryListOpsHistoryByRefId(t *testing.T) {
	e := ilstSetup(t, "opsref", "+62811100334")
	ctx := context.Background()

	// Transfer lengkap (pola Task 3): item + lot + saldo purchase, POST
	// /stock/transfers dengan receiver_name + signature.
	itemID := ilstSeedItem(t, ctx, e, "ITM-IL-REF", "Obat Mutasi Ref", false)
	lot := ilstSeedLot(t, ctx, e, itemID, "IL-REF", time.Now().UTC().AddDate(0, 0, 100).Format("2006-01-02"))
	ilstSeedBalance(t, ctx, e, e.warehouse, itemID, lot, "purchase", "available", "10000")
	raw, _ := json.Marshal(map[string]any{
		"from_location_id": e.warehouse, "to_location_id": e.otherLoc,
		"receiver_name": "Sari Wulandari", "signature": json.RawMessage(ilstHandoverSigJSON),
		"lines": []map[string]any{{"item_id": itemID, "lot_id": lot,
			"source": "purchase", "quantity": "1"}},
	})
	rec := accountRequest(e.router, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/stock/transfers", e.token, e.companyID, e.merchantID, raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("transfer expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	created := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	createdData, _ := created["data"].(map[string]any)
	transferID, _ := createdData["transfer_id"].(string)
	if transferID == "" {
		t.Fatalf("missing transfer_id: %v", createdData)
	}

	// ref_id=<transfer_id> → tepat 2 baris (transfer_out + transfer_in),
	// keduanya memuat expiry_date (string|null) dan unit_name terisi.
	// @AC-30: filter ref_id mengembalikan pasangan move transfer itu saja.
	status, out := ilstGetPath(t, e, ilstOpsHistoryPath(e),
		"?kind=transfer_out,transfer_in&ref_id="+transferID)
	if status != http.StatusOK {
		t.Fatalf("GET ref_id: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("ref_id rows: %d (%v)", len(rows), out)
	}
	for _, r := range rows {
		if _, ok := r["expiry_date"]; !ok {
			t.Fatalf("expiry_date hilang: %v", r)
		}
		if r["unit_name"] == nil || r["unit_name"] == "" {
			t.Fatalf("unit_name harus terisi: %v", r)
		}
		if r["ref_id"] != transferID {
			t.Fatalf("ref_id baris = %v, want %s", r["ref_id"], transferID)
		}
	}

	// Tanpa ref_id → jumlah baris seperti lama (2 move transfer).
	status, out = ilstGetPath(t, e, ilstOpsHistoryPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET tanpa ref_id: %d %v", status, out)
	}
	if rows = ilstRows(t, out); len(rows) != 2 {
		t.Fatalf("tanpa ref_id rows: %d (%v)", len(rows), out)
	}

	// ref_id bukan uuid → 400 INVALID_PARAM.
	status, out = ilstGetPath(t, e, ilstOpsHistoryPath(e), "?ref_id=bukan-uuid")
	if status != http.StatusBadRequest || out["error"] != "INVALID_PARAM" {
		t.Fatalf("ref_id invalid expected 400 INVALID_PARAM, got %d: %v", status, out)
	}
}

// ilstHandoverSigJSON — fixture tanda tangan digital, literal PERSIS
// mreqSigJSON (material_request_test.go, package server; plan-01 Task 4).
const ilstHandoverSigJSON = `{"strokes":[{"points":[{"x":0.12,"y":0.40},{"x":0.13,"y":0.41}],"color":"#1769aa","width":2,"label":null}],"name":"Penerima Uji","at":"2026-12-16T10:00:00+07:00"}`

// ilstSeedHandoverProof plants one handover_proof row (owner pool bypasses
// RLS; policy handover_proof_isolation is company-level, migration 000134).
func ilstSeedHandoverProof(t *testing.T, ctx context.Context, e *ilstEnv, merchantID, ownerType, ownerID, docNo, receiver string) {
	t.Helper()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO inventory.handover_proof
			(company_id, merchant_id, owner_type, owner_id, doc_no, receiver_name, signature, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,$8)`,
		e.companyID, merchantID, ownerType, ownerID, docNo, receiver, ilstHandoverSigJSON, e.userID); err != nil {
		t.Fatalf("insert handover_proof %s: %v", docNo, err)
	}
}

// TestHandoverProofEndpoint — E10 (plan 2026-12-10-inventory-dokumen-bukti
// plan-02 Task 3, R-08): baca satu bukti serah terima per dokumen.
// Whitelist ownerType (lainnya 404); guard milik eksplisit karena RLS
// handover_proof company-level: IMT dibaca pengirim ATAU penerima, owner
// lain hanya merchant pemilik baris; 403 tanpa inventory.stock.view.
func TestHandoverProofEndpoint(t *testing.T) {
	e := ilstSetup(t, "handover", "+62811100333")
	ctx := context.Background()
	handoverPath := func(ownerType, ownerID, merchant string) string {
		return "/api/v1/merchants/" + merchant + "/handovers/" + ownerType + "/" + ownerID
	}

	// Transfer lengkap (pola Task 2): item + lot + saldo purchase, POST
	// /stock/transfers dengan receiver_name + signature → bukti SBBK.
	itemID := ilstSeedItem(t, ctx, e, "ITM-IL-SBBK", "Obat Mutasi Uji", false)
	lot := ilstSeedLot(t, ctx, e, itemID, "IL-SBBK", time.Now().UTC().AddDate(0, 0, 100).Format("2006-01-02"))
	ilstSeedBalance(t, ctx, e, e.warehouse, itemID, lot, "purchase", "available", "10000")
	raw, _ := json.Marshal(map[string]any{
		"from_location_id": e.warehouse, "to_location_id": e.otherLoc,
		"receiver_name": "Sari Wulandari", "signature": json.RawMessage(ilstHandoverSigJSON),
		"lines": []map[string]any{{"item_id": itemID, "lot_id": lot,
			"source": "purchase", "quantity": "1"}},
	})
	rec := accountRequest(e.router, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/stock/transfers", e.token, e.companyID, e.merchantID, raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("transfer expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	created := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	createdData, _ := created["data"].(map[string]any)
	transferID, _ := createdData["transfer_id"].(string)
	if transferID == "" {
		t.Fatalf("missing transfer_id: %v", createdData)
	}

	// (1) stock_transfer → 200: receiver_name terisi + doc_no SBBK-.
	status, out := ilstGetPath(t, e, handoverPath("stock_transfer", transferID, e.merchantID), "")
	if status != http.StatusOK {
		t.Fatalf("GET handover stock_transfer: %d %v", status, out)
	}
	proof, _ := out["data"].(map[string]any)
	if proof["receiver_name"] != "Sari Wulandari" {
		t.Fatalf("receiver_name = %v, want Sari Wulandari", proof["receiver_name"])
	}
	docNo, _ := proof["doc_no"].(string)
	if !strings.HasPrefix(docNo, "SBBK-") {
		t.Fatalf("doc_no = %q, want prefix SBBK-", docNo)
	}
	if _, ok := proof["signature"]; !ok {
		t.Fatalf("signature hilang: %v", proof)
	}
	if proof["signed_at"] == nil {
		t.Fatalf("signed_at = %v, want terisi", proof["signed_at"])
	}

	// (2) material_request dengan uuid acak (belum ada bukti) → 404.
	status, out = ilstGetPath(t, e, handoverPath("material_request",
		"11111111-1111-4111-8111-111111111111", e.merchantID), "")
	if status != http.StatusNotFound || out["error"] != "not_found" {
		t.Fatalf("material_request acak expected 404 not_found, got %d: %v", status, out)
	}

	// (3) ownerType di luar whitelist → 404.
	status, out = ilstGetPath(t, e, handoverPath("tidak_ada", transferID, e.merchantID), "")
	if status != http.StatusNotFound || out["error"] != "not_found" {
		t.Fatalf("ownerType tidak_ada expected 404 not_found, got %d: %v", status, out)
	}

	// (4) staf tanpa inventory.stock.view → 403.
	noPerm := ilstStaffToken(t, ctx, e, "noperm")
	rec = accountRequest(e.router, http.MethodGet,
		handoverPath("stock_transfer", transferID, e.merchantID), noPerm, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET tanpa izin expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// (5) IMT: bukti milik merchant PENERIMA (second), dibaca PENGIRIM
	// (merchant from) → 200 — RLS handover_proof company-level, guard
	// from/to mengizinkan kedua pihak.
	secondMerchant, secondLoc := ilstSeedSecondMerchant(t, ctx, e, "HO")
	imtID := ilstSeedIMT(t, ctx, e, secondMerchant, secondLoc, "IMT-SBBK-1")
	ilstSeedHandoverProof(t, ctx, e, secondMerchant, "inter_merchant_transfer", imtID, "IMT-SBBK-1", "Penerima Cabang")
	status, out = ilstGetPath(t, e, handoverPath("inter_merchant_transfer", imtID, e.merchantID), "")
	if status != http.StatusOK {
		t.Fatalf("GET handover IMT sebagai pengirim: %d %v", status, out)
	}
	if proof, _ = out["data"].(map[string]any); proof["receiver_name"] != "Penerima Cabang" {
		t.Fatalf("IMT receiver_name = %v, want Penerima Cabang", proof["receiver_name"])
	}

	// (6) material_request milik merchant LAIN (company sama) → 404
	// (guard milik, bukan RLS).
	ilstSeedHandoverProof(t, ctx, e, secondMerchant, "material_request",
		"22222222-2222-4222-8222-222222222222", "SBBK-LAIN-1", "Penerima Merchant Lain")
	status, out = ilstGetPath(t, e, handoverPath("material_request",
		"22222222-2222-4222-8222-222222222222", e.merchantID), "")
	if status != http.StatusNotFound || out["error"] != "not_found" {
		t.Fatalf("material_request merchant lain expected 404 not_found, got %d: %v", status, out)
	}
}

// TestInventoryListStockCounts — envelope opname list (Task 3 b): kunci
// baris kontrak tanpa kolom `number`, filter status/location_id.
func TestInventoryListStockCounts(t *testing.T) {
	e := ilstSetup(t, "countslist", "+62811100320")
	ctx := context.Background()
	scDraft := ilstSeedStockCount(t, ctx, e, "draft", e.warehouse, "2026-01-10", "opname uji")
	ilstSeedStockCount(t, ctx, e, "posted", e.otherLoc, "2026-01-11", "")

	status, out := ilstGetPath(t, e, ilstStockCountsPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET stock-counts: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("stock-counts rows: %d (%v)", len(rows), out)
	}
	if _, ada := rows[0]["number"]; ada {
		t.Fatalf("kolom number tidak boleh ada (kontrak b): %v", rows[0])
	}
	ilstAssertKeys(t, "stock-count row", rows[0], []string{
		"id", "count_date", "status", "location_id", "location_name", "note",
		"posted_at", "posted_by_name", "total_lines", "variance_lines",
	})
	// posted (2026-01-11) lebih baru → urutan count_date DESC.
	if rows[0]["status"] != "posted" {
		t.Fatalf("urutan count_date DESC: %v", rows[0])
	}

	status, out = ilstGetPath(t, e, ilstStockCountsPath(e), "?limit=10&offset=0&status=draft&location_id="+e.warehouse)
	if status != http.StatusOK {
		t.Fatalf("GET stock-counts filter: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != scDraft {
		t.Fatalf("filter rows: %v (want %s)", out, scDraft)
	}
}

// TestInventoryListStockCountDetail — detail opname (Task 3 c): kunci root +
// lines kontrak; expiring_6m = expiry_date ≤ count_date + 6 bulan.
func TestInventoryListStockCountDetail(t *testing.T) {
	e := ilstSetup(t, "countdetail", "+62811100321")
	ctx := context.Background()
	lotA := ilstSeedLot(t, ctx, e, ilstItemID(t, ctx, e, "ITM-IL-FLAG"), "IL-DET-A",
		time.Now().UTC().AddDate(0, 0, 10).Format("2006-01-02")) // ≤ 6 bulan → true
	lotB := ilstSeedLot(t, ctx, e, ilstItemID(t, ctx, e, "ITM-IL-FLAG"), "IL-DET-B",
		time.Now().UTC().AddDate(0, 0, 400).Format("2006-01-02")) // > 6 bulan → false
	countID := ilstSeedStockCount(t, ctx, e, "draft", e.warehouse, time.Now().Format("2006-01-02"), "detail uji")
	// stock_count_line merujuk balance_id — tanam saldo untuk kedua lot.
	ilstSeedBalance(t, ctx, e, e.warehouse, ilstItemID(t, ctx, e, "ITM-IL-FLAG"), lotA, "purchase", "available", "10.000")
	ilstSeedBalance(t, ctx, e, e.warehouse, ilstItemID(t, ctx, e, "ITM-IL-FLAG"), lotB, "purchase", "available", "5.000")
	ilstSeedStockCountLine(t, ctx, e, countID, ilstBalanceIDByLot(t, ctx, e, lotA), "10.000", "9.000")
	ilstSeedStockCountLine(t, ctx, e, countID, ilstBalanceIDByLot(t, ctx, e, lotB), "5.000", "")

	status, out := ilstGetPath(t, e, "/api/v1/stock-counts/"+countID, "")
	if status != http.StatusOK {
		t.Fatalf("GET stock-count detail: %d %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("detail data bukan objek: %v", out["data"])
	}
	ilstAssertKeys(t, "detail root", data, []string{
		"id", "count_date", "status", "location_id", "location_name", "note",
		"created_by_name", "posted_at", "posted_by_name", "lines",
	})
	rawLines, _ := data["lines"].([]any)
	if len(rawLines) != 2 {
		t.Fatalf("detail lines: %d (%v)", len(rawLines), out)
	}
	expiring := map[bool]int{true: 0, false: 0}
	for _, raw := range rawLines {
		line, _ := raw.(map[string]any)
		ilstAssertKeys(t, "detail line", line, []string{
			"id", "item_id", "item_code", "item_name", "unit_code", "batch_no",
			"expiry_date", "source", "status", "system_qty", "counted_qty",
			"reason", "expiring_6m",
		})
		if v, ok := line["expiring_6m"].(bool); ok {
			expiring[v]++
		}
	}
	if expiring[true] != 1 || expiring[false] != 1 {
		t.Fatalf("expiring_6m: %v", rawLines)
	}

	// UUID valid tapi tidak ada → 404.
	status, out = ilstGetPath(t, e, "/api/v1/stock-counts/00000000-0000-0000-0000-0000000000ff", "")
	if status != http.StatusNotFound {
		t.Fatalf("detail 404: %d %v", status, out)
	}
}

// TestInventoryListStockCountLast — kontrak (d): satu baris per lokasi
// gudang merchant, lokasi tanpa riwayat → last_posted_on null.
func TestInventoryListStockCountLast(t *testing.T) {
	e := ilstSetup(t, "countlast", "+62811100322")
	ctx := context.Background()
	ilstSeedStockCount(t, ctx, e, "posted", e.warehouse, time.Now().Format("2006-01-02"), "")

	status, out := ilstGetPath(t, e, ilstStockCountsPath(e)+"/last", "")
	if status != http.StatusOK {
		t.Fatalf("GET stock-counts/last: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("last rows: %d (%v)", len(rows), out)
	}
	byLoc := map[string]map[string]any{}
	for _, r := range rows {
		ilstAssertKeys(t, "last row", r, []string{
			"location_id", "location_name", "last_posted_on", "days_ago",
		})
		byLoc[r["location_id"].(string)] = r
	}
	wRow, okW := byLoc[e.warehouse]
	oRow, okO := byLoc[e.otherLoc]
	if !okW || !okO {
		t.Fatalf("baris per lokasi hilang: %v", rows)
	}
	if wRow["last_posted_on"] == nil || wRow["days_ago"] != float64(0) {
		t.Fatalf("warehouse row: %v", wRow)
	}
	if oRow["last_posted_on"] != nil || oRow["days_ago"] != nil {
		t.Fatalf("lokasi tanpa riwayat harus null: %v", oRow)
	}
}

// TestInventoryListReturns — envelope supplier-returns (Task 4): kunci lama
// utuh, filter source = EXISTS baris line dengan source itu.
func TestInventoryListReturns(t *testing.T) {
	e := ilstSetup(t, "returns", "+62811100323")
	ctx := context.Background()
	sup := ilstSeedSupplier(t, ctx, e, "SUP-RET", "Supplier Retur Uji")
	itemID := ilstItemID(t, ctx, e, "ITM-IL-FLAG")
	lot := ilstSeedLot(t, ctx, e, itemID, "IL-RET", time.Now().UTC().AddDate(0, 0, 100).Format("2006-01-02"))
	retA := ilstSeedReturn(t, ctx, e, sup, "RET-UJI-1", "expired")
	retB := ilstSeedReturn(t, ctx, e, sup, "RET-UJI-2", "salah kirim")
	ilstSeedReturnLine(t, ctx, e, retA, itemID, lot, "purchase")
	ilstSeedReturnLine(t, ctx, e, retB, itemID, lot, "consignment")

	status, out := ilstGetPath(t, e, ilstReturnsPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET returns: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("returns rows: %d (%v)", len(rows), out)
	}
	ilstAssertKeys(t, "return row", rows[0], ilstReturnRowKeys)

	status, out = ilstGetPath(t, e, ilstReturnsPath(e), "?limit=10&offset=0&source=purchase")
	if status != http.StatusOK {
		t.Fatalf("GET source=purchase: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != retA {
		t.Fatalf("source=purchase rows: %v (want %s)", out, retA)
	}
	status, out = ilstGetPath(t, e, ilstReturnsPath(e), "?limit=10&offset=0&source=consignment")
	if status != http.StatusOK {
		t.Fatalf("GET source=consignment: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != retB {
		t.Fatalf("source=consignment rows: %v (want %s)", out, retB)
	}
}

// TestInventoryListDestructions — envelope destructions (Task 4): kunci
// lama utuh, filter source = EXISTS baris line.
func TestInventoryListDestructions(t *testing.T) {
	e := ilstSetup(t, "destr", "+62811100324")
	ctx := context.Background()
	itemID := ilstItemID(t, ctx, e, "ITM-IL-FLAG")
	lot := ilstSeedLot(t, ctx, e, itemID, "IL-DES", time.Now().UTC().AddDate(0, 0, 100).Format("2006-01-02"))
	desA := ilstSeedDestruction(t, ctx, e, "DES-UJI-1", "insinerasi")
	desB := ilstSeedDestruction(t, ctx, e, "DES-UJI-2", "dimusnahkan")
	ilstSeedDestructionLine(t, ctx, e, desA, itemID, lot, "purchase")
	ilstSeedDestructionLine(t, ctx, e, desB, itemID, lot, "consignment")

	status, out := ilstGetPath(t, e, ilstDestructionsPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET destructions: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("destructions rows: %d (%v)", len(rows), out)
	}
	ilstAssertKeys(t, "destruction row", rows[0], ilstDestructionRowKeys)

	// Agregat mockup V11 (2026-12-11): baris pertama + line_count +
	// first_exp_days per row — DES-UJI-1 punya 1 line (base_qty 1).
	var desARow map[string]any
	for _, r := range rows {
		if r["id"] == desA {
			desARow = r
		}
	}
	if desARow == nil {
		t.Fatalf("row %s tidak ada: %v", desA, out)
	}
	if desARow["first_item_name"] == nil || desARow["first_batch_no"] != "IL-DES" {
		t.Fatalf("first line aggregates: %v", desARow)
	}
	if desARow["line_count"] != float64(1) {
		t.Fatalf("line_count: %v", desARow["line_count"])
	}
	if _, ok := desARow["first_exp_days"].(float64); !ok {
		t.Fatalf("first_exp_days number: %v", desARow["first_exp_days"])
	}

	status, out = ilstGetPath(t, e, ilstDestructionsPath(e), "?limit=10&offset=0&source=consignment")
	if status != http.StatusOK {
		t.Fatalf("GET source=consignment: %d %v", status, out)
	}
	rows = ilstRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != desB {
		t.Fatalf("source=consignment rows: %v (want %s)", out, desB)
	}
}

// TestInventoryListIMT — envelope inter-merchant-transfers (Task 4): kunci
// lama utuh, filter q pada imt_no.
func TestInventoryListIMT(t *testing.T) {
	e := ilstSetup(t, "imt", "+62811100325")
	ctx := context.Background()
	toMerchant, toLoc := ilstSeedSecondMerchant(t, ctx, e, "IMT")
	ilstSeedIMT(t, ctx, e, toMerchant, toLoc, "IMT-UJI-0001")

	status, out := ilstGetPath(t, e, ilstIMTPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET IMT: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 1 {
		t.Fatalf("IMT rows: %d (%v)", len(rows), out)
	}
	ilstAssertKeys(t, "imt row", rows[0], ilstIMTRowKeys)

	status, out = ilstGetPath(t, e, ilstIMTPath(e), "?limit=10&offset=0&q=IMT-UJI-0001")
	if status != http.StatusOK {
		t.Fatalf("GET q: %d %v", status, out)
	}
	if rows = ilstRows(t, out); len(rows) != 1 {
		t.Fatalf("q rows: %v", out)
	}
	status, out = ilstGetPath(t, e, ilstIMTPath(e), "?limit=10&offset=0&q=IMT-UJI-9999")
	if status != http.StatusOK {
		t.Fatalf("GET q miss: %d %v", status, out)
	}
	if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(0) {
		t.Fatalf("q miss total: %v", meta["total"])
	}
}

// TestInventoryListRepacksConsignment — envelope repacks + consignment
// report (Task 4): kunci lama utuh; konsinyasi data tetap grouped
// {suppliers:[…]} dan meta.total menghitung baris item terfilter.
func TestInventoryListRepacksConsignment(t *testing.T) {
	e := ilstSetup(t, "repackcons", "+62811100326")
	ctx := context.Background()
	rep := ilstSeedRepack(t, ctx, e, "repack uji")

	status, out := ilstGetPath(t, e, ilstRepacksPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET repacks: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != rep {
		t.Fatalf("repacks rows: %v (want %s)", out, rep)
	}
	ilstAssertKeys(t, "repack row", rows[0], ilstRepackRowKeys)

	sup := ilstSeedSupplier(t, ctx, e, "SUP-CONS-UJI", "Supplier Konsinyasi Uji")
	itemID := ilstItemID(t, ctx, e, "ITM-IL-FLAG")
	lot := ilstSeedLot(t, ctx, e, itemID, "IL-CONS-UJI", time.Now().UTC().AddDate(0, 0, 200).Format("2006-01-02"))
	ilstSeedConsignmentUsage(t, ctx, e, sup, itemID, lot)
	status, out = ilstGetPath(t, e, ilstConsignmentPath(e), "?from=2026-01-01&to=2026-02-28&limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET consignment: %d %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	rawSup, _ := data["suppliers"].([]any)
	if len(rawSup) != 1 {
		t.Fatalf("consignment suppliers: %d (%v)", len(rawSup), out)
	}
	supplier, _ := rawSup[0].(map[string]any)
	rawItems, _ := supplier["items"].([]any)
	if len(rawItems) != 1 {
		t.Fatalf("consignment items: %d (%v)", len(rawItems), out)
	}
	item, _ := rawItems[0].(map[string]any)
	if _, ada := item["item_name"]; !ada {
		t.Fatalf("kunci item_name hilang: %v", item)
	}
	if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(1) ||
		meta["limit"] != float64(10) || meta["offset"] != float64(0) {
		t.Fatalf("consignment meta: %v", meta)
	}
	// Rentang di luar pemakaian → suppliers kosong, total 0.
	status, out = ilstGetPath(t, e, ilstConsignmentPath(e), "?from=2020-01-01&to=2020-01-31&limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET consignment kosong: %d %v", status, out)
	}
	if data, _ = out["data"].(map[string]any); data == nil {
		t.Fatalf("data kosong bukan objek: %v", out["data"])
	}
	if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(0) {
		t.Fatalf("konsinyasi total kosong: %v", meta["total"])
	}
}

// TestInventoryListEmergencyKits — kits dual-shape (Task 6 a): envelope +
// kolom tambahan seal_status/items_total/items_ok pada KEDUA bentuk;
// seal aktif → utuh, tanpa segel → belum_tersegel, semua broken →
// dipecahkan; items_ok = item standar bersaldo ≥ base_qty.
func TestInventoryListEmergencyKits(t *testing.T) {
	e := ilstSetup(t, "kits", "+62811100327")
	ctx := context.Background()
	item1 := ilstItemID(t, ctx, e, "ITM-IL-FLAG") // saldo warehouse 15 available
	item2 := ilstItemID(t, ctx, e, "ITM-IL-PLAIN")
	kitA := ilstSeedKit(t, ctx, e, "Troli A", e.warehouse)
	ilstSeedKit(t, ctx, e, "Troli B", e.warehouse) // tanpa segel, tanpa item
	kitC := ilstSeedKit(t, ctx, e, "Troli C", e.warehouse)
	ilstSeedKitItem(t, ctx, e, kitA, item1, "5")   // 15 ≥ 5 → ok
	ilstSeedKitItem(t, ctx, e, kitA, item2, "100") // saldo item2 di warehouse 0 → kurang
	ilstSeedKitSeal(t, ctx, e, kitA, "SEGEL-A", false)
	ilstSeedKitSeal(t, ctx, e, kitC, "SEGEL-C", true)

	status, out := ilstGetPath(t, e, ilstKitsPath(e), "?limit=10&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET kits paged: %d %v", status, out)
	}
	rows := ilstRows(t, out)
	if len(rows) != 3 {
		t.Fatalf("kits rows: %d (%v)", len(rows), out)
	}
	if meta, _ := out["meta"].(map[string]any); meta["total"] != float64(3) {
		t.Fatalf("kits meta: %v", meta)
	}
	ilstAssertKeys(t, "kit row", rows[0], []string{
		"id", "merchant_id", "name", "location_id", "note", "is_active",
		"seal_status", "items_total", "items_ok",
	})
	byName := map[string]map[string]any{}
	for _, r := range rows {
		byName[r["name"].(string)] = r
	}
	if got := byName["Troli A"]; got == nil || got["seal_status"] != "utuh" ||
		got["items_total"] != float64(2) || got["items_ok"] != float64(1) {
		t.Fatalf("Troli A: %v", got)
	}
	if got := byName["Troli B"]; got == nil || got["seal_status"] != "belum_tersegel" ||
		got["items_total"] != float64(0) || got["items_ok"] != float64(0) {
		t.Fatalf("Troli B: %v", got)
	}
	if got := byName["Troli C"]; got == nil || got["seal_status"] != "dipecahkan" {
		t.Fatalf("Troli C: %v", got)
	}

	// q filter envelope.
	status, out = ilstGetPath(t, e, ilstKitsPath(e), "?limit=10&offset=0&q=Troli+A")
	if status != http.StatusOK {
		t.Fatalf("GET kits q: %d %v", status, out)
	}
	if rows = ilstRows(t, out); len(rows) != 1 || rows[0]["name"] != "Troli A" {
		t.Fatalf("q rows: %v", out)
	}

	// Bentuk lama: kolom tambahan tetap hadir (additive kedua bentuk).
	status, out = ilstGetPath(t, e, ilstKitsPath(e), "")
	if status != http.StatusOK {
		t.Fatalf("GET kits legacy: %d %v", status, out)
	}
	first := ilstFirstRow(t, out)
	ilstAssertKeys(t, "kit legacy row", first, []string{"seal_status", "items_total", "items_ok"})
}

// TestInventoryListPaginationMeta — konvensi paginasi repo: limit di luar
// 1..200 → fallback default 20 (bukan clamp), total = baris terfilter.
func TestInventoryListPaginationMeta(t *testing.T) {
	e := ilstSetup(t, "paging", "+62811100328")

	status, out := ilstGet(t, e, "?limit=1&offset=1")
	if status != http.StatusOK {
		t.Fatalf("GET paging: %d %v", status, out)
	}
	meta, _ := out["meta"].(map[string]any)
	if meta["limit"] != float64(1) || meta["offset"] != float64(1) || meta["total"] != float64(3) {
		t.Fatalf("meta limit=1&offset=1: %v", meta)
	}
	status, out = ilstGet(t, e, "?limit=500&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET limit=500: %d %v", status, out)
	}
	if meta, _ = out["meta"].(map[string]any); meta["limit"] != float64(20) || meta["total"] != float64(3) {
		t.Fatalf("limit=500 harus fallback 20: %v", meta)
	}

	// Endpoint baru mengikuti konvensi yang sama.
	status, out = ilstGetPath(t, e, ilstStockLevelsPath(e), "?limit=999&offset=0")
	if status != http.StatusOK {
		t.Fatalf("GET levels limit=999: %d %v", status, out)
	}
	if meta, _ = out["meta"].(map[string]any); meta["limit"] != float64(20) {
		t.Fatalf("levels limit=999 harus fallback 20: %v", meta)
	}
}

// TestInventoryListNewEndpointsPermission — endpoint baru menolak akun
// staf tanpa izinnya (403): gudang list butuh inventory.stock.view, troli
// emergensi butuh inventory.emergency.use. SATU staf tanpa izin apa pun
// (seedMerchantStaff memakai role UUID tetap → satu staf per company).
func TestInventoryListNewEndpointsPermission(t *testing.T) {
	e := ilstSetup(t, "perm", "+62811100329")
	ctx := context.Background()
	countID := ilstSeedStockCount(t, ctx, e, "draft", e.warehouse, time.Now().Format("2006-01-02"), "")
	token := ilstStaffToken(t, ctx, e, "noperm")
	for _, tc := range []struct{ path, query string }{
		{ilstStockLevelsPath(e), "?limit=10&offset=0"},
		{ilstOpsHistoryPath(e), "?limit=10&offset=0"},
		{ilstStockCountsPath(e), "?limit=10&offset=0"},
		{ilstStockCountsPath(e) + "/last", ""},
		{"/api/v1/stock-counts/" + countID, ""},
		{ilstKitsPath(e), "?limit=10&offset=0"},
	} {
		rec := accountRequest(e.router, http.MethodGet, tc.path+tc.query, token, e.companyID, e.merchantID, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s tanpa izin: %d (want 403)", tc.path, rec.Code)
		}
	}
}
