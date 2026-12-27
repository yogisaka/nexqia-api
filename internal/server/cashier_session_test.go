//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// TestCashierSession_* — API siklus sesi kas (plan-05 Task 1, spec
// 2026-12-23-kasir-rajal-v1 §T.4e/§T.5): buka/tutup, setoran, kas masuk,
// koreksi ber-alasan, X-report, idempotensi request_id.

// sessCents parses "500000.00" into cents for expectations arithmetic.
func sessCents(s string) int64 {
	whole, frac, _ := strings.Cut(s, ".")
	v, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// sessMoney renders cents back to a 2-decimal string.
func sessMoney(c int64) string {
	sign := ""
	if c < 0 {
		sign, c = "-", -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}

// sessErr returns the literal error message of a response.
func sessErr(t *testing.T, out map[string]any) string {
	t.Helper()
	s, _ := out["error"].(string)
	if s == "" {
		t.Fatalf("missing error message: %v", out)
	}
	return s
}

// sessNewWorld is kasNewWorld with the NIK encryption/search keys set —
// seedStaffUser (POST users/with-person) butuh kunci itu (pola
// physician_guard_test.go:30-35); tanpa itu pgcrypto 39000.
func sessNewWorld(t *testing.T, label string) *kasWorld {
	t.Helper()
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	cfg := testConfig()
	cfg.RateLimitAPITokensPerMinute = 6000
	cfg.RateLimitAPIBurst = 1000
	cfg.NIKEncryptionKey = "test-nik-key"
	cfg.NIKSearchKey = "test-search-key"
	router := server.NewRouter(pool, redisClient, cfg)
	phone := fmt.Sprintf("0812378%05d", kasPhoneSeq.Add(1))
	companyID, merchantID, userID, token, cookie := seedAccountOwner(t, ctx, pool, router, "sess."+label, phone)
	w := &kasWorld{
		qeEnv:  &qeEnv{pool: pool, router: router, companyID: companyID, merchantID: merchantID, token: token},
		cookie: cookie, userID: userID,
	}
	var ownerRole string
	if err := pool.QueryRow(ctx,
		"SELECT core.default_user_role($1::uuid, $2::uuid)::text",
		userID, merchantID).Scan(&ownerRole); err != nil {
		t.Fatalf("resolve owner role: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO core.role_permission (role_id, permission_id)
		SELECT $1::uuid, id FROM core.permission
		WHERE code = ANY($2::text[])
		ON CONFLICT DO NOTHING`,
		ownerRole, []string{
			"cashier.payment.create", "cashier.session.manage", "cashier.session.verify",
			"cashier.method.manage", "cashier.discount.manage", "cashier.refund.approve",
			"reporting.cash.view",
		}); err != nil {
		t.Fatalf("grant cashier perms to owner: %v", err)
	}
	return w
}

// sessOpen opens a session as the env user.
func sessOpen(t *testing.T, e *qeEnv, opening string) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions",
		map[string]any{"opening_float": opening})
}

// sessReasonID returns one active master reason of `category` (TIDAK hardcode).
func sessReasonID(t *testing.T, e *qeEnv, category string) string {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/reasons", nil)
	if status != http.StatusOK {
		t.Fatalf("GET reasons = %d %v", status, out)
	}
	for _, row := range payDataSlice(t, out) {
		if row["category"] == category && row["is_active"] == true {
			return row["id"].(string)
		}
	}
	t.Fatalf("no active %s reason", category)
	return ""
}

// sessSetting GETs the cashier setting of the env merchant.
func sessSetting(t *testing.T, e *qeEnv) map[string]any {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/settings", nil)
	return payMapData(t, status, out, http.StatusOK)
}

// sessSetMode patches close_mode keeping the threshold, with fresh row_version.
func sessSetMode(t *testing.T, e *qeEnv, mode string) {
	t.Helper()
	cur := sessSetting(t, e)
	status, out := qeRequest(t, e, http.MethodPut, "/api/v1/cashier/settings", map[string]any{
		"close_mode": mode, "close_threshold_amount": cur["close_threshold_amount"],
		"receipt_layout": cur["receipt_layout"], "row_version": cur["row_version"],
	})
	payMapData(t, status, out, http.StatusOK)
}

// sessSQLClose force-closes a session row via SQL (menghindari blok
// uq_cash_session_active untuk sesi pending pada shift berikutnya).
func sessSQLClose(t *testing.T, w *kasWorld, id string) {
	t.Helper()
	if _, err := w.pool.Exec(context.Background(),
		"UPDATE cashier.cash_session SET status='closed', closed_at=now(), closed_day=CURRENT_DATE WHERE id=$1", id); err != nil {
		t.Fatalf("sql close session: %v", err)
	}
}

// sessSQLPending flips a session row to pending_verification via SQL.
func sessSQLPending(t *testing.T, w *kasWorld, id string) {
	t.Helper()
	if _, err := w.pool.Exec(context.Background(),
		"UPDATE cashier.cash_session SET status='pending_verification', blind=false, close_submitted_at=now(), counted_cash=0 WHERE id=$1", id); err != nil {
		t.Fatalf("sql pending session: %v", err)
	}
}

// sessOpenSQL inserts one open session row for a user via SQL.
func sessOpenSQL(t *testing.T, w *kasWorld, userID string) string {
	t.Helper()
	var id string
	if err := w.pool.QueryRow(context.Background(),
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opening_float, opened_day) VALUES ($1,$2,$3,'open',0,CURRENT_DATE) RETURNING id::text",
		w.companyID, w.merchantID, userID).Scan(&id); err != nil {
		t.Fatalf("sql open session: %v", err)
	}
	return id
}

// sessStaffToken logs a staff user in and returns the bearer token.
func sessStaffToken(t *testing.T, w *kasWorld, username string) string {
	t.Helper()
	device := "sess-dev-" + username
	rec := loginFromDevice(w.router, w.companyID, username, device, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("staff login %s = %d %s", username, rec.Code, rec.Body.String())
	}
	data := decodePlatformData(t, rec)
	if v, _ := data["requires_merchant_selection"].(bool); v {
		body, _ := json.Marshal(map[string]string{
			"selection_token": data["selection_token"].(string), "merchant_id": w.merchantID,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/select-merchant", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Company-ID", w.companyID)
		req.Header.Set("X-Device-Id", device)
		sel := httptest.NewRecorder()
		w.router.ServeHTTP(sel, req)
		if sel.Code != http.StatusOK {
			t.Fatalf("select-merchant %s = %d %s", username, sel.Code, sel.Body.String())
		}
		data = decodePlatformData(t, sel)
	}
	token, _ := data["token"].(string)
	if token == "" {
		t.Fatalf("staff token missing: %v", data)
	}
	return token
}

// sessPost posts a session-scoped request with an explicit token.
func sessPost(t *testing.T, w *kasWorld, token, path string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequestToken(t, w.router, http.MethodPost, path, token, w.companyID, w.merchantID, body)
}

// sessSub returns a nested object of data.
func sessSub(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data object: %v", out)
	}
	return data
}

// sessMovement asserts status and returns data.movement.
func sessMovement(t *testing.T, status int, out map[string]any, want int) map[string]any {
	t.Helper()
	data := payMapData(t, status, out, want)
	m, _ := data["movement"].(map[string]any)
	if m == nil {
		t.Fatalf("missing movement: %v", data)
	}
	return m
}

// TestCashierSession_Lifecycle — @AC-15 @AC-50: buka → bayar tunai → setoran
// → kas masuk → X-report (sesi tetap open) → detail events/movements.
func TestCashierSession_Lifecycle(t *testing.T) {
	w := sessNewWorld(t, "life")
	e := w.qeEnv

	// buka pertama → 201 open + summary terisi.
	status, out := sessOpen(t, e, "500000.00")
	sess := payMapData(t, status, out, http.StatusCreated)
	if sess["status"] != "open" || sess["summary"] == nil {
		t.Fatalf("open = %v", sess)
	}
	sessID, _ := sess["id"].(string)
	if sessID == "" {
		t.Fatalf("session id missing: %v", sess)
	}
	// buka kedua → 409 open cash session exists.
	status, out = sessOpen(t, e, "0.00")
	if status != http.StatusConflict || sessErr(t, out) != "open cash session exists" {
		t.Fatalf("second open = %d %v", status, out)
	}

	// bayar tunai Rp 1.920.000 menautkan sesi (plan-03 endpoint).
	_, admissionID := bilNewPersonAndVisit(t, e, "SESS", "Pasien Sesi Life")
	payChargeAPI(t, e, admissionID, "SESS", "1920000.00")
	methods := payMethods(t, e)
	status, out = payPostPayment(t, e, admissionID, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "1920000.00", nil)},
		"request_id": payReqID(),
	})
	payMapData(t, status, out, http.StatusCreated)

	// GET me → expected = 500000 + 1920000 = 2420000.
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/me", nil)
	me := payMapData(t, status, out, http.StatusOK)
	if me["expected_cash"] != "2420000.00" {
		t.Fatalf("me expected_cash = %v, want 2420000.00", me["expected_cash"])
	}

	// setoran Brankas 500000 (approver = verifier/owner) → expected 1920000.
	approver := w.userID
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "500000.00", "destination": "vault", "approved_by": approver, "request_id": payReqID()})
	stor := sessMovement(t, status, out, http.StatusCreated)
	if stor["amount"] != "500000.00" || stor["destination"] != "vault" || stor["bank"] != nil {
		t.Fatalf("setoran movement = %v", stor)
	}
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/me", nil)
	me = payMapData(t, status, out, http.StatusOK)
	if me["expected_cash"] != "1920000.00" {
		t.Fatalf("after setoran expected = %v, want 1920000.00", me["expected_cash"])
	}

	// kas masuk 300000 → expected 2220000.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/cash-in",
		map[string]any{"amount": "300000.00", "approved_by": approver, "request_id": payReqID()})
	payMapData(t, status, out, http.StatusCreated)
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/me", nil)
	me = payMapData(t, status, out, http.StatusOK)
	if me["expected_cash"] != "2220000.00" {
		t.Fatalf("after cash-in expected = %v, want 2220000.00", me["expected_cash"])
	}

	// X-report: sesi TETAP open (AC-15), event x_report tercatat.
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/"+sessID+"/x-report", nil)
	rep := payMapData(t, status, out, http.StatusOK)
	if rep["refill_total"] != "300000.00" || rep["setoran_total"] != "500000.00" || rep["expected_cash"] != "2220000.00" {
		t.Fatalf("x-report = %v", rep)
	}
	if counts, _ := rep["counts"].(map[string]any); counts["payments"].(float64) < 1 {
		t.Fatalf("x-report counts = %v", rep["counts"])
	}
	// sesi TETAP open setelah X-report (AC-15).
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/me", nil)
	if payMapData(t, status, out, http.StatusOK)["status"] != "open" {
		t.Fatalf("session not open after x-report")
	}

	// movements urut waktu, bentuk field lengkap (bank null utk Brankas).
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/"+sessID+"/movements", nil)
	movs := payDataSlice(t, out)
	if len(movs) != 2 || movs[0]["kind"] != "setoran" || movs[1]["kind"] != "cash_in" {
		t.Fatalf("movements = %v", movs)
	}
	m0 := movs[0]
	for _, key := range []string{"id", "kind", "amount", "destination", "bank", "reference", "note", "approved_by", "recorded_at", "voided", "void_reason", "voided_by"} {
		if _, ok := m0[key]; !ok {
			t.Fatalf("movement field %q missing: %v", key, m0)
		}
	}
	if m0["bank"] != nil || m0["voided"] != false {
		t.Fatalf("movement[0] = %v", m0)
	}
	if ab, _ := m0["approved_by"].(map[string]any); ab["id"] != approver {
		t.Fatalf("approved_by = %v", m0["approved_by"])
	}

	// detail: events urut occurred_at menaik, kind sesuai skenario.
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/"+sessID, nil)
	detail := payMapData(t, status, out, http.StatusOK)
	events, _ := detail["events"].([]any)
	wantKinds := []string{"opened", "setoran", "cash_in", "x_report"}
	if len(events) != len(wantKinds) {
		t.Fatalf("events = %v", events)
	}
	for i, ev := range events {
		em, _ := ev.(map[string]any)
		if em["kind"] != wantKinds[i] {
			t.Fatalf("event[%d] kind = %v, want %s", i, em["kind"], wantKinds[i])
		}
		if actor, _ := em["actor"].(map[string]any); actor["name"] == "" {
			t.Fatalf("event[%d] actor = %v", i, em["actor"])
		}
	}
	first, _ := events[0].(map[string]any)
	if first["amount"] != nil || first["reason"] != nil {
		t.Fatalf("opened event = %v", first)
	}
}

// TestCashierSession_CloseModes — @AC-15 @AC-35: self / supervisor (blind) /
// threshold, alasan selisih wajib, close pada sesi closed, closed_day.
func TestCashierSession_CloseModes(t *testing.T) {
	w := sessNewWorld(t, "close")
	e := w.qeEnv
	varianceReason := sessReasonID(t, e, "shift_variance")

	// (self, default) counted = expected → closed, variance 0, summary terisi.
	status, out := sessOpen(t, e, "500000.00")
	a := payMapData(t, status, out, http.StatusCreated)
	expected := sessCents(a["expected_cash"].(string))
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+a["id"].(string)+"/close",
		map[string]any{"counted_cash": sessMoney(expected)})
	closed := payMapData(t, status, out, http.StatusOK)
	if closed["status"] != "closed" || closed["variance"] != "0.00" || closed["summary"] == nil {
		t.Fatalf("self close = %v", closed)
	}
	if sum, _ := closed["summary"].(map[string]any); sum["expected_cash"] == nil {
		t.Fatalf("close summary = %v", closed["summary"])
	}

	// (self) selisih 200000 tanpa alasan → 400; dengan alasan → closed.
	status, out = sessOpen(t, e, "500000.00")
	b := payMapData(t, status, out, http.StatusCreated)
	expB := sessCents(b["expected_cash"].(string))
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+b["id"].(string)+"/close",
		map[string]any{"counted_cash": sessMoney(expB - sessCents("200000.00"))})
	if status != http.StatusBadRequest || sessErr(t, out) != "variance reason required" {
		t.Fatalf("no-reason close = %d %v", status, out)
	}
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+b["id"].(string)+"/close",
		map[string]any{"counted_cash": sessMoney(expB - sessCents("200000.00")), "variance_reason_id": varianceReason})
	closedB := payMapData(t, status, out, http.StatusOK)
	if closedB["status"] != "closed" || closedB["variance"] != "-200000.00" {
		t.Fatalf("reasoned close = %v", closedB)
	}

	// supervisor → pending_verification blind, angka disembunyikan, kolom DB terisi.
	sessSetMode(t, e, "supervisor")
	status, out = sessOpen(t, e, "500000.00")
	c := payMapData(t, status, out, http.StatusCreated)
	expC := sessCents(c["expected_cash"].(string))
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+c["id"].(string)+"/close",
		map[string]any{"counted_cash": sessMoney(expC)})
	pend := payMapData(t, status, out, http.StatusOK)
	if pend["status"] != "pending_verification" || pend["blind"] != true ||
		pend["expected_cash"] != nil || pend["variance"] != nil || pend["summary"] != nil {
		t.Fatalf("supervisor close = %v", pend)
	}
	var dbExpected string
	if err := w.pool.QueryRow(context.Background(),
		"SELECT expected_cash::text FROM cashier.cash_session WHERE id=$1", c["id"].(string)).Scan(&dbExpected); err != nil || dbExpected != "500000.00" {
		t.Fatalf("db expected_cash = %s (err %v)", dbExpected, err)
	}
	sessSQLClose(t, w, c["id"].(string))

	// threshold default 10000: selisih 5000 → closed; selisih 20000 → pending
	// blind=false DENGAN expected_cash tampil (AC-35).
	sessSetMode(t, e, "threshold")
	status, out = sessOpen(t, e, "500000.00")
	d := payMapData(t, status, out, http.StatusCreated)
	expD := sessCents(d["expected_cash"].(string))
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+d["id"].(string)+"/close",
		map[string]any{"counted_cash": sessMoney(expD - sessCents("5000.00")), "variance_reason_id": varianceReason})
	if payMapData(t, status, out, http.StatusOK)["status"] != "closed" {
		t.Fatalf("threshold 5000 close = %v", out)
	}
	status, out = sessOpen(t, e, "500000.00")
	f := payMapData(t, status, out, http.StatusCreated)
	expF := sessCents(f["expected_cash"].(string))
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+f["id"].(string)+"/close",
		map[string]any{"counted_cash": sessMoney(expF - sessCents("20000.00")), "variance_reason_id": varianceReason})
	pendF := payMapData(t, status, out, http.StatusOK)
	if pendF["status"] != "pending_verification" || pendF["blind"] != false || pendF["expected_cash"] == nil {
		t.Fatalf("threshold 20000 close = %v", pendF)
	}
	sessSQLClose(t, w, f["id"].(string))

	// close pada sesi closed → 409 session not open.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+a["id"].(string)+"/close",
		map[string]any{"counted_cash": "0.00"})
	if status != http.StatusConflict || sessErr(t, out) != "session not open" {
		t.Fatalf("close closed = %d %v", status, out)
	}

	// closed_day = hari zona merchant (bukan UTC mentah).
	var closedDay string
	if err := w.pool.QueryRow(context.Background(),
		"SELECT closed_day::text FROM cashier.cash_session WHERE id=$1", a["id"].(string)).Scan(&closedDay); err != nil || closedDay != payJakartaToday(t) {
		t.Fatalf("closed_day = %s (err %v), want %s", closedDay, err, payJakartaToday(t))
	}
}

// TestCashierSession_MovementGuards — @AC-50: guard setoran/kas masuk.
func TestCashierSession_MovementGuards(t *testing.T) {
	w := sessNewWorld(t, "guards")
	e := w.qeEnv
	status, out := sessOpen(t, e, "500000.00")
	sess := payMapData(t, status, out, http.StatusCreated)
	sessID := sess["id"].(string)
	approver := w.userID

	// tanpa approved_by → 400 approver is required.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "100000.00", "destination": "vault", "request_id": payReqID()})
	if status != http.StatusBadRequest || sessErr(t, out) != "approver is required" {
		t.Fatalf("no approver = %d %v", status, out)
	}

	// approver tanpa cashier.session.verify → 400 approver is not a verifier.
	staffID, _ := seedStaffUser(t, w.router, w.token, w.companyID, w.merchantID, "911", "3174010101900001")
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "100000.00", "destination": "vault", "approved_by": staffID, "request_id": payReqID()})
	if status != http.StatusBadRequest || sessErr(t, out) != "approver is not a verifier" {
		t.Fatalf("non-verifier approver = %d %v", status, out)
	}

	// bank tanpa bank_id → 400 bank is required.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "100000.00", "destination": "bank", "approved_by": approver, "request_id": payReqID()})
	if status != http.StatusBadRequest || sessErr(t, out) != "bank is required" {
		t.Fatalf("bank w/o bank_id = %d %v", status, out)
	}

	// destination aneh → 400 invalid destination.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "100000.00", "destination": "safe", "approved_by": approver, "request_id": payReqID()})
	if status != http.StatusBadRequest || sessErr(t, out) != "invalid destination" {
		t.Fatalf("invalid destination = %d %v", status, out)
	}

	// setoran > expected saat itu → 409 setoran exceeds expected cash.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "10000000.00", "destination": "vault", "approved_by": approver, "request_id": payReqID()})
	if status != http.StatusConflict || sessErr(t, out) != "setoran exceeds expected cash" {
		t.Fatalf("over setoran = %d %v", status, out)
	}

	// kas masuk pada sesi milik kasir lain → 409 session not owned.
	other := sessOpenSQL(t, w, staffID)
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+other+"/cash-in",
		map[string]any{"amount": "100000.00", "approved_by": approver, "request_id": payReqID()})
	if status != http.StatusConflict || sessErr(t, out) != "session not owned" {
		t.Fatalf("other session cash-in = %d %v", status, out)
	}

	// amount 0 → 400 amount must be greater than zero.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/cash-in",
		map[string]any{"amount": "0.00", "approved_by": approver, "request_id": payReqID()})
	if status != http.StatusBadRequest || sessErr(t, out) != "amount must be greater than zero" {
		t.Fatalf("zero cash-in = %d %v", status, out)
	}

	// request_id bukan UUID → 400 invalid request id.
	status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "100000.00", "destination": "vault", "approved_by": approver, "request_id": "bukan-uuid"})
	if status != http.StatusBadRequest || sessErr(t, out) != "invalid request id" {
		t.Fatalf("bad request id = %d %v", status, out)
	}

	// sesi pending_verification → 409 session not open (setoran + kas masuk).
	sessSQLPending(t, w, sessID)
	for _, p := range []string{"/setoran", "/cash-in"} {
		body := map[string]any{"amount": "100000.00", "approved_by": approver, "request_id": payReqID()}
		if p == "/setoran" {
			body["destination"] = "vault"
		}
		status, out = qeRequest(t, e, http.MethodPost, "/api/v1/cashier/sessions/"+sessID+p, body)
		if status != http.StatusConflict || sessErr(t, out) != "session not open" {
			t.Fatalf("pending %s = %d %v", p, status, out)
		}
	}
}

// TestCashierSession_MovementVoid — @AC-51: cermin setoran oleh verifier,
// guard void, expected kembali ke nilai sebelum setoran.
func TestCashierSession_MovementVoid(t *testing.T) {
	w := sessNewWorld(t, "void")
	e := w.qeEnv
	ctx := context.Background()

	// kasir kedua (staff) membuka sesi; owner = verifier.
	staffID, _ := seedStaffUser(t, w.router, w.token, w.companyID, w.merchantID, "912", "3174010101900002")
	seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, staffID, "Kasir Void",
		"cashier.payment.create", "cashier.session.manage", "cashier.session.verify")
	staffToken := sessStaffToken(t, w, "revoke.912")

	// staff buka sesi + bayar tunai + setoran (approver = owner/verifier).
	status, out := sessPost(t, w, staffToken, "/api/v1/cashier/sessions", map[string]any{"opening_float": "500000.00"})
	sess := payMapData(t, status, out, http.StatusCreated)
	sessID := sess["id"].(string)
	approver := w.userID
	_, admissionID := bilNewPersonAndVisit(t, e, "VOID", "Pasien Sesi Void")
	paySeedSenCharge(t, w, admissionID, "VOID", "1920000.00")
	methods := payMethods(t, e)
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/admissions/"+admissionID+"/payments", map[string]any{
		"lines": []map[string]any{payMethodBody(methods, "cash", "1920000.00", nil)}, "request_id": payReqID(),
	})
	payMapData(t, status, out, http.StatusCreated)
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "500000.00", "destination": "vault", "approved_by": approver, "request_id": payReqID()})
	setoran := sessMovement(t, status, out, http.StatusCreated)
	movID := setoran["id"].(string)
	// kas masuk kedua (untuk guard void berikutnya).
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessID+"/cash-in",
		map[string]any{"amount": "100000.00", "approved_by": approver, "request_id": payReqID()})
	cashIn := sessMovement(t, status, out, http.StatusCreated)
	cashInID := cashIn["id"].(string)

	voidPath := "/api/v1/cashier/sessions/" + sessID + "/movements/" + movID + "/void"

	// tanpa reason_id → 400 void reason required.
	status, out = sessPost(t, w, w.token, voidPath, map[string]any{"request_id": payReqID()})
	if status != http.StatusBadRequest || sessErr(t, out) != "void reason required" {
		t.Fatalf("void w/o reason = %d %v", status, out)
	}
	// alasan kategori discount → 400 reason is not active.
	status, out = sessPost(t, w, w.token, voidPath, map[string]any{
		"reason_id": payDiscountReasonID(t, e), "request_id": payReqID()})
	if status != http.StatusBadRequest || sessErr(t, out) != "reason is not active" {
		t.Fatalf("discount reason void = %d %v", status, out)
	}
	// void oleh pemilik sesi → 409 cannot correct own session.
	status, out = sessPost(t, w, staffToken, voidPath, map[string]any{
		"reason_id": sessReasonID(t, e, "movement_void"), "request_id": payReqID()})
	if status != http.StatusConflict || sessErr(t, out) != "cannot correct own session" {
		t.Fatalf("own-session void = %d %v", status, out)
	}

	// verifier (owner, bukan pemilik) void setoran → 200 cermin −500000.
	status, out = sessPost(t, w, w.token, voidPath, map[string]any{
		"reason_id": sessReasonID(t, e, "movement_void"), "request_id": payReqID()})
	mirror := sessMovement(t, status, out, http.StatusOK)
	if mirror["amount"] != "-500000.00" {
		t.Fatalf("mirror = %v", mirror)
	}

	// void kedua pada movement sama → 409 movement already voided.
	status, out = sessPost(t, w, w.token, voidPath, map[string]any{
		"reason_id": sessReasonID(t, e, "movement_void"), "request_id": payReqID()})
	if status != http.StatusConflict || sessErr(t, out) != "movement already voided" {
		t.Fatalf("re-void = %d %v", status, out)
	}

	// GET movements → baris asli voided=true + void_reason/voided_by terisi.
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/sessions/"+sessID+"/movements",
		staffToken, w.companyID, w.merchantID, nil)
	movs := payDataSlice(t, out)
	var orig map[string]any
	for _, m := range movs {
		if m["id"] == movID {
			orig = m
		}
	}
	if orig == nil || orig["voided"] != true || orig["void_reason"] == nil || orig["voided_by"] == nil {
		t.Fatalf("orig movement after void = %v", orig)
	}

	// expected kembali = nilai sebelum setoran (AC-51): 2420000 + kas masuk
	// 100000 yang terjadi setelahnya = 2520000.
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/sessions/me",
		staffToken, w.companyID, w.merchantID, nil)
	me := payMapData(t, status, out, http.StatusOK)
	if me["expected_cash"] != "2520000.00" {
		t.Fatalf("after void expected = %v, want 2520000.00", me["expected_cash"])
	}

	// void pada sesi pending_verification → 409 session not open.
	sessSQLPending(t, w, sessID)
	status, out = sessPost(t, w, w.token, "/api/v1/cashier/sessions/"+sessID+"/movements/"+cashInID+"/void",
		map[string]any{"reason_id": sessReasonID(t, e, "movement_void"), "request_id": payReqID()})
	if status != http.StatusConflict || sessErr(t, out) != "session not open" {
		t.Fatalf("pending void = %d %v", status, out)
	}
}

// TestCashierSession_OtherUserActive — @AC-15: buka sesi saat PENGGUNA LAIN
// punya sesi aktif → 201 (desain multi-kasir, AC-22 bukti TestCashierReport_
// SessionsAndPerUser); sesi milik SENDIRI berstatus <>closed (pending_
// verification — TAK terlihat /me yang hanya menyaring open) → 409
// `open cash session exists`, bukan 500 dari pelanggaran uq_cash_session_
// active (KEPUTUSAN USER 26 Des: 500 → 409).
func TestCashierSession_OtherUserActive(t *testing.T) {
	w := sessNewWorld(t, "otheractive")
	e := w.qeEnv
	ctx := context.Background()

	staffID, _ := seedStaffUser(t, w.router, w.token, w.companyID, w.merchantID, "915", "3174010101900005")
	seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, staffID, "Kasir OtherActive", "cashier.session.manage")
	staffToken := sessStaffToken(t, w, "revoke.915")

	// kasir lain membuka sesi lebih dulu.
	status, out := sessPost(t, w, staffToken, "/api/v1/cashier/sessions", map[string]any{"opening_float": "500000.00"})
	payMapData(t, status, out, http.StatusCreated)

	// owner (tanpa sesi sendiri) tetap bisa membuka sesi → 201.
	status, out = sessOpen(t, e, "0.00")
	own := payMapData(t, status, out, http.StatusCreated)

	// /me owner menunjukkan sesinya.
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/me", nil)
	if data := payMapData(t, status, out, http.StatusOK); data["id"] != own["id"] {
		t.Fatalf("owner me = %v, want %v", data, own["id"])
	}

	// sesi owner masuk pending_verification (blind close disetujui proses
	// verifikasi); /me kini TETAP menunjukkan sesi pending milik sendiri
	// (fix known issue 27 Des 2026 — dulu null → ShiftTab tampilkan form
	// buka → 409 menggantung).
	sessSQLPending(t, w, own["id"].(string))
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/me", nil)
	me := payMapData(t, status, out, http.StatusOK)
	if me["id"] != own["id"] || me["status"] != "pending_verification" {
		t.Fatalf("owner me pending = %v, want id %v status pending_verification", me, own["id"])
	}

	// buka lagi saat sesi sendiri masih <>closed → 409 pesan kontrak
	// (SEBELUM fix: 500 dari uq_cash_session_active).
	status, out = sessOpen(t, e, "0.00")
	if status != http.StatusConflict || sessErr(t, out) != "open cash session exists" {
		t.Fatalf("open while own pending = %d %v", status, out)
	}

	// buka kedua milik kasir lain (sesinya masih open) tetap 409.
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions", map[string]any{"opening_float": "0.00"})
	if status != http.StatusConflict || sessErr(t, out) != "open cash session exists" {
		t.Fatalf("second own open = %d %v", status, out)
	}
}

// TestCashierSession_OpenCrossMerchant — bukti known issue (3b) 27 Des 2026:
// open-check dan uq_cash_session_active konsisten ber-scope merchant — sesi
// <>closed milik sendiri di merchant lain TIDAK memblokir buka sesi (201),
// duplikat di merchant yang sama tetap 409, dan /me ber-scope merchant.
func TestCashierSession_OpenCrossMerchant(t *testing.T) {
	w := sessNewWorld(t, "xmerch")
	e := w.qeEnv
	ctx := context.Background()

	// merchant kedua milik company yang sama, dibuat lewat endpoint asli.
	m2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "Sess XM2")

	// sesi open di merchant pertama.
	status, out := sessOpen(t, e, "0.00")
	m1sess := payMapData(t, status, out, http.StatusCreated)

	// buka sesi di merchant kedua dengan sesi m1 masih terbuka → 201
	// (SEBELUM verifikasi ini: dugaan 409 lintas-merchant; buktinya tidak).
	status, out = qeRequestToken(t, w.router, http.MethodPost, "/api/v1/cashier/sessions",
		w.token, w.companyID, m2, map[string]any{"opening_float": "0.00"})
	m2sess := payMapData(t, status, out, http.StatusCreated)
	if m2sess["id"] == m1sess["id"] {
		t.Fatalf("m2 session = m1 session id")
	}

	// duplikat di merchant yang sama tetap 409 pesan kontrak.
	status, out = sessOpen(t, e, "0.00")
	if status != http.StatusConflict || sessErr(t, out) != "open cash session exists" {
		t.Fatalf("second own open m1 = %d %v", status, out)
	}

	// /me ber-scope merchant: di m1 → sesi m1; di m2 → sesi m2.
	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/me", nil)
	if me := payMapData(t, status, out, http.StatusOK); me["id"] != m1sess["id"] {
		t.Fatalf("m1 me = %v, want %v", me, m1sess["id"])
	}
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/sessions/me",
		w.token, w.companyID, m2, nil)
	if me := payMapData(t, status, out, http.StatusOK); me["id"] != m2sess["id"] {
		t.Fatalf("m2 me = %v, want %v", me, m2sess["id"])
	}
}

// TestCashierSession_Mine — GET /cashier/sessions/mine: open + pending +
// maks 10 closed terakhir, isolasi user lain, kosong, tanpa izin 403.
func TestCashierSession_Mine(t *testing.T) {
	w := sessNewWorld(t, "mine")
	e := w.qeEnv
	ctx := context.Background()

	// staff lain (belum punya sesi) → {"data":[]}.
	staffID, _ := seedStaffUser(t, w.router, w.token, w.companyID, w.merchantID, "913", "3174010101900003")
	seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, staffID, "Kasir Mine", "cashier.session.manage")

	// owner: 2 sesi closed (SQL, opened_at lama) + 1 open (API).
	for i, back := range []string{"2 hours", "1 hours"} {
		if _, err := w.pool.Exec(ctx,
			"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opening_float, opened_at, opened_day, closed_at, closed_day) VALUES ($1,$2,$3,'closed',0, now() - $4::interval, CURRENT_DATE, now() - $4::interval, CURRENT_DATE)",
			w.companyID, w.merchantID, w.userID, back); err != nil {
			t.Fatalf("seed closed[%d]: %v", i, err)
		}
	}
	status, out := sessOpen(t, e, "0.00")
	payMapData(t, status, out, http.StatusCreated)

	// sesi open milik user lain TIDAK ikut.
	sessOpenSQL(t, w, staffID)

	status, out = qeRequest(t, e, http.MethodGet, "/api/v1/cashier/sessions/mine", nil)
	rows := payDataSlice(t, out)
	if len(rows) != 3 {
		t.Fatalf("mine = %d rows: %v", len(rows), rows)
	}
	// urut opened_at menurun: open terbaru duluan, closed 1 jam sebelum 2 jam.
	if rows[0]["status"] != "open" || rows[1]["status"] != "closed" || rows[2]["status"] != "closed" {
		t.Fatalf("mine order = %v", rows)
	}
	for i := 1; i < len(rows); i++ {
		if rows[i-1]["opened_at"] == rows[i]["opened_at"] {
			t.Fatalf("duplicate opened_at order: %v", rows)
		}
	}

	// isolasi: mine milik kasir lain HANYA sesinya sendiri (sesi owner tidak
	// bocor); staff 913 punya tepat 1 sesi open dari sessOpenSQL di atas.
	otherToken := sessStaffToken(t, w, "revoke.913")
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/sessions/mine",
		otherToken, w.companyID, w.merchantID, nil)
	rows = payDataSlice(t, out)
	if len(rows) != 1 {
		t.Fatalf("other mine = %d rows: %v", len(rows), rows)
	}
	if u, _ := rows[0]["user"].(map[string]any); u["id"] != staffID {
		t.Fatalf("other mine row = %v, want own session of %s", rows[0], staffID)
	}

	// tanpa izin manapun → 403 teks bawaan gate (KOREKSI main 26 Des).
	restricted := kasRestrictedToken(t, w, "Kasir Mine Restricted")
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/sessions/mine",
		restricted, w.companyID, w.merchantID, nil)
	if status != http.StatusForbidden || !strings.HasPrefix(sessErr(t, out), "missing permission: ") {
		t.Fatalf("restricted mine = %d %v", status, out)
	}
}

// TestCashierSession_MovementIdempotency — @AC-48 subset shift: replay 200
// tanpa tulisan; request_id sama antar merchant normal; kas masuk + koreksi
// idempoten.
func TestCashierSession_MovementIdempotency(t *testing.T) {
	w := sessNewWorld(t, "idem")
	e := w.qeEnv
	ctx := context.Background()

	staffID, _ := seedStaffUser(t, w.router, w.token, w.companyID, w.merchantID, "914", "3174010101900004")
	seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, staffID, "Kasir Idem",
		"cashier.payment.create", "cashier.session.manage")
	staffToken := sessStaffToken(t, w, "revoke.914")
	approver := w.userID

	// staff buka sesi.
	status, out := sessPost(t, w, staffToken, "/api/v1/cashier/sessions", map[string]any{"opening_float": "500000.00"})
	sess := payMapData(t, status, out, http.StatusCreated)
	sessID := sess["id"].(string)

	setoranID := payReqID()
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "200000.00", "destination": "vault", "approved_by": approver, "request_id": setoranID})
	first := sessMovement(t, status, out, http.StatusCreated)
	// replay → 200 dengan id SAMA.
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessID+"/setoran",
		map[string]any{"amount": "200000.00", "destination": "vault", "approved_by": approver, "request_id": setoranID})
	replay := sessMovement(t, status, out, http.StatusOK)
	if replay["id"] != first["id"] {
		t.Fatalf("replay id = %v, want %v", replay["id"], first["id"])
	}
	// GET movements SATU baris setoran.
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/sessions/"+sessID+"/movements",
		staffToken, w.companyID, w.merchantID, nil)
	movs := payDataSlice(t, out)
	if len(movs) != 1 {
		t.Fatalf("movements = %d rows, want 1", len(movs))
	}

	// kas masuk idempoten.
	cashInID := payReqID()
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessID+"/cash-in",
		map[string]any{"amount": "50000.00", "approved_by": approver, "request_id": cashInID})
	cin := sessMovement(t, status, out, http.StatusCreated)
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessID+"/cash-in",
		map[string]any{"amount": "50000.00", "approved_by": approver, "request_id": cashInID})
	cinReplay := sessMovement(t, status, out, http.StatusOK)
	if cinReplay["id"] != cin["id"] {
		t.Fatalf("cash-in replay id mismatch")
	}

	// koreksi idempoten: owner (verifier) void cash-in, replay tanpa tulisan.
	voidPath := "/api/v1/cashier/sessions/" + sessID + "/movements/" + cin["id"].(string) + "/void"
	voidReq := payReqID()
	status, out = sessPost(t, w, w.token, voidPath, map[string]any{
		"reason_id": sessReasonID(t, e, "movement_void"), "request_id": voidReq})
	mirror := sessMovement(t, status, out, http.StatusOK)
	status, out = sessPost(t, w, w.token, voidPath, map[string]any{
		"reason_id": sessReasonID(t, e, "movement_void"), "request_id": voidReq})
	mirrorReplay := sessMovement(t, status, out, http.StatusOK)
	if mirrorReplay["id"] != mirror["id"] {
		t.Fatalf("void replay id mismatch")
	}
	var mirrors int
	if err := w.pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM cashier.cash_movement WHERE session_id=$1 AND reversal_of IS NOT NULL", sessID).Scan(&mirrors); err != nil || mirrors != 1 {
		t.Fatalf("mirror rows = %d (err %v), want 1", mirrors, err)
	}

	// request_id sama di merchant kedua → 201 normal.
	mid2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "kasir-idem-2")
	// seed metode + setting merchant kedua (lazy via GET).
	qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/payment-methods",
		w.token, w.companyID, mid2, nil)
	status, out = qeRequestToken(t, w.router, http.MethodPost, "/api/v1/cashier/sessions",
		w.token, w.companyID, mid2, map[string]any{"opening_float": "500000.00"})
	sess2 := payMapData(t, status, out, http.StatusCreated)
	status, out = qeRequestToken(t, w.router, http.MethodPost, "/api/v1/cashier/sessions/"+sess2["id"].(string)+"/setoran",
		w.token, w.companyID, mid2, map[string]any{"amount": "200000.00", "destination": "vault", "approved_by": approver, "request_id": setoranID})
	payMapData(t, status, out, http.StatusCreated)
}
