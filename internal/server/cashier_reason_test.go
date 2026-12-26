//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
)

// TestCashierReason_SeedAndGuards + TestCashierBank_SeedAndGuards — API master
// alasan + bank (plan-01 Task 4, spec 2026-12-23-kasir-rajal-v1 §T.3): lazy-seed
// 37 alasan (9 kategori) + 20 bank, guard hapus sistem/dipakai, kode alasan
// opsional, izin tulis cashier.method.manage.

// TestCashierReason_SeedAndGuards — @AC master alasan: GET pertama menyemai
// TEPAT 37 baris sistem (5/5/4/4/4/3/3/4/5 per kategori), kode opsional dari
// nama, duplikat 409, kategori tak sah 400, hapus/pindah sistem ditolak,
// nonaktifkan sistem boleh, hapus buatan sendiri 204.
func TestCashierReason_SeedAndGuards(t *testing.T) {
	w := kasNewWorld(t, "reason")

	// GET pertama: 37 baris, semua is_system=true.
	list := func() []map[string]any {
		t.Helper()
		status, out := qeRequest(t, w.qeEnv, http.MethodGet, "/api/v1/cashier/reasons", nil)
		if status != http.StatusOK {
			t.Fatalf("GET reasons = %d %v", status, out)
		}
		return payDataSlice(t, out)
	}
	rows := list()
	if len(rows) != 37 {
		t.Fatalf("lazy seed = %d baris, want 37", len(rows))
	}
	for _, row := range rows {
		if row["is_system"] != true {
			t.Fatalf("baris %v bukan is_system=true", row["code"])
		}
	}
	wantCounts := map[string]int{
		"discount": 5, "receipt_void": 5, "refund_request": 4, "refund_reject": 4,
		"shift_variance": 4, "shift_force_close": 3, "shift_verify_reject": 3,
		"line_void": 4, "movement_void": 5,
	}
	gotCounts := map[string]int{}
	for _, row := range rows {
		gotCounts[row["category"].(string)]++
	}
	for cat, want := range wantCounts {
		if gotCounts[cat] != want {
			t.Fatalf("kategori %s = %d baris, want %d", cat, gotCounts[cat], want)
		}
	}

	// GET kedua tetap 37 — seed idempoten.
	if again := list(); len(again) != 37 {
		t.Fatalf("GET kedua = %d baris, want 37", len(again))
	}

	// POST dengan kode eksplisit → 201 is_system=false.
	status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/reasons",
		map[string]any{"category": "discount", "code": "promo_ramadhan", "name": "Promo Ramadhan"})
	data := payMapData(t, status, out, http.StatusCreated)
	promoID, _ := data["id"].(string)
	if promoID == "" || data["is_system"] != false || data["category"] != "discount" {
		t.Fatalf("POST data = %v", data)
	}

	// Duplikat kode dalam kategori → 409.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/reasons",
		map[string]any{"category": "discount", "code": "promo_ramadhan", "name": "Promo Lain"})
	if status != http.StatusConflict || out["error"] != "reason already exists" {
		t.Fatalf("dup kode = %d %v", status, out)
	}

	// POST tanpa kode: "Selisih Timbang !" → code="selisih_timbang".
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/reasons",
		map[string]any{"category": "shift_variance", "name": "Selisih Timbang !"})
	data = payMapData(t, status, out, http.StatusCreated)
	if data["code"] != "selisih_timbang" || data["is_system"] != false {
		t.Fatalf("POST tanpa kode = %v, want code=selisih_timbang", data)
	}

	// Kategori tak sah → 400 (pola manufacturer: validation_failed).
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/reasons",
		map[string]any{"category": "magic", "code": "x", "name": "X"})
	if status != http.StatusBadRequest {
		t.Fatalf("kategori aneh = %d %v", status, out)
	}

	// Baris sistem pertama (discount/policy) untuk guard.
	var sysID string
	var sysVer float64
	for _, row := range rows {
		if row["category"] == "discount" && row["code"] == "policy" {
			sysID = row["id"].(string)
			sysVer = row["row_version"].(float64)
		}
	}
	if sysID == "" {
		t.Fatalf("baris sistem discount/policy tidak ditemukan")
	}

	// DELETE sistem → 409 system reason cannot be deleted.
	status, out = qeRequest(t, w.qeEnv, http.MethodDelete, "/api/v1/cashier/reasons/"+sysID, nil)
	if status != http.StatusConflict || out["error"] != "system reason cannot be deleted" {
		t.Fatalf("DELETE sistem = %d %v", status, out)
	}

	// PATCH sistem pindah kategori → 409 system reason cannot be moved.
	status, out = qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/cashier/reasons/"+sysID,
		map[string]any{"category": "shift_variance", "row_version": sysVer})
	if status != http.StatusConflict || out["error"] != "system reason cannot be moved" {
		t.Fatalf("PATCH pindah kategori = %d %v", status, out)
	}

	// PATCH sistem is_active=false → 200 (dinonaktifkan boleh).
	status, out = qeRequest(t, w.qeEnv, http.MethodPatch, "/api/v1/cashier/reasons/"+sysID,
		map[string]any{"is_active": false, "row_version": sysVer})
	data = payMapData(t, status, out, http.StatusOK)
	if data["is_active"] != false || data["is_system"] != true {
		t.Fatalf("PATCH nonaktif sistem = %v", data)
	}

	// DELETE baris buatan sendiri → 204.
	status, out = qeRequest(t, w.qeEnv, http.MethodDelete, "/api/v1/cashier/reasons/"+promoID, nil)
	if status != http.StatusNoContent {
		t.Fatalf("DELETE promo_ramadhan = %d %v", status, out)
	}
}

// TestCashierBank_SeedAndGuards — @AC master bank: 20 baris BCA pertama, CRUD,
// duplikat 409, hapus sistem ditolak, bank yang dipakai cash_movement tidak
// dapat dihapus + in_use=true, tanpa izin tulis → 403.
func TestCashierBank_SeedAndGuards(t *testing.T) {
	ctx := context.Background()
	w := kasNewWorld(t, "bank")

	list := func() []map[string]any {
		t.Helper()
		status, out := qeRequest(t, w.qeEnv, http.MethodGet, "/api/v1/cashier/banks", nil)
		if status != http.StatusOK {
			t.Fatalf("GET banks = %d %v", status, out)
		}
		return payDataSlice(t, out)
	}
	rows := list()
	if len(rows) != 20 {
		t.Fatalf("lazy seed = %d baris, want 20", len(rows))
	}
	if rows[0]["code"] != "bca" || rows[0]["name"] != "BCA" || rows[0]["is_system"] != true {
		t.Fatalf("baris pertama = %v, want BCA", rows[0])
	}
	bcaID := rows[0]["id"].(string)

	// POST → 201.
	status, out := qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/banks",
		map[string]any{"code": "bpd_jatim", "name": "Bank BPD Jawa Timur"})
	data := payMapData(t, status, out, http.StatusCreated)
	if data["is_system"] != false {
		t.Fatalf("POST data = %v", data)
	}

	// Duplikat kode → 409.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/cashier/banks",
		map[string]any{"code": "bpd_jatim", "name": "Bank Lain"})
	if status != http.StatusConflict || out["error"] != "bank already exists" {
		t.Fatalf("dup kode bank = %d %v", status, out)
	}

	// DELETE sistem → 409 system bank cannot be deleted.
	status, out = qeRequest(t, w.qeEnv, http.MethodDelete, "/api/v1/cashier/banks/"+bcaID, nil)
	if status != http.StatusConflict || out["error"] != "system bank cannot be deleted" {
		t.Fatalf("DELETE BCA = %d %v", status, out)
	}

	// INSERT langsung cash_movement menaut BCA (setoran ke bank) — sesi open
	// milik user env, approved_by + recorded_by = user env.
	var sessionID string
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opened_day) VALUES ($1,$2,$3,'open','2026-01-01') RETURNING id::text",
		w.companyID, w.merchantID, w.userID).Scan(&sessionID); err != nil {
		t.Fatalf("seed cash_session: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO cashier.cash_movement (company_id, merchant_id, session_id, kind, amount, destination,
			bank_id, approved_by, recorded_by, request_id, tx_day)
		VALUES ($1,$2,$3,'setoran',1,'bank',$4,$5,$5,gen_random_uuid(),'2026-01-01')`,
		w.companyID, w.merchantID, sessionID, bcaID, w.userID); err != nil {
		t.Fatalf("seed cash_movement: %v", err)
	}

	// DELETE BCA kini → 409 bank in use.
	status, out = qeRequest(t, w.qeEnv, http.MethodDelete, "/api/v1/cashier/banks/"+bcaID, nil)
	if status != http.StatusConflict || out["error"] != "bank in use" {
		t.Fatalf("DELETE BCA dipakai = %d %v", status, out)
	}

	// GET menandai BCA in_use=true.
	for _, row := range list() {
		if row["code"] == "bca" && row["in_use"] != true {
			t.Fatalf("BCA in_use = %v, want true", row["in_use"])
		}
	}

	// POST tanpa cashier.method.manage → 403.
	restToken := kasRestrictedToken(t, w, "Kasir Terbatas Bank")
	status, out = qeRequestToken(t, w.router, http.MethodPost, "/api/v1/cashier/banks",
		restToken, w.companyID, w.merchantID, map[string]any{"code": "abc", "name": "Bank ABC"})
	if status != http.StatusForbidden {
		t.Fatalf("POST tanpa izin = %d %v", status, out)
	}
}
