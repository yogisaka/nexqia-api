//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestCashierReport_* — API 3 laporan agregat + buku transaksi kasir
// (plan-08 Task 1, spec 2026-12-23-kasir-rajal-v1 §T.4g/§T.5): kas harian
// per metode + ringkasan (AC-22), sesi + per-user (AC-22), buku transaksi
// (AC-52). Rentang tanggal = kolom DATE INKLUSIF di zona merchant.

// repRows extracts data.rows as a slice of objects.
func repRows(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	data, _ := out["data"].(map[string]any)
	arr, _ := data["rows"].([]any)
	res := make([]map[string]any, 0, len(arr))
	for _, v := range arr {
		m, _ := v.(map[string]any)
		res = append(res, m)
	}
	return res
}

// repTotal extracts data.total as float64.
func repTotal(t *testing.T, out map[string]any) float64 {
	t.Helper()
	data, _ := out["data"].(map[string]any)
	v, _ := data["total"].(float64)
	return v
}

// repSub returns a nested object of data.
func repSub(t *testing.T, out map[string]any, key string) map[string]any {
	t.Helper()
	data, _ := out["data"].(map[string]any)
	m, _ := data[key].(map[string]any)
	if m == nil {
		t.Fatalf("missing data.%s: %v", key, out)
	}
	return m
}

// repGet GETs one report path with the given token.
func repGet(t *testing.T, e *qeEnv, token, path string) (int, map[string]any) {
	t.Helper()
	return qeRequestToken(t, e.router, http.MethodGet, path, token, e.companyID, e.merchantID, nil)
}

// repFind returns the first row whose key equals val.
func repFind(t *testing.T, rows []map[string]any, key, val string) map[string]any {
	t.Helper()
	for _, r := range rows {
		if r[key] == val {
			return r
		}
	}
	t.Fatalf("no row with %s=%q in %v", key, val, rows)
	return nil
}

// repStaff creates one staff user with cashier permissions and returns
// (userID, username).
func repStaff(t *testing.T, w *kasWorld, suffix, nik string, perms ...string) (string, string) {
	t.Helper()
	ctx := context.Background()
	id, _ := seedStaffUser(t, w.router, w.token, w.companyID, w.merchantID, suffix, nik)
	seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, id, "Kasir Rep "+suffix, perms...)
	return id, "revoke." + suffix
}

// repInsertCashOut inserts one operations.payment (doc_kind='cash_out') with
// one mirror-negative tunai line (DDL plan-01:261-326) — untuk skenario yang
// API tidak memungkinkan (tx_day di luar hari ini / jam 23:30).
func repInsertCashOut(t *testing.T, w *kasWorld, personID, sessionID, methodID, docNo, txDay string, amount string, recordedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	var lineSess any
	if sessionID != "" {
		lineSess = sessionID
	}
	query := "INSERT INTO operations.payment (company_id, merchant_id, person_id, session_id, touches_cash, doc_kind, doc_no, tx_day, total_received, total_tendered, total_change, total_allocated, request_id, recorded_by, recorded_at) VALUES ($1,$2,$3,$4,$5,'cash_out',$6,$7,$8,$8,0,0,gen_random_uuid(),$9,$10) RETURNING id"
	var payID string
	args := []any{w.companyID, w.merchantID, personID, lineSess, sessionID != "", docNo, txDay, amount, w.userID, recordedAt}
	if err := w.pool.QueryRow(ctx, query, args...).Scan(&payID); err != nil {
		t.Fatalf("insert cash_out payment: %v", err)
	}
	if _, err := w.pool.Exec(ctx,
		"INSERT INTO operations.payment_line (company_id, merchant_id, payment_id, session_id, method_id, direction, amount, tendered, change_amount) VALUES ($1,$2,$3,$4,$5,'out',$6,0,0)",
		w.companyID, w.merchantID, payID, lineSess, methodID, "-"+amount); err != nil {
		t.Fatalf("insert cash_out line: %v", err)
	}
}

// repBoundaryOut inserts one out-of-range cash_out (tx_day di luar rentang,
// tanpa sesi) — harus TIDAK muncul di keempat endpoint.
func repBoundaryOut(t *testing.T, w *kasWorld, personID, methodID, docNo, txDay string) {
	t.Helper()
	repInsertCashOut(t, w, personID, "", methodID, docNo, txDay, "1000.00",
		time.Date(2000, 1, 1, 12, 0, 0, 0, time.UTC))
}

// repSecondAdmission adds one more active visit for the same person.
func repSecondAdmission(t *testing.T, w *kasWorld, personID, label string) string {
	t.Helper()
	ctx := context.Background()
	mergeSeedAdmission(t, ctx, w.pool, w.companyID, w.merchantID, personID, label)
	return paySQLString(t, w.qeEnv,
		"SELECT id::text FROM operations.admission WHERE merchant_id=$1 AND person_id=$2 ORDER BY created_at DESC LIMIT 1",
		w.merchantID, personID)
}

// repInsertNightReceipt inserts one receipt + tunai line stamped recorded_at
// 23:30 zona merchant dengan tx_day hari yang sama (bukan UTC H-1).
func repInsertNightReceipt(t *testing.T, w *kasWorld, personID, methodID, docNo, txDay string, amount string, recordedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	var payID string
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO operations.payment (company_id, merchant_id, person_id, touches_cash, doc_kind, doc_no, tx_day, total_received, total_tendered, total_change, total_allocated, request_id, recorded_by, recorded_at) VALUES ($1,$2,$3,false,'receipt',$4,$5,$6,$6,0,0,gen_random_uuid(),$7,$8) RETURNING id",
		w.companyID, w.merchantID, personID, docNo, txDay, amount, w.userID, recordedAt).Scan(&payID); err != nil {
		t.Fatalf("insert night receipt: %v", err)
	}
	if _, err := w.pool.Exec(ctx,
		"INSERT INTO operations.payment_line (company_id, merchant_id, payment_id, method_id, direction, amount, tendered, change_amount) VALUES ($1,$2,$3,$4,'in',$5,$5,0)",
		w.companyID, w.merchantID, payID, methodID, amount); err != nil {
		t.Fatalf("insert night line: %v", err)
	}
}

// repBadRanges asserts the three 400 cases on one endpoint path prefix:
// from kosong / format salah → "invalid date format", from > to →
// "invalid date range".
func repBadRanges(t *testing.T, w *kasWorld, token, path string) {
	t.Helper()
	today := payJakartaToday(t)
	status, out := repGet(t, w.qeEnv, token, path+"?to="+today)
	if status != http.StatusBadRequest || out["error"] != "invalid date format" {
		t.Fatalf("from kosong %s = %d %v", path, status, out)
	}
	status, out = repGet(t, w.qeEnv, token, path+"?from=31-12-2026&to="+today)
	if status != http.StatusBadRequest || out["error"] != "invalid date format" {
		t.Fatalf("format salah %s = %d %v", path, status, out)
	}
	status, out = repGet(t, w.qeEnv, token, path+"?from="+today+"&to=2000-01-01")
	if status != http.StatusBadRequest || out["error"] != "invalid date range" {
		t.Fatalf("from>to %s = %d %v", path, status, out)
	}
}

// TestCashierReport_DailyAndStats — @AC-22: kas harian per metode (NET),
// total_received, cash_on_hand rumus §T.5, void_count hanya kwitansi,
// inklusif batas hari, zona waktu merchant, 400 rentang, 403 tanpa izin.
func TestCashierReport_DailyAndStats(t *testing.T) {
	w := sessNewWorld(t, "repdaily")
	e := w.qeEnv
	today := payJakartaToday(t)
	methods := payMethods(t, e)
	cashID := methods["cash"]["id"].(string)

	// Sesi owner (opening 500.000) + kwitansi campuran (charge 150.000).
	status, out := sessOpen(t, e, "500000.00")
	sess := payMapData(t, status, out, http.StatusCreated)
	sessID := sess["id"].(string)
	personA, admA := bilNewPersonAndVisit(t, e, "RPDA", "Pasien Rep Daily")
	payChargeAPI(t, e, admA, "RPDA", "150000.00")
	status, out = payPostPayment(t, e, admA, map[string]any{
		"lines": []map[string]any{
			payMethodBody(methods, "cash", "100000.00", nil),
			payMethodBody(methods, "transfer", "50000.00", map[string]any{"reference": "TRF-REP-01"}),
		},
		"request_id": payReqID(),
	})
	payID := voidPayID(t, status, out, http.StatusCreated)

	// Daily awal: Tunai 100.000, Transfer 50.000; baris metode tanpa
	// transaksi TIDAK muncul.
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/daily?from="+today+"&to="+today)
	payMapData(t, status, out, http.StatusOK)
	rows := repRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("daily rows = %v", rows)
	}
	tunai := repFind(t, rows, "method_name", "Tunai")
	if tunai["cash_in"] != "100000.00" || tunai["cash_out"] != "0.00" {
		t.Fatalf("Tunai row = %v", tunai)
	}
	if tr := repFind(t, rows, "method_name", "Transfer Bank"); tr["cash_in"] != "50000.00" {
		t.Fatalf("Transfer row = %v", tr)
	}
	// Paginasi (gelombang pasca-gate #3): limit memotong, total = 2 grup
	// metode; urut nama → "Transfer Bank" baris 0, "Tunai" baris 1.
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/daily?from="+today+"&to="+today+"&limit=1")
	payMapData(t, status, out, http.StatusOK)
	if rows = repRows(t, out); len(rows) != 1 || rows[0]["method_name"] != "Transfer Bank" || repTotal(t, out) != 2 {
		t.Fatalf("daily limit=1 rows=%v total=%v", rows, repTotal(t, out))
	}
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/daily?from="+today+"&to="+today+"&limit=1&offset=1")
	if rows = repRows(t, out); len(rows) != 1 || rows[0]["method_name"] != "Tunai" {
		t.Fatalf("daily limit=1 offset=1 = %v", rows)
	}
	sum := repSub(t, out, "summary")
	if sum["total_received"] != "150000.00" || sum["cash_on_hand"] != "600000.00" {
		t.Fatalf("summary = %v", sum)
	}
	// tx_count = kwitansi dengan baris ledger (deposit-apply tanpa baris
	// tidak masuk ledger — kontrak "jumlah baris ledger NET").
	if sum["void_count"] != float64(0) || sum["tx_count"] != float64(1) {
		t.Fatalf("summary counts = %v", sum)
	}

	// setoran 500.000 + kas masuk 300.000 → cash_on_hand = 500000 + 100000
	// + 300000 − 500000 = 400000 (rumus §T.5).
	approver := w.userID
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "500000.00", "destination": "vault", "approved_by": approver, "request_id": payReqID()})
	sessMovement(t, status, out, http.StatusCreated)
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/cash-in",
		map[string]any{"amount": "300000.00", "approved_by": approver, "request_id": payReqID()})
	sessMovement(t, status, out, http.StatusCreated)
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/daily?from="+today+"&to="+today)
	if got := repSub(t, out, "summary")["cash_on_hand"]; got != "400000.00" {
		t.Fatalf("cash_on_hand = %v, want 400000.00", got)
	}

	// Refund tunai cash-out 50.000 (INSERT langsung, plan-06 DDL) →
	// void_count TETAP 0 (cash_out bukan pembatalan kwitansi, MAYOR-2).
	repInsertCashOut(t, w, personA, sessID, cashID, "BK-19900101-9001", today, "50000.00",
		time.Date(2000, 1, 1, 10, 0, 0, 0, time.UTC))
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/daily?from="+today+"&to="+today)
	sum = repSub(t, out, "summary")
	if sum["void_count"] != float64(0) {
		t.Fatalf("void_count after cash_out = %v", sum)
	}

	// Topup deposit 35.000 via TRANSFER (tanpa garis tunai — angka kas
	// tidak bergeser) agar deposit-apply berikutnya punya saldo.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  personA,
		"lines":      []map[string]any{payMethodBody(methods, "transfer", "35000.00", map[string]any{"reference": "TRF-REP-TOPUP"})},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)

	// Batal kwitansi (plan-06) → Tunai NET berkurang, void_count = 1.
	rid, _ := creditReasonID(t, e, "receipt_void")
	status, out = voidPost(t, e, payID, map[string]any{"reason_id": rid})
	if status != http.StatusOK {
		t.Fatalf("void = %d %v", status, out)
	}
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/daily?from="+today+"&to="+today)
	rows = repRows(t, out)
	if got := repFind(t, rows, "method_name", "Tunai")["cash_in"]; got != "0.00" {
		t.Fatalf("Tunai after void = %v, want 0.00 (NET)", got)
	}
	sum = repSub(t, out, "summary")
	// K1 NET 0 (baris cermin arah sama, amount negatif) + topup transfer
	// 35000 → total_received NET 35000.00; cash_on_hand = 500000 +
	// (100000 − 100000 − 50000 tunai NET) + 300000 − 500000 = 250000.
	if sum["void_count"] != float64(1) || sum["total_received"] != "35000.00" || sum["cash_on_hand"] != "250000.00" {
		t.Fatalf("summary after void = %v", sum)
	}

	// Deposit-apply 35.000 di kunjungan lain (dilakukan SETELAH void K1:
	// void membalikkan deposit_add 50.000 → butuh saldo deposit penuh).
	admA2 := repSecondAdmission(t, w, personA, "RPDA2")
	payChargeAPI(t, e, admA2, "RPDAB", "35000.00")
	status, out = payPostPayment(t, e, admA2, map[string]any{
		"lines": []map[string]any{}, "deposit_apply": "35000.00", "request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)

	// Zona waktu: transaksi jam 23:30 WIB → tx_day hari yang sama.
	loc, _ := time.LoadLocation("Asia/Jakarta")
	y, m, d := time.Now().In(loc).Date()
	night := time.Date(y, m, d, 23, 30, 0, 0, loc)
	repInsertNightReceipt(t, w, personA, methods["transfer"]["id"].(string), "RT-19900101-9002", today, "7000.00", night)
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/daily?from="+today+"&to="+today)
	rows = repRows(t, out)
	// Transfer NET = 35000 (topup; K1 ter-void → NET 0) + 7000 (23:30 WIB)
	// = 42000 — kwitansi 23:30 masuk tx_day hari yang sama, bukan UTC H-1.
	if got := repFind(t, rows, "method_name", "Transfer Bank")["cash_in"]; got != "42000.00" {
		t.Fatalf("Transfer after 23:30 WIB tx = %v, want 42000.00 (tx_day hari sama)", got)
	}

	// Batas hari INKLUSIF (MAYOR-1): tx tx_day = kemarin & besok TIDAK
	// muncul di KEEMPAT endpoint.
	repBoundaryOut(t, w, personA, cashID, "BK-19900101-9003", payJakartaDayOffset(t, -1))
	repBoundaryOut(t, w, personA, cashID, "BK-19900101-9004", payJakartaDayOffset(t, 1))
	if _, err := w.pool.Exec(context.Background(),
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opening_float, opened_at, opened_day, closed_at, closed_day) VALUES ($1,$2,$3,'closed',0,now()-interval '2 days',$4,now(),$4)",
		w.companyID, w.merchantID, w.userID, payJakartaDayOffset(t, -1)); err != nil {
		t.Fatalf("insert out-of-range session: %v", err)
	}
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/daily?from="+today+"&to="+today)
	if rows = repRows(t, out); len(rows) != 2 {
		t.Fatalf("daily rows with boundary = %v", rows)
	}
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/sessions?from="+today+"&to="+today)
	if rows = repRows(t, out); len(rows) != 1 || rows[0]["id"] != sessID {
		t.Fatalf("sessions with boundary = %v", rows)
	}
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/per-user?from="+today+"&to="+today)
	rows = repRows(t, out)
	if len(rows) != 1 {
		t.Fatalf("per-user rows with boundary = %v", rows)
	}
	// tx hari ini milik owner: kwitansi campuran, deposit-apply, RT 23:30,
	// cash-out 50.000 = 5 (K1, topup, deposit-apply, RT 23:30, cash-out;
	// boundary cash_out tidak masuk).
	if rows[0]["tx_count"] != float64(5) {
		t.Fatalf("per-user tx_count = %v, want 5", rows[0])
	}
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/transactions?from="+today+"&to="+today)
	payMapData(t, status, out, http.StatusOK)
	total := repTotal(t, out)
	rows = repRows(t, out)
	if total != float64(len(rows)) {
		t.Fatalf("transactions total = %v rows = %d", total, len(rows))
	}
	// ledger hari ini: 2 receipt + 2 receipt_void + 1 cash_out + 1 receipt
	// ledger hari ini: 2 receipt + 2 receipt_void + 1 cash_out + 1 receipt
	// 23:30 + 1 receipt topup + 1 setoran + 1 cash_in = 9 (boundary tidak
	// masuk).
	if total != float64(9) {
		t.Fatalf("transactions total = %v, want 9", total)
	}
	for _, r := range rows {
		if r["tx_day"] != today {
			t.Fatalf("boundary tx leaked: %v", r)
		}
	}

	// 400 rentang pada keempat endpoint.
	for _, p := range []string{
		"/api/v1/reports/cash/daily", "/api/v1/reports/cash/sessions",
		"/api/v1/reports/cash/per-user", "/api/v1/reports/cash/transactions",
	} {
		repBadRanges(t, w, e.token, p)
	}

	// Tanpa izin reporting.cash.view → 403.
	token := kasRestrictedToken(t, w, "Rep Daily Nol")
	status, out = repGet(t, w.qeEnv, token, "/api/v1/reports/cash/daily?from="+today+"&to="+today)
	if status != http.StatusForbidden {
		t.Fatalf("403 daily = %d %v", status, out)
	}
}

// payJakartaDayOffset returns today±n days in the merchant timezone.
func payJakartaDayOffset(t *testing.T, n int) string {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	return time.Now().In(loc).AddDate(0, 0, n).Format("2006-01-02")
}

// TestCashierReport_SessionsAndPerUser — @AC-22: daftar sesi (open/closed,
// setoran NET setelah koreksi, filter user_id, batas hari) dan rekap
// per-kasir (tunai/non-tunai NET, void_count, refund_total).
func TestCashierReport_SessionsAndPerUser(t *testing.T) {
	w := sessNewWorld(t, "repsess")
	e := w.qeEnv
	ctx := context.Background()
	today := payJakartaToday(t)
	methods := payMethods(t, e)

	_, userA := repStaff(t, w, "951", "3174010196000101",
		"cashier.payment.create", "cashier.session.manage")
	staffAID := paySQLString(t, e, "SELECT id::text FROM core.app_user WHERE username=$1", userA)
	tokenA := sessStaffToken(t, w, userA)
	_, userB := repStaff(t, w, "952", "3174010196000102", "cashier.session.manage")
	tokenB := sessStaffToken(t, w, userB)

	// Sesi A (open) + B (open → closed via SQL), sesi owner di luar rentang.
	status, out := sessPost(t, w, tokenA, "/api/v1/cashier/sessions", map[string]any{"opening_float": "100000.00"})
	sessA := payMapData(t, status, out, http.StatusCreated)
	sessAID := sessA["id"].(string)
	status, out = sessPost(t, w, tokenB, "/api/v1/cashier/sessions", map[string]any{"opening_float": "50000.00"})
	sessB := payMapData(t, status, out, http.StatusCreated)
	sessBID := sessB["id"].(string)
	if _, err := w.pool.Exec(ctx,
		"UPDATE cashier.cash_session SET status='closed', closed_at=now(), closed_day=$2, expected_cash=55000, counted_cash=60000 WHERE id=$1",
		sessBID, today); err != nil {
		t.Fatalf("close session B: %v", err)
	}
	var outSession string
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opening_float, opened_at, opened_day, closed_at, closed_day) VALUES ($1,$2,$3,'closed',0,now()-interval '2 days',$4,now(),$4) RETURNING id::text",
		w.companyID, w.merchantID, w.userID, payJakartaDayOffset(t, -1)).Scan(&outSession); err != nil {
		t.Fatalf("insert out-of-range session: %v", err)
	}
	_ = outSession

	// Kasir A: kwitansi campuran (tetap) + kwitansi tunai (di-void A).
	_, adm1 := bilNewPersonAndVisit(t, e, "RPSA", "Pasien Rep Sess 1")
	payChargeAPI(t, e, adm1, "RPSA", "150000.00")
	status, out = sessPost(t, w, tokenA, "/api/v1/cashier/admissions/"+adm1+"/payments", map[string]any{
		"lines": []map[string]any{
			payMethodBody(methods, "cash", "100000.00", nil),
			payMethodBody(methods, "transfer", "50000.00", map[string]any{"reference": "TRF-REP-01"}),
		}, "request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)
	_, adm2 := bilNewPersonAndVisit(t, e, "RPSB", "Pasien Rep Sess 2")
	payChargeAPI(t, e, adm2, "RPSB", "70000.00")
	status, out = sessPost(t, w, tokenA, "/api/v1/cashier/admissions/"+adm2+"/payments", map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "70000.00", nil)},
		"request_id": payReqID(),
	})
	payID2 := voidPayID(t, status, out, http.StatusCreated)
	rid, _ := creditReasonID(t, e, "receipt_void")
	status, out = sessPost(t, w, tokenA, "/api/v1/cashier/payments/"+payID2+"/void", map[string]any{"reason_id": rid})
	if status != http.StatusOK {
		t.Fatalf("void K2 = %d %v", status, out)
	}

	// Setoran A: 30.000 lalu di-koreksi owner (verifier) → NET + 50.000.
	status, out = sessPost(t, w, tokenA, "/api/v1/cashier/sessions/"+sessAID+"/setoran",
		map[string]any{"amount": "30000.00", "destination": "vault", "approved_by": w.userID, "request_id": payReqID()})
	stor := sessMovement(t, status, out, http.StatusCreated)
	status, out = sessPost(t, w, w.token, "/api/v1/cashier/sessions/"+sessAID+"/movements/"+stor["id"].(string)+"/void",
		map[string]any{"reason_id": sessReasonID(t, e, "movement_void"), "request_id": payReqID()})
	sessMovement(t, status, out, http.StatusOK)
	status, out = sessPost(t, w, tokenA, "/api/v1/cashier/sessions/"+sessAID+"/setoran",
		map[string]any{"amount": "50000.00", "destination": "vault", "approved_by": w.userID, "request_id": payReqID()})
	sessMovement(t, status, out, http.StatusCreated)

	// Refund tunai cash-out dicatat A (kredit pasien 35.000 → tunai).
	_, adm3 := bilNewPersonAndVisit(t, e, "RPSC", "Pasien Rep Sess 3")
	payChargeAPI(t, e, adm3, "RPSC", "150000.00")
	creditSeedCharge(t, w, adm3, "RPSC2", "35000.00")
	status, out = sessPost(t, w, tokenA, "/api/v1/cashier/admissions/"+adm3+"/payments", map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)
	chargeID := paySQLString(t, e,
		"SELECT id::text FROM operations.charge WHERE admission_id=$1 ORDER BY created_at DESC LIMIT 1", adm3)
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/charges/"+chargeID+"/void", map[string]any{"reason": "item salah"})
	payMapData(t, status, out, http.StatusOK)
	rr, _ := creditReasonID(t, e, "refund_request")
	status, out = sessPost(t, w, tokenA, "/api/v1/cashier/admissions/"+adm3+"/credit/cash-refund",
		map[string]any{"amount": "35000.00", "reason_id": rr, "request_id": payReqID()})
	voidPayID(t, status, out, http.StatusCreated)

	// Sessions: hanya dua sesi dalam rentang; B closed mentah + variance;
	// setoran A = NET 50.000.
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/sessions?from="+today+"&to="+today)
	payMapData(t, status, out, http.StatusOK)
	rows := repRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("sessions rows = %v", rows)
	}
	rowA := repFind(t, rows, "id", sessAID)
	if rowA["status"] != "open" || rowA["user_name"] != "Staf Revoke 951" {
		t.Fatalf("session A = %v", rowA)
	}
	if rowA["setoran"] != "50000.00" || rowA["counted_cash"] != nil || rowA["variance"] != nil || rowA["closed_at"] != nil {
		t.Fatalf("session A detail = %v", rowA)
	}
	rowB := repFind(t, rows, "id", sessBID)
	if rowB["status"] != "closed" || rowB["counted_cash"] != "60000.00" || rowB["variance"] != "5000.00" || rowB["closed_at"] == nil {
		t.Fatalf("session B = %v", rowB)
	}
	// Paginasi (gelombang pasca-gate #3): limit=1&offset=1 → sesi kedua
	// (urut opened_at), total tetap 2.
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/sessions?from="+today+"&to="+today+"&limit=1&offset=1")
	payMapData(t, status, out, http.StatusOK)
	if rows = repRows(t, out); len(rows) != 1 || rows[0]["id"] != sessBID || repTotal(t, out) != 2 {
		t.Fatalf("sessions limit=1 offset=1 = %v total=%v", rows, repTotal(t, out))
	}
	// Filter user_id menyaring.
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/sessions?from="+today+"&to="+today+"&user_id="+staffAID)
	rows = repRows(t, out)
	if len(rows) != 1 || rows[0]["id"] != sessAID {
		t.Fatalf("sessions filtered = %v", rows)
	}

	// Per-user: hanya A (B tanpa transaksi tidak muncul); NET tunai =
	// 100000 + (70000−70000) + 185000 − 35000 = 250000.
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/per-user?from="+today+"&to="+today)
	rows = repRows(t, out)
	if len(rows) != 1 {
		t.Fatalf("per-user rows = %v", rows)
	}
	pu := rows[0]
	if pu["user_id"] != staffAID || pu["tx_count"] != float64(4) {
		t.Fatalf("per-user A = %v", pu)
	}
	if pu["cash_total"] != "250000.00" || pu["non_cash_total"] != "50000.00" {
		t.Fatalf("per-user money = %v", pu)
	}
	if pu["void_count"] != float64(1) || pu["refund_total"] != "35000.00" {
		t.Fatalf("per-user void/refund = %v", pu)
	}
	// Paginasi (gelombang pasca-gate #3): offset melewati baris terakhir →
	// halaman kosong, total tetap 1.
	status, out = repGet(t, e, e.token, "/api/v1/reports/cash/per-user?from="+today+"&to="+today+"&limit=1&offset=1")
	payMapData(t, status, out, http.StatusOK)
	if rows = repRows(t, out); len(rows) != 0 || repTotal(t, out) != 1 {
		t.Fatalf("per-user offset melewati akhir rows=%d total=%v", len(rows), repTotal(t, out))
	}

	// Tanpa izin → 403 pada kedua endpoint.
	token := kasRestrictedToken(t, w, "Rep Sess Nol")
	status, out = repGet(t, w.qeEnv, token, "/api/v1/reports/cash/sessions?from="+today+"&to="+today)
	if status != http.StatusForbidden {
		t.Fatalf("403 sessions = %d %v", status, out)
	}
	status, out = repGet(t, w.qeEnv, token, "/api/v1/reports/cash/per-user?from="+today+"&to="+today)
	if status != http.StatusForbidden {
		t.Fatalf("403 per-user = %d %v", status, out)
	}
}

// TestCashierReport_Transactions — @AC-52: satu baris per baris ledger,
// kind/direction kontrak, amount ABS positif, filter kind/method/user,
// offset+limit, urutan menurun, isolasi merchant kedua, 400 kind, 403.
func TestCashierReport_Transactions(t *testing.T) {
	w := sessNewWorld(t, "reptx")
	e := w.qeEnv
	ctx := context.Background()
	today := payJakartaToday(t)
	methods := payMethods(t, e)

	_, userS := repStaff(t, w, "961", "3174010196000103",
		"cashier.payment.create", "cashier.session.manage")
	tokenS := sessStaffToken(t, w, userS)

	// Kasir S membuka sesi; seluruh transaksi tunai lewat S.
	status, out := sessPost(t, w, tokenS, "/api/v1/cashier/sessions", map[string]any{"opening_float": "100000.00"})
	sessS := payMapData(t, status, out, http.StatusCreated)
	sessSID := sessS["id"].(string)

	// Kwitansi 2 metode (2 baris receipt) lalu di-void (2 receipt_void).
	personV1, adm1 := bilNewPersonAndVisit(t, e, "RPTA", "Pasien Rep TX 1")
	payChargeAPI(t, e, adm1, "RPTA", "200000.00")
	status, out = sessPost(t, w, tokenS, "/api/v1/cashier/admissions/"+adm1+"/payments", map[string]any{
		"lines": []map[string]any{
			payMethodBody(methods, "cash", "100000.00", nil),
			payMethodBody(methods, "transfer", "100000.00", map[string]any{"reference": "TRF-REP-TX"}),
		}, "request_id": payReqID(),
	})
	k1 := voidPayID(t, status, out, http.StatusCreated)
	rid, _ := creditReasonID(t, e, "receipt_void")
	status, out = sessPost(t, w, tokenS, "/api/v1/cashier/payments/"+k1+"/void", map[string]any{"reason_id": rid})
	if status != http.StatusOK {
		t.Fatalf("void K1 = %d %v", status, out)
	}

	// Topup deposit (receipt TANPA visit_no).
	status, out = sessPost(t, w, tokenS, "/api/v1/cashier/deposits/topup", map[string]any{
		"person_id":  personV1,
		"lines":      []map[string]any{payMethodBody(methods, "cash", "50000.00", nil)},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)

	// Cash-out kredit (BK-) oleh S.
	_, adm2 := bilNewPersonAndVisit(t, e, "RPTB", "Pasien Rep TX 2")
	payChargeAPI(t, e, adm2, "RPTB", "150000.00")
	creditSeedCharge(t, w, adm2, "RPTB2", "35000.00")
	status, out = sessPost(t, w, tokenS, "/api/v1/cashier/admissions/"+adm2+"/payments", map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)
	chargeID := paySQLString(t, e,
		"SELECT id::text FROM operations.charge WHERE admission_id=$1 ORDER BY created_at DESC LIMIT 1", adm2)
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/charges/"+chargeID+"/void", map[string]any{"reason": "item salah"})
	payMapData(t, status, out, http.StatusOK)
	rr, _ := creditReasonID(t, e, "refund_request")
	status, out = sessPost(t, w, tokenS, "/api/v1/cashier/admissions/"+adm2+"/credit/cash-refund",
		map[string]any{"amount": "35000.00", "reason_id": rr, "request_id": payReqID()})
	voidPayID(t, status, out, http.StatusCreated)

	// Setoran 20.000 → koreksi owner (setoran_void); kas masuk 30.000 →
	// koreksi owner (cash_in_void).
	status, out = sessPost(t, w, tokenS, "/api/v1/cashier/sessions/"+sessSID+"/setoran",
		map[string]any{"amount": "20000.00", "destination": "vault", "approved_by": w.userID, "request_id": payReqID()})
	stor := sessMovement(t, status, out, http.StatusCreated)
	status, out = sessPost(t, w, w.token, "/api/v1/cashier/sessions/"+sessSID+"/movements/"+stor["id"].(string)+"/void",
		map[string]any{"reason_id": sessReasonID(t, e, "movement_void"), "request_id": payReqID()})
	sessMovement(t, status, out, http.StatusOK)
	status, out = sessPost(t, w, tokenS, "/api/v1/cashier/sessions/"+sessSID+"/cash-in",
		map[string]any{"amount": "30000.00", "approved_by": w.userID, "request_id": payReqID()})
	cashIn := sessMovement(t, status, out, http.StatusCreated)
	status, out = sessPost(t, w, w.token, "/api/v1/cashier/sessions/"+sessSID+"/movements/"+cashIn["id"].(string)+"/void",
		map[string]any{"reason_id": sessReasonID(t, e, "movement_void"), "request_id": payReqID()})
	sessMovement(t, status, out, http.StatusOK)

	// Kwitansi transfer milik owner (tanpa sesi — touches_cash false).
	_, adm3 := bilNewPersonAndVisit(t, e, "RPTC", "Pasien Rep TX 3")
	payChargeAPI(t, e, adm3, "RPTC", "50000.00")
	status, out = payPostPayment(t, e, adm3, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "transfer", "50000.00", map[string]any{"reference": "TRF-REP-O"})},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)

	path := "/api/v1/reports/cash/transactions?from=" + today + "&to=" + today
	status, out = repGet(t, e, e.token, path)
	payMapData(t, status, out, http.StatusOK)
	rows := repRows(t, out)
	total := repTotal(t, out)
	// 5 receipt (K1×2, topup, 185000, transfer owner) + 2 receipt_void +
	// 1 cash_out + 1 setoran + 1 setoran_void + 1 cash_in + 1 cash_in_void.
	if total != float64(12) || len(rows) != 12 {
		t.Fatalf("transactions total=%v len=%d rows=%v", total, len(rows), rows)
	}
	// Urutan recorded_at menurun.
	for i := 1; i < len(rows); i++ {
		prev, _ := rows[i-1]["recorded_at"].(string)
		cur, _ := rows[i]["recorded_at"].(string)
		if prev < cur {
			t.Fatalf("order broken at %d: %v < %v", i, prev, cur)
		}
	}
	// Semua amount positif.
	for _, r := range rows {
		s, _ := r["amount"].(string)
		if s == "" || s == "0.00" || strings.HasPrefix(s, "-") {
			t.Fatalf("amount not positive: %v", r)
		}
	}
	// Bentuk baris per kind.
	byKind := map[string][]map[string]any{}
	for _, r := range rows {
		k, _ := r["kind"].(string)
		byKind[k] = append(byKind[k], r)
	}
	if len(byKind["receipt"]) != 5 || len(byKind["receipt_void"]) != 2 ||
		len(byKind["cash_out"]) != 1 || len(byKind["setoran"]) != 1 ||
		len(byKind["setoran_void"]) != 1 || len(byKind["cash_in"]) != 1 ||
		len(byKind["cash_in_void"]) != 1 {
		t.Fatalf("kind counts = %v", byKind)
	}
	for _, r := range byKind["receipt"] {
		if r["direction"] != "in" {
			t.Fatalf("receipt direction = %v", r)
		}
		m, _ := r["method"].(map[string]any)
		p, _ := r["patient"].(map[string]any)
		if m == nil || p == nil || m["id"] == nil {
			t.Fatalf("receipt method/patient = %v", r)
		}
		docNo, _ := r["doc_no"].(string)
		if !strings.HasPrefix(docNo, "RT-") {
			t.Fatalf("receipt doc_no = %v", r)
		}
	}
	if v, _ := byKind["receipt"][0]["visit_no"]; v == nil || v == "" {
		t.Fatalf("receipt visit_no = %v", byKind["receipt"][0])
	}
	var topupRow map[string]any
	for _, r := range byKind["receipt"] {
		if v, _ := r["visit_no"]; v == nil {
			topupRow = r
		}
	}
	if topupRow == nil {
		t.Fatalf("no topup (visit_no null) row: %v", byKind["receipt"])
	}
	for _, r := range byKind["receipt_void"] {
		if r["direction"] != "out" || r["amount"] != "100000.00" {
			t.Fatalf("receipt_void = %v", r)
		}
	}
	co := byKind["cash_out"][0]
	if co["direction"] != "out" {
		t.Fatalf("cash_out = %v", co)
	}
	if docNo, _ := co["doc_no"].(string); !strings.HasPrefix(docNo, "BK-") {
		t.Fatalf("cash_out doc_no = %v", co)
	}
	if byKind["setoran"][0]["direction"] != "out" || byKind["setoran"][0]["doc_no"] != nil || byKind["setoran"][0]["amount"] != "20000.00" {
		t.Fatalf("setoran = %v", byKind["setoran"][0])
	}
	if byKind["setoran_void"][0]["direction"] != "in" || byKind["setoran_void"][0]["amount"] != "20000.00" {
		t.Fatalf("setoran_void = %v", byKind["setoran_void"][0])
	}
	if byKind["cash_in"][0]["direction"] != "in" || byKind["cash_in"][0]["amount"] != "30000.00" {
		t.Fatalf("cash_in = %v", byKind["cash_in"][0])
	}
	if byKind["cash_in_void"][0]["direction"] != "out" || byKind["cash_in_void"][0]["amount"] != "30000.00" {
		t.Fatalf("cash_in_void = %v", byKind["cash_in_void"][0])
	}
	for _, k := range []string{"setoran", "setoran_void", "cash_in", "cash_in_void"} {
		if byKind[k][0]["method"] != nil || byKind[k][0]["patient"] != nil {
			t.Fatalf("%s method/patient = %v", k, byKind[k][0])
		}
	}

	// kind=voids → hanya baris *_void (2 receipt_void + setoran_void +
	// cash_in_void = 4; kontrak teks "2 baris" tidak konsisten dengan
	// skenario kontraknya sendiri — semantik SQL yang diikuti).
	status, out = repGet(t, e, e.token, path+"&kind=voids")
	rows = repRows(t, out)
	if len(rows) != 4 {
		t.Fatalf("kind=voids rows = %v", rows)
	}
	for _, r := range rows {
		if !strings.HasSuffix(r["kind"].(string), "_void") {
			t.Fatalf("voids leaked %v", r)
		}
	}
	// kind=bogus → 400 invalid kind.
	status, out = repGet(t, e, e.token, path+"&kind=bogus")
	if status != http.StatusBadRequest || out["error"] != "invalid kind" {
		t.Fatalf("kind bogus = %d %v", status, out)
	}
	// Filter method_id: hanya baris metode transfer (K1 transfer + void +
	// transfer owner = 3).
	transferID := methods["transfer"]["id"].(string)
	status, out = repGet(t, e, e.token, path+"&method_id="+transferID)
	rows = repRows(t, out)
	if len(rows) != 3 {
		t.Fatalf("method filter rows = %v", rows)
	}
	for _, r := range rows {
		m, _ := r["method"].(map[string]any)
		if m["id"] != transferID {
			t.Fatalf("method filter leaked %v", r)
		}
	}
	// Filter user_id: kasir S saja — 12 baris − kwitansi owner − 2 cermin
	// koreksi (setoran_void/cash_in_void dicatat owner sebagai verifier)
	// = 9.
	staffUUID := paySQLString(t, e, "SELECT id::text FROM core.app_user WHERE username=$1", userS)
	ownerUUID := paySQLString(t, e, "SELECT id::text FROM core.app_user WHERE username=$1", "sess.reptx")
	status, out = repGet(t, e, e.token, path+"&user_id="+staffUUID)
	rows = repRows(t, out)
	if len(rows) != 9 {
		t.Fatalf("user filter S = %d rows", len(rows))
	}
	status, out = repGet(t, e, e.token, path+"&user_id="+ownerUUID)
	rows = repRows(t, out)
	// Owner: kwitansi transfernya + 2 cermin koreksi yang dia verifikasi.
	if len(rows) != 3 || rows[0]["kind"] != "receipt" {
		t.Fatalf("user filter owner = %v", rows)
	}
	// offset=1&limit=2 → subset benar, total tetap.
	status, out = repGet(t, e, e.token, path+"&offset=1&limit=2")
	rows = repRows(t, out)
	if repTotal(t, out) != float64(12) || len(rows) != 2 ||
		rows[0]["id"] != repGetFullRow(t, w, e.token, path, 1) ||
		rows[1]["id"] != repGetFullRow(t, w, e.token, path, 2) {
		t.Fatalf("offset/limit rows = %v", rows)
	}

	// Tanpa izin → 403 (SEBELUM blok merchant-2: POST /merchants memutar
	// token aktif owner, kasRestrictedToken butuh token lama yang sah).
	token := kasRestrictedToken(t, w, "Rep TX Nol")
	status, out = repGet(t, w.qeEnv, token, path)
	if status != http.StatusForbidden {
		t.Fatalf("403 transactions = %d %v", status, out)
	}

	// Isolasi merchant kedua: tidak membocorkan baris merchant pertama.
	// POST /merchants meng-issue token merchant-scoped langsung di response
	// (CreateMerchantHandler SwitchMerchant) — pakai token itu; re-login
	// + select-merchant ditolak device limit.
	token2 := repMerchantToken(t, w, e.token, w.cookie, "Rep TX 2")
	mid2 := paySQLString(t, e,
		"SELECT id::text FROM core.merchant WHERE company_id=$1 AND name=$2",
		w.companyID, "Rep TX 2")
	if _, err := w.pool.Exec(ctx,
		"INSERT INTO core.role_permission (role_id, permission_id) SELECT core.default_user_role($1::uuid,$2::uuid), id FROM core.permission WHERE code='reporting.cash.view' ON CONFLICT DO NOTHING",
		w.userID, mid2); err != nil {
		t.Fatalf("grant merchant2: %v", err)
	}
	status, out = qeRequestToken(t, w.router, http.MethodGet,
		"/api/v1/reports/cash/transactions?from="+today+"&to="+today,
		token2, w.companyID, mid2, nil)
	if status != http.StatusOK {
		t.Fatalf("merchant2 transactions = %d %v", status, out)
	}
	if rows = repRows(t, out); len(rows) != 0 {
		t.Fatalf("merchant2 leaked rows = %v", rows)
	}
}

// repGetFullRow returns rows[i]["id"] of an unfiltered transactions call.
func repGetFullRow(t *testing.T, w *kasWorld, token, path string, i int) any {
	t.Helper()
	status, out := repGet(t, w.qeEnv, token, path)
	if status != http.StatusOK {
		t.Fatalf("GET %s = %d %v", path, status, out)
	}
	rows := repRows(t, out)
	if i >= len(rows) {
		t.Fatalf("index %d out of %d rows", i, len(rows))
	}
	return rows[i]["id"]
}

// repMerchantToken creates one tenant merchant via POST /merchants and
// returns the merchant-scoped token issued in the response.
func repMerchantToken(t *testing.T, w *kasWorld, token string, refreshCookie *http.Cookie, name string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]string{
		"company_id": w.companyID, "name": name, "timezone": "Asia/Jakarta",
	})
	if err != nil {
		t.Fatalf("marshal merchant: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/merchants", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", w.companyID)
	req.AddCookie(refreshCookie)
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create merchant %q = %d %s", name, rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode merchant response: %v", err)
	}
	data, _ := out["data"].(map[string]any)
	tok, _ := data["token"].(string)
	if tok == "" {
		t.Fatalf("merchant token missing: %v", out)
	}
	return tok
}
