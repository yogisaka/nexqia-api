//go:build integration

package server

// Tests for the gudang export endpoints wave 2 (plan
// 2026-12-05-gudang-p2-api-ekspor-impor Task 3). Header rows are asserted
// byte-exact (joinCSV round-trip): pinned literals for the template exports,
// the P3 T5 LIST keys for consignment-settlements, and the JSON row keys of
// the paired list handlers for consignment report / IMT / repacks.

import (
	"context"
	"net/http"
	"testing"
)

// assertCSVHeader GETs an export endpoint and asserts the first CSV line is
// exactly `want` (single header row on an empty dataset).
func assertCSVHeader(t *testing.T, e *opsEnv, path, query, want string) {
	t.Helper()
	rec := csvRequest(t, e, path, query)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
	}
	lines := csvLines(t, rec.Body.Bytes())
	if len(lines) < 1 || joinCSV(lines[0]) != want {
		t.Fatalf("%s header: %v (want %q)", path, lines, want)
	}
}

// TestInventoryExportProcurementHeaders — header persis 4 endpoint pengadaan.
func TestInventoryExportProcurementHeaders(t *testing.T) {
	e := opsSetup(t, "expproc", "+62811100511")
	m := "/api/v1/merchants/" + e.w.merchantStr
	assertCSVHeader(t, e, m+"/purchase-requests/export.csv", "",
		"request_no,needed_on,status,location_name,line_count,total_value,note")
	assertCSVHeader(t, e, m+"/purchase-orders/export.csv", "",
		"order_no,supplier_name,status,location_name,line_count,total_value,note")
	assertCSVHeader(t, e, "/api/v1/contract-prices/export.csv", "",
		"supplier_name,item_code,item_name,price,valid_from,valid_to,active")
	assertCSVHeader(t, e, "/api/v1/companies/"+e.w.companyStr+"/procurement-central-items/export.csv", "",
		"item_code")
}

// TestInventoryExportOthersHeaders — baris pertama 5 template + konsinyasi
// settlement (literal dipin) + 3 ekspor kunci JSON list pasangan + sisanya.
func TestInventoryExportOthersHeaders(t *testing.T) {
	e := opsSetup(t, "expothers", "+62811100512")
	m := "/api/v1/merchants/" + e.w.merchantStr
	// 5 template exports (kontrak literal).
	assertCSVHeader(t, e, m+"/stock-levels/export.csv", "",
		"item_code,location_code,min_qty,max_qty")
	assertCSVHeader(t, e, m+"/fridges/export.csv", "",
		"name,location_code,kind,temp_min,temp_max")
	assertCSVHeader(t, e, m+"/emergency-kits/export.csv", "",
		"kit_code,item_code,standard_qty")
	assertCSVHeader(t, e, m+"/item-barcodes/export.csv", "",
		"barcode,item_code,kind")
	assertCSVHeader(t, e, "/api/v1/companies/"+e.w.companyStr+"/procurement-central-items/export.csv", "",
		"item_code")
	// konsinyasi settlement — kunci LIST P3 T5 dipin (literal).
	assertCSVHeader(t, e, m+"/consignment-settlements/export.csv", "",
		"settlement_no,supplier_name,period_start,period_end,total_qty,total_amount,status")
	// 3 ekspor dengan header = kunci baris JSON list pasangan.
	assertCSVHeader(t, e, m+"/consignment/report/export.csv", "?from=2026-01-01&to=2026-12-31",
		"supplier_id,supplier_name,item_id,item_name,qty,value")
	assertCSVHeader(t, e, m+"/inter-merchant-transfers/export.csv", "",
		"id,company_id,from_merchant_id,to_merchant_id,from_location_id,to_location_id,imt_no,status,note,sent_at,sent_by,received_at,received_by,received_on,created_at,row_version")
	assertCSVHeader(t, e, m+"/repacks/export.csv", "",
		"id,merchant_id,out_location_id,in_location_id,status,note,posted_at,void_reason,created_at,row_version")
	// Sisanya — header kontrak literal Task 3.
	assertCSVHeader(t, e, m+"/material-requests/export.csv", "",
		"request_no,unit_location_name,status,created_at,item_count,note")
	assertCSVHeader(t, e, m+"/stock-counts/export.csv", "",
		"count_date,location_name,status,total_lines,variance_lines,note")
	assertCSVHeader(t, e, m+"/fridge-temp-logs/export.csv", "",
		"logged_at,fridge_name,temperature,out_of_range,note,taken_by_name")
	assertCSVHeader(t, e, m+"/stock/ops-history/export.csv", "",
		"created_at,kind,item_code,item_name,location_name,qty_delta,source,reason,created_by_name")
}

// TestInventoryExportOthersRows — stock-levels (2 level ter-seed) dan
// stock-counts (2 opname ter-seed): jumlah baris + isi kolom kunci.
func TestInventoryExportOthersRows(t *testing.T) {
	ctx := context.Background()
	e := opsSetup(t, "exprows", "+62811100513")
	// Dua stock_level: item utama @ gudang ops (min 10 max 20) dan @ apotek
	// ops (min 5 max 8) — pola INSERT inventory_list_test.go.
	tx := stockRuntimeTx(t, ctx, e.w.pool, e.w.companyStr, e.w.merchantStr)
	for _, lv := range []struct {
		loc string
		min string
		max string
	}{
		{e.w.location.String(), "10", "20"},
		{e.loc2.String(), "5", "8"},
	} {
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.stock_level (company_id, merchant_id, location_id, item_id, min_qty, max_qty)
			VALUES ($1,$2,$3,$4,$5,$6)`,
			e.w.companyStr, e.w.merchantStr, lv.loc, e.w.item, lv.min, lv.max); err != nil {
			t.Fatalf("insert stock_level: %v", err)
		}
	}
	// Dua stock_count: 1 draft + 1 posted — uq_stock_count_draft melarang dua
	// draft per lokasi (000071:195); posted wajib posted_at/posted_by terisi.
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.stock_count
			(company_id, merchant_id, location_id, count_date, status, note, created_by)
		VALUES ($1,$2,$3,'yesterday'::date,'draft','opname uji draft',$4)`,
		e.w.companyStr, e.w.merchantStr, e.w.location, e.w.user); err != nil {
		t.Fatalf("insert stock_count draft: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.stock_count
			(company_id, merchant_id, location_id, count_date, status, note, created_by, posted_at, posted_by)
		VALUES ($1,$2,$3,'today'::date,'posted','opname uji posted',$4, now(), $4)`,
		e.w.companyStr, e.w.merchantStr, e.w.location, e.w.user); err != nil {
		t.Fatalf("insert stock_count posted: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit seeds: %v", err)
	}
	// Saldo available di kedua lokasi (query stock-levels hanya menampilkan
	// slot dengan qty_on_hand > 0 bila tanpa chip/below_min).
	lot := opsSeedLot(t, ctx, e, "LOT-EXP2", opsED(200))
	opsSeedBalanceAt(t, ctx, e, e.w.location, lot, "purchase", 5000)
	opsSeedBalanceAt(t, ctx, e, e.loc2, lot, "purchase", 3000)

	m := "/api/v1/merchants/" + e.w.merchantStr
	rec := csvRequest(t, e, m+"/stock-levels/export.csv", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET levels export: %d %s", rec.Code, rec.Body.String())
	}
	lines := csvLines(t, rec.Body.Bytes())
	if len(lines) != 3 { // header + 2 rows
		t.Fatalf("levels csv rows: %d (%v)", len(lines), lines)
	}
	// Kolom template item_code,location_code,min_qty,max_qty; numerik mengikuti
	// konvensi numericExact (skala 3) dari insert "10"/"20".
	if joinCSV(lines[1]) != "ITM-OPS,GUD-OPS,10.000,20.000" {
		t.Fatalf("levels row 1: %v", lines[1])
	}
	if joinCSV(lines[2]) != "ITM-OPS,APK-OPS,5.000,8.000" {
		t.Fatalf("levels row 2: %v", lines[2])
	}
	if got := rec.Header().Get("X-Rows-Count"); got != "2" {
		t.Fatalf("levels X-Rows-Count: %s (want 2)", got)
	}

	rec = csvRequest(t, e, m+"/stock-counts/export.csv", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET counts export: %d %s", rec.Code, rec.Body.String())
	}
	lines = csvLines(t, rec.Body.Bytes())
	if len(lines) != 3 { // header + 2 rows
		t.Fatalf("counts csv rows: %d (%v)", len(lines), lines)
	}
	// count_date,location_name,status,total_lines,variance_lines,note;
	// urutan list = created_at DESC (posted hari ini lebih dulu dari draft).
	if lines[1][2] != "posted" || lines[1][3] != "0" || lines[1][4] != "0" {
		t.Fatalf("counts row 1: %v", lines[1])
	}
	if lines[2][2] != "draft" || lines[2][3] != "0" || lines[2][4] != "0" {
		t.Fatalf("counts row 2: %v", lines[2])
	}
	if got := rec.Header().Get("X-Rows-Count"); got != "2" {
		t.Fatalf("counts X-Rows-Count: %s (want 2)", got)
	}
}
