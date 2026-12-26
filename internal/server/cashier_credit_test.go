//go:build integration

package server_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestCashierCredit_* — kredit pasien 3 jalur + pengembalian saldo deposit +
// antrean pengembalian dana (plan-06 Task 3, spec 2026-12-23-kasir-rajal-v1
// §T.4c/§T.4d: to-deposit AC-10, refund tunai AC-11, deposit tunai AC-30,
// antrean AC-12/AC-28).

// creditReasonID returns one active master reason of category (id dari API
// master — TIDAK hardcode; seed generated).
func creditReasonID(t *testing.T, e *qeEnv, category string) (string, string) {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/reasons", nil)
	if status != http.StatusOK {
		t.Fatalf("GET reasons = %d %v", status, out)
	}
	for _, row := range payDataSlice(t, out) {
		if row["category"] == category && row["is_active"] == true {
			return row["id"].(string), row["name"].(string)
		}
	}
	t.Fatalf("no active %s reason", category)
	return "", ""
}

// creditBankID resolves a bank by name from the API master list.
func creditBankID(t *testing.T, e *qeEnv, name string) string {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/banks", nil)
	if status != http.StatusOK {
		t.Fatalf("GET banks = %d %v", status, out)
	}
	for _, row := range payDataSlice(t, out) {
		if row["name"] == name {
			return row["id"].(string)
		}
	}
	t.Fatalf("bank %q not found", name)
	return ""
}

// creditSeedCharge inserts one extra 35000 charge row (SQL — pola Task 1
// test (h)) and returns its id.
func creditSeedCharge(t *testing.T, w *kasWorld, adm, label, amount string) string {
	t.Helper()
	item := plCreateItem(t, w.qeEnv, "BIL-"+label, "consultation")
	list := plCreateList(t, w.qeEnv, "BILL-"+label, "", "", "")
	acct := paySQLString(t, w.qeEnv,
		"SELECT id::text FROM operations.billing_account WHERE admission_id=$1", adm)
	var chargeID string
	if err := w.pool.QueryRow(context.Background(),
		"INSERT INTO operations.charge (company_id, merchant_id, account_id, admission_id, service_item_id, quantity, service_date) VALUES ($1,$2,$3,$4,$5,1,CURRENT_DATE) RETURNING id::text",
		w.companyID, w.merchantID, acct, adm, item).Scan(&chargeID); err != nil {
		t.Fatalf("seed charge %s: %v", label, err)
	}
	if _, err := w.pool.Exec(context.Background(),
		"INSERT INTO operations.charge_split (company_id, merchant_id, charge_id, seq, party, coverage, price_list_id, unit_amount, gross_amount, amount) VALUES ($1,$2,$3,1,'patient','uncovered',$4,$5,$5,$5)",
		w.companyID, w.merchantID, chargeID, list, amount); err != nil {
		t.Fatalf("seed split %s: %v", label, err)
	}
	return chargeID
}

// creditVisitWithCredit builds one visit whose patient holds a 35000 credit:
// charge 150000 (API) + 35000 (SQL), bayar penuh 185000 tunai, void SATU
// baris 35000 (pola Task 2). Returns admission, payment id, person id.
func creditVisitWithCredit(t *testing.T, w *kasWorld, label, name string) (string, string, string) {
	t.Helper()
	_, adm := bilNewPersonAndVisit(t, w.qeEnv, label, name)
	payChargeAPI(t, w.qeEnv, adm, label, "150000.00")
	creditSeedCharge(t, w, adm, label+"-2", "35000.00")
	// satu sesi open per user (uq_cash_session_active) — buka bila belum ada.
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM cashier.cash_session WHERE merchant_id=$1 AND user_id=$2 AND status='open'",
		w.merchantID, w.userID); got == "0" {
		payOpenSession(t, w)
	}
	methods := payMethods(t, w.qeEnv)
	status, out := payPostPayment(t, w.qeEnv, adm, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	payID := voidPayID(t, status, out, http.StatusCreated)
	chargeID := paySQLString(t, w.qeEnv,
		"SELECT id::text FROM operations.charge WHERE admission_id=$1 ORDER BY created_at DESC LIMIT 1", adm)
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/charges/"+chargeID+"/void",
		map[string]any{"reason": "item salah"})
	payMapData(t, status, out, http.StatusOK)
	person := paySQLString(t, w.qeEnv,
		"SELECT person_id::text FROM operations.admission WHERE id=$1", adm)
	return adm, payID, person
}

// creditToDeposit POSTs the credit to-deposit endpoint.
func creditToDeposit(t *testing.T, e *qeEnv, adm string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e, http.MethodPost, "/api/v1/cashier/admissions/"+adm+"/credit/to-deposit", body)
}

// creditCashRefund POSTs the credit cash-refund endpoint.
func creditCashRefund(t *testing.T, e *qeEnv, adm string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e, http.MethodPost, "/api/v1/cashier/admissions/"+adm+"/credit/cash-refund", body)
}

// TestCashierCredit_ToDepositAndGuards — @AC-10 + @AC-48: kredit → saldo
// uang muka (idempoten), guards, dan guard MINOR-6 credit already settled.
func TestCashierCredit_ToDepositAndGuards(t *testing.T) {
	w := kasNewWorld(t, "credit.deposit")
	methods := payMethods(t, w.qeEnv)
	_ = methods

	// kredit 35000 → to-deposit → 200.
	adm, _, person := creditVisitWithCredit(t, w, "CRTA", "Pasien Credit A")
	sum := paySummary(t, w.qeEnv, adm)
	if paySub(sum, "credit")["available"] != "35000.00" {
		t.Fatalf("pre credit = %v", paySub(sum, "credit"))
	}
	// amount melebihi kredit → 409 (kredit masih penuh 35000).
	status, out := creditToDeposit(t, w.qeEnv, adm, map[string]any{
		"amount": "40000.00", "request_id": payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "amount exceeds credit" {
		t.Fatalf("exceed = %d %v", status, out)
	}
	// to-deposit 35000 → 200.
	reqID := payReqID()
	status, out = creditToDeposit(t, w.qeEnv, adm, map[string]any{
		"amount": "35000.00", "request_id": reqID,
	})
	data := payMapData(t, status, out, http.StatusOK)
	if paySub(data, "deposit")["available"] != "35000.00" {
		t.Fatalf("post deposit = %v", paySub(data, "deposit"))
	}
	if paySub(data, "credit")["available"] != "0.00" || paySub(data, "credit")["balance"] != "0.00" {
		t.Fatalf("post credit = %v", paySub(data, "credit"))
	}
	// SQL: deposit credit_transfer +35000; alokasi refund −35000.
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2 AND kind='credit_transfer'",
		w.merchantID, person); got != "35000.00" {
		t.Fatalf("credit_transfer = %s", got)
	}
	if got := paySQLString(t, w.qeEnv, `
		SELECT a.amount::text FROM operations.payment_allocation a
		JOIN operations.payment p ON p.id=a.payment_id
		WHERE p.request_id=$1 AND a.source='refund'`, reqID); got != "-35000.00" {
		t.Fatalf("refund allocation = %s", got)
	}

	// replay request_id sama → 200 summary sama TANPA dokumen baru.
	status, out = creditToDeposit(t, w.qeEnv, adm, map[string]any{
		"amount": "35000.00", "request_id": reqID,
	})
	data = payMapData(t, status, out, http.StatusOK)
	if paySub(data, "deposit")["available"] != "35000.00" || paySub(data, "credit")["balance"] != "0.00" {
		t.Fatalf("replay summary = %v", data)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM operations.payment WHERE merchant_id=$1 AND request_id=$2",
		w.merchantID, reqID); got != "1" {
		t.Fatalf("replay wrote docs = %s", got)
	}

	// kunjungan tanpa kredit → 409 no patient credit.
	_, admB := bilNewPersonAndVisit(t, w.qeEnv, "CRTB", "Pasien Credit B")
	payChargeAPI(t, w.qeEnv, admB, "CRTB", "185000.00")
	status, out = creditToDeposit(t, w.qeEnv, admB, map[string]any{
		"amount": "1000.00", "request_id": payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "no patient credit" {
		t.Fatalf("no credit = %d %v", status, out)
	}

	// GUARD MINOR-6: bayar penuh → void SATU baris (kredit 35000) →
	// to-deposit 35000 → batalkan kwitansi → 409 credit already settled,
	// saldo deposit TIDAK berubah.
	admC, payC, personC := creditVisitWithCredit(t, w, "CRTC", "Pasien Credit C")
	status, out = creditToDeposit(t, w.qeEnv, admC, map[string]any{
		"amount": "35000.00", "request_id": payReqID(),
	})
	payMapData(t, status, out, http.StatusOK)
	rid, _ := creditReasonID(t, w.qeEnv, "receipt_void")
	status, out = voidPost(t, w.qeEnv, payC, map[string]any{"reason_id": rid})
	if status != http.StatusConflict || out["error"] != "credit already settled" {
		t.Fatalf("settled guard = %d %v", status, out)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2",
		w.merchantID, personC); got != "35000.00" {
		t.Fatalf("deposit after guard = %s want 35000.00", got)
	}
}

// TestCashierCredit_CashRefund — @AC-11 + @AC-32: refund tunai kredit →
// BK- berurutan tanpa gap, baris out negatif, kas sesi turun, deret RT
// terpisah, guards.
func TestCashierCredit_CashRefund(t *testing.T) {
	w := kasNewWorld(t, "credit.cash")
	methods := payMethods(t, w.qeEnv)
	_ = methods
	reason, _ := creditReasonID(t, w.qeEnv, "refund_request")

	// refund pertama → BK-…-0001.
	adm, _, _ := creditVisitWithCredit(t, w, "CRC1", "Pasien Credit Cash 1")
	sessionID := paySQLString(t, w.qeEnv, `
		SELECT id::text FROM cashier.cash_session WHERE merchant_id=$1 AND status='open' LIMIT 1`,
		w.merchantID)
	netBefore := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.payment_line WHERE session_id=$1", sessionID)
	status, out := creditCashRefund(t, w.qeEnv, adm, map[string]any{
		"amount": "35000.00", "reason_id": reason, "note": "kembali tunai",
		"request_id": payReqID(),
	})
	data := payMapData(t, status, out, http.StatusCreated)
	doc := paySub(data, "payment")
	docNo := doc["doc_no"].(string)
	if !bkRegexLike(docNo) {
		t.Fatalf("doc_no = %s not BK-YYYYMMDD-NNNN", docNo)
	}
	if !strings.HasSuffix(docNo, "-0001") {
		t.Fatalf("first BK = %s want -0001", docNo)
	}
	payID := doc["id"].(string)
	// baris out tunai negatif, tendered 0.
	rows := voidSQLRows(t, w.qeEnv, `
		SELECT direction, amount::text, tendered::text, change_amount::text
		FROM operations.payment_line WHERE payment_id=$1`, payID)
	if len(rows) != 1 || rows[0][0] != "out" || rows[0][1] != "-35000.00" || rows[0][2] != "0.00" {
		t.Fatalf("out line = %v", rows)
	}
	// alokasi refund dengan reason_id body; payment.note = note body.
	if got := paySQLString(t, w.qeEnv, `
		SELECT COALESCE(reason_id::text,'NULL') FROM operations.payment_allocation
		WHERE payment_id=$1 AND source='refund'`, payID); got != reason {
		t.Fatalf("alloc reason = %s want %s", got, reason)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT note FROM operations.payment WHERE id=$1", payID); got != "kembali tunai" {
		t.Fatalf("payment note = %s", got)
	}
	// kas sesi turun 35000.
	netAfter := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.payment_line WHERE session_id=$1", sessionID)
	if netAfter != "-35000.00" {
		// NET = sebelum + (−35000); bandingkan delta.
		var before, after float64
		fmt.Sscanf(netBefore, "%f", &before)
		fmt.Sscanf(netAfter, "%f", &after)
		if after-before != -35000 {
			t.Fatalf("session net %s → %s", netBefore, netAfter)
		}
	}
	// kredit tertutup.
	sum := paySummary(t, w.qeEnv, adm)
	if paySub(sum, "credit")["balance"] != "0.00" {
		t.Fatalf("post refund credit = %v", paySub(sum, "credit"))
	}

	// refund kedua (kunjungan berbeda) → BK-…-0002 tanpa gap.
	adm2, _, _ := creditVisitWithCredit(t, w, "CRC2", "Pasien Credit Cash 2")
	status, out = creditCashRefund(t, w.qeEnv, adm2, map[string]any{
		"amount": "35000.00", "reason_id": reason, "note": "kembali lagi",
		"request_id": payReqID(),
	})
	data = payMapData(t, status, out, http.StatusCreated)
	docNo2 := paySub(data, "payment")["doc_no"].(string)
	if !strings.HasSuffix(docNo2, "-0002") {
		t.Fatalf("second BK = %s want -0002", docNo2)
	}

	// deret RT TIDAK bergeser: kwitansi berikutnya = jumlah kwitansi
	// sekarang + 1 (BK- tidak ikut deret RT).
	receiptsBefore := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM operations.payment WHERE merchant_id=$1 AND doc_kind='receipt'",
		w.merchantID)
	_, adm3 := bilNewPersonAndVisit(t, w.qeEnv, "CRC3", "Pasien Credit Cash 3")
	payChargeAPI(t, w.qeEnv, adm3, "CRC3", "100000.00")
	status, out = payPostPayment(t, w.qeEnv, adm3, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "100000.00", nil)},
		"request_id": payReqID(),
	})
	data = payMapData(t, status, out, http.StatusCreated)
	rt := paySub(data, "payment")["doc_no"].(string)
	if !strings.HasSuffix(rt, "-000"+fmt.Sprint(toInt(receiptsBefore)+1)) {
		t.Fatalf("next RT = %s want seq %s+1", rt, receiptsBefore)
	}

	// tanpa sesi open → 409 no open cash session.
	adm4, _, _ := creditVisitWithCredit(t, w, "CRC4", "Pasien Credit Cash 4")
	voidCloseSessions(t, w.qeEnv)
	status, out = creditCashRefund(t, w.qeEnv, adm4, map[string]any{
		"amount": "35000.00", "reason_id": reason, "request_id": payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "no open cash session" {
		t.Fatalf("no session = %d %v", status, out)
	}

	// user tanpa cashier.payment.create → 403.
	token := kasRestrictedToken(t, w, "Kasir Credit Nol")
	status, out = qeRequestToken(t, w.router, http.MethodPost,
		"/api/v1/cashier/admissions/"+adm4+"/credit/cash-refund",
		token, w.companyID, w.merchantID, map[string]any{
			"amount": "35000.00", "reason_id": reason, "request_id": payReqID(),
		})
	if status != http.StatusForbidden {
		t.Fatalf("403 = %d %v", status, out)
	}
}

// bkRegexLike reports whether s matches ^BK-\d{8}-\d{4}$.
func bkRegexLike(s string) bool {
	if len(s) != 16 || !strings.HasPrefix(s, "BK-") {
		return false
	}
	for i := 3; i < 11; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	if s[11] != '-' {
		return false
	}
	for i := 12; i < 16; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// toInt parses a small decimal count string.
func toInt(s string) int {
	var v int
	fmt.Sscanf(s, "%d", &v)
	return v
}

// TestCashierCredit_DepositCashRefund — @AC-30: kembalikan saldo uang muka
// tunai → BK-, saldo 0, note = "<nama alasan> — <note>", tanpa alokasi.
func TestCashierCredit_DepositCashRefund(t *testing.T) {
	w := kasNewWorld(t, "credit.depout")
	methods := payMethods(t, w.qeEnv)
	reason, reasonName := creditReasonID(t, w.qeEnv, "refund_request")
	person := pcNewPerson(t, w.qeEnv, "Pasien Deposit Out")
	payOpenSession(t, w)
	status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  person,
		"lines":      []map[string]any{payMethodBody(methods, "cash", "120000.00", nil)},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)

	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/cash-refund", map[string]any{
		"person_id": person, "amount": "120000.00", "reason_id": reason,
		"note": "uang kembali", "request_id": payReqID(),
	})
	data := payMapData(t, status, out, http.StatusCreated)
	doc := paySub(data, "payment")
	if !bkRegexLike(doc["doc_no"].(string)) {
		t.Fatalf("doc_no = %v", doc["doc_no"])
	}
	// saldo 0.
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2",
		w.merchantID, person); got != "0.00" {
		t.Fatalf("deposit balance = %s want 0.00", got)
	}
	// payment.note = "<nama alasan> — <note>".
	if got := paySQLString(t, w.qeEnv,
		"SELECT note FROM operations.payment WHERE id=$1", doc["id"].(string)); got != reasonName+" — uang kembali" {
		t.Fatalf("note = %s want %s", got, reasonName+" — uang kembali")
	}
	// deposit withdraw_cash −120000; TANPA baris alokasi.
	if got := paySQLString(t, w.qeEnv,
		"SELECT amount::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2 AND kind='withdraw_cash'",
		w.merchantID, person); got != "-120000.00" {
		t.Fatalf("withdraw_cash = %s", got)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM operations.payment_allocation WHERE payment_id=$1",
		doc["id"].(string)); got != "0" {
		t.Fatalf("allocations = %s want 0", got)
	}
	// pengulangan > available → 409 insufficient deposit balance.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/cash-refund", map[string]any{
		"person_id": person, "amount": "1000.00", "reason_id": reason,
		"request_id": payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "insufficient deposit balance" {
		t.Fatalf("insufficient = %d %v", status, out)
	}
}

// TestCashierCredit_RefundQueue — @AC-12 + @AC-28 + @AC-30: pengajuan
// (credit/deposit), validasi, alur penuh Keuangan, list + visibilitas.
func TestCashierCredit_RefundQueue(t *testing.T) {
	w := kasNewWorld(t, "credit.queue")
	methods := payMethods(t, w.qeEnv)
	transferID := methods["transfer"]["id"].(string)
	cashID := methods["cash"]["id"].(string)
	reason, _ := creditReasonID(t, w.qeEnv, "refund_request")
	rejectReason, _ := creditReasonID(t, w.qeEnv, "refund_reject")
	bankBCA := creditBankID(t, w.qeEnv, "BCA")

	// kredit 35000 (visit A) → pengajuan credit non-tunai.
	admA, _, personA := creditVisitWithCredit(t, w, "CRQ-A", "Pasien Queue A")
	reqA := payReqID()
	// pengajuan SEBAGIAN kredit (20000 dari 35000) — sisanya 15000 tetap
	// available untuk guard berikutnya.
	status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests", map[string]any{
		"source": "credit", "admission_id": admA, "person_id": personA,
		"amount": "20000.00", "method_id": transferID, "bank_id": bankBCA,
		"account_number": "1234567890", "account_name": "Pasien Queue A",
		"reason_id": reason, "note": "transfer ke BCA", "request_id": reqA,
	})
	data := payMapData(t, status, out, http.StatusCreated)
	rrA := data["id"].(string)
	if data["status"] != "requested" {
		t.Fatalf("status = %v", data["status"])
	}
	bank := paySub(data, "bank")
	if bank["name"] != "BCA" {
		t.Fatalf("bank = %v", bank)
	}
	if paySub(data, "method")["kind"] != "transfer" {
		t.Fatalf("method = %v", data["method"])
	}
	// credit.available berkurang (pending).
	sum := paySummary(t, w.qeEnv, admA)
	credit := paySub(sum, "credit")
	if credit["balance"] != "35000.00" || credit["pending_refund"] != "20000.00" || credit["available"] != "15000.00" {
		t.Fatalf("pending credit = %v", credit)
	}
	// method tunai → 400 (amount 15000 = available, lolos cek kredit).
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests", map[string]any{
		"source": "credit", "admission_id": admA, "person_id": personA,
		"amount": "15000.00", "method_id": cashID, "bank_id": bankBCA,
		"account_number": "1234567890", "account_name": "x",
		"reason_id": reason, "request_id": payReqID(),
	})
	if status != http.StatusBadRequest || out["error"] != "method must be non-cash" {
		t.Fatalf("cash method = %d %v", status, out)
	}
	// tanpa bank/account → 400.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests", map[string]any{
		"source": "credit", "admission_id": admA, "person_id": personA,
		"amount": "15000.00", "method_id": transferID,
		"reason_id": reason, "request_id": payReqID(),
	})
	if status != http.StatusBadRequest || out["error"] != "bank account required" {
		t.Fatalf("no bank = %d %v", status, out)
	}
	// replay request_id sama → 200 pengajuan asli.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests", map[string]any{
		"source": "credit", "admission_id": admA, "person_id": personA,
		"amount": "20000.00", "method_id": transferID, "bank_id": bankBCA,
		"account_number": "1234567890", "account_name": "Pasien Queue A",
		"reason_id": reason, "request_id": reqA,
	})
	data = payMapData(t, status, out, http.StatusOK)
	if data["id"].(string) != rrA || data["status"] != "requested" {
		t.Fatalf("replay = %v", data["status"])
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM cashier.refund_request WHERE merchant_id=$1 AND request_id=$2",
		w.merchantID, reqA); got != "1" {
		t.Fatalf("replay wrote = %s", got)
	}

	// deposit: topup 2×120000 → pengajuan deposit 120000 (held; tersedia
	// masih 120000 — void kwitansi topup lolos guard saldo Task 1 lalu
	// kena guard refund pending).
	_, admB := bilNewPersonAndVisit(t, w.qeEnv, "CRQ-B", "Pasien Queue B")
	personB := paySQLString(t, w.qeEnv,
		"SELECT person_id::text FROM operations.admission WHERE id=$1", admB)
	ridVoid, _ := creditReasonID(t, w.qeEnv, "receipt_void")
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM cashier.cash_session WHERE merchant_id=$1 AND user_id=$2 AND status='open'",
		w.merchantID, w.userID); got == "0" {
		payOpenSession(t, w)
	}
	var topB string
	for range [2]struct{}{} {
		status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
			"person_id":  personB,
			"lines":      []map[string]any{payMethodBody(methods, "cash", "120000.00", nil)},
			"request_id": payReqID(),
		})
		topB = voidPayID(t, status, out, http.StatusCreated)
	}
	reqB := payReqID()
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests", map[string]any{
		"source": "deposit", "person_id": personB,
		"amount": "120000.00", "method_id": transferID, "bank_id": bankBCA,
		"account_number": "9998887776", "account_name": "Pasien Queue B",
		"reason_id": reason, "request_id": reqB,
	})
	data = payMapData(t, status, out, http.StatusCreated)
	rrB := data["id"].(string)

	// saldo terkunci: deposit_apply 170000 (= tersedia 120000 + 50000
	// di atas sisa tersedia) → 409.
	payChargeAPI(t, w.qeEnv, admB, "CRQ-B", "170000.00")
	status, out = payPostPayment(t, w.qeEnv, admB, map[string]any{
		"lines":         []map[string]any{},
		"deposit_apply": "170000.00",
		"request_id":    payReqID(),
	})
	if status != http.StatusConflict || out["error"] != "insufficient deposit balance" {
		t.Fatalf("held deposit = %d %v", status, out)
	}

	// ALUR PENUH MINOR-1: void kwitansi topup (120000) dengan pengajuan
	// pending → 409 refund request pending (guard saldo Task 1 lolos:
	// tersedia 120000 ≥ Σ topup kwitansi).
	status, out = voidPost(t, w.qeEnv, topB, map[string]any{"reason_id": ridVoid})
	if status != http.StatusConflict || out["error"] != "refund request pending" {
		t.Fatalf("pending guard = %d %v", status, out)
	}

	// decide paid tanpa reference → 400.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests/"+rrB+"/decide",
		map[string]any{"decision": "paid"})
	if status != http.StatusBadRequest || out["error"] != "reference required" {
		t.Fatalf("no reference = %d %v", status, out)
	}
	// decide paid + reference → 200 paid.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests/"+rrB+"/decide",
		map[string]any{"decision": "paid", "reference": "TRF-88213"})
	data = payMapData(t, status, out, http.StatusOK)
	if data["status"] != "paid" || data["paid_reference"] != "TRF-88213" {
		t.Fatalf("decide paid = %v %v", data["status"], data["paid_reference"])
	}
	payB := data["payment_id"].(string)
	// deposit withdraw_transfer + payment transfer tercatat; saldo 0.
	if got := paySQLString(t, w.qeEnv, `
		SELECT amount::text FROM operations.deposit WHERE refund_request_id=$1 AND kind='withdraw_transfer'`,
		rrB); got != "-120000.00" {
		t.Fatalf("withdraw_transfer = %s", got)
	}
	if got := paySQLString(t, w.qeEnv, `
		SELECT doc_kind FROM operations.payment WHERE id=$1`, payB); got != "transfer" {
		t.Fatalf("proof payment = %s", got)
	}
	if got := paySQLString(t, w.qeEnv, `
		SELECT COALESCE(doc_no::text,'NULL') FROM operations.payment WHERE id=$1`, payB); got != "NULL" {
		t.Fatalf("proof doc_no = %s", got)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2",
		w.merchantID, personB); got != "120000.00" {
		t.Fatalf("post-paid balance = %s", got)
	}
	// decide ulang → 409.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests/"+rrB+"/decide",
		map[string]any{"decision": "paid", "reference": "TRF-88213"})
	if status != http.StatusConflict || out["error"] != "refund request already decided" {
		t.Fatalf("re-decide = %d %v", status, out)
	}

	// pengajuan A di-reject: tanpa alasan → 400; dengan alasan → 200,
	// held terbuka (kredit kembali available).
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests/"+rrA+"/decide",
		map[string]any{"decision": "rejected"})
	if status != http.StatusBadRequest || out["error"] != "reject reason required" {
		t.Fatalf("no reject reason = %d %v", status, out)
	}
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/refund-requests/"+rrA+"/decide",
		map[string]any{"decision": "rejected", "reason_id": rejectReason})
	data = payMapData(t, status, out, http.StatusOK)
	if data["status"] != "rejected" {
		t.Fatalf("decide rejected = %v", data["status"])
	}
	sum = paySummary(t, w.qeEnv, admA)
	if paySub(sum, "credit")["available"] != "35000.00" {
		t.Fatalf("released credit = %v", paySub(sum, "credit"))
	}

	// GET list status=requested → 0; decided → total 2; offset/limit.
	status, out = qeRequest(t, w.qeEnv, http.MethodGet,
		"/api/v1/cashier/refund-requests?status=requested&offset=0&limit=20", nil)
	data = payMapData(t, status, out, http.StatusOK)
	if data["total"].(float64) != 0 {
		t.Fatalf("requested total = %v", data["total"])
	}
	status, out = qeRequest(t, w.qeEnv, http.MethodGet,
		"/api/v1/cashier/refund-requests?status=decided&offset=0&limit=20", nil)
	data = payMapData(t, status, out, http.StatusOK)
	if data["total"].(float64) != 2 {
		t.Fatalf("decided total = %v", data["total"])
	}
	rows, _ := data["rows"].([]any)
	row0 := rows[0].(map[string]any)
	// requested_at DESC → pengajuan B (terbaru) di atas; rekening PENUH
	// bagi approver.
	if row0["account_number"] != "9998887776" {
		t.Fatalf("row0 account = %v", row0["account_number"])
	}
	if paySub(row0, "patient")["full_name"] != "Pasien Queue B" {
		t.Fatalf("row0 patient = %v", row0["patient"])
	}
	if paySub(row0, "bank")["name"] != "BCA" || paySub(row0, "method")["kind"] != "transfer" {
		t.Fatalf("row0 bank/method = %v %v", row0["bank"], row0["method"])
	}
	status, out = qeRequest(t, w.qeEnv, http.MethodGet,
		"/api/v1/cashier/refund-requests?status=decided&offset=1&limit=1", nil)
	data = payMapData(t, status, out, http.StatusOK)
	rows, _ = data["rows"].([]any)
	if data["total"].(float64) != 2 || len(rows) != 1 {
		t.Fatalf("paged = %v %d", data["total"], len(rows))
	}
	if rows[0].(map[string]any)["id"].(string) != rrA {
		t.Fatalf("page 2 row = %v", rows[0])
	}

	// VISIBILITAS MINOR-7: pembuat (kasir payment.create tanpa approve)
	// → hanya pengajuan sendiri + account_number '****'.
	ctx := context.Background()
	kasirRole := seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, w.userID, "Kasir Queue", "cashier.payment.create")
	rec := switchRole(w.router, w.token, w.companyID, w.merchantID, kasirRole, w.cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch kasir = %d %s", rec.Code, rec.Body.String())
	}
	kasirToken, _ := dataStringMap(t, rec)["token"].(string)
	// pembuat buat SATU pengajuan baru (kredit A masih 35000 available).
	reqC := payReqID()
	status, out = qeRequestToken(t, w.router, http.MethodPost, "/api/v1/cashier/refund-requests",
		kasirToken, w.companyID, w.merchantID, map[string]any{
			"source": "credit", "admission_id": admA, "person_id": personA,
			"amount": "35000.00", "method_id": transferID, "bank_id": bankBCA,
			"account_number": "5555444433", "account_name": "Pasien Queue A",
			"reason_id": reason, "request_id": reqC,
		})
	data = payMapData(t, status, out, http.StatusCreated)
	rrC := data["id"].(string)
	status, out = qeRequestToken(t, w.router, http.MethodGet,
		"/api/v1/cashier/refund-requests?status=requested&offset=0&limit=20",
		kasirToken, w.companyID, w.merchantID, nil)
	data = payMapData(t, status, out, http.StatusOK)
	rows, _ = data["rows"].([]any)
	if data["total"].(float64) != 1 || len(rows) != 1 {
		t.Fatalf("creator list = %v %d", data["total"], len(rows))
	}
	if rows[0].(map[string]any)["account_number"] != "****" {
		t.Fatalf("creator sees account = %v", rows[0].(map[string]any)["account_number"])
	}
	// decide oleh pembuat → 403.
	status, out = qeRequestToken(t, w.router, http.MethodPost,
		"/api/v1/cashier/refund-requests/"+rrC+"/decide",
		kasirToken, w.companyID, w.merchantID, map[string]any{"decision": "paid", "reference": "X"})
	if status != http.StatusForbidden {
		t.Fatalf("creator decide = %d %v", status, out)
	}

	// user tanpa keduanya → GET list 403.
	token := kasRestrictedToken(t, w, "Tanpa Izin Queue")
	status, out = qeRequestToken(t, w.router, http.MethodGet,
		"/api/v1/cashier/refund-requests?status=requested", token, w.companyID, w.merchantID, nil)
	if status != http.StatusForbidden {
		t.Fatalf("no-perm list = %d %v", status, out)
	}
}
