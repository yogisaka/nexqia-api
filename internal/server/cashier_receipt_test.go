//go:build integration

package server_test

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// TestCashierReceipt_* — payload kwitansi GET /cashier/payments/:id
// (plan-07 Task 1, spec 2026-12-23-kasir-rajal-v1 §T.4h; AC-45, AC-55).

// receiptGET fetches the receipt payload of one payment.
func receiptGET(t *testing.T, e *qeEnv, paymentID string) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e, http.MethodGet, "/api/v1/cashier/payments/"+paymentID, nil)
}

// receiptSub returns a nested map of data (nil-safe).
func receiptSub(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	if v == nil {
		v = map[string]any{}
	}
	return v
}

// receiptList returns data[key] as a slice of objects.
func receiptList(m map[string]any, key string) []map[string]any {
	arr, _ := m[key].([]any)
	res := make([]map[string]any, 0, len(arr))
	for _, v := range arr {
		if obj, ok := v.(map[string]any); ok {
			res = append(res, obj)
		}
	}
	return res
}

// receiptReasonID returns one active master reason of the given category
// (GET memicu lazy-seed alasan sistem).
func receiptReasonID(t *testing.T, e *qeEnv, category string) (string, string) {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/reasons", nil)
	if status != http.StatusOK {
		t.Fatalf("GET reasons = %d %v", status, out)
	}
	for _, row := range payDataSlice(t, out) {
		if row["category"] == category && row["is_active"] == true {
			id, _ := row["id"].(string)
			name, _ := row["name"].(string)
			return id, name
		}
	}
	t.Fatalf("no active %q reason", category)
	return "", ""
}

// receiptAccountID returns the billing account id of one visit.
func receiptAccountID(t *testing.T, e *qeEnv, admissionID string) string {
	t.Helper()
	return paySQLString(t, e, "SELECT id::text FROM operations.billing_account WHERE admission_id=$1", admissionID)
}

// TestCashierReceipt_Payload — @AC-45 semua field payload: nomor RT-,
// recorded_at +07:00, tx_day hari zona merchant, pasien+RM, kunjungan
// (visit_no · department · visit_date), lines tunai tendered/change,
// charges SATU baris per tagihan aktif (baris void TIDAK masuk, jumlah
// PENUH baris), totals, balance_after lunas & cicilan, deposit_add naik,
// diskon terisi, voided=false, doc_kind="receipt".
func TestCashierReceipt_Payload(t *testing.T) {
	w := kasNewWorld(t, "rcpt")
	_, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "RCPA", "Pasien Kwitansi Payload")
	// DUA tagihan dalam SATU list default (recompute mem-price ulang seluruh
	// charge akun terhadap default list terkini — dua list → price_missing).
	listID := plCreateList(t, w.qeEnv, "BILL-RCPA", "", "", "")
	item1 := plCreateItem(t, w.qeEnv, "BIL-RCPA1", "consultation")
	comp1 := plCreateComponent(t, w.qeEnv, "BILC-RCPA1")
	if status, out := plSetPrice(t, w.qeEnv, listID, item1, plToday(w.qeEnv, 0), map[string]string{comp1: "80000.00"}); status != http.StatusOK {
		t.Fatalf("set price 1 = %d %v", status, out)
	}
	item2 := plCreateItem(t, w.qeEnv, "BIL-RCPA2", "consultation")
	comp2 := plCreateComponent(t, w.qeEnv, "BILC-RCPA2")
	if status, out := plSetPrice(t, w.qeEnv, listID, item2, plToday(w.qeEnv, 0), map[string]string{comp2: "105000.00"}); status != http.StatusOK {
		t.Fatalf("set price 2 = %d %v", status, out)
	}
	if status, out := qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/merchants/"+w.merchantID+"/billing-profile",
		map[string]any{"default_price_list_id": listID}); status != http.StatusOK {
		t.Fatalf("set default list = %d %v", status, out)
	}
	for _, itemID := range []string{item1, item2} {
		status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/admissions/"+admissionID+"/charges",
			map[string]any{"service_item_id": itemID, "quantity": "1"})
		payMapData(t, status, out, http.StatusCreated)
	}
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)

	// charge tambahan status void (CHECK 000068: voided_at + void_reason
	// terisi) → TIDAK masuk charges[] (MAYOR-5).
	acctA := receiptAccountID(t, w.qeEnv, admissionID)
	itemVoid := plCreateItem(t, w.qeEnv, "BIL-RCPA-VOID", "consultation")
	if _, err := w.pool.Exec(context.Background(),
		`INSERT INTO operations.charge (company_id, merchant_id, account_id, admission_id, service_item_id, quantity, service_date, status, void_reason, voided_by, voided_at)
		 VALUES ($1,$2,$3,$4,$5,1,CURRENT_DATE,'void','salah input',$6, now())`,
		w.companyID, w.merchantID, acctA, admissionID, itemVoid, w.userID); err != nil {
		t.Fatalf("insert void charge: %v", err)
	}

	// pembayaran campuran: tunai 185.000 diterima 200.000 → kembalian 15.000.
	status, out := payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", map[string]any{"tendered": "200000.00"})},
		"request_id": payReqID(),
	})
	data := payMapData(t, status, out, http.StatusCreated)
	payID, _ := receiptSub(data, "payment")["id"].(string)

	status, out = receiptGET(t, w.qeEnv, payID)
	data = payMapData(t, status, out, http.StatusOK)
	if data["id"] != payID || data["doc_kind"] != "receipt" || data["voided"] != false {
		t.Fatalf("header = %v", data)
	}
	docNo, _ := data["doc_no"].(string)
	if !regexp.MustCompile(`^RT-\d{8}-\d{4}$`).MatchString(docNo) {
		t.Fatalf("doc_no = %v", data["doc_no"])
	}
	recordedAt, _ := data["recorded_at"].(string)
	if !strings.HasSuffix(recordedAt, "+07:00") {
		t.Fatalf("recorded_at = %s want +07:00 offset", recordedAt)
	}
	if data["tx_day"] != payJakartaToday(t) {
		t.Fatalf("tx_day = %v want %s", data["tx_day"], payJakartaToday(t))
	}
	if data["reason_text"] != nil {
		t.Fatalf("reason_text = %v want nil (bukan cash_out)", data["reason_text"])
	}

	merchant := receiptSub(data, "merchant")
	if merchant["name"] == "" {
		t.Fatalf("merchant = %v", merchant)
	}
	patient := receiptSub(data, "patient")
	if patient["id"] == "" || patient["full_name"] != "Pasien Kwitansi Payload" || patient["medical_record_no"] == "" {
		t.Fatalf("patient = %v", patient)
	}
	adm := receiptSub(data, "admission")
	if adm["visit_no"] == "" || adm["visit_date"] != payJakartaToday(t) || adm["status"] == "" || adm["department"] == "" {
		t.Fatalf("admission = %v", adm)
	}
	if receiptSub(data, "cashier")["id"] == "" {
		t.Fatalf("cashier = %v", data["cashier"])
	}

	// lines[]: SATU baris Tunai dengan tendered/change.
	lines := receiptList(data, "lines")
	if len(lines) != 1 {
		t.Fatalf("lines = %v", lines)
	}
	if lines[0]["method"] != "Tunai" || lines[0]["kind"] != "cash" ||
		lines[0]["amount"] != "185000.00" || lines[0]["tendered"] != "200000.00" ||
		lines[0]["change_amount"] != "15000.00" || lines[0]["reference"] != nil {
		t.Fatalf("line[0] = %v", lines[0])
	}

	// charges[] = SATU baris per tagihan AKTIF, jumlah PENUH (bukan pro-rata
	// alokasi), item_name sama dengan summary.charges aktif; baris void
	// tidak ikut (MAYOR-5).
	charges := receiptList(data, "charges")
	if len(charges) != 2 {
		t.Fatalf("charges = %v", charges)
	}
	sum := paySummary(t, w.qeEnv, admissionID)
	sumActive := map[string]string{}
	for _, ch := range receiptList(sum, "charges") {
		if ch["status"] == "active" {
			sumActive[ch["item_name"].(string)] = ch["amount"].(string)
		}
	}
	if len(sumActive) != 2 {
		t.Fatalf("summary active charges = %v", sum["charges"])
	}
	for _, ch := range charges {
		name, _ := ch["item_name"].(string)
		want, ok := sumActive[name]
		if !ok || ch["amount"] != want {
			t.Fatalf("charge %v want amount %q (summary %v)", ch, want, sumActive)
		}
	}

	totals := receiptSub(data, "totals")
	for k, want := range map[string]any{
		"total_received": "185000.00", "total_tendered": "200000.00",
		"total_change": "15000.00", "total_allocated": "185000.00",
		"deposit_added": "0.00", "deposit_applied": "0.00", "discount_amount": "0.00",
	} {
		if totals[k] != want {
			t.Fatalf("totals.%s = %v want %v", k, totals[k], want)
		}
	}
	// PELUNASAN PENUH → balance_after "0.00".
	if data["balance_after"] != "0.00" {
		t.Fatalf("balance_after = %v want 0.00", data["balance_after"])
	}
	if data["deposit_balance_after"] != "0.00" {
		t.Fatalf("deposit_balance_after = %v", data["deposit_balance_after"])
	}

	// CICILAN PARSIAL: charges TETAP jumlah penuh + balance_after = sisa
	// (= summary.totals.balance setelah bayar).
	_, admB := bilNewPersonAndVisit(t, w.qeEnv, "RCPB", "Pasien Kwitansi Cicilan")
	payChargeAPI(t, w.qeEnv, admB, "RCPB1", "185000.00")
	status, out = payPostPayment(t, w.qeEnv, admB, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "50000.00", nil)},
		"request_id": payReqID(),
	})
	data = payMapData(t, status, out, http.StatusCreated)
	payID = receiptSub(data, "payment")["id"].(string)
	status, out = receiptGET(t, w.qeEnv, payID)
	data = payMapData(t, status, out, http.StatusOK)
	charges = receiptList(data, "charges")
	if len(charges) != 1 || charges[0]["amount"] != "185000.00" {
		t.Fatalf("partial charges = %v", charges)
	}
	wantBalance := paySub(paySummary(t, w.qeEnv, admB), "totals")["balance"]
	if data["balance_after"] != wantBalance || wantBalance != "135000.00" {
		t.Fatalf("partial balance_after = %v want %v", data["balance_after"], wantBalance)
	}

	// deposit_add=100000 → deposit_added terisi + saldo uang muka naik.
	_, admC := bilNewPersonAndVisit(t, w.qeEnv, "RCPC", "Pasien Kwitansi Deposit")
	payChargeAPI(t, w.qeEnv, admC, "RCPC1", "185000.00")
	status, out = payPostPayment(t, w.qeEnv, admC, map[string]any{
		"lines":       []map[string]any{payMethodBody(methods, "cash", "285000.00", map[string]any{"tendered": "285000.00"})},
		"deposit_add": "100000.00",
		"request_id":  payReqID(),
	})
	data = payMapData(t, status, out, http.StatusCreated)
	payID = receiptSub(data, "payment")["id"].(string)
	status, out = receiptGET(t, w.qeEnv, payID)
	data = payMapData(t, status, out, http.StatusOK)
	if receiptSub(data, "totals")["deposit_added"] != "100000.00" {
		t.Fatalf("deposit_added = %v", data["totals"])
	}
	if data["deposit_balance_after"] != "100000.00" {
		t.Fatalf("deposit_balance_after = %v want 100000.00", data["deposit_balance_after"])
	}

	// diskon → totals.discount_amount terisi, charges TETAP tagihan penuh.
	reasonID, _ := receiptReasonID(t, w.qeEnv, "discount")
	_, admD := bilNewPersonAndVisit(t, w.qeEnv, "RCPD", "Pasien Kwitansi Diskon")
	payChargeAPI(t, w.qeEnv, admD, "RCPD1", "185000.00")
	status, out = payPostPayment(t, w.qeEnv, admD, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "160000.00", nil)},
		"discount":   map[string]any{"type": "nominal", "value": "25000.00", "reason_id": reasonID},
		"request_id": payReqID(),
	})
	data = payMapData(t, status, out, http.StatusCreated)
	payID = receiptSub(data, "payment")["id"].(string)
	status, out = receiptGET(t, w.qeEnv, payID)
	data = payMapData(t, status, out, http.StatusOK)
	if receiptSub(data, "totals")["discount_amount"] != "25000.00" {
		t.Fatalf("discount_amount = %v", data["totals"])
	}
	charges = receiptList(data, "charges")
	if len(charges) != 1 || charges[0]["amount"] != "185000.00" {
		t.Fatalf("discount charges = %v", charges)
	}
}

// TestCashierReceipt_MirrorExcluded — @AC-45/MINOR-1 baris cermin
// payment_line + payment_allocation (INSERT langsung, negasi + reversal_of)
// TIDAK mengubah payload: lines[] hanya baris ASLI, charges[] tidak berubah.
func TestCashierReceipt_MirrorExcluded(t *testing.T) {
	w := kasNewWorld(t, "rcpt.mirror")
	_, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "RCM", "Pasien Kwitansi Mirror")
	payChargeAPI(t, w.qeEnv, admissionID, "RCM1", "185000.00")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)
	status, out := payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	data := payMapData(t, status, out, http.StatusCreated)
	payID := receiptSub(data, "payment")["id"].(string)

	// baris cermin payment_line (kolom persis DDL plan-01:296-320).
	var origLineID, origAllocID string
	if err := w.pool.QueryRow(context.Background(),
		"SELECT id::text FROM operations.payment_line WHERE payment_id=$1 AND reversal_of IS NULL",
		payID).Scan(&origLineID); err != nil {
		t.Fatalf("find line: %v", err)
	}
	if _, err := w.pool.Exec(context.Background(), `
		INSERT INTO operations.payment_line (company_id, merchant_id, payment_id, session_id, method_id,
			direction, amount, tendered, change_amount, reference, reversal_of)
		SELECT company_id, merchant_id, payment_id, session_id, method_id,
			direction, -amount, -tendered, -change_amount, reference, id
		FROM operations.payment_line WHERE id = $1`, origLineID); err != nil {
		t.Fatalf("insert mirror line: %v", err)
	}
	// baris cermin payment_allocation (kolom DDL plan-01:328-346).
	if err := w.pool.QueryRow(context.Background(),
		"SELECT id::text FROM operations.payment_allocation WHERE payment_id=$1 AND reversal_of IS NULL",
		payID).Scan(&origAllocID); err != nil {
		t.Fatalf("find allocation: %v", err)
	}
	if _, err := w.pool.Exec(context.Background(), `
		INSERT INTO operations.payment_allocation (company_id, merchant_id, payment_id, admission_id, account_id,
			source, amount, discount_type, discount_value, reason_id, reversal_of)
		SELECT company_id, merchant_id, payment_id, admission_id, account_id,
			source, -amount, discount_type, discount_value, reason_id, id
		FROM operations.payment_allocation WHERE id = $1`, origAllocID); err != nil {
		t.Fatalf("insert mirror allocation: %v", err)
	}

	status, out = receiptGET(t, w.qeEnv, payID)
	data = payMapData(t, status, out, http.StatusOK)
	if lines := receiptList(data, "lines"); len(lines) != 1 {
		t.Fatalf("lines with mirror = %v", lines)
	}
	if charges := receiptList(data, "charges"); len(charges) != 1 || charges[0]["amount"] != "185000.00" {
		t.Fatalf("charges with mirror = %v", charges)
	}
}

// TestCashierReceipt_Guards — @AC-45: 404 lintas merchant, 403 tanpa izin;
// cash_out: admission=null, charges=null, balance_after=null, reason_text
// dua kasus (a) refund+note (b) note saja; payment_void → voided=true.
func TestCashierReceipt_Guards(t *testing.T) {
	w := kasNewWorld(t, "rcpt.guard")
	_, admissionID := bilNewPersonAndVisit(t, w.qeEnv, "RCG", "Pasien Kwitansi Guard")
	payChargeAPI(t, w.qeEnv, admissionID, "RCG1", "185000.00")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)
	status, out := payPostPayment(t, w.qeEnv, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	data := payMapData(t, status, out, http.StatusCreated)
	payID := receiptSub(data, "payment")["id"].(string)

	// tanpa kedua izin → 403 teks bawaan gate (SEBELUM createTenantMerchant —
	// POST /merchants memindahkan sesi refresh ke merchant baru).
	limited := kasRestrictedToken(t, w, "Tanpa Izin Kwitansi")
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/payments/"+payID,
		limited, w.companyID, w.merchantID, nil)
	if status != http.StatusForbidden {
		t.Fatalf("403 = %d %v", status, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "missing permission:") {
		t.Fatalf("403 text = %v", out["error"])
	}

	// payment merchant lain → 404 payment not found (AC-45).
	ctx := context.Background()
	mid2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "kasir-rcpt-2")
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/payments/"+payID,
		w.token, w.companyID, mid2, nil)
	if status != http.StatusNotFound || out["error"] != "payment not found" {
		t.Fatalf("cross merchant = %d %v", status, out)
	}

	personA := paySQLString(t, w.qeEnv, "SELECT person_id::text FROM operations.admission WHERE id=$1", admissionID)
	acctA := receiptAccountID(t, w.qeEnv, admissionID)
	refundReasonID, refundReasonName := receiptReasonID(t, w.qeEnv, "refund_request")

	// (a) cash_out DENGAN alokasi refund + note → "<nama alasan> — <note>".
	var cashOutA string
	if err := w.pool.QueryRow(ctx, `
		INSERT INTO operations.payment (company_id, merchant_id, person_id, touches_cash, doc_kind,
			doc_no, tx_day, total_received, total_tendered, note, request_id, recorded_by)
		VALUES ($1,$2,$3,false,'cash_out','BK-20260101-0001',CURRENT_DATE,0,0,'Biaya administrasi',$4,$5)
		RETURNING id::text`,
		w.companyID, w.merchantID, personA, payReqID(), w.userID).Scan(&cashOutA); err != nil {
		t.Fatalf("insert cash_out a: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO operations.payment_allocation (company_id, merchant_id, payment_id, admission_id,
			account_id, source, amount, reason_id)
		VALUES ($1,$2,$3,$4,$5,'refund',-50000.00,$6)`,
		w.companyID, w.merchantID, cashOutA, admissionID, acctA, refundReasonID); err != nil {
		t.Fatalf("insert refund allocation: %v", err)
	}
	status, out = receiptGET(t, w.qeEnv, cashOutA)
	data = payMapData(t, status, out, http.StatusOK)
	if data["doc_kind"] != "cash_out" || data["doc_no"] != "BK-20260101-0001" {
		t.Fatalf("cash_out header = %v", data)
	}
	if data["admission"] != nil || data["charges"] != nil || data["balance_after"] != nil {
		t.Fatalf("cash_out admission/charges/balance = %v", data)
	}
	wantReason := refundReasonName + " — Biaya administrasi"
	if data["reason_text"] != wantReason {
		t.Fatalf("reason_text (a) = %v want %q", data["reason_text"], wantReason)
	}

	// (b) cash_out TANPA alokasi → reason_text = note apa adanya.
	var cashOutB string
	if err := w.pool.QueryRow(ctx, `
		INSERT INTO operations.payment (company_id, merchant_id, person_id, touches_cash, doc_kind,
			doc_no, tx_day, total_received, total_tendered, note, request_id, recorded_by)
		VALUES ($1,$2,$3,false,'cash_out','BK-20260101-0002',CURRENT_DATE,0,0,'Kembalian deposit — permintaan pasien',$4,$5)
		RETURNING id::text`,
		w.companyID, w.merchantID, personA, payReqID(), w.userID).Scan(&cashOutB); err != nil {
		t.Fatalf("insert cash_out b: %v", err)
	}
	status, out = receiptGET(t, w.qeEnv, cashOutB)
	data = payMapData(t, status, out, http.StatusOK)
	if data["reason_text"] != "Kembalian deposit — permintaan pasien" {
		t.Fatalf("reason_text (b) = %v", data["reason_text"])
	}

	// bukan cash_out → reason_text null (sudah dibuktikan di Test_Payload),
	// dan payment yang dibatalkan → voided=true.
	discReasonID, _ := receiptReasonID(t, w.qeEnv, "discount")
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO operations.payment_void (company_id, merchant_id, payment_id, reason_id,
			note, session_id, voided_by, tx_day)
		VALUES ($1,$2,$3,$4,NULL,NULL,$5,CURRENT_DATE)`,
		w.companyID, w.merchantID, payID, discReasonID, w.userID); err != nil {
		t.Fatalf("insert payment_void: %v", err)
	}
	status, out = receiptGET(t, w.qeEnv, payID)
	data = payMapData(t, status, out, http.StatusOK)
	if data["voided"] != true {
		t.Fatalf("voided = %v want true", data["voided"])
	}
}
