//go:build integration

package server_test

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestCashierPayment_* — API ringkasan + terima pembayaran + topup uang muka
// + nomor harian (plan-03 Task 1, spec 2026-12-23-kasir-rajal-v1 §T.4b/§T.5).

var payReqSeq atomic.Int64

// payReqID mints a fresh UUID-shaped request_id.
func payReqID() string {
	return fmt.Sprintf("99900000-0000-4000-8000-%012d", payReqSeq.Add(1))
}

// payJakartaToday is today's date (merchant timezone Asia/Jakarta).
func payJakartaToday(t *testing.T) string {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	y, m, d := time.Now().In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc).Format("2006-01-02")
}

// payOpenSession inserts one open cash session for the world user (SQL —
// pola plan-01) and returns its id.
func payOpenSession(t *testing.T, w *kasWorld) string {
	t.Helper()
	var id string
	if err := w.pool.QueryRow(context.Background(),
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opening_float, opened_day) VALUES ($1,$2,$3,'open',0,$4) RETURNING id::text",
		w.companyID, w.merchantID, w.userID, payJakartaToday(t)).Scan(&id); err != nil {
		t.Fatalf("open session: %v", err)
	}
	return id
}

// payChargeAPI creates the default price list + item and adds one charge of
// `amount` (qty 1) to the visit — the account is created by the first charge.
// env menentukan merchant pemilik master item (merchant kedua memakai env2).
func payChargeAPI(t *testing.T, env *qeEnv, admissionID, label, amount string) {
	t.Helper()
	_, itemID := bilDefaultList(t, env, label, amount)
	status, out := qeRequest(t, env, http.MethodPost, "/api/v1/admissions/"+admissionID+"/charges",
		map[string]any{"service_item_id": itemID, "quantity": "1"})
	payMapData(t, status, out, http.StatusCreated)
}

// paySeedSenCharge inserts charge + patient split directly (sen via SQL) and
// returns the account id.
func paySeedSenCharge(t *testing.T, w *kasWorld, admissionID, label, amount string) string {
	t.Helper()
	ctx := context.Background()
	itemID := plCreateItem(t, w.qeEnv, "BILSEN-"+label, "consultation")
	listID := plCreateList(t, w.qeEnv, "BILSEN-"+label, "", "", "")
	var acctID string
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO operations.billing_account (company_id, merchant_id, admission_id) VALUES ($1,$2,$3) RETURNING id::text",
		w.companyID, w.merchantID, admissionID).Scan(&acctID); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	var chargeID string
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO operations.charge (company_id, merchant_id, account_id, admission_id, service_item_id, quantity, service_date) VALUES ($1,$2,$3,$4,$5,1,CURRENT_DATE) RETURNING id::text",
		w.companyID, w.merchantID, acctID, admissionID, itemID).Scan(&chargeID); err != nil {
		t.Fatalf("seed charge: %v", err)
	}
	if _, err := w.pool.Exec(ctx,
		"INSERT INTO operations.charge_split (company_id, merchant_id, charge_id, seq, party, coverage, price_list_id, unit_amount, gross_amount, amount) VALUES ($1,$2,$3,1,'patient','uncovered',$4,$5,$5,$5)",
		w.companyID, w.merchantID, chargeID, listID, amount); err != nil {
		t.Fatalf("seed split: %v", err)
	}
	return acctID
}

// payMethods maps payment methods by code (id dari master — TIDAK hardcode).
func payMethods(t *testing.T, e *qeEnv) map[string]map[string]any {
	t.Helper()
	rows := kasList(t, e)
	byCode := map[string]map[string]any{}
	for _, row := range rows {
		byCode[row["code"].(string)] = row
	}
	return byCode
}

// payMethodBody builds one payment line for the method code.
func payMethodBody(methods map[string]map[string]any, code, amount string, rest map[string]any) map[string]any {
	line := map[string]any{"method_id": methods[code]["id"], "amount": amount}
	for k, v := range rest {
		line[k] = v
	}
	return line
}

// payDiscountReasonID returns one active master reason of category discount.
func payDiscountReasonID(t *testing.T, e *qeEnv) string {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/reasons", nil)
	if status != http.StatusOK {
		t.Fatalf("GET reasons = %d %v", status, out)
	}
	for _, row := range payDataSlice(t, out) {
		if row["category"] == "discount" && row["is_active"] == true {
			return row["id"].(string)
		}
	}
	t.Fatalf("no active discount reason")
	return ""
}

// paySummary GETs the cashier summary of one visit.
func paySummary(t *testing.T, e *qeEnv, admissionID string) map[string]any {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/admissions/"+admissionID, nil)
	return payMapData(t, status, out, http.StatusOK)
}

// payPostPayment posts a payment to one visit and asserts the given status.
func payPostPayment(t *testing.T, e *qeEnv, admissionID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e, http.MethodPost, "/api/v1/cashier/admissions/"+admissionID+"/payments", body)
}

// paySQLString reads one text scalar from SQL.
func paySQLString(t *testing.T, e *qeEnv, query string, args ...any) string {
	t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), query, args...).Scan(&s); err != nil {
		t.Fatalf("sql %q: %v", query, err)
	}
	return s
}

// paySub returns a nested map of data.
func paySub(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	if v == nil {
		v = map[string]any{}
	}
	return v
}

// TestCashierPayment_Summary — @AC-6 ringkasan §T.4b: due, status unpaid →
// paid (selisih sen) → partial → finalized tetap bisa dibayar, 404 lintas
// merchant.
func TestCashierPayment_Summary(t *testing.T) {
	w := kasNewWorld(t, "pay.sum")
	_, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "PAYS", "Pasien Kasir Summary")
	payChargeAPI(t, w.qeEnv, admissionID, "PAYS", "185000.00")

	sum := paySummary(t, w.qeEnv, admissionID)
	totals := paySub(sum, "totals")
	if totals["due"] != "185000.00" || sum["status"] != "unpaid" {
		t.Fatalf("totals/status = %v %v", totals, sum["status"])
	}
	if paySub(sum, "deposit")["balance"] != "0.00" {
		t.Fatalf("deposit = %v", sum["deposit"])
	}
	if paySub(sum, "session")["open"] != false {
		t.Fatalf("session = %v", sum["session"])
	}
	if arr, _ := sum["payments"].([]any); len(arr) != 0 {
		t.Fatalf("payments = %v", sum["payments"])
	}

	// visit kedua: tagihan sen 150309.25 → bayar 150309 → paid (selisih 0.25).
	_, admB := bilNewPersonAndVisit(t, w.qeEnv, "PAYS-B", "Pasien Kasir Sen")
	paySeedSenCharge(t, w, admB, "PAYSB", "150309.25")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)
	body := map[string]any{
		"lines":         []map[string]any{payMethodBody(methods, "cash", "150309.00", nil)},
		"request_id":    payReqID(),
		"deposit_apply": "0.00",
		"deposit_add":   "0.00",
	}
	status, out := payPostPayment(t, w.qeEnv, admB, body)
	data := payMapData(t, status, out, http.StatusCreated)
	if paySub(data, "summary")["status"] != "paid" {
		t.Fatalf("sen payment status = %v", data["summary"])
	}

	// visit ketiga: 150309.25 dibayar 150308 → partial (sisa 1.25).
	_, admC := bilNewPersonAndVisit(t, w.qeEnv, "PAYS-C", "Pasien Kasir Partial")
	paySeedSenCharge(t, w, admC, "PAYSC", "150309.25")
	body2 := map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "150308.00", nil)},
		"request_id": payReqID(),
	}
	status, out = payPostPayment(t, w.qeEnv, admC, body2)
	data = payMapData(t, status, out, http.StatusCreated)
	if paySub(data, "summary")["status"] != "partial" {
		t.Fatalf("partial status = %v", data["summary"])
	}

	// akun A di-finalize (SQL) → bayar sisanya tetap 201 dan paid (AC-6).
	if _, err := w.pool.Exec(context.Background(),
		"UPDATE operations.billing_account SET status='finalized', finalized_at=now(), patient_total=185000.00, payer_total=0.00 WHERE admission_id=$1",
		admissionID); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	body3 := map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	}
	status, out = payPostPayment(t, w.qeEnv, admissionID, body3)
	data = payMapData(t, status, out, http.StatusCreated)
	if paySub(data, "summary")["status"] != "paid" {
		t.Fatalf("finalized payment status = %v", data["summary"])
	}

	// kunjungan merchant lain → 404 admission not found.
	ctx := context.Background()
	mid2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "kasir-sum-2")
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/admissions/"+admissionID,
		w.token, w.companyID, mid2, nil)
	if status != http.StatusNotFound {
		t.Fatalf("cross merchant GET = %d %v", status, out)
	}
	if out["error"] != "admission not found" {
		t.Fatalf("error = %v", out["error"])
	}
}

// TestCashierPayment_MixedAndChange — @AC-1 pembayaran campuran 3 metode,
// kembalian tunai, doc_no RT-, session_id tersimpan di header + baris tunai.
func TestCashierPayment_MixedAndChange(t *testing.T) {
	w := kasNewWorld(t, "pay.mix")
	_, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "PAYM", "Pasien Kasir Mixed")
	payChargeAPI(t, w.qeEnv, admissionID, "PAYM", "185000.00")
	sessionID := payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)

	body := map[string]any{
		"lines": []map[string]any{
			payMethodBody(methods, "cash", "100000.00", map[string]any{"tendered": "100000.00"}),
			payMethodBody(methods, "transfer", "50000.00", map[string]any{"reference": "TRF-8821301177"}),
			payMethodBody(methods, "qris", "35000.00", map[string]any{"reference": "QR-20261223-0931"}),
		},
		"request_id": payReqID(),
	}
	status, out := payPostPayment(t, w.qeEnv, admissionID, body)
	data := payMapData(t, status, out, http.StatusCreated)
	doc := paySub(data, "payment")
	if doc["total_change"] != "0.00" {
		t.Fatalf("total_change = %v", doc["total_change"])
	}
	docNo, _ := doc["doc_no"].(string)
	if !regexp.MustCompile(`^RT-\d{8}-\d{4}$`).MatchString(docNo) {
		t.Fatalf("doc_no = %v", doc["doc_no"])
	}
	// session_id header + baris tunai = sesi helper (AC-1, dibaca SQL).
	if got := paySQLString(t, w.qeEnv, "SELECT session_id::text FROM operations.payment WHERE id=$1", doc["id"]); got != sessionID {
		t.Fatalf("payment session = %s want %s", got, sessionID)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT session_id::text FROM operations.payment_line l JOIN cashier.payment_method pm ON pm.id=l.method_id WHERE l.payment_id=$1 AND pm.kind='cash'", doc["id"]); got != sessionID {
		t.Fatalf("cash line session = %s want %s", got, sessionID)
	}
	// riwayat payments[] memuat 3 baris lines dengan method/kind dari master.
	sum := paySummary(t, w.qeEnv, admissionID)
	pays, _ := sum["payments"].([]any)
	if len(pays) != 1 {
		t.Fatalf("payments = %v", sum["payments"])
	}
	pays0, _ := pays[0].(map[string]any)
	lines, _ := pays0["lines"].([]any)
	if len(lines) != 3 {
		t.Fatalf("lines = %v", lines)
	}
	kindByMethod := map[string]string{"Tunai": "cash", "Transfer Bank": "transfer", "QRIS/E-Wallet": "qris"}
	for _, l := range lines {
		lm := l.(map[string]any)
		if kindByMethod[lm["method"].(string)] != lm["kind"] {
			t.Fatalf("method/kind = %v", lm)
		}
	}
	if paySub(sum, "totals")["balance"] != "0.00" || sum["status"] != "paid" {
		t.Fatalf("summary = %v", sum)
	}

	// tunai diterima 200.000 → kembalian 15.000, Σ alokasi tetap 185.000.
	_, admB := bilNewPersonAndVisit(t, w.qeEnv, "PAYM-B", "Pasien Kasir Change")
	payChargeAPI(t, w.qeEnv, admB, "PAYMB", "185000.00")
	body2 := map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", map[string]any{"tendered": "200000.00"})},
		"request_id": payReqID(),
	}
	status, out = payPostPayment(t, w.qeEnv, admB, body2)
	data = payMapData(t, status, out, http.StatusCreated)
	doc = paySub(data, "payment")
	if doc["total_change"] != "15000.00" {
		t.Fatalf("change = %v", doc["total_change"])
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount)::numeric(15,2)::text,'0') FROM operations.payment_allocation WHERE admission_id=$1", admB); got != "185000.00" {
		t.Fatalf("allocations = %s", got)
	}
	if paySub(data, "summary")["status"] != "paid" {
		t.Fatalf("status = %v", data["summary"])
	}
}

// TestCashierPayment_Guards — @AC-1/@AC-3/@AC-5 pesan validasi §T.4b.
func TestCashierPayment_Guards(t *testing.T) {
	w := kasNewWorld(t, "pay.guard")
	_, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "PAYG", "Pasien Kasir Guard")
	payChargeAPI(t, w.qeEnv, admissionID, "PAYG", "185000.00")
	methods := payMethods(t, w.qeEnv)

	// tanpa sesi open → 409 no open cash session (AC-1).
	status, out := payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "1000.00", nil)},
		"request_id": payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "no open cash session" {
		t.Fatalf("no session = %d %v", status, out)
	}
	payOpenSession(t, w)

	// body kosong → 400 nothing to record.
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines": []map[string]any{}, "request_id": payReqID(),
	})
	if status != http.StatusBadRequest || out["error"] != "nothing to record" {
		t.Fatalf("empty = %d %v", status, out)
	}

	// amount 0 → 400.
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "0.00", nil)},
		"request_id": payReqID(),
	})
	if status != http.StatusBadRequest || out["error"] != "amount must be greater than zero" {
		t.Fatalf("zero = %d %v", status, out)
	}

	// metode nonaktif (PATCH master) → 400.
	tunai := kasByID(t, kasList(t, w.qeEnv), "cash")
	status, out = qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/cashier/payment-methods/"+tunai["id"].(string),
		map[string]any{"is_active": false, "row_version": 1})
	payMapData(t, status, out, http.StatusOK)
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "1000.00", nil)},
		"request_id": payReqID(),
	})
	if status != http.StatusBadRequest || out["error"] != "payment method is not active" {
		t.Fatalf("inactive = %d %v", status, out)
	}
	status, out = qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/cashier/payment-methods/"+tunai["id"].(string),
		map[string]any{"is_active": true, "row_version": 2})
	payMapData(t, status, out, http.StatusOK)

	// transfer tanpa reference → 400.
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "transfer", "1000.00", nil)},
		"request_id": payReqID(),
	})
	if status != http.StatusBadRequest || out["error"] != "reference required for non-cash method" {
		t.Fatalf("ref = %d %v", status, out)
	}

	// tunai tendered < amount → 400.
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "5000.00", map[string]any{"tendered": "4000.00"})},
		"request_id": payReqID(),
	})
	if status != http.StatusBadRequest || out["error"] != "tendered less than amount" {
		t.Fatalf("tendered = %d %v", status, out)
	}

	// tunai tanpa tendered → sah (tendered = amount) (AC-5).
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "5000.00", nil)},
		"request_id": payReqID(),
	})
	data := payMapData(t, status, out, http.StatusCreated)
	sum := paySub(data, "summary")
	pays, _ := sum["payments"].([]any)
	pays0, _ := pays[0].(map[string]any)
	lines, _ := pays0["lines"].([]any)
	l0 := lines[0].(map[string]any)
	if l0["tendered"] != "5000.00" || l0["change_amount"] != "0.00" {
		t.Fatalf("tendered line = %v", l0)
	}

	// alokasi melebihi sisa: lunasi, topup besar, lalu deposit_apply besar
	// → 409 allocation exceeds patient balance.
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "180000.00", nil)},
		"request_id": payReqID(),
	})
	payMapData(t, status, out, http.StatusCreated)
	admSummary := paySummary(t, w.qeEnv, admissionID)
	admPatient := paySub(paySub(admSummary, "admission"), "patient")
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  admPatient["id"],
		"lines":      []map[string]any{payMethodBody(methods, "cash", "300000.00", nil)},
		"request_id": payReqID(),
	})
	payMapData(t, status, out, http.StatusCreated)
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":         []map[string]any{},
		"deposit_apply": "200000.00",
		"request_id":    payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "allocation exceeds patient balance" {
		t.Fatalf("over allocate = %d %v", status, out)
	}

	// uang masuk > Σ alokasi → 400 unallocated amount (add tidak terserap).
	_, admB := bilNewPersonAndVisit(t, w.qeEnv, "PAYG-B", "Pasien Kasir Unallocated")
	payChargeAPI(t, w.qeEnv, admB, "PAYGB", "185000.00")
	status, out = payPostPayment(t, w.qeEnv, admB, map[string]any{
		"lines":       []map[string]any{payMethodBody(methods, "cash", "100000.00", nil)},
		"deposit_add": "50000.00",
		"request_id":  payReqID(),
	})
	if status != http.StatusBadRequest || out["error"] != "unallocated amount" {
		t.Fatalf("unallocated = %d %v", status, out)
	}

	// akun belum ada (kunjungan tanpa charge) → 409 billing account not
	// found (AC-3).
	_, admC := bilNewPersonAndVisit(t, w.qeEnv, "PAYG-C", "Pasien Kasir NoAccount")
	status, out = payPostPayment(t, w.qeEnv, admC, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "1000.00", nil)},
		"request_id": payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "billing account not found" {
		t.Fatalf("no account = %d %v", status, out)
	}
}

// TestCashierPayment_DepositAndDiscount — @AC-7/@AC-31/@AC-8 uang muka +
// diskon.
func TestCashierPayment_DepositAndDiscount(t *testing.T) {
	w := kasNewWorld(t, "pay.dep")
	personID, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "PAYD", "Pasien Kasir Deposit")
	// Tagihan 195.000: apply 50.000 + tunai 135.000 menyisakan 10.000 utk
	// transaksi murni deposit berikutnya (nominal visit ini bebas — kontrak
	// hanya menyematkan angka topup/apply/tunai).
	payChargeAPI(t, w.qeEnv, admissionID, "PAYD", "195000.00")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)
	reasonID := payDiscountReasonID(t, w.qeEnv)

	// topup uang muka → 201 RT-, saldo naik (AC-7).
	status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  personID,
		"lines":      []map[string]any{payMethodBody(methods, "cash", "120000.00", nil)},
		"request_id": payReqID(),
	})
	data := payMapData(t, status, out, http.StatusCreated)
	docNo, _ := paySub(data, "payment")["doc_no"].(string)
	if !regexp.MustCompile(`^RT-\d{8}-\d{4}$`).MatchString(docNo) {
		t.Fatalf("topup doc_no = %v", data)
	}
	if got := paySub(paySummary(t, w.qeEnv, admissionID), "deposit")["balance"]; got != "120000.00" {
		t.Fatalf("deposit balance = %v", got)
	}

	// bayar deposit_apply 50000 + tunai 135000 → sah, saldo turun 50.000.
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":         []map[string]any{payMethodBody(methods, "cash", "135000.00", nil)},
		"deposit_apply": "50000.00",
		"request_id":    payReqID(),
	})
	payMapData(t, status, out, http.StatusCreated)
	if got := paySub(paySummary(t, w.qeEnv, admissionID), "deposit")["balance"]; got != "70000.00" {
		t.Fatalf("deposit after apply = %v", got)
	}

	// transaksi murni deposit (lines [], apply = sisa 10.000) → kwitansi
	// terbit (AC-31).
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":         []map[string]any{},
		"deposit_apply": "10000.00",
		"request_id":    payReqID(),
	})
	data = payMapData(t, status, out, http.StatusCreated)
	if paySub(data, "payment")["total_received"] != "0.00" {
		t.Fatalf("pure deposit received = %v", data["payment"])
	}

	// apply > saldo → 409 insufficient deposit balance.
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":         []map[string]any{},
		"deposit_apply": "80000.00",
		"request_id":    payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "insufficient deposit balance" {
		t.Fatalf("over apply = %d %v", status, out)
	}

	// bayar + deposit_add SATU transaksi (AC-31): tagihan 185.000 + tunai
	// diterima 285.000 → saldo naik 100.000, money ke akun = 185.000.
	_, admB := bilNewPersonAndVisit(t, w.qeEnv, "PAYD-B", "Pasien Kasir DepositAdd")
	payChargeAPI(t, w.qeEnv, admB, "PAYDB", "185000.00")
	body := map[string]any{
		"lines":       []map[string]any{payMethodBody(methods, "cash", "285000.00", map[string]any{"tendered": "285000.00"})},
		"deposit_add": "100000.00",
		"request_id":  payReqID(),
	}
	status, out = payPostPayment(t, w.qeEnv, admB, body)
	data = payMapData(t, status, out, http.StatusCreated)
	doc := paySub(data, "payment")
	if doc["deposit_added"] != "100000.00" {
		t.Fatalf("deposit_added = %v", doc["deposit_added"])
	}
	sum := paySub(data, "summary")
	if paySub(sum, "deposit")["balance"] != "100000.00" {
		t.Fatalf("balance after add = %v", sum["deposit"])
	}
	if sum["status"] != "paid" || paySub(sum, "totals")["balance"] != "0.00" {
		t.Fatalf("not settled = %v", sum)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount)::numeric(15,2)::text,'0') FROM operations.payment_allocation WHERE admission_id=$1 AND source='money'", admB); got != "185000.00" {
		t.Fatalf("money allocation = %s", got)
	}

	// diskon nominal 25.000 + alasan master kategori discount (AC-8).
	_, admC := bilNewPersonAndVisit(t, w.qeEnv, "PAYD-C", "Pasien Kasir Diskon")
	payChargeAPI(t, w.qeEnv, admC, "PAYDC", "185000.00")
	body = map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "160000.00", nil)},
		"discount":   map[string]any{"type": "nominal", "value": "25000.00", "reason_id": reasonID, "note": nil},
		"request_id": payReqID(),
	}
	status, out = payPostPayment(t, w.qeEnv, admC, body)
	data = payMapData(t, status, out, http.StatusCreated)
	if paySub(data, "payment")["discount_amount"] != "25000.00" {
		t.Fatalf("discount_amount = %v", data["payment"])
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount)::numeric(15,2)::text,'0') FROM operations.payment_allocation WHERE payment_id=$1 AND source='discount'",
		paySub(data, "payment")["id"]); got != "25000.00" {
		t.Fatalf("discount allocation = %s", got)
	}
	if paySub(data, "summary")["status"] != "paid" {
		t.Fatalf("discount paid = %v", data["summary"])
	}

	// diskon persen 10% dari 185.000 → 18.500.
	_, admD := bilNewPersonAndVisit(t, w.qeEnv, "PAYD-D", "Pasien Kasir Diskon Persen")
	payChargeAPI(t, w.qeEnv, admD, "PAYDD", "185000.00")
	body = map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "166500.00", nil)},
		"discount":   map[string]any{"type": "percent", "value": "10.00", "reason_id": reasonID},
		"request_id": payReqID(),
	}
	status, out = payPostPayment(t, w.qeEnv, admD, body)
	data = payMapData(t, status, out, http.StatusCreated)
	if paySub(data, "payment")["discount_amount"] != "18500.00" {
		t.Fatalf("percent discount = %v", data["payment"])
	}

	// tanpa reason_id → 400 discount reason required.
	body = map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "1000.00", nil)},
		"discount":   map[string]any{"type": "nominal", "value": "1000.00"},
		"request_id": payReqID(),
	}
	status, out = payPostPayment(t, w.qeEnv, admD, body)
	if status != http.StatusBadRequest || out["error"] != "discount reason required" {
		t.Fatalf("no reason = %d %v", status, out)
	}

	// alasan nonaktif → 400 reason is not active.
	status, out = qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/cashier/reasons/"+reasonID,
		map[string]any{"is_active": false, "row_version": 1})
	payMapData(t, status, out, http.StatusOK)
	body["discount"] = map[string]any{"type": "nominal", "value": "1000.00", "reason_id": reasonID}
	body["request_id"] = payReqID()
	status, out = payPostPayment(t, w.qeEnv, admD, body)
	if status != http.StatusBadRequest || out["error"] != "reason is not active" {
		t.Fatalf("inactive reason = %d %v", status, out)
	}
	status, _ = qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/cashier/reasons/"+reasonID,
		map[string]any{"is_active": true, "row_version": 2})

	// diskon > sisa → 400 discount exceeds remaining balance.
	_, admE := bilNewPersonAndVisit(t, w.qeEnv, "PAYD-E", "Pasien Kasir Diskon Besar")
	payChargeAPI(t, w.qeEnv, admE, "PAYDE", "185000.00")
	body = map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "1000.00", nil)},
		"discount":   map[string]any{"type": "nominal", "value": "999999.00", "reason_id": reasonID},
		"request_id": payReqID(),
	}
	status, out = payPostPayment(t, w.qeEnv, admE, body)
	if status != http.StatusBadRequest || out["error"] != "discount exceeds remaining balance" {
		t.Fatalf("big discount = %d %v", status, out)
	}

	// diskon tanpa izin (user Kasir polos: payment.create saja) → 403 —
	// dijalankan TERAKHIR: switch-role mengganti klaim rid pada token yang
	// sama untuk sisa test.
	ctx := context.Background()
	kasirRole := seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, w.userID, "Kasir Polos", "cashier.payment.create")
	rec := switchRole(w.router, w.token, w.companyID, w.merchantID, kasirRole, w.cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch-role = %d %s", rec.Code, rec.Body.String())
	}
	kasirToken, _ := dataStringMap(t, rec)["token"].(string)
	status, out = qeRequestToken(t, w.router, http.MethodPost, "/api/v1/cashier/admissions/"+admE+"/payments",
		kasirToken, w.companyID, w.merchantID, map[string]any{
			"lines":      []map[string]any{payMethodBody(methods, "cash", "1000.00", nil)},
			"discount":   map[string]any{"type": "nominal", "value": "1000.00", "reason_id": reasonID},
			"request_id": payReqID(),
		})
	if status != http.StatusForbidden {
		t.Fatalf("discount 403 = %d %v", status, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "missing permission: cashier.discount.manage") {
		t.Fatalf("403 text = %v", out["error"])
	}
}

// TestCashierPayment_DailyNumbers — @AC-18 nomor harian RT- berurutan tanpa
// gap, gagal validasi tidak menaikkan deret, merchant kedua mulai 0001,
// tx_day = hari zona merchant.
func TestCashierPayment_DailyNumbers(t *testing.T) {
	w := kasNewWorld(t, "pay.num")
	_, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "PAYN", "Pasien Kasir Nomor")
	payChargeAPI(t, w.qeEnv, admissionID, "PAYN", "185000.00")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)

	// tiga pembayaran cicilan hari yang sama → 0001/0002/0003.
	for _, amount := range []string{"50000.00", "50000.00", "50000.00"} {
		status, out := payPostPayment(t, w.qeEnv, admissionID, map[string]any{
			"lines":      []map[string]any{payMethodBody(methods, "cash", amount, nil)},
			"request_id": payReqID(),
		})
		payMapData(t, status, out, http.StatusCreated)
	}
	docs := []string{}
	rows, err := w.pool.Query(context.Background(),
		"SELECT doc_no FROM operations.payment WHERE merchant_id=$1 ORDER BY recorded_at, id", w.merchantID)
	if err != nil {
		t.Fatalf("list doc: %v", err)
	}
	defer rows.Close()
	docs = nil
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatalf("scan: %v", err)
		}
		docs = append(docs, d)
	}
	wantSuffix := []string{"0001", "0002", "0003"}
	if len(docs) != 3 {
		t.Fatalf("docs = %v", docs)
	}
	for i, d := range docs {
		if !strings.HasSuffix(d, "-"+wantSuffix[i]) {
			t.Fatalf("doc[%d] = %s want suffix %s", i, d, wantSuffix[i])
		}
	}

	// gagal validasi (400) TIDAK menaikkan deret → berikut tetap 0004.
	status, out := payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "0.00", nil)},
		"request_id": payReqID(),
	})
	if status != http.StatusBadRequest {
		t.Fatalf("invalid = %d %v", status, out)
	}
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "35000.00", nil)},
		"request_id": payReqID(),
	})
	payMapData(t, status, out, http.StatusCreated)
	if got := paySQLString(t, w.qeEnv, "SELECT doc_no FROM operations.payment WHERE merchant_id=$1 ORDER BY recorded_at DESC, id DESC LIMIT 1", w.merchantID); !strings.HasSuffix(got, "-0004") {
		t.Fatalf("next doc = %s want 0004", got)
	}

	// tx_day = hari zona merchant (bukan UTC) — bandingkan dengan opened_day sesi.
	if txDay := paySQLString(t, w.qeEnv, "SELECT DISTINCT p.tx_day::text FROM operations.payment p WHERE p.merchant_id=$1", w.merchantID); txDay != payJakartaToday(t) {
		t.Fatalf("tx_day = %s want %s", txDay, payJakartaToday(t))
	}

	// merchant kedua mulai dari 0001 sendiri (AC-18).
	ctx := context.Background()
	mid2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "kasir-num-2")
	var role2 string
	if err := w.pool.QueryRow(ctx, "SELECT core.default_user_role($1::uuid, $2::uuid)::text", w.userID, mid2).Scan(&role2); err != nil {
		t.Fatalf("role2: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO core.role_permission (role_id, permission_id)
		SELECT $1::uuid, id FROM core.permission WHERE code = ANY($2::text[])
		ON CONFLICT DO NOTHING`,
		role2, []string{"cashier.payment.create", "cashier.session.manage", "cashier.method.manage"}); err != nil {
		t.Fatalf("grant2: %v", err)
	}
	env2 := &qeEnv{pool: w.pool, router: w.router, companyID: w.companyID, merchantID: mid2, token: w.token}
	var session2 string
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opening_float, opened_day) VALUES ($1,$2,$3,'open',0,$4) RETURNING id::text",
		w.companyID, mid2, w.userID, payJakartaToday(t)).Scan(&session2); err != nil {
		t.Fatalf("session2: %v", err)
	}
	_, adm2 := bilNewPersonAndVisit(t, env2, "PAYN2", "Pasien Kasir Nomor 2")
	payChargeAPI(t, env2, adm2, "PAYN2", "50000.00")
	methods2 := payMethods(t, env2)
	status, out = payPostPayment(t, env2, adm2, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods2, "cash", "50000.00", nil)},
		"request_id": payReqID(),
	})
	payMapData(t, status, out, http.StatusCreated)
	doc2 := paySQLString(t, w.qeEnv, "SELECT doc_no FROM operations.payment WHERE merchant_id=$1", mid2)
	if !strings.HasSuffix(doc2, "-0001") {
		t.Fatalf("merchant2 doc = %s want 0001", doc2)
	}
}

// TestCashierPayment_IdempotencyAndLock — @AC-48 replay request_id, @AC-49
// kunci akun saat dua pembayaran bersamaan.
func TestCashierPayment_IdempotencyAndLock(t *testing.T) {
	w := kasNewWorld(t, "pay.idem")
	_, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "PAYI", "Pasien Kasir Idem")
	payChargeAPI(t, w.qeEnv, admissionID, "PAYI", "185000.00")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)

	reqID := payReqID()
	body := map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": reqID,
	}
	status, out := payPostPayment(t, w.qeEnv, admissionID, body)
	first := payMapData(t, status, out, http.StatusCreated)
	firstDoc := paySub(first, "payment")
	status, out = payPostPayment(t, w.qeEnv, admissionID, body)
	second := payMapData(t, status, out, http.StatusOK)
	if paySub(second, "payment")["id"] != firstDoc["id"] {
		t.Fatalf("replay id = %v want %v", paySub(second, "payment")["id"], firstDoc["id"])
	}
	sum := paySummary(t, w.qeEnv, admissionID)
	pays, _ := sum["payments"].([]any)
	if len(pays) != 1 {
		t.Fatalf("documents = %d want 1", len(pays))
	}
	// request_id bukan UUID → 400 invalid request id.
	status, out = payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines": []map[string]any{}, "request_id": "bukan-uuid",
	})
	if status != http.StatusBadRequest || out["error"] != "invalid request id" {
		t.Fatalf("bad uuid = %d %v", status, out)
	}

	// request_id sama di merchant kedua → 201 normal (tidak saling blokir).
	ctx := context.Background()
	mid2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "kasir-idem-2")
	var role2 string
	if err := w.pool.QueryRow(ctx, "SELECT core.default_user_role($1::uuid, $2::uuid)::text", w.userID, mid2).Scan(&role2); err != nil {
		t.Fatalf("role2: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO core.role_permission (role_id, permission_id)
		SELECT $1::uuid, id FROM core.permission WHERE code = ANY($2::text[])
		ON CONFLICT DO NOTHING`,
		role2, []string{"cashier.payment.create"}); err != nil {
		t.Fatalf("grant2: %v", err)
	}
	env2 := &qeEnv{pool: w.pool, router: w.router, companyID: w.companyID, merchantID: mid2, token: w.token}
	if _, err := w.pool.Exec(ctx,
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opening_float, opened_day) VALUES ($1,$2,$3,'open',0,$4)",
		w.companyID, mid2, w.userID, payJakartaToday(t)); err != nil {
		t.Fatalf("session2: %v", err)
	}
	_, adm2 := bilNewPersonAndVisit(t, env2, "PAYI2", "Pasien Kasir Idem 2")
	payChargeAPI(t, env2, adm2, "PAYI2", "50000.00")
	methods2 := payMethods(t, env2)
	status, out = payPostPayment(t, env2, adm2, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods2, "cash", "50000.00", nil)},
		"request_id": reqID,
	})
	payMapData(t, status, out, http.StatusCreated)

	// dua POST bersamaan, sisa cukup satu bayaran → tepat satu 201, satu
	// 409 allocation exceeds patient balance (AC-49).
	_, adm3 := bilNewPersonAndVisit(t, w.qeEnv, "PAYI3", "Pasien Kasir Race")
	payChargeAPI(t, w.qeEnv, adm3, "PAYI3", "185000.00")
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = dnPost(w.qeEnv, "/api/v1/cashier/admissions/"+adm3+"/payments", map[string]any{
				"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
				"request_id": payReqID(),
			})
		}(i)
	}
	wg.Wait()
	created, conflict := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflict++
		}
	}
	if created != 1 || conflict != 1 {
		t.Fatalf("race codes = %v (201=%d 409=%d)", codes, created, conflict)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount)::numeric(15,2)::text,'0') FROM operations.payment_allocation WHERE admission_id=$1", adm3); got != "185000.00" {
		t.Fatalf("race allocations = %s", got)
	}
}
