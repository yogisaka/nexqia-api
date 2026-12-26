//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// TestCashierReopen_* / TestCashierVoidLine_* — guard reopen berbasis
// alokasi bersih + batal baris pasca-bayar dengan retur farmasi otomatis
// (plan-06 Task 2, spec 2026-12-23-kasir-rajal-v1 §T.5/AC-14 dan
// R2.10/AC-13).

// voidAcctID resolves the billing account of one admission (SQL).
func voidAcctID(t *testing.T, e *qeEnv, admissionID string) string {
	t.Helper()
	return paySQLString(t, e,
		"SELECT id::text FROM operations.billing_account WHERE admission_id=$1", admissionID)
}

// voidFinalize marks the billing account finalized (UPDATE langsung SQL —
// pola kontrak Task 2; finalize API tidak dipanggil). CHECK
// chk_billing_account_final (000068:173) wajib finalized_at + totals.
func voidFinalize(t *testing.T, e *qeEnv, accountID string) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		"UPDATE operations.billing_account SET status='finalized', finalized_at=now(), patient_total=0, payer_total=0 WHERE id=$1", accountID); err != nil {
		t.Fatalf("finalize account: %v", err)
	}
}

// voidReopen posts POST /admissions/:id/billing/reopen.
func voidReopen(t *testing.T, e *qeEnv, admissionID string) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e, http.MethodPost, "/api/v1/admissions/"+admissionID+"/billing/reopen",
		map[string]any{"reason": "koreksi kasir"})
}

// TestCashierReopen_GuardPayment — @AC-14 akun finalized dengan alokasi
// bersih ≠ 0 ditolak reopen (409 billing has payments); setelah kwitansi
// dibatalkan (alokasi bersih = 0, baris cermin ikut terhitung) reopen 200.
func TestCashierReopen_GuardPayment(t *testing.T) {
	w := kasNewWorld(t, "reopen.guard")
	_, adm := bilNewPersonAndVisit(t, w.qeEnv, "RGN", "Pasien Reopen Guard")
	payChargeAPI(t, w.qeEnv, adm, "RGN", "185000.00")
	payOpenSession(t, w)
	methods := payMethods(t, w.qeEnv)
	status, out := payPostPayment(t, w.qeEnv, adm, map[string]any{
		"lines":      []map[string]any{payMethodBody(methods, "cash", "185000.00", nil)},
		"request_id": payReqID(),
	})
	payID := voidPayID(t, status, out, http.StatusCreated)

	acct := voidAcctID(t, w.qeEnv, adm)
	voidFinalize(t, w.qeEnv, acct)
	status, out = voidReopen(t, w.qeEnv, adm)
	if status != http.StatusConflict || out["error"] != "billing has payments" {
		t.Fatalf("reopen with payments = %d %v", status, out)
	}

	// Batal kwitansi → alokasi bersih = 0 (cermin −185000) → reopen 200.
	rid := voidReasonID(t, w.qeEnv)
	status, out = voidPost(t, w.qeEnv, payID, map[string]any{"reason_id": rid})
	payMapData(t, status, out, http.StatusOK)
	status, out = voidReopen(t, w.qeEnv, adm)
	payMapData(t, status, out, http.StatusOK)
}

// TestCashierVoidLine_AutoReturn — @AC-13 void baris obat (charge sumber
// dispense) pasca-bayar → retur farmasi otomatis: status resep 'returned',
// event 'returned', stok kembali ke lot asal dispense, gerakan
// prescription_return tercatat; baris non-obat void tanpa gerakan stok;
// akun finalized → 409 billing is finalized.
func TestCashierVoidLine_AutoReturn(t *testing.T) {
	w := kasNewWorld(t, "voidline.auto")
	ctx := context.Background()

	// Env farmasi di atas world kasir (apotek + item bebas + physician).
	e := &phEnv{qeEnv: w.qeEnv, userID: w.userID}
	if err := w.pool.QueryRow(ctx,
		"INSERT INTO core.location (company_id, merchant_id, kind, code, name) VALUES ($1,$2,'room',('APT-'||$3),'Apotek') RETURNING id::text",
		w.companyID, w.merchantID, "vla").Scan(&e.apotekID); err != nil {
		t.Fatalf("seed apotek: %v", err)
	}
	unit := phUnitID(t, ctx, w.pool, "tablet")
	e.bebas = phSeedItem(t, ctx, e, "vla", "Paracetamol Void Line", "drug", "bebas", "1", "931000301", unit, true)
	e.phySip = phSeedPhysician(t, ctx, e, "vla", "SIP-VLA")
	svc := phSvcID(t, e, e.bebas)
	phSeedPrices(t, e, map[string]string{svc: "25000.00"})
	lot := phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "10")
	preBal, okBal := phBalanceQty(t, e, e.bebas, lot, "available")
	if !okBal || preBal != 10 {
		t.Fatalf("seed balance = %v found=%v", preBal, okBal)
	}

	// Kunjungan + resep dispensed (1 item qty 2 → charge 2×25000).
	adm := phAdmission(t, e, "vla", e.phySip)
	body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
	body["apotek_location_id"] = e.apotekID
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)
	phDispenseTo(t, e, rxID)

	dispMoves := phMoves(t, e, rxID, e.bebas, "dispense")
	if len(dispMoves) != 1 || dispMoves[0].LotID != lot || dispMoves[0].Qty != -2 {
		t.Fatalf("dispense moves = %v", dispMoves)
	}
	chargeID := paySQLString(t, w.qeEnv,
		"SELECT id::text FROM operations.charge WHERE source='dispense' AND source_ref=$1::uuid", rxID)

	// Bayar penuh sisa tagihan (charge dispense adalah satu-satunya baris).
	bal := paySub(paySummary(t, w.qeEnv, adm), "totals")["balance"].(string)
	payOpenSession(t, w)
	status, out = payPostPayment(t, w.qeEnv, adm, map[string]any{
		"lines":      []map[string]any{payMethodBody(payMethods(t, w.qeEnv), "cash", bal, nil)},
		"request_id": payReqID(),
	})
	voidPayID(t, status, out, http.StatusCreated)

	// Void baris obat (izin billing.invoice.create milik owner) → 200 +
	// retur farmasi otomatis.
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/charges/"+chargeID+"/void",
		map[string]any{"reason": "baris obat salah"})
	payMapData(t, status, out, http.StatusOK)

	if got := phStatus(t, e, rxID); got != "returned" {
		t.Fatalf("rx status = %s want returned", got)
	}
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM pharmacy.prescription_event WHERE prescription_id=$1::uuid AND kind='returned'", rxID); got != "1" {
		t.Fatalf("returned events = %s", got)
	}
	// Stok kembali ke LOT ASAL dispense (slot purchase/available sama) —
	// kembali persis ke saldo pra-dispense.
	postBal, okPost := phBalanceQty(t, e, e.bebas, lot, "available")
	if !okPost || postBal != preBal {
		t.Fatalf("post balance = %v found=%v want %v", postBal, okPost, preBal)
	}
	// Gerakan prescription_return: reversal move dispense asal, qty 2.
	retMoves := phMoves(t, e, rxID, e.bebas, "prescription_return")
	if len(retMoves) != 1 || retMoves[0].LotID != lot || retMoves[0].Qty != 2 ||
		retMoves[0].MoveType != "reversal" || retMoves[0].ReversalOf == "" {
		t.Fatalf("return moves = %v", retMoves)
	}

	// Ringkasan kasir: baris tercoret voided, balance negatif, overpaid,
	// kredit tersedia.
	sum := paySummary(t, w.qeEnv, adm)
	found := false
	for _, row := range sum["charges"].([]any) {
		ch := row.(map[string]any)
		if ch["id"] == chargeID {
			found = true
			if ch["status"] != "void" { // status kolom charge = 'void' (tercoret)
				t.Fatalf("charge status = %v want void", ch["status"])
			}
		}
	}
	if !found {
		t.Fatalf("charge %s missing from summary", chargeID)
	}
	if paySub(sum, "totals")["balance"] != "-"+bal || sum["status"] != "overpaid" {
		t.Fatalf("totals/status = %v %v", paySub(sum, "totals")["balance"], sum["status"])
	}
	if got, _ := paySub(sum, "credit")["available"].(string); got != bal {
		t.Fatalf("credit available = %v want %s", paySub(sum, "credit")["available"], bal)
	}

	// Void baris non-obat (konsultasi) → 200 TANPA gerakan stok tambahan.
	movesBefore := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM inventory.stock_move WHERE ref_type='prescription_return'")
	payChargeAPI(t, w.qeEnv, adm, "VLAC", "50000.00")
	cID := paySQLString(t, w.qeEnv,
		"SELECT id::text FROM operations.charge WHERE admission_id=$1 AND source IS DISTINCT FROM 'dispense' ORDER BY created_at DESC LIMIT 1", adm)
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/charges/"+cID+"/void",
		map[string]any{"reason": "konsultasi salah"})
	payMapData(t, status, out, http.StatusOK)
	if got := paySQLString(t, w.qeEnv,
		"SELECT COUNT(*)::text FROM inventory.stock_move WHERE ref_type='prescription_return'"); got != movesBefore {
		t.Fatalf("prescription_return moves %s → %s (harus tetap)", movesBefore, got)
	}

	// Akun finalized → 409 billing is finalized (charge aktif disiapkan
	// SEBELUM finalize — charge baru ke akun finalized memang ditolak).
	payChargeAPI(t, w.qeEnv, adm, "VLAF", "10000.00")
	voidFinalize(t, w.qeEnv, voidAcctID(t, w.qeEnv, adm))
	fID := paySQLString(t, w.qeEnv,
		"SELECT id::text FROM operations.charge WHERE admission_id=$1 AND status='active' ORDER BY created_at DESC LIMIT 1", adm)
	status, out = qeRequest(t, w.qeEnv, http.MethodPost, "/api/v1/charges/"+fID+"/void",
		map[string]any{"reason": "setelah final"})
	if status != http.StatusConflict || out["error"] != "billing is finalized" {
		t.Fatalf("void on finalized = %d %v", status, out)
	}
}
