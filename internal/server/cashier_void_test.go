//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
)

// TestCashierVoid_* — pembatalan kwitansi kasir (plan-06 Task 1, spec
// 2026-12-23-kasir-rajal-v1 §T.2/§T.4c: baris cermin mirror penuh, guards,
// kwitansi deposit murni).

// voidReasonID returns one active master reason of category receipt_void
// (id dari API master — TIDAK hardcode).
func voidReasonID(t *testing.T, e *qeEnv) string {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/reasons", nil)
	if status != http.StatusOK {
		t.Fatalf("GET reasons = %d %v", status, out)
	}
	for _, row := range payDataSlice(t, out) {
		if row["category"] == "receipt_void" && row["is_active"] == true {
			return row["id"].(string)
		}
	}
	t.Fatalf("no active receipt_void reason")
	return ""
}

// voidPost posts POST /cashier/payments/:id/void.
func voidPost(t *testing.T, e *qeEnv, paymentID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e, http.MethodPost, "/api/v1/cashier/payments/"+paymentID+"/void", body)
}

// voidSQLRows reads text columns of several rows (assertion helper).
func voidSQLRows(t *testing.T, e *qeEnv, query string, args ...any) [][]string {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("sql %q: %v", query, err)
	}
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			t.Fatalf("rows.Values: %v", err)
		}
		row := make([]string, 0, len(vals))
		for _, v := range vals {
			s, _ := v.(string)
			row = append(row, s)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	return out
}

// voidCloseSessions closes every open/pending cash session of the merchant
// (SQL — meniru tutup shift tanpa API sesi).
func voidCloseSessions(t *testing.T, e *qeEnv) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		"UPDATE cashier.cash_session SET status='closed', closed_at=now(), closed_day=CURRENT_DATE WHERE merchant_id=$1 AND status <> 'closed'",
		e.merchantID); err != nil {
		t.Fatalf("close sessions: %v", err)
	}
}

// voidPendingDepositRefund inserts one refund_request (source=deposit,
// status=requested, TANPA tautan deposit — guard berbasis person, MINOR-1).
func voidPendingDepositRefund(t *testing.T, w *kasWorld, personID, methodID, reasonID string, amount string) {
	t.Helper()
	ctx := context.Background()
	// lazy seed bank lewat API master (GET /cashier/banks), lalu ambil satu id.
	if status, out := qeRequest(t, w.qeEnv, http.MethodGet, "/api/v1/cashier/banks", nil); status != http.StatusOK {
		t.Fatalf("GET banks = %d %v", status, out)
	}
	var bankID string
	if err := w.pool.QueryRow(ctx,
		"SELECT id::text FROM cashier.bank WHERE merchant_id=$1 ORDER BY sort_order LIMIT 1",
		w.merchantID).Scan(&bankID); err != nil {
		t.Fatalf("resolve bank: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO cashier.refund_request (company_id, merchant_id, person_id, source, amount,
			method_id, bank_id, account_number, account_name, reason_id, requested_by, request_id, tx_day)
		VALUES ($1,$2,$3,'deposit',$4::numeric,$5::uuid,$6::uuid,'1234567890','PT Test',$7::uuid,$8::uuid,$9::uuid,CURRENT_DATE)`,
		w.companyID, w.merchantID, personID, amount, methodID, bankID, reasonID, w.userID, payReqID()); err != nil {
		t.Fatalf("insert refund_request: %v", err)
	}
}

// voidPayID asserts 201/200 and returns the payment id.
func voidPayID(t *testing.T, status int, out map[string]any, want int) string {
	t.Helper()
	data := payMapData(t, status, out, want)
	doc := paySub(data, "payment")
	id, _ := doc["id"].(string)
	if id == "" {
		t.Fatalf("missing payment id: %v", data)
	}
	return id
}

// TestCashierVoid_FullMirror — @AC-9 pembayaran campuran + deposit_apply →
// void → baris cermin lengkap, saldo deposit kembali, sisa tagihan unpaid.
func TestCashierVoid_FullMirror(t *testing.T) {
	w := kasNewWorld(t, "void.mirror")
	_, adm := bilNewPersonAndVisit(t, w.qeEnv, "VOIDM", "Pasien Void Mirror")
	personID := paySQLString(t, w.qeEnv, "SELECT person_id::text FROM operations.admission WHERE id=$1", adm)
	payChargeAPI(t, w.qeEnv, adm, "VOIDM", "185000.00")
	sessionID := payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)
	// isi saldo uang muka dulu (kwitansi topup 50.000, sesi kas sama).
	status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  personID,
		"lines":      []map[string]any{payMethodBody(methods, "cash", "50000.00", nil)},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)

	status, out = payPostPayment(t, w.qeEnv, adm, map[string]any{
		"lines": []map[string]any{
			payMethodBody(methods, "cash", "100000.00", map[string]any{"tendered": "100000.00"}),
			payMethodBody(methods, "transfer", "35000.00", map[string]any{"reference": "TRF-VOID-1"}),
		},
		"deposit_apply": "50000.00",
		"request_id":    payReqID(),
	})
	payID := voidPayID(t, status, out, http.StatusCreated)

	// void.
	rid := voidReasonID(t, w.qeEnv)
	status, out = voidPost(t, w.qeEnv, payID, map[string]any{"reason_id": rid, "note": "salah pasien"})
	data := payMapData(t, status, out, http.StatusOK)
	doc := paySub(data, "payment")
	if doc["voided"] != true {
		t.Fatalf("payment.voided = %v", doc["voided"])
	}
	sum := paySub(data, "summary")
	totals := paySub(sum, "totals")
	if totals["balance"] != "185000.00" || sum["status"] != "unpaid" {
		t.Fatalf("after void totals/status = %v %v", totals, sum["status"])
	}
	pays, _ := sum["payments"].([]any)
	if len(pays) != 1 {
		t.Fatalf("payments = %v", sum["payments"])
	}
	pays0 := pays[0].(map[string]any)
	if pays0["voided"] != true {
		t.Fatalf("history voided = %v", pays0["voided"])
	}

	// baris cermin payment_line: direction disalin, angka negatif,
	// reversal_of benar, sesi tunai = sesi PEMBATAL, non-tunai NULL.
	mirror := voidSQLRows(t, w.qeEnv, `
		SELECT pm.kind, l.direction, l.amount::text, COALESCE(l.session_id::text,'NULL')
		FROM operations.payment_line l
		JOIN cashier.payment_method pm ON pm.id = l.method_id
		WHERE l.payment_id=$1 AND l.reversal_of IS NOT NULL ORDER BY pm.kind`, payID)
	if len(mirror) != 2 {
		t.Fatalf("mirror lines = %v", mirror)
	}
	if mirror[0][0] != "cash" || mirror[0][1] != "in" || mirror[0][2] != "-100000.00" || mirror[0][3] != sessionID {
		t.Fatalf("cash mirror = %v want in -100000.00 session %s", mirror[0], sessionID)
	}
	if mirror[1][0] != "transfer" || mirror[1][1] != "in" || mirror[1][2] != "-35000.00" || mirror[1][3] != "NULL" {
		t.Fatalf("transfer mirror = %v", mirror[1])
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM operations.payment_line m JOIN operations.payment_line o ON o.id=m.reversal_of WHERE m.payment_id=$1", payID); got != "2" {
		t.Fatalf("reversal_of links = %s", got)
	}
	// kas sesi pembatal: baris tunai cermin −100.000; NET sesi = 0
	// (kwitansi asli bayar di sesi yang sama).
	if got := paySQLString(t, w.qeEnv, `
		SELECT COALESCE(SUM(l.amount),0)::text FROM operations.payment_line l
		JOIN cashier.payment_method pm ON pm.id=l.method_id
		WHERE l.session_id=$1 AND l.reversal_of IS NOT NULL AND pm.kind='cash'`, sessionID); got != "-100000.00" {
		t.Fatalf("void session cash mirror = %s", got)
	}
	// NET sesi = topup tunai 50.000 (masuk tetap); baris tunai kwitansi
	// yang dibatalkan sudah dinegasikan cerminnya (−100.000 − +100.000 = 0).
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.payment_line WHERE session_id=$1", sessionID); got != "50000.00" {
		t.Fatalf("void session cash NET = %s want 50000.00", got)
	}

	// alokasi cermin money + deposit.
	if got := paySQLString(t, w.qeEnv,
		"SELECT amount::text FROM operations.payment_allocation WHERE payment_id=$1 AND source='money' AND reversal_of IS NOT NULL", payID); got != "-135000.00" {
		t.Fatalf("money mirror = %s", got)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT amount::text FROM operations.payment_allocation WHERE payment_id=$1 AND source='deposit' AND reversal_of IS NOT NULL", payID); got != "-50000.00" {
		t.Fatalf("deposit mirror = %s", got)
	}
	// deposit apply cermin → saldo deposit kembali +50.000.
	if got := paySQLString(t, w.qeEnv,
		"SELECT amount::text FROM operations.deposit WHERE payment_id=$1 AND kind='apply' AND reversal_of IS NOT NULL", payID); got != "50000.00" {
		t.Fatalf("apply mirror = %s", got)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2",
		w.merchantID, personID); got != "50000.00" {
		t.Fatalf("deposit balance = %s want 50000.00", got)
	}
	// payment_void tepat 1 baris, sesi = sesi pembatal.
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM operations.payment_void WHERE payment_id=$1", payID); got != "1" {
		t.Fatalf("payment_void count = %s", got)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT session_id::text FROM operations.payment_void WHERE payment_id=$1", payID); got != sessionID {
		t.Fatalf("void session = %s want %s", got, sessionID)
	}
}

// TestCashierVoid_DepositAndDiscount — @AC-9 bayar + deposit_add + diskon
// nominal → void → saldo deposit turun, sisa penuh, diskon cermin.
func TestCashierVoid_DepositAndDiscount(t *testing.T) {
	w := kasNewWorld(t, "void.disc")
	_, adm := bilNewPersonAndVisit(t, w.qeEnv, "VOIDD", "Pasien Void Diskon")
	personID := paySQLString(t, w.qeEnv, "SELECT person_id::text FROM operations.admission WHERE id=$1", adm)
	payChargeAPI(t, w.qeEnv, adm, "VOIDD", "185000.00")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)
	discReason := payDiscountReasonID(t, w.qeEnv)

	status, out := payPostPayment(t, w.qeEnv, adm, map[string]any{
		"lines":       []map[string]any{payMethodBody(methods, "cash", "260000.00", nil)},
		"deposit_add": "100000.00",
		"discount":    map[string]any{"type": "nominal", "value": "25000.00", "reason_id": discReason},
		"request_id":  payReqID(),
	})
	payID := voidPayID(t, status, out, http.StatusCreated)
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2",
		w.merchantID, personID); got != "100000.00" {
		t.Fatalf("pre-void deposit = %s", got)
	}

	rid := voidReasonID(t, w.qeEnv)
	status, out = voidPost(t, w.qeEnv, payID, map[string]any{"reason_id": rid, "note": "batal"})
	payMapData(t, status, out, http.StatusOK)

	// saldo deposit kembali −100.000 (jadi 0), sisa kembali penuh.
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2",
		w.merchantID, personID); got != "0.00" {
		t.Fatalf("post-void deposit = %s want 0.00", got)
	}
	sum := paySummary(t, w.qeEnv, adm)
	totals := paySub(sum, "totals")
	if totals["balance"] != "185000.00" || totals["discount"] != "0.00" || sum["status"] != "unpaid" {
		t.Fatalf("post-void totals/status = %v %v", totals, sum["status"])
	}
	// alokasi diskon cermin dengan reason_id disalin.
	dm := voidSQLRows(t, w.qeEnv, `
		SELECT amount::text, COALESCE(discount_type::text,''), COALESCE(discount_value::text,''), COALESCE(reason_id::text,'')
		FROM operations.payment_allocation
		WHERE payment_id=$1 AND source='discount' AND reversal_of IS NOT NULL`, payID)
	if len(dm) != 1 || dm[0][0] != "-25000.00" || dm[0][1] != "nominal" || dm[0][2] != "25000.00" || dm[0][3] != discReason {
		t.Fatalf("discount mirror = %v want -25000.00 nominal 25000.00 %s", dm, discReason)
	}
}

// TestCashierVoid_Guards — pesan validasi §T.4c: sudah batal, saldo uang
// muka, doc_kind, sesi kas, alasan, lintas merchant, refund pending, dan
// EQUAL-PASS guard kredit.
func TestCashierVoid_Guards(t *testing.T) {
	w := kasNewWorld(t, "void.guard")
	methods := payMethods(t, w.qeEnv)
	rid := voidReasonID(t, w.qeEnv)
	discReason := payDiscountReasonID(t, w.qeEnv)

	// (a) void dua kali → 409 payment already voided.
	_, admA := bilNewPersonAndVisit(t, w.qeEnv, "VOIDG-A", "Pasien Void Guard A")
	payChargeAPI(t, w.qeEnv, admA, "VOIDG-A", "185000.00")
	payOpenSession(t, w)
	status, out := payPostPayment(t, w.qeEnv, admA, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	p1 := voidPayID(t, status, out, http.StatusCreated)
	status, out = voidPost(t, w.qeEnv, p1, map[string]any{"reason_id": rid})
	payMapData(t, status, out, http.StatusOK)
	status, out = voidPost(t, w.qeEnv, p1, map[string]any{"reason_id": rid})
	if status != http.StatusConflict || out["error"] != "payment already voided" {
		t.Fatalf("re-void = %d %v", status, out)
	}

	// (b) void topup setelah saldonya dipakai bayar → 409 insufficient.
	_, admB := bilNewPersonAndVisit(t, w.qeEnv, "VOIDG-B", "Pasien Void Guard B")
	personB := paySQLString(t, w.qeEnv, "SELECT person_id::text FROM operations.admission WHERE id=$1", admB)
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  personB,
		"lines":      []map[string]any{payMethodBody(methods, "cash", "100000.00", nil)},
		"request_id": payReqID(),
	})
	rTop := voidPayID(t, status, out, http.StatusCreated)
	payChargeAPI(t, w.qeEnv, admB, "VOIDG-B", "100000.00")
	status, out = payPostPayment(t, w.qeEnv, admB, map[string]any{
		"lines":         []map[string]any{},
		"deposit_apply": "100000.00",
		"request_id":    payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)
	status, out = voidPost(t, w.qeEnv, rTop, map[string]any{"reason_id": rid})
	if status != http.StatusConflict || out["error"] != "insufficient deposit balance" {
		t.Fatalf("void spent topup = %d %v", status, out)
	}

	// (c) doc_kind='cash_out' → 409 document cannot be voided.
	personA := paySQLString(t, w.qeEnv, "SELECT person_id::text FROM operations.admission WHERE id=$1", admA)
	var cashOutID string
	if err := w.pool.QueryRow(context.Background(), `
		INSERT INTO operations.payment (company_id, merchant_id, person_id, touches_cash, doc_kind,
			doc_no, tx_day, total_received, total_tendered, request_id, recorded_by)
		VALUES ($1,$2,$3,false,'cash_out','BK-20260101-0001',CURRENT_DATE,0,0,$4,$5) RETURNING id::text`,
		w.companyID, w.merchantID, personA, payReqID(), w.userID).Scan(&cashOutID); err != nil {
		t.Fatalf("insert cash_out: %v", err)
	}
	status, out = voidPost(t, w.qeEnv, cashOutID, map[string]any{"reason_id": rid})
	if status != http.StatusConflict || out["error"] != "document cannot be voided" {
		t.Fatalf("void cash_out = %d %v", status, out)
	}

	// (d) alasan: kosong → 400 reason is required; kategori discount →
	// 400 reason is not active (kwitansi tunai P2, sesi masih open).
	_, admC := bilNewPersonAndVisit(t, w.qeEnv, "VOIDG-C", "Pasien Void Guard C")
	payChargeAPI(t, w.qeEnv, admC, "VOIDG-C", "185000.00")
	status, out = payPostPayment(t, w.qeEnv, admC, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	p2 := voidPayID(t, status, out, http.StatusCreated)
	status, out = voidPost(t, w.qeEnv, p2, map[string]any{})
	if status != http.StatusBadRequest || out["error"] != "reason is required" {
		t.Fatalf("no reason = %d %v", status, out)
	}
	status, out = voidPost(t, w.qeEnv, p2, map[string]any{"reason_id": discReason})
	if status != http.StatusBadRequest || out["error"] != "reason is not active" {
		t.Fatalf("discount reason = %d %v", status, out)
	}

	// (e) kwitansi merchant lain → 404 payment not found.
	ctx := context.Background()
	mid2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "kasir-void-2")
	status, out = qeRequestToken(t, w.router, http.MethodPost, "/api/v1/cashier/payments/"+p2+"/void",
		w.token, w.companyID, mid2, map[string]any{"reason_id": rid})
	if status != http.StatusNotFound || out["error"] != "payment not found" {
		t.Fatalf("cross merchant = %d %v", status, out)
	}

	// (f) tutup semua sesi → kwitansi murni NON-TUNAI tetap bisa batal
	// (200) dengan baris cermin session_id NULL (MINOR-3); baris TUNAI
	// ditolak 409 no open cash session.
	voidCloseSessions(t, w.qeEnv)
	_, admD := bilNewPersonAndVisit(t, w.qeEnv, "VOIDG-D", "Pasien Void NonCash")
	payChargeAPI(t, w.qeEnv, admD, "VOIDG-D", "185000.00")
	status, out = payPostPayment(t, w.qeEnv, admD, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "transfer", "185000.00", map[string]any{"reference": "TRF-VOID-NC"})},
		"request_id": payReqID(),
	})
	p3 := voidPayID(t, status, out, http.StatusCreated)
	status, out = voidPost(t, w.qeEnv, p3, map[string]any{"reason_id": rid})
	payMapData(t, status, out, http.StatusOK)
	if got := paySQLString(t, w.qeEnv, `
		SELECT COALESCE(session_id::text,'NULL') FROM operations.payment_line
		WHERE payment_id=$1 AND reversal_of IS NOT NULL`, p3); got != "NULL" {
		t.Fatalf("non-cash mirror session = %s want NULL", got)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(session_id::text,'NULL') FROM operations.payment_void WHERE payment_id=$1", p3); got != "NULL" {
		t.Fatalf("non-cash void session = %s want NULL", got)
	}
	status, out = voidPost(t, w.qeEnv, p2, map[string]any{"reason_id": rid})
	if status != http.StatusConflict || out["error"] != "no open cash session" {
		t.Fatalf("cash void without session = %d %v", status, out)
	}

	// (g) topup dengan pengajuan deposit masih requested → 409 refund
	// request pending (topup kedua menutup guard saldo: tersedia ≥ Σ topup).
	payOpenSession(t, w)
	personD := pcNewPerson(t, w.qeEnv, "Pasien Void Refund")
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  personD,
		"lines":      []map[string]any{payMethodBody(methods, "cash", "100000.00", nil)},
		"request_id": payReqID(),
	})
	rD1 := voidPayID(t, status, out, http.StatusCreated)
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  personD,
		"lines":      []map[string]any{payMethodBody(methods, "cash", "50000.00", nil)},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)
	voidPendingDepositRefund(t, w, personD, methods["transfer"]["id"].(string), rid, "50000.00")
	status, out = voidPost(t, w.qeEnv, rD1, map[string]any{"reason_id": rid})
	if status != http.StatusConflict || out["error"] != "refund request pending" {
		t.Fatalf("refund pending = %d %v", status, out)
	}

	// (h) EQUAL-PASS guard kredit: kredit TERBUKA 35.000 (bayar penuh →
	// batal SATU baris tagihan → kwitansi BELUM dibatalkan) → void kwitansi
	// → 200 dan saldo kredit kembali 0 — tidak yatim.
	_, admF := bilNewPersonAndVisit(t, w.qeEnv, "VOIDG-F", "Pasien Void Kredit")
	payChargeAPI(t, w.qeEnv, admF, "VOIDG-F1", "150000.00")
	// charge kedua 35.000 via SQL (baris + split patient — default list
	// merchant tidak memuat item ini).
	itemF2 := plCreateItem(t, w.qeEnv, "BIL-VOIDG-F2", "consultation")
	listF2 := plCreateList(t, w.qeEnv, "BILL-VOIDG-F2", "", "", "")
	var acctF string
	if err := w.pool.QueryRow(context.Background(),
		"SELECT id::text FROM operations.billing_account WHERE admission_id=$1", admF).Scan(&acctF); err != nil {
		t.Fatalf("resolve account: %v", err)
	}
	var chargeF2 string
	if err := w.pool.QueryRow(context.Background(),
		"INSERT INTO operations.charge (company_id, merchant_id, account_id, admission_id, service_item_id, quantity, service_date) VALUES ($1,$2,$3,$4,$5,1,CURRENT_DATE) RETURNING id::text",
		w.companyID, w.merchantID, acctF, admF, itemF2).Scan(&chargeF2); err != nil {
		t.Fatalf("seed charge F2: %v", err)
	}
	if _, err := w.pool.Exec(context.Background(),
		"INSERT INTO operations.charge_split (company_id, merchant_id, charge_id, seq, party, coverage, price_list_id, unit_amount, gross_amount, amount) VALUES ($1,$2,$3,1,'patient','uncovered',$4,$5,$5,$5)",
		w.companyID, w.merchantID, chargeF2, listF2, "35000.00"); err != nil {
		t.Fatalf("seed split F2: %v", err)
	}
	status, out = payPostPayment(t, w.qeEnv, admF, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	pF := voidPayID(t, status, out, http.StatusCreated)
	chargeB := paySQLString(t, w.qeEnv,
		"SELECT id::text FROM operations.charge WHERE admission_id=$1 ORDER BY created_at DESC LIMIT 1", admF)
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/charges/"+chargeB+"/void", map[string]any{"reason": "item salah"})
	payMapData(t, status, out, http.StatusOK)
	sum := paySummary(t, w.qeEnv, admF)
	if paySub(sum, "credit")["balance"] != "35000.00" {
		t.Fatalf("pre-void credit = %v", paySub(sum, "credit"))
	}
	status, out = voidPost(t, w.qeEnv, pF, map[string]any{"reason_id": rid})
	data := payMapData(t, status, out, http.StatusOK)
	sum = paySub(data, "summary")
	// kredit kembali 0 (tidak yatim); sisa = due 150.000 (charge 35.000
	// sudah dibatalkan, seluruh pembayaran 185.000 terbalikkan cermin).
	if paySub(sum, "credit")["balance"] != "0.00" || paySub(sum, "totals")["balance"] != "150000.00" {
		t.Fatalf("post-void credit/totals = %v %v", paySub(sum, "credit"), paySub(sum, "totals"))
	}

	// (i) FIRING guard kredit (skenario MINOR-6 Task 3): due 35.000
	// setelah void SATU baris; kwitansi target money 70.000; kwitansi
	// LAIN punya alokasi refund −35.000 (to-deposit) → saldo kredit NET
	// 0 < kredit yang akan dibalik 35.000 → 409 credit already settled.
	_, admG := bilNewPersonAndVisit(t, w.qeEnv, "VOIDG-G", "Pasien Void Kredit Fire")
	payChargeAPI(t, w.qeEnv, admG, "VOIDG-G1", "35000.00")
	itemG2 := plCreateItem(t, w.qeEnv, "BIL-VOIDG-G2", "consultation")
	listG2 := plCreateList(t, w.qeEnv, "BILL-VOIDG-G2", "", "", "")
	acctG := paySQLString(t, w.qeEnv,
		"SELECT id::text FROM operations.billing_account WHERE admission_id=$1", admG)
	personG := paySQLString(t, w.qeEnv, "SELECT person_id::text FROM operations.admission WHERE id=$1", admG)
	var chargeG2 string
	if err := w.pool.QueryRow(context.Background(),
		"INSERT INTO operations.charge (company_id, merchant_id, account_id, admission_id, service_item_id, quantity, service_date) VALUES ($1,$2,$3,$4,$5,1,CURRENT_DATE) RETURNING id::text",
		w.companyID, w.merchantID, acctG, admG, itemG2).Scan(&chargeG2); err != nil {
		t.Fatalf("seed charge G2: %v", err)
	}
	if _, err := w.pool.Exec(context.Background(),
		"INSERT INTO operations.charge_split (company_id, merchant_id, charge_id, seq, party, coverage, price_list_id, unit_amount, gross_amount, amount) VALUES ($1,$2,$3,1,'patient','uncovered',$4,$5,$5,$5)",
		w.companyID, w.merchantID, chargeG2, listG2, "70000.00"); err != nil {
		t.Fatalf("seed split G2: %v", err)
	}
	status, out = payPostPayment(t, w.qeEnv, admG, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "70000.00", nil)},
		"request_id": payReqID(),
	})
	pG := voidPayID(t, status, out, http.StatusCreated)
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/charges/"+chargeG2+"/void", map[string]any{"reason": "item salah"})
	payMapData(t, status, out, http.StatusOK)
	// kwitansi LAIN + alokasi refund −35.000 (pola INSERT SQL; CHECK
	// chk_payment_allocation_sign: refund → amount < 0).
	var otherPay string
	if err := w.pool.QueryRow(context.Background(), `
		INSERT INTO operations.payment (company_id, merchant_id, person_id, touches_cash, doc_kind,
			doc_no, tx_day, total_received, total_tendered, request_id, recorded_by)
		VALUES ($1,$2,$3,false,'receipt','RT-20990101-0042',CURRENT_DATE,0,0,$4,$5) RETURNING id::text`,
		w.companyID, w.merchantID, personG, payReqID(), w.userID).Scan(&otherPay); err != nil {
		t.Fatalf("insert other payment: %v", err)
	}
	if _, err := w.pool.Exec(context.Background(), `
		INSERT INTO operations.payment_allocation (company_id, merchant_id, payment_id, admission_id,
			account_id, source, amount)
		VALUES ($1,$2,$3,$4,$5,'refund',-35000.00)`,
		w.companyID, w.merchantID, otherPay, admG, acctG); err != nil {
		t.Fatalf("insert refund allocation: %v", err)
	}
	status, out = voidPost(t, w.qeEnv, pG, map[string]any{"reason_id": rid})
	if status != http.StatusConflict || out["error"] != "credit already settled" {
		t.Fatalf("credit settled guard = %d %v", status, out)
	}
}

// TestCashierVoid_KwitansiDepositMurni — @AC-31 lanjutan: kwitansi murni
// deposit apply → void → saldo kembali penuh TANPA uang keluar
// (touches_cash false, tanpa baris tunai cermin).
func TestCashierVoid_KwitansiDepositMurni(t *testing.T) {
	w := kasNewWorld(t, "void.puredep")
	person, adm := bilNewPersonAndVisit(t, w.qeEnv, "VOIDP", "Pasien Void Pure Deposit")
	payChargeAPI(t, w.qeEnv, adm, "VOIDP", "100000.00")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)

	// topup 100.000 lalu kwitansi deposit murni (apply, tanpa baris kas).
	status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  person,
		"lines":      []map[string]any{payMethodBody(methods, "cash", "100000.00", nil)},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)
	status, out = payPostPayment(t, w.qeEnv, adm, map[string]any{
		"lines":         []map[string]any{},
		"deposit_apply": "100000.00",
		"request_id":    payReqID(),
	})
	payID := voidPayID(t, status, out, http.StatusCreated)
	if got := paySQLString(t, w.qeEnv,
		"SELECT touches_cash::text FROM operations.payment WHERE id=$1", payID); got != "false" {
		t.Fatalf("touches_cash = %s", got)
	}

	rid := voidReasonID(t, w.qeEnv)
	status, out = voidPost(t, w.qeEnv, payID, map[string]any{"reason_id": rid, "note": "batal deposit"})
	data := payMapData(t, status, out, http.StatusOK)
	doc := paySub(data, "payment")
	if doc["voided"] != true {
		t.Fatalf("voided = %v", doc["voided"])
	}
	if data["summary"] == nil {
		t.Fatalf("summary missing: %v", data)
	}
	sum := paySub(data, "summary")
	if paySub(sum, "totals")["balance"] != "100000.00" || sum["status"] != "unpaid" {
		t.Fatalf("post-void totals/status = %v %v", paySub(sum, "totals"), sum["status"])
	}
	// saldo deposit kembali penuh 100.000.
	if got := paySQLString(t, w.qeEnv,
		"SELECT COALESCE(SUM(amount),0)::text FROM operations.deposit WHERE merchant_id=$1 AND person_id=$2",
		w.merchantID, person); got != "100000.00" {
		t.Fatalf("deposit balance = %s want 100000.00", got)
	}
	// TANPA baris tunai cermin (kwitansi asli tanpa baris apa pun).
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM operations.payment_line WHERE payment_id=$1", payID); got != "0" {
		t.Fatalf("mirror lines = %s want 0", got)
	}
}
