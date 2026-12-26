//go:build integration

package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// TestCashierMethod_* + TestCashierSetting_* + TestCashierSchema_* — API
// metode pembayaran + setting kasir (plan-01 Task 3, spec
// 2026-12-23-kasir-rajal-v1 §T.4a) dan bukti skema AC-34.

var kasPhoneSeq atomic.Int64

// kasWorld is a qeEnv plus the owner refresh cookie (dibutuhkan switch-role dan
// create-merchant kedua) — helper existing (seedAccountOwner) mengembalikan
// cookie, qeEnv tidak menyimpannya.
type kasWorld struct {
	*qeEnv
	cookie *http.Cookie
	userID string
}

func kasNewWorld(t *testing.T, label string) *kasWorld {
	t.Helper()
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	cfg := testConfig()
	cfg.RateLimitAPITokensPerMinute = 6000
	cfg.RateLimitAPIBurst = 1000
	router := server.NewRouter(pool, redisClient, cfg)
	phone := fmt.Sprintf("0812377%05d", kasPhoneSeq.Add(1))
	companyID, merchantID, userID, token, cookie := seedAccountOwner(t, ctx, pool, router, "kasm."+label, phone)
	w := &kasWorld{
		qeEnv:  &qeEnv{pool: pool, router: router, companyID: companyID, merchantID: merchantID, token: token},
		cookie: cookie, userID: userID,
	}
	// Bootstrap registrasi TIDAK memuat izin kasir baru (000142) pada role
	// aktif default user — grant ke role yang PERSIS dipakai gate
	// (core.default_user_role, pola 000053) dengan ON CONFLICT DO NOTHING.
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

// kasList GETs the payment-method list and asserts the status.
func kasList(t *testing.T, e *qeEnv) []map[string]any {
	t.Helper()
	status, out := qeRequest(t, e, http.MethodGet, "/api/v1/cashier/payment-methods", nil)
	if status != http.StatusOK {
		t.Fatalf("GET payment-methods = %d %v", status, out)
	}
	return payDataSlice(t, out)
}

// kasByID finds one seeded row by code.
func kasByID(t *testing.T, list []map[string]any, code string) map[string]any {
	t.Helper()
	for _, row := range list {
		if row["code"] == code {
			return row
		}
	}
	t.Fatalf("payment method %q not in %v", code, list)
	return nil
}

// kasRestrictedToken switches the world user to a role WITHOUT any cashier
// permission and returns the reissued token.
func kasRestrictedToken(t *testing.T, w *kasWorld, name string) string {
	t.Helper()
	roleID := seedActiveRole(t, context.Background(), w.pool, w.companyID, w.merchantID, w.userID, name)
	rec := switchRole(w.router, w.token, w.companyID, w.merchantID, roleID, w.cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch-role %q = %d %s", name, rec.Code, rec.Body.String())
	}
	token, _ := dataStringMap(t, rec)["token"].(string)
	if token == "" {
		t.Fatalf("switch-role did not reissue token: %s", rec.Body.String())
	}
	return token
}

// is42501 reports whether err is a permission-denied SQLSTATE.
func is42501(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// kasMustReject — @AC-34 append-only guard: app_runtime ditolak 42501.
// GUC tenant diset dulu (pola phSeedLot pharmacy_dispense_test.go:39-45):
// tanpa itu RLS/policy memunculkan 42704 sebelum cek privilege 42501.
func kasMustReject(t *testing.T, ctx context.Context, pool *pgxpool.Pool, stmt string) {
	t.Helper()
	tx := beginAsRuntime(t, ctx, pool)
	_, _ = tx.Exec(ctx, "SELECT set_config('app.current_merchant_id', '00000000-0000-0000-0000-000000000001', true), set_config('app.current_company_id', '00000000-0000-0000-0000-000000000001', true)")
	_, err := tx.Exec(ctx, stmt)
	if err == nil || !is42501(err) {
		tx.Rollback(ctx)
		t.Fatalf("expected 42501 for %q, got %v", stmt, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
}

// TestCashierMethod_LazySeedAndCRUD — merchant baru: GET pertama menyemai
// TEPAT 5 metode default (Tunai pertama, urutan 10..50) dan idempoten; CRUD
// lengkap dengan pesan 409 konflik kode/nama/kas dan optimistic row_version.
func TestCashierMethod_LazySeedAndCRUD(t *testing.T) {
	env := kasNewWorld(t, "crud")

	list := kasList(t, env.qeEnv)
	if len(list) != 5 {
		t.Fatalf("lazy seed = %d baris, want 5: %v", len(list), list)
	}
	if list[0]["code"] != "cash" || list[0]["name"] != "Tunai" || list[0]["kind"] != "cash" {
		t.Fatalf("baris pertama = %v, want Tunai (cash)", list[0])
	}
	for i, wantOrder := range []float64{10, 20, 30, 40, 50} {
		if list[i]["sort_order"] != wantOrder {
			t.Fatalf("sort_order[%d] = %v, want %v", i, list[i]["sort_order"], wantOrder)
		}
	}
	if list[0]["in_use"] != false || list[0]["is_active"] != true {
		t.Fatalf("baris pertama = %v", list[0])
	}

	// GET kedua tetap 5 — seed idempoten.
	if again := kasList(t, env.qeEnv); len(again) != 5 {
		t.Fatalf("GET kedua = %d baris, want 5", len(again))
	}

	// POST + tiga konflik 409.
	status, out := qeRequest(t, env.qeEnv, http.MethodPost, "/api/v1/cashier/payment-methods",
		map[string]any{"code": "gopay", "name": "GoPay", "kind": "qris"})
	data := payMapData(t, status, out, http.StatusCreated)
	gopayID, _ := data["id"].(string)
	if gopayID == "" || data["is_active"] != true || data["sort_order"] != float64(100) {
		t.Fatalf("POST data = %v", data)
	}

	status, out = qeRequest(t, env.qeEnv, http.MethodPost, "/api/v1/cashier/payment-methods",
		map[string]any{"code": "gopay", "name": "GoPay Lain", "kind": "qris"})
	if status != http.StatusConflict || out["error"] != "payment method code already exists" {
		t.Fatalf("dup kode = %d %v", status, out)
	}
	status, out = qeRequest(t, env.qeEnv, http.MethodPost, "/api/v1/cashier/payment-methods",
		map[string]any{"code": "gopay2", "name": "GoPay", "kind": "qris"})
	if status != http.StatusConflict || out["error"] != "payment method name already exists" {
		t.Fatalf("dup nama = %d %v", status, out)
	}
	status, out = qeRequest(t, env.qeEnv, http.MethodPost, "/api/v1/cashier/payment-methods",
		map[string]any{"code": "tunai2", "name": "Tunai 2", "kind": "cash"})
	if status != http.StatusConflict || out["error"] != "cash method already exists" {
		t.Fatalf("dup kas = %d %v", status, out)
	}

	// PATCH nonaktif + urutan; lalu konflik versi.
	patchURL := "/api/v1/cashier/payment-methods/" + gopayID
	status, out = qeRequest(t, env.qeEnv, http.MethodPatch, patchURL,
		map[string]any{"is_active": false, "sort_order": 5, "row_version": 1})
	data = payMapData(t, status, out, http.StatusOK)
	if data["is_active"] != false || data["row_version"] != float64(2) || data["sort_order"] != float64(5) {
		t.Fatalf("PATCH data = %v", data)
	}
	status, out = qeRequest(t, env.qeEnv, http.MethodPatch, patchURL,
		map[string]any{"is_active": true, "row_version": 1})
	if status != http.StatusConflict {
		t.Fatalf("PATCH versi lama = %d %v", status, out)
	}

	// GET menunjukkan hasil patch (termasuk nonaktif).
	for _, row := range kasList(t, env.qeEnv) {
		if row["id"] == gopayID && (row["is_active"] != false || row["row_version"] != float64(2)) {
			t.Fatalf("GET setelah PATCH = %v", row)
		}
	}
}

// TestCashierMethod_Guards — hapus bebas sebelum dipakai; setelah baris
// transaksional menaut metode Tunai: 409 in use + in_use=true; akun tanpa
// cashier.method.manage ditolak 403.
func TestCashierMethod_Guards(t *testing.T) {
	ctx := context.Background()
	w := kasNewWorld(t, "guard")

	// GET pertama menyemai 5 metode default SEBELUM POST gopay — seed
	// melewati merchant yang sudah punya baris (NOT EXISTS).
	list := kasList(t, w.qeEnv)
	tunai := kasByID(t, list, "cash")
	status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/payment-methods",
		map[string]any{"code": "gopay", "name": "GoPay", "kind": "qris"})
	payMapData(t, status, out, http.StatusCreated)
	list = kasList(t, w.qeEnv)
	gopay := kasByID(t, list, "gopay")

	// gopay belum dipakai → 204.
	status, out = qeRequest(t, w.qeEnv, http.MethodDelete, "/api/v1/cashier/payment-methods/"+gopay["id"].(string), nil)
	if status != http.StatusNoContent {
		t.Fatalf("DELETE gopay = %d %v", status, out)
	}

	personID := w.seedPerson(t, "Pasien Kasir Guard")
	var sessionID string
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opened_day) VALUES ($1,$2,$3,'open','2026-01-01') RETURNING id::text",
		w.companyID, w.merchantID, w.userID).Scan(&sessionID); err != nil {
		t.Fatalf("seed cash_session: %v", err)
	}
	var paymentID string
	if err := w.pool.QueryRow(ctx, `
		INSERT INTO operations.payment (company_id, merchant_id, person_id, doc_kind, doc_no, tx_day,
			touches_cash, total_received, total_tendered, request_id, recorded_by)
		VALUES ($1,$2,$3,'receipt','RT-20260101-0001','2026-01-01',false,1,1,gen_random_uuid(),$4)
		RETURNING id::text`,
		w.companyID, w.merchantID, personID, w.userID).Scan(&paymentID); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO operations.payment_line (company_id, merchant_id, payment_id, direction, amount, tendered, change_amount, method_id)
		VALUES ($1,$2,$3,'in',1,1,0,$4)`,
		w.companyID, w.merchantID, paymentID, tunai["id"]); err != nil {
		t.Fatalf("seed payment_line: %v", err)
	}

	// Tunai kini dipakai → 409 in use; GET menandai in_use=true.
	status, out = qeRequest(t, w.qeEnv, http.MethodDelete, "/api/v1/cashier/payment-methods/"+tunai["id"].(string), nil)
	if status != http.StatusConflict || out["error"] != "payment method in use" {
		t.Fatalf("DELETE Tunai = %d %v", status, out)
	}
	for _, row := range kasList(t, w.qeEnv) {
		if row["code"] == "cash" && row["in_use"] != true {
			t.Fatalf("Tunai in_use = %v, want true", row["in_use"])
		}
	}

	// Akun dengan role TANPA cashier.method.manage: POST → 403, GET → 403.
	restToken := kasRestrictedToken(t, w, "Kasir Terbatas Guard")
	status, out = qeRequestToken(t, w.router, http.MethodPost, "/api/v1/cashier/payment-methods",
		restToken, w.companyID, w.merchantID, map[string]any{"code": "ovo", "name": "OVO", "kind": "ewallet"})
	if status != http.StatusForbidden {
		t.Fatalf("POST tanpa izin = %d %v", status, out)
	}
	status, out = qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/payment-methods",
		restToken, w.companyID, w.merchantID, nil)
	if status != http.StatusForbidden {
		t.Fatalf("GET tanpa izin = %d %v", status, out)
	}
}

// TestCashierSetting_DefaultUpdateIsolated — default self/10000.00/full/1,
// update patch COALESCE terisolasi antar merchant.
func TestCashierSetting_DefaultUpdateIsolated(t *testing.T) {
	ctx := context.Background()
	w := kasNewWorld(t, "setting")

	getSetting := func(merchantID string) map[string]any {
		t.Helper()
		status, out := qeRequestToken(t, w.router, http.MethodGet, "/api/v1/cashier/settings",
			w.token, w.companyID, merchantID, nil)
		return payMapData(t, status, out, http.StatusOK)
	}

	got := getSetting(w.merchantID)
	if got["close_mode"] != "self" || got["close_threshold_amount"] != "10000.00" ||
		got["receipt_layout"] != "full" || got["row_version"] != float64(1) {
		t.Fatalf("default = %v", got)
	}

	status, out := qeRequest(t, w.qeEnv, http.MethodPut, "/api/v1/cashier/settings",
		map[string]any{"close_mode": "supervisor", "close_threshold_amount": "25000.00", "receipt_layout": "thermal", "row_version": 1})
	data := payMapData(t, status, out, http.StatusOK)
	if data["close_mode"] != "supervisor" || data["close_threshold_amount"] != "25000.00" ||
		data["receipt_layout"] != "thermal" || data["row_version"] != float64(2) {
		t.Fatalf("PUT data = %v", data)
	}
	if got = getSetting(w.merchantID); got["close_mode"] != "supervisor" || got["receipt_layout"] != "thermal" {
		t.Fatalf("GET setelah PUT = %v", got)
	}
	// Perubahan setting tercatat di audit_log (lazy-create + update = >= 2).
	var auditedSettings int
	if err := w.pool.QueryRow(ctx,
		"SELECT count(*) FROM core.audit_log WHERE table_name = 'cashier.merchant_setting'").Scan(&auditedSettings); err != nil {
		t.Fatalf("audit_log merchant_setting: %v", err)
	}
	if auditedSettings < 2 {
		t.Fatalf("audit_log cashier.merchant_setting = %d, want >= 2", auditedSettings)
	}

	status, out = qeRequest(t, w.qeEnv, http.MethodPut, "/api/v1/cashier/settings",
		map[string]any{"close_mode": "magic", "row_version": 2})
	if status != http.StatusBadRequest || out["error"] != "invalid close mode" {
		t.Fatalf("mode aneh = %d %v", status, out)
	}
	status, out = qeRequest(t, w.qeEnv, http.MethodPut, "/api/v1/cashier/settings",
		map[string]any{"close_threshold_amount": "-1.00", "row_version": 2})
	if status != http.StatusBadRequest || out["error"] != "close threshold must be >= 0" {
		t.Fatalf("ambang negatif = %d %v", status, out)
	}

	// PUT tanpa cashier.method.manage → 403.
	restToken := kasRestrictedToken(t, w, "Kasir Terbatas Setting")
	status, out = qeRequestToken(t, w.router, http.MethodPut, "/api/v1/cashier/settings",
		restToken, w.companyID, w.merchantID, map[string]any{"receipt_layout": "thermal", "row_version": 2})
	if status != http.StatusForbidden {
		t.Fatalf("PUT tanpa izin = %d %v", status, out)
	}

	// Merchant kedua tetap default — setting terisolasi per merchant.
	merchant2 := createTenantMerchant(t, ctx, w.pool, w.router, w.token, w.cookie, w.companyID, "Klinik Kasir Dua")
	got = getSetting(merchant2)
	if got["close_mode"] != "self" || got["receipt_layout"] != "full" || got["close_threshold_amount"] != "10000.00" {
		t.Fatalf("merchant kedua = %v", got)
	}
}

// TestCashierSchema_AppendOnlyAuditDimensions — bukti skema AC-34: 42501 pada
// UPDATE/DELETE append-only sebagai app_runtime; grant skema cashier cukup
// untuk INSERT cash_movement; audit_log tercatat; dimensi audit ada di 13 tabel.
func TestCashierSchema_AppendOnlyAuditDimensions(t *testing.T) {
	ctx := context.Background()
	w := kasNewWorld(t, "schema")
	pool := w.pool

	// Append-only: app_runtime ditolak (42501).
	kasMustReject(t, ctx, pool, "UPDATE operations.payment SET note = 'x'")
	kasMustReject(t, ctx, pool, "DELETE FROM cashier.cash_movement")
	kasMustReject(t, ctx, pool, "UPDATE cashier.cash_session_event SET note = 'x'")

	// Grant skema cashier + INSERT cash_movement sebagai app_runtime
	// (SATU container/DB dengan env — beginAsRuntime di pool yang sama).
	userID := w.userID
	var sessionID string
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opened_day) VALUES ($1,$2,$3,'open','2026-01-01') RETURNING id::text",
		w.companyID, w.merchantID, userID).Scan(&sessionID); err != nil {
		t.Fatalf("seed cash_session: %v", err)
	}
	tx := beginAsRuntime(t, ctx, pool)
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_merchant_id', $1, true), set_config('app.current_company_id', $2, true)",
		w.merchantID, w.companyID); err != nil {
		t.Fatalf("set GUC: %v", err)
	}
	var n int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM cashier.payment_method").Scan(&n); err != nil {
		tx.Rollback(ctx)
		t.Fatalf("SELECT payment_method sebagai app_runtime: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO cashier.cash_movement (company_id, merchant_id, session_id, kind, amount, destination,
			approved_by, request_id, recorded_by, tx_day)
		VALUES ($1,$2,$3,'cash_in',1,'vault',$4,gen_random_uuid(),$4,'2026-01-01')`,
		w.companyID, w.merchantID, sessionID, userID); err != nil {
		tx.Rollback(ctx)
		t.Fatalf("INSERT cash_movement sebagai app_runtime: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit movement: %v", err)
	}

	// Perubahan master tercatat di core.audit_log (kolom table_name).
	list := kasList(t, w.qeEnv)
	tunai := kasByID(t, list, "cash")
	status, out := qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/cashier/payment-methods/"+tunai["id"].(string),
		map[string]any{"name": "Tunai", "row_version": 1})
	payMapData(t, status, out, http.StatusOK)
	var audited int
	if err := w.pool.QueryRow(ctx,
		"SELECT count(*) FROM core.audit_log WHERE table_name = 'cashier.payment_method'").Scan(&audited); err != nil {
		t.Fatalf("audit_log: %v", err)
	}
	if audited < 1 {
		t.Fatalf("audit_log cashier.payment_method = %d, want >= 1", audited)
	}

	// company_id + merchant_id pada SEMUA 13 tabel baru.
	tables := [][2]string{
		{"cashier", "payment_method"}, {"cashier", "reason"}, {"cashier", "bank"},
		{"cashier", "merchant_setting"}, {"cashier", "cash_session"}, {"cashier", "cash_session_event"},
		{"cashier", "cash_movement"}, {"cashier", "refund_request"},
		{"operations", "payment"}, {"operations", "payment_line"}, {"operations", "payment_allocation"},
		{"operations", "payment_void"}, {"operations", "deposit"},
	}
	for _, tt := range tables {
		for _, col := range []string{"company_id", "merchant_id"} {
			var has int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
				WHERE table_schema = $1 AND table_name = $2 AND column_name = $3`, tt[0], tt[1], col).Scan(&has); err != nil || has != 1 {
				t.Fatalf("%s.%s tanpa kolom %s (has=%d err=%v)", tt[0], tt[1], col, has, err)
			}
		}
	}

	// tx_day NOT NULL pada 6 tabel transaksional.
	txDayTables := [][2]string{
		{"operations", "payment"}, {"operations", "payment_void"}, {"operations", "deposit"},
		{"cashier", "cash_session_event"}, {"cashier", "cash_movement"}, {"cashier", "refund_request"},
	}
	for _, tt := range txDayTables {
		var nullable string
		if err := pool.QueryRow(ctx, `SELECT is_nullable FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = $2 AND column_name = 'tx_day'`, tt[0], tt[1]).Scan(&nullable); err != nil || nullable != "NO" {
			t.Fatalf("%s.%s.tx_day nullable=%q err=%v", tt[0], tt[1], nullable, err)
		}
	}

	// Perekam NOT NULL pada tabel yang punya kolom perekam (deposit tidak
	// memiliki kolom perekam di skema 000142).
	recorderCols := [][3]string{
		{"operations", "payment", "recorded_by"}, {"operations", "payment_void", "voided_by"},
		{"cashier", "cash_session_event", "actor_id"}, {"cashier", "cash_movement", "recorded_by"},
		{"cashier", "refund_request", "requested_by"},
	}
	for _, cc := range recorderCols {
		var nullable string
		if err := pool.QueryRow(ctx, `SELECT is_nullable FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = $2 AND column_name = $3`, cc[0], cc[1], cc[2]).Scan(&nullable); err != nil || nullable != "NO" {
			t.Fatalf("%s.%s.%s nullable=%q err=%v", cc[0], cc[1], cc[2], nullable, err)
		}
	}

	// request_id + UNIQUE (merchant_id, request_id) pada 3 tabel.
	for _, pair := range [][2]string{{"operations", "payment"}, {"cashier", "refund_request"}, {"cashier", "cash_movement"}} {
		var has int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = $2 AND column_name = 'request_id'`, pair[0], pair[1]).Scan(&has); err != nil || has != 1 {
			t.Fatalf("%s.%s tanpa request_id", pair[0], pair[1])
		}
	}
	var uqs int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint
		WHERE conname IN ('uq_payment_request','uq_refund_request_request','uq_cash_movement_request') AND contype = 'u'`).Scan(&uqs); err != nil || uqs != 3 {
		t.Fatalf("UNIQUE (merchant_id, request_id) = %d/3 err=%v", uqs, err)
	}
}
