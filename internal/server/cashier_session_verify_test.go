//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// TestCashierSession_VerifyAndForceClose — @AC-16 @AC-17: verifikasi tutup
// shift (terima/tolak) + tutup paksa verifier (plan-05 Task 2).
func TestCashierSession_VerifyAndForceClose(t *testing.T) {
	w := sessNewWorld(t, "verify")
	e := w.qeEnv
	ctx := context.Background()

	// Kasir (staff) punya manage + verify; verifier lain = owner dunia.
	staffID, _ := seedStaffUser(t, w.router, w.token, w.companyID, w.merchantID, "921", "3174010101900003")
	seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, staffID, "Kasir Verify",
		"cashier.payment.create", "cashier.session.manage", "cashier.session.verify")
	staffToken := sessStaffToken(t, w, "revoke.921")
	sessSetMode(t, e, "supervisor")

	// Sesi A: staff buka + close → pending_verification + blind.
	status, out := sessPost(t, w, staffToken, "/api/v1/cashier/sessions", map[string]any{"opening_float": "500000.00"})
	a := payMapData(t, status, out, http.StatusCreated)
	sessA := a["id"].(string)
	expA := sessCents(a["expected_cash"].(string))
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessA+"/close",
		map[string]any{"counted_cash": sessMoney(expA)})
	pend := payMapData(t, status, out, http.StatusOK)
	if pend["status"] != "pending_verification" || pend["blind"] != true || pend["expected_cash"] != nil {
		t.Fatalf("staff close = %v", pend)
	}

	// Verifier = pemilik sesi → 409 cannot verify own session.
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessA+"/verify",
		map[string]any{"decision": "accept"})
	if status != http.StatusConflict || sessErr(t, out) != "cannot verify own session" {
		t.Fatalf("verify own = %d %v", status, out)
	}

	// Verifier lain accept → 200 closed + verified_by = verifier + expected terkirim.
	status, out = sessPost(t, w, e.token, "/api/v1/cashier/sessions/"+sessA+"/verify",
		map[string]any{"decision": "accept"})
	accepted := payMapData(t, status, out, http.StatusOK)
	if accepted["status"] != "closed" || accepted["expected_cash"] == nil || accepted["summary"] == nil {
		t.Fatalf("verify accept = %v", accepted)
	}
	if vb, _ := accepted["verified_by"].(map[string]any); vb == nil || vb["id"] != w.userID {
		t.Fatalf("verified_by = %v", accepted["verified_by"])
	}

	// Sesi B: staff buka (A sudah closed) → verify saat masih open → 409.
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions", map[string]any{"opening_float": "500000.00"})
	b := payMapData(t, status, out, http.StatusCreated)
	sessB := b["id"].(string)
	status, out = sessPost(t, w, e.token, "/api/v1/cashier/sessions/"+sessB+"/verify",
		map[string]any{"decision": "accept"})
	if status != http.StatusConflict || sessErr(t, out) != "session not pending verification" {
		t.Fatalf("verify open = %d %v", status, out)
	}

	// Staff close B → pending; reject tanpa reason_id → 400.
	expB := sessCents(b["expected_cash"].(string))
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions/"+sessB+"/close",
		map[string]any{"counted_cash": sessMoney(expB)})
	payMapData(t, status, out, http.StatusOK)
	status, out = sessPost(t, w, e.token, "/api/v1/cashier/sessions/"+sessB+"/verify",
		map[string]any{"decision": "reject"})
	if status != http.StatusBadRequest || sessErr(t, out) != "reject reason required" {
		t.Fatalf("reject no reason = %d %v", status, out)
	}

	// Alur tolak: reject dengan alasan shift_verify_reject → 200 open tanpa hitungan.
	rejectReason := sessReasonID(t, e, "shift_verify_reject")
	status, out = sessPost(t, w, e.token, "/api/v1/cashier/sessions/"+sessB+"/verify",
		map[string]any{"decision": "reject", "reason_id": rejectReason, "note": "hitung ulang"})
	reopened := payMapData(t, status, out, http.StatusOK)
	if reopened["status"] != "open" || reopened["blind"] != false || reopened["counted_cash"] != nil {
		t.Fatalf("verify reject = %v", reopened)
	}
	// Alasan selisih lama tidak tertinggal + event close_rejected tercatat.
	var varianceReason any
	if err := w.pool.QueryRow(ctx,
		"SELECT variance_reason_id FROM cashier.cash_session WHERE id=$1", sessB).Scan(&varianceReason); err != nil || varianceReason != nil {
		t.Fatalf("variance_reason_id after reopen = %v (err %v)", varianceReason, err)
	}
	var rejected bool
	if err := w.pool.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM cashier.cash_session_event WHERE session_id=$1 AND kind='close_rejected')", sessB).Scan(&rejected); err != nil || !rejected {
		t.Fatalf("close_rejected event = %v (err %v)", rejected, err)
	}

	// Force-close tanpa alasan → 400 force close reason required (B open lagi).
	status, out = sessPost(t, w, e.token, "/api/v1/cashier/sessions/"+sessB+"/force-close", map[string]any{})
	if status != http.StatusBadRequest || sessErr(t, out) != "force close reason required" {
		t.Fatalf("force close no reason = %d %v", status, out)
	}

	// Force-close sesi open milik user lain → closed + force_closed + tanpa hitungan.
	forceReason := sessReasonID(t, e, "shift_force_close")
	status, out = sessPost(t, w, e.token, "/api/v1/cashier/sessions/"+sessB+"/force-close",
		map[string]any{"reason_id": forceReason, "note": "kasir absen"})
	forced := payMapData(t, status, out, http.StatusOK)
	if forced["status"] != "closed" || forced["force_closed"] != true || forced["counted_cash"] != nil ||
		forced["expected_cash"] != "500000.00" {
		t.Fatalf("force close = %v", forced)
	}

	// Force-close sesi milik sendiri → 409 cannot force close own session.
	status, out = sessOpen(t, e, "500000.00")
	own := payMapData(t, status, out, http.StatusCreated)
	status, out = sessPost(t, w, e.token, "/api/v1/cashier/sessions/"+own["id"].(string)+"/force-close",
		map[string]any{"reason_id": forceReason})
	if status != http.StatusConflict || sessErr(t, out) != "cannot force close own session" {
		t.Fatalf("force close own = %d %v", status, out)
	}
	sessSQLClose(t, w, own["id"].(string))

	// Force-close pada sesi closed → 409 session already closed.
	status, out = sessPost(t, w, e.token, "/api/v1/cashier/sessions/"+sessB+"/force-close",
		map[string]any{"reason_id": forceReason})
	if status != http.StatusConflict || sessErr(t, out) != "session already closed" {
		t.Fatalf("force close closed = %d %v", status, out)
	}

	// Kasir biasa (tanpa cashier.session.verify) → 403 teks bawaan gate.
	otherID, _ := seedStaffUser(t, w.router, w.token, w.companyID, w.merchantID, "931", "3174010101900004")
	seedActiveRole(t, ctx, w.pool, w.companyID, w.merchantID, otherID, "Kasir Biasa",
		"cashier.payment.create", "cashier.session.manage")
	otherToken := sessStaffToken(t, w, "revoke.931")
	status, out = sessPost(t, w, otherToken, "/api/v1/cashier/sessions/"+sessB+"/verify",
		map[string]any{"decision": "accept"})
	if status != http.StatusForbidden || sessErr(t, out) != "missing permission: "+server.PermCashierSessionVerify {
		t.Fatalf("no verify perm = %d %v", status, out)
	}

	// Pemilik sesi terpaksa (force-close) dapat buka sesi BARU (UNIQUE parsial lepas).
	status, out = sessPost(t, w, staffToken, "/api/v1/cashier/sessions", map[string]any{"opening_float": "500000.00"})
	payMapData(t, status, out, http.StatusCreated)
}
