//go:build integration

package server

// Tests for the shared CSV module and the gudang export endpoints (plan
// 2026-12-05-gudang-p2-api-ekspor-impor Task 2, spec r4 §5.2). HTTP-level
// integration tests reuse the stock-ops test world (opsSetup + stock ledger
// helpers, stock_ops_test.go).

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"
)

// TestCsvFilename — "<entitas>-<YYYYMMDDTHHmm>.csv" dari waktu zona merchant
// (kontrak literal: 2026-12-06 09:41 → saldo-stok-20261206T0941.csv).
func TestCsvFilename(t *testing.T) {
	loc := time.FixedZone("UJI", 7*3600)
	ts := time.Date(2026, 12, 6, 9, 41, 0, 0, loc)
	if got := csvFilename("saldo-stok", ts); got != "saldo-stok-20261206T0941.csv" {
		t.Fatalf("csvFilename: %s (want saldo-stok-20261206T0941.csv)", got)
	}
}

// csvRequest sends an authenticated tenant GET and returns the raw recorder
// (CSV body + response headers).
func csvRequest(t *testing.T, e *opsEnv, path, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path+query, nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("X-Company-ID", e.w.companyStr)
	req.Header.Set("X-Merchant-ID", e.w.merchantStr)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

// csvLines parses the recorder body as CSV records.
func csvLines(t *testing.T, body []byte) [][]string {
	t.Helper()
	recs, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	return recs
}

// TestInventoryExportStockHeaders — baris pertama CSV persis header koma
// template saldo awal; Content-Disposition cocok pola nama file; X-Rows-Count
// = jumlah baris data.
func TestInventoryExportStockHeaders(t *testing.T) {
	ctx := context.Background()
	e := opsSetup(t, "expstock", "+62811100501")
	lot := opsSeedLot(t, ctx, e, "LOT-EXP", opsED(200))
	opsSeedBalanceAt(t, ctx, e, e.w.location, lot, "purchase", 7500)

	rec := csvRequest(t, e, "/api/v1/merchants/"+e.w.merchantStr+"/stock/export.csv", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET export.csv: %d %s", rec.Code, rec.Body.String())
	}
	lines := csvLines(t, rec.Body.Bytes())
	wantHeader := "item_code,location_code,batch_no,exp_date,qty,unit_code,source,unit_cost,serials"
	if len(lines) != 2 || lines[0] == nil || joinCSV(lines[0]) != wantHeader {
		t.Fatalf("csv header/body: %v (want %q + 1 data row)", lines, wantHeader)
	}
	if got := rec.Header().Get("Content-Disposition"); !regexp.MustCompile(
		`^attachment; filename="saldo-stok-\d{8}T\d{4}\.csv"$`).MatchString(got) {
		t.Fatalf("Content-Disposition: %s", got)
	}
	if got := rec.Header().Get("X-Rows-Count"); got != "1" {
		t.Fatalf("X-Rows-Count: %s (want 1)", got)
	}
}

// joinCSV re-joins one parsed CSV record (round-trip check that the header
// line is byte-exact: comma separator, no quoting surprises).
func joinCSV(rec []string) string {
	out := ""
	for i, f := range rec {
		if i > 0 {
			out += ","
		}
		out += f
	}
	return out
}

// TestInventoryExportFollowsFilter — jumlah baris ekspor = meta.total list
// pasangannya dengan filter sama (status=draft pada goods-receipts).
func TestInventoryExportFollowsFilter(t *testing.T) {
	ctx := context.Background()
	e := opsSetup(t, "expfilter", "+62811100502")
	tx := stockRuntimeTx(t, ctx, e.w.pool, e.w.companyStr, e.w.merchantStr)
	for i, st := range []string{"draft", "draft", "void"} { // source='program' tanpa supplier sah (chk_goods_receipt_supplier
		// 000071:132 — purchase/consignment saja yang wajib supplier);
		// status ≠ draft wajib posted_at terisi (chk_goods_receipt_posted).
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.goods_receipt
				(company_id, merchant_id, location_id, source, received_on, status, receipt_no, note, created_by, posted_at, void_reason)
			VALUES ($1,$2,$3,'program',CURRENT_DATE,$4,$5,'uji ekspor',$6,
			        CASE WHEN $4 = 'draft' THEN NULL ELSE now() END,
			        CASE WHEN $4 = 'void' THEN 'uji batal' ELSE NULL END)`,
			e.w.companyStr, e.w.merchantStr, e.w.location, st,
			fmt.Sprintf("GR-EXP-%d", i), e.w.user); err != nil {
			t.Fatalf("insert goods_receipt %s: %v", st, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit seeds: %v", err)
	}

	rec := csvRequest(t, e, "/api/v1/merchants/"+e.w.merchantStr+"/goods-receipts/export.csv", "?status=draft")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET receipts export: %d %s", rec.Code, rec.Body.String())
	}
	lines := csvLines(t, rec.Body.Bytes())
	if len(lines) != 3 { // header + 2 data rows
		t.Fatalf("filtered csv rows: %d (%v)", len(lines), lines)
	}
	if got := rec.Header().Get("X-Rows-Count"); got != "2" {
		t.Fatalf("X-Rows-Count: %s (want 2)", got)
	}

	status, out := opsRequest(t, e, http.MethodGet,
		"/api/v1/merchants/"+e.w.merchantStr+"/goods-receipts?status=draft&limit=10&offset=0", nil)
	if status != http.StatusOK {
		t.Fatalf("GET list: %d %v", status, out)
	}
	meta, _ := out["meta"].(map[string]any)
	if meta["total"] != float64(2) {
		t.Fatalf("list meta.total: %v (want 2)", meta["total"])
	}
}
