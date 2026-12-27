//go:build integration

package server_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestCashierAccounts_* — API daftar tagihan kasir (plan-04 Task 1, spec
// 2026-12-23-kasir-rajal-v1 §T.4f/§T.5): filter status/tanggal, cari nomor
// dokumen RT-/BK-, cacah per status, paginasi, format uang 2 desimal.

var accMRNSeq atomic.Int64

// accList GETs /cashier/accounts with the given query string.
func accList(t *testing.T, e *qeEnv, qs string) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e, http.MethodGet, "/api/v1/cashier/accounts"+qs, nil)
}

// accRows extracts the rows slice of a list response data.
func accRows(t *testing.T, data map[string]any) []map[string]any {
	t.Helper()
	arr, _ := data["rows"].([]any)
	rows := make([]map[string]any, 0, len(arr))
	for _, v := range arr {
		m, _ := v.(map[string]any)
		if m == nil {
			t.Fatalf("row bukan objek: %v", v)
		}
		rows = append(rows, m)
	}
	return rows
}

// accIDs returns the admission_id list of rows.
func accIDs(rows []map[string]any) []string {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r["admission_id"].(string))
	}
	return ids
}

// accCounts reads the counts object as int map.
func accCounts(t *testing.T, data map[string]any) map[string]int {
	t.Helper()
	m, _ := data["counts"].(map[string]any)
	if m == nil {
		t.Fatalf("missing counts: %v", data)
	}
	out := map[string]int{}
	for k, v := range m {
		out[k] = int(v.(float64))
	}
	return out
}

// accSetStatus flips an admission's status directly (SQL) — status kunjungan
// tidak punya endpoint transisi di sini.
func accSetStatus(t *testing.T, e *qeEnv, admissionID, status string) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		"UPDATE operations.admission SET status = $2 WHERE id = $1", admissionID, status); err != nil {
		t.Fatalf("set admission status: %v", err)
	}
}

// accVoidSecondCharge voids the charge of the given amount on the visit
// (billing.invoice.create — owner punya) dan asserts 200.
func accVoidSecondCharge(t *testing.T, e *qeEnv, admissionID, amount string) {
	t.Helper()
	data := bilAdmissionBilling(t, e, admissionID)
	arr, _ := data["charges"].([]any)
	for _, v := range arr {
		ch := v.(map[string]any)
		if ch["status"] != "active" {
			continue
		}
		splits, _ := ch["splits"].([]any)
		for _, sv := range splits {
			sp := sv.(map[string]any)
			if sp["party"] == "patient" && sp["amount"] == amount {
				st, out := qeRequest(t, e, http.MethodPost,
					"/api/v1/charges/"+ch["id"].(string)+"/void", map[string]any{"reason": "salah entri"})
				payMapData(t, st, out, http.StatusOK)
				return
			}
		}
	}
	t.Fatalf("charge %s tidak ditemukan pada %v", amount, data["charges"])
}

// accSeedVisit seeds one person+visit with one API charge of amount.
func accSeedVisit(t *testing.T, e *qeEnv, label, name, amount string) (string, string) {
	t.Helper()
	personID, admissionID := bilNewPersonAndVisit(t, e, label, name)
	payChargeAPI(t, e, admissionID, label, amount)
	return personID, admissionID
}

// accPay posts one single-method cash payment of amount to the visit.
func accPay(t *testing.T, e *qeEnv, admissionID, amount string) {
	t.Helper()
	methods := payMethods(t, e)
	status, out := payPostPayment(t, e, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", amount, nil)},
		"request_id": payReqID(),
	})
	payMapData(t, status, out, http.StatusCreated)
}

// accSeedTwoChargeVisit seeds one person+visit billed by TWO items on ONE
// default price list (185.000 + 35.000) — dua list default berbeda membuat
// recompute akun menghitung ulang charge lama dengan list baru (price_missing).
func accSeedTwoChargeVisit(t *testing.T, e *qeEnv, label, name string) (string, string) {
	t.Helper()
	personID, admissionID := bilNewPersonAndVisit(t, e, label, name)
	itemA := plCreateItem(t, e, "BILX-"+label+"A", "consultation")
	itemB := plCreateItem(t, e, "BILX-"+label+"B", "consultation")
	compA := plCreateComponent(t, e, "BILXC-"+label+"A")
	compB := plCreateComponent(t, e, "BILXC-"+label+"B")
	listID := plCreateList(t, e, "BILLX-"+label, "", "", "")
	if st, out := plSetPrice(t, e, listID, itemA, plToday(e, 0), map[string]string{compA: "185000.00"}); st != http.StatusOK {
		t.Fatalf("set price A = %d %v", st, out)
	}
	if st, out := plSetPrice(t, e, listID, itemB, plToday(e, 0), map[string]string{compB: "35000.00"}); st != http.StatusOK {
		t.Fatalf("set price B = %d %v", st, out)
	}
	st, out := qeRequest(t, e, http.MethodPatch, "/api/v1/merchants/"+e.merchantID+"/billing-profile",
		map[string]any{"default_price_list_id": listID})
	payMapData(t, st, out, http.StatusOK)
	for _, itemID := range []string{itemA, itemB} {
		st, out := qeRequest(t, e, http.MethodPost, "/api/v1/admissions/"+admissionID+"/charges",
			map[string]any{"service_item_id": itemID, "quantity": "1"})
		payMapData(t, st, out, http.StatusCreated)
	}
	return personID, admissionID
}

// TestCashierAccounts_FilterAndCounts — @AC-24 status all + 4 bucket tepat,
// discharged tetap tampil, filter tanggal/paginasi, validasi dan 403.
func TestCashierAccounts_FilterAndCounts(t *testing.T) {
	w := kasNewWorld(t, "acc.filter")
	payOpenSession(t, w)

	_, admUnpaid := accSeedVisit(t, w.qeEnv, "ACC1", "Pasien Acc Belum Bayar", "185000.00")
	_, admPartial := accSeedVisit(t, w.qeEnv, "ACC2", "Pasien Acc Sebagian", "185000.00")
	accPay(t, w.qeEnv, admPartial, "100000.00")
	_, admPaid := accSeedVisit(t, w.qeEnv, "ACC3", "Pasien Acc Lunas", "185000.00")
	accPay(t, w.qeEnv, admPaid, "185000.00")
	// Lebih bayar: 185.000 + 35.000 dibayar penuh, lalu void 35.000 pasca-lunas
	// → patient_total 185.000 − paid 220.000 = −35.000 (pola R2.10).
	_, admOver := accSeedTwoChargeVisit(t, w.qeEnv, "ACC4", "Pasien Acc Lebih Bayar")
	accPay(t, w.qeEnv, admOver, "220000.00")
	accVoidSecondCharge(t, w.qeEnv, admOver, "35000.00")

	status, out := accList(t, w.qeEnv, "?status=all")
	data := payMapData(t, status, out, http.StatusOK)
	if int(data["total"].(float64)) != 4 {
		t.Fatalf("total = %v, want 4", data["total"])
	}
	counts := accCounts(t, data)
	if counts["all"] != 4 || counts["unpaid"] != 1 || counts["partial"] != 1 ||
		counts["paid"] != 1 || counts["overpaid"] != 1 {
		t.Fatalf("counts = %v", counts)
	}

	// masing-masing filter mengembalikan tepat satu kunjungan yang benar.
	for wantStatus, wantID := range map[string]string{
		"unpaid": admUnpaid, "partial": admPartial, "paid": admPaid, "overpaid": admOver,
	} {
		st, o := accList(t, w.qeEnv, "?status="+wantStatus)
		d := payMapData(t, st, o, http.StatusOK)
		rows := accRows(t, d)
		if len(rows) != 1 || rows[0]["admission_id"] != wantID {
			t.Fatalf("filter %s = %v, want [%s]", wantStatus, accIDs(rows), wantID)
		}
		if rows[0]["status"] != wantStatus {
			t.Fatalf("row status = %v, want %s", rows[0]["status"], wantStatus)
		}
	}

	// kunjungan discharged belum lunas tetap muncul di filter unpaid.
	accSetStatus(t, w.qeEnv, admUnpaid, "discharged")
	st, o := accList(t, w.qeEnv, "?status=unpaid")
	d := payMapData(t, st, o, http.StatusOK)
	rows := accRows(t, d)
	if len(rows) != 1 || rows[0]["admission_id"] != admUnpaid || rows[0]["admission_status"] != "discharged" {
		t.Fatalf("discharged unpaid rows = %v", accIDs(rows))
	}

	// tanpa status param = all.
	st, o = accList(t, w.qeEnv, "")
	d = payMapData(t, st, o, http.StatusOK)
	if int(d["total"].(float64)) != 4 {
		t.Fatalf("total tanpa status = %v, want 4", d["total"])
	}

	// status tidak valid → 400.
	st, o = accList(t, w.qeEnv, "?status=bogus")
	if st != http.StatusBadRequest || o["error"] != "invalid status" {
		t.Fatalf("status bogus = %d %v", st, o)
	}

	// filter tanggal: kunjungan kemarin keluar bila from=hari ini.
	yesterday := time.Now().In(timeUTCJakarta()).AddDate(0, 0, -1)
	if _, err := w.pool.Exec(context.Background(),
		"UPDATE operations.admission SET admission_at = $2 WHERE id = $1", admUnpaid, yesterday); err != nil {
		t.Fatalf("set admission_at: %v", err)
	}
	today := payJakartaToday(t)
	st, o = accList(t, w.qeEnv, "?from="+today)
	d = payMapData(t, st, o, http.StatusOK)
	if int(d["total"].(float64)) != 3 {
		t.Fatalf("total from=today = %v, want 3", d["total"])
	}
	for _, id := range accIDs(accRows(t, d)) {
		if id == admUnpaid {
			t.Fatalf("kunjungan kemarin masih muncul dengan from=today")
		}
	}
	if c := accCounts(t, d); c["all"] != 3 {
		t.Fatalf("counts mengikuti filter tanggal = %v", c)
	}

	// from > to → 400.
	st, o = accList(t, w.qeEnv, "?from="+today+"&to="+payJakartaYesterday(t))
	if st != http.StatusBadRequest || o["error"] != "invalid date range" {
		t.Fatalf("from>to = %d %v", st, o)
	}
	// format tanggal salah → 400.
	st, o = accList(t, w.qeEnv, "?from=2026/01/01")
	if st != http.StatusBadRequest || o["error"] != "invalid date format" {
		t.Fatalf("format tanggal = %d %v", st, o)
	}

	// paginasi: offset=1&limit=2 → baris ke-2..3, total tetap 4.
	st, o = accList(t, w.qeEnv, "?offset=1&limit=2")
	d = payMapData(t, st, o, http.StatusOK)
	rows = accRows(t, d)
	if int(d["total"].(float64)) != 4 || len(rows) != 2 {
		t.Fatalf("paginasi total=%v len=%d", d["total"], len(rows))
	}
	for _, id := range accIDs(rows) {
		if id == admUnpaid {
			t.Fatalf("paginasi memuat kunjungan terlama: %v", accIDs(rows))
		}
	}

	// limit=0 → default 20 (semua baris kembali).
	st, o = accList(t, w.qeEnv, "?limit=0")
	d = payMapData(t, st, o, http.StatusOK)
	if len(accRows(t, d)) != 4 {
		t.Fatalf("limit=0 rows = %d, want 4", len(accRows(t, d)))
	}

	// user tanpa billing.invoice.view dan cashier.payment.create → 403.
	token := kasRestrictedToken(t, w, "acc-noperm")
	st, _ = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/accounts",
		token, w.companyID, w.merchantID, nil)
	if st != http.StatusForbidden {
		t.Fatalf("tanpa izin = %d, want 403", st)
	}
}

// timeUTCJakarta loads Asia/Jakarta for the test file.
func timeUTCJakarta() *time.Location {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	return loc
}

// payJakartaYesterday is yesterday's date in Asia/Jakarta.
func payJakartaYesterday(t *testing.T) string {
	t.Helper()
	return time.Now().In(timeUTCJakarta()).AddDate(0, 0, -1).Format("2006-01-02")
}

// TestCashierAccounts_Search — @AC-53 cari nomor dokumen RT-/BK- (dengan dan
// tanpa prefiks), nama, RM, visit_no; dokumen merchant kedua tidak bocor;
// q > 64 dipotong; q tidak cocok → rows kosong (bukan 404).
func TestCashierAccounts_Search(t *testing.T) {
	w := kasNewWorld(t, "acc.search")
	payOpenSession(t, w)

	personA, admA := accSeedVisit(t, w.qeEnv, "ACSA", "Siti Rahmawati Acc A", "185000.00")
	accPay(t, w.qeEnv, admA, "185000.00")
	summary := paySummary(t, w.qeEnv, admA)
	payments, _ := summary["payments"].([]any)
	if len(payments) == 0 {
		t.Fatalf("kwitansi tidak ada pada summary: %v", summary["payments"])
	}
	docNo, _ := payments[0].(map[string]any)["doc_no"].(string)
	if !strings.HasPrefix(docNo, "RT-") {
		t.Fatalf("doc_no = %q, want RT-…", docNo)
	}

	_, admB := accSeedVisit(t, w.qeEnv, "ACSB", "Budi Santoso Acc B", "185000.00")
	mrnA := fmt.Sprintf("00-12-45-%04d", accMRNSeq.Add(1))
	if _, err := w.pool.Exec(context.Background(),
		"UPDATE core.person SET medical_record_no = $2 WHERE id = $1", personA, mrnA); err != nil {
		t.Fatalf("set mrn A: %v", err)
	}
	visitNoA := "MRGT-ACSA-1"

	// nomor dokumen BK (cash_out) via INSERT langsung — kolom literal DDL
	// 000142 (touches_cash=false → session_id NULL).
	if _, err := w.pool.Exec(context.Background(), `
		INSERT INTO operations.payment (company_id, merchant_id, admission_id, person_id, touches_cash,
			doc_kind, doc_no, tx_day, total_received, total_tendered, request_id, recorded_by)
		VALUES ($1,$2,$3,$4,false,'cash_out','BK-20261223-0007',$5,50000,50000,gen_random_uuid(),$6)`,
		w.companyID, w.merchantID, admB, personA, payJakartaToday(t), w.userID); err != nil {
		t.Fatalf("seed payment BK: %v", err)
	}

	assertRows := func(qs, wantID string, wantLen int) {
		t.Helper()
		st, o := accList(t, w.qeEnv, "?q="+url.QueryEscape(qs))
		d := payMapData(t, st, o, http.StatusOK)
		rows := accRows(t, d)
		if len(rows) != wantLen {
			t.Fatalf("q=%q rows = %v, want %d baris", qs, accIDs(rows), wantLen)
		}
		if wantLen == 1 && rows[0]["admission_id"] != wantID {
			t.Fatalf("q=%q = %v, want [%s]", qs, accIDs(rows), wantID)
		}
		if wantLen == 0 && int(d["total"].(float64)) != 0 {
			t.Fatalf("q=%q total = %v, want 0", qs, d["total"])
		}
	}

	assertRows(docNo, admA, 1)                            // nomor lengkap
	assertRows(strings.TrimPrefix(docNo, "RT-"), admA, 1) // tanpa prefiks
	assertRows("Budi Santoso Acc B", admB, 1)             // nama pasien B
	assertRows(mrnA, admA, 1)                             // medical_record_no
	assertRows(visitNoA, admA, 1)                         // visit_no
	assertRows("BK-20261223-0007", admB, 1)               // BK lengkap
	assertRows("20261223-0007", admB, 1)                  // BK tanpa prefiks
	assertRows(strings.Repeat("a", 65), "", 0)            // 65 karakter → dipotong, tanpa error
	assertRows("zz-tidak-ada-xyz", "", 0)                 // tidak cocok → rows kosong

	// dokumen merchant kedua tidak muncul di merchant pertama.
	ctx := context.Background()
	mid2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "kasir-acc-2")
	env2 := &qeEnv{pool: w.pool, router: w.router, companyID: w.companyID, merchantID: mid2, token: w.token}
	person2, adm2 := bilNewPersonAndVisit(t, env2, "ACS2", "Pasien Acc Merchant 2")
	payChargeAPI(t, env2, adm2, "ACS2", "50000.00")
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO operations.payment (company_id, merchant_id, admission_id, person_id, touches_cash,
			doc_kind, doc_no, tx_day, total_received, total_tendered, request_id, recorded_by)
		VALUES ($1,$2,$3,$4,false,'receipt',$5,$6,50000,50000,gen_random_uuid(),$7)`,
		w.companyID, mid2, adm2, person2, docNo, payJakartaToday(t), w.userID); err != nil {
		t.Fatalf("seed payment merchant 2: %v", err)
	}
	// doc_no merchant kedua identik dengan merchant pertama (urutan per merchant).
	st, o := accList(t, w.qeEnv, "?q="+docNo)
	d := payMapData(t, st, o, http.StatusOK)
	rows := accRows(t, d)
	if len(rows) != 1 || rows[0]["admission_id"] != admA {
		t.Fatalf("q doc lintas merchant = %v, want [%s]", accIDs(rows), admA)
	}

	// asersi visit_at: RFC3339 ber-offset +07:00, visit_date = tanggal visit_at.
	if _, err := time.Parse("2006-01-02T15:04:05-07:00", rows[0]["visit_at"].(string)); err != nil {
		t.Fatalf("visit_at bukan RFC3339: %v", rows[0]["visit_at"])
	}
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\+07:00$`).MatchString(rows[0]["visit_at"].(string)) {
		t.Fatalf("visit_at bukan offset +07:00: %v", rows[0]["visit_at"])
	}
	if rows[0]["visit_date"] != rows[0]["visit_at"].(string)[:10] {
		t.Fatalf("visit_date %v != tanggal visit_at %v", rows[0]["visit_date"], rows[0]["visit_at"])
	}
}

// TestCashierAccounts_AmountFormat — @AC-24 uang string 2 desimal (termasuk
// negatif) dan sen: balance 0.25 (< 1.00) = paid, bukan overpaid (§T.5).
func TestCashierAccounts_AmountFormat(t *testing.T) {
	w := kasNewWorld(t, "acc.fmt")
	payOpenSession(t, w)

	_, admUnpaid := accSeedVisit(t, w.qeEnv, "ACCF1", "Pasien Acc Format Belum", "185000.00")
	_, admOver := accSeedTwoChargeVisit(t, w.qeEnv, "ACCF2", "Pasien Acc Format Lebih")
	accPay(t, w.qeEnv, admOver, "220000.00")
	accVoidSecondCharge(t, w.qeEnv, admOver, "35000.00")
	_, admSen := bilNewPersonAndVisit(t, w.qeEnv, "ACCF3", "Pasien Acc Format Sen")

	// tagihan sen via SQL langsung (charge + split patient) pada admSen.
	itemID := plCreateItem(t, w.qeEnv, "BILSEN-ACCF", "consultation")
	listID := plCreateList(t, w.qeEnv, "BILSEN-ACCF", "", "", "")
	var acctID string
	if err := w.pool.QueryRow(context.Background(),
		"INSERT INTO operations.billing_account (company_id, merchant_id, admission_id) VALUES ($1,$2,$3) RETURNING id::text",
		w.companyID, w.merchantID, admSen).Scan(&acctID); err != nil {
		t.Fatalf("seed account sen: %v", err)
	}
	var chargeID string
	if err := w.pool.QueryRow(context.Background(),
		"INSERT INTO operations.charge (company_id, merchant_id, account_id, admission_id, service_item_id, quantity, service_date) VALUES ($1,$2,$3,$4,$5,1,CURRENT_DATE) RETURNING id::text",
		w.companyID, w.merchantID, acctID, admSen, itemID).Scan(&chargeID); err != nil {
		t.Fatalf("seed charge sen: %v", err)
	}
	if _, err := w.pool.Exec(context.Background(),
		"INSERT INTO operations.charge_split (company_id, merchant_id, charge_id, seq, party, coverage, price_list_id, unit_amount, gross_amount, amount) VALUES ($1,$2,$3,1,'patient','uncovered',$4,150309.25,150309.25,150309.25)",
		w.companyID, w.merchantID, chargeID, listID); err != nil {
		t.Fatalf("seed split sen: %v", err)
	}
	accPay(t, w.qeEnv, admSen, "150309")

	st, o := accList(t, w.qeEnv, "?status=all")
	data := payMapData(t, st, o, http.StatusOK)
	rows := accRows(t, data)
	byID := map[string]map[string]any{}
	for _, r := range rows {
		byID[r["admission_id"].(string)] = r
	}
	if r := byID[admUnpaid]; r["patient_total"] != "185000.00" || r["balance"] != "185000.00" {
		t.Fatalf("unpaid = %v / %v, want 185000.00", r["patient_total"], r["balance"])
	}
	if r := byID[admOver]; r["patient_total"] != "185000.00" || r["balance"] != "-35000.00" {
		t.Fatalf("overpaid = %v / %v, want -35000.00", r["patient_total"], r["balance"])
	}
	if r := byID[admSen]; r["status"] != "paid" || r["patient_total"] != "150309.25" || r["balance"] != "0.25" {
		t.Fatalf("sen = status %v, %v / %v, want paid 150309.25 / 0.25", r["status"], r["patient_total"], r["balance"])
	}
}

// TestCashierAccounts_ReceiptPaymentID — receipt_payment_id baris daftar
// (spec §T.4(f) diamend 27 Des, KEPUTUSAN USER 26 Des 22.30): lunas = id
// kwitansi terakhir yang belum dibatalkan; unpaid = null; kwitansi dibatalkan
// → null lagi.
func TestCashierAccounts_ReceiptPaymentID(t *testing.T) {
	w := kasNewWorld(t, "acc.rpid")
	payOpenSession(t, w)

	// SATU list default untuk kedua kunjungan — dua list membuat recompute
	// saat void menghitung ulang charge dengan list baru (price_missing,
	// pola accSeedTwoChargeVisit).
	listID := plCreateList(t, w.qeEnv, "BILACCR", "", "", "")
	itemID := plCreateItem(t, w.qeEnv, "BILACCR-ITEM", "consultation")
	compID := plCreateComponent(t, w.qeEnv, "BILACCR-COMP")
	if st, out := plSetPrice(t, w.qeEnv, listID, itemID, plToday(w.qeEnv, 0), map[string]string{compID: "185000.00"}); st != http.StatusOK {
		t.Fatalf("set price = %d %v", st, out)
	}
	if st, out := qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/merchants/"+w.merchantID+"/billing-profile",
		map[string]any{"default_price_list_id": listID}); st != http.StatusOK {
		t.Fatalf("set default list = %d %v", st, out)
	}

	_, admPaid := bilNewPersonAndVisit(t, w.qeEnv, "ACCR1", "Pasien Acc Kwitansi")
	_, admUnpaid := bilNewPersonAndVisit(t, w.qeEnv, "ACCR2", "Pasien Acc Kwitansi Belum")
	for _, adm := range []string{admPaid, admUnpaid} {
		st, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/admissions/"+adm+"/charges",
			map[string]any{"service_item_id": itemID, "quantity": "1"})
		payMapData(t, st, out, http.StatusCreated)
	}

	methods := payMethods(t, w.qeEnv)
	status, out := payPostPayment(t, w.qeEnv, admPaid, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	data := payMapData(t, status, out, http.StatusCreated)
	payment, _ := data["payment"].(map[string]any)
	if payment == nil || payment["id"] == nil {
		t.Fatalf("payment response = %v, want data.payment.id", data)
	}
	paymentID := payment["id"].(string)

	// baris lunas membawa id kwitansi; baris unpaid null.
	st, o := accList(t, w.qeEnv, "?status=all")
	d := payMapData(t, st, o, http.StatusOK)
	byID := map[string]map[string]any{}
	for _, r := range accRows(t, d) {
		byID[r["admission_id"].(string)] = r
	}
	if got := byID[admPaid]["receipt_payment_id"]; got != paymentID {
		t.Fatalf("paid receipt_payment_id = %v, want %v", got, paymentID)
	}
	if got := byID[admUnpaid]["receipt_payment_id"]; got != nil {
		t.Fatalf("unpaid receipt_payment_id = %v, want null", got)
	}

	// kwitansi dibatalkan → null lagi (status akun kembali unpaid — paid kosong).
	st, o = voidPost(t, w.qeEnv, paymentID, map[string]any{"reason_id": voidReasonID(t, w.qeEnv)})
	payMapData(t, st, o, http.StatusOK)
	st, o = accList(t, w.qeEnv, "?status=all")
	d = payMapData(t, st, o, http.StatusOK)
	byID = map[string]map[string]any{}
	for _, r := range accRows(t, d) {
		byID[r["admission_id"].(string)] = r
	}
	if got := byID[admPaid]["receipt_payment_id"]; got != nil {
		t.Fatalf("voided receipt_payment_id = %v, want null", got)
	}
	if byID[admPaid]["status"] != "unpaid" {
		t.Fatalf("voided status = %v, want unpaid", byID[admPaid]["status"])
	}
}
