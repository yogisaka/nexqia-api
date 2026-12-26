//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// TestCashierSeam_PayFirstLiveness @AC-25 — seam pembayaran kasir hidup di
// gerbang farmasi (plan-03 Task 2, spec §T.5): pay_first menolak dispense
// sebelum lunas, pembayaran penuh membuka dispense, totally_paid worklist
// mengikuti nilai terbayar, cicilan (sisa > Rp1) tetap ditolak, selisih sen
// ≤ 99 dianggap lunas.
func TestCashierSeam_PayFirstLiveness(t *testing.T) {
	e := phNewEnv(t, "seam")
	ctx := context.Background()
	svcBebas := phSvcID(t, e, e.bebas)
	phSeedPrices(t, e, map[string]string{svcBebas: "10000"}) // pasien menanggung penuh
	phSetSetting(t, e, func(b map[string]any) { b["release_policy"] = "pay_first" })
	seamGrantCashier(t, e)
	seamOpenSession(t, e)
	methods := payMethods(t, e.qeEnv)

	// orderRx orders one bebas rx (qty x @10000) and returns the rx id.
	orderRx := func(adm, label string, qty float64) string {
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, qty)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		id, _ := rx["id"].(string)
		return id
	}
	// readyLot walks the rx to ready and seeds a dispense-able lot.
	readyLot := func(rxID string) {
		phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")
		phToReady(t, e, rxID)
	}
	// pay posts one cash payment line and asserts 201.
	pay := func(adm, amount string) {
		t.Helper()
		status, out := payPostPayment(t, e.qeEnv, adm, map[string]any{
			"lines":      []map[string]any{payMethodBody(methods, "cash", amount, nil)},
			"request_id": payReqID(),
		})
		payMapData(t, status, out, http.StatusCreated)
	}
	// totallyPaid returns billing_summary.totally_paid of the rx row on the
	// worklist filtered by admission.
	totallyPaid := func(adm, rxID string) string {
		t.Helper()
		status, out := qeRequest(t, e.qeEnv, http.MethodGet,
			"/api/v1/pharmacy/prescriptions?admission_id="+adm, nil)
		if status != http.StatusOK {
			t.Fatalf("worklist = %d: %v", status, out)
		}
		for _, row := range payDataSlice(t, out) {
			if row["id"] != rxID {
				continue
			}
			bs, _ := row["billing_summary"].(map[string]any)
			got, _ := bs["totally_paid"].(string)
			return got
		}
		t.Fatalf("rx %s not on worklist of admission %s", rxID, adm)
		return ""
	}

	t.Run("unpaid_409_full_pay_then_dispense", func(t *testing.T) {
		adm := phAdmission(t, e, "seam-full", e.phySip)
		rxID := orderRx(adm, "seam-full", 2) // due 20000.00
		readyLot(rxID)

		// Sebelum bayar → 409 payment required.
		status, out := phDispense(t, e, rxID, map[string]any{"education_note": "seam"})
		phWantError(t, status, out, http.StatusConflict, "payment required")
		if got := phStatus(t, e, rxID); got != "ready" {
			t.Fatalf("status = %s, want ready", got)
		}

		// Bayar penuh → worklist totally_paid = nilai dibayar → dispense sukses.
		pay(adm, "20000.00")
		if got := totallyPaid(adm, rxID); got != "20000.00" {
			t.Fatalf("totally_paid = %s, want 20000.00", got)
		}
		status, out = phDispense(t, e, rxID, map[string]any{"education_note": "seam lunas"})
		payMapData(t, status, out, http.StatusOK)
	})

	t.Run("installment_remaining_over_one_rupiah_409", func(t *testing.T) {
		adm := phAdmission(t, e, "seam-inst", e.phySip)
		rxID := orderRx(adm, "seam-inst", 2) // due 20000.00
		readyLot(rxID)

		pay(adm, "10000.00") // sisa 10000.00 (> Rp1)
		status, out := phDispense(t, e, rxID, map[string]any{"education_note": "cicilan"})
		phWantError(t, status, out, http.StatusConflict, "payment required")
	})

	t.Run("sen_difference_is_settled", func(t *testing.T) {
		adm := phAdmission(t, e, "seam-sen", e.phySip)
		// Item manual berharga (WAJIB: recomputeAccount membangun ulang semua
		// split — item tanpa harga membatalkan rebuild errPriceMissing sehingga
		// charge dispense tak dapat split). Tagihan sen 150309.25 = manual
		// 130309.25 + dispense 20000.00.
		svcSeam := plCreateItem(t, e.qeEnv, "SEAMCHG-"+adm[:8], "consultation")
		seamSeedPrices(t, e, adm, map[string]string{svcBebas: "10000", svcSeam: "130309.25"})
		seamSeedCharge(t, e, adm, svcSeam)
		rxID := orderRx(adm, "seam-sen", 2)
		readyLot(rxID)

		pay(adm, "150309.00") // selisih 25 sen ≤ 99 sen → lunas (§T.5)
		status, out := phDispense(t, e, rxID, map[string]any{"education_note": "sen lunas"})
		payMapData(t, status, out, http.StatusOK)
	})
}

// seamGrantCashier grants the cashier permission set to the active default
// role of the pharmacy env user (pola kasNewWorld — bootstrap 000142 tidak
// memuat izin kasir).
func seamGrantCashier(t *testing.T, e *phEnv) {
	t.Helper()
	var role string
	if err := e.pool.QueryRow(context.Background(),
		"SELECT core.default_user_role($1::uuid, $2::uuid)::text",
		e.userID, e.merchantID).Scan(&role); err != nil {
		t.Fatalf("resolve owner role: %v", err)
	}
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO core.role_permission (role_id, permission_id)
		SELECT $1::uuid, id FROM core.permission
		WHERE code = ANY($2::text[])
		ON CONFLICT DO NOTHING`,
		role, []string{
			"cashier.payment.create", "cashier.session.manage", "cashier.session.verify",
			"cashier.method.manage", "cashier.discount.manage", "cashier.refund.approve",
			"reporting.cash.view",
		}); err != nil {
		t.Fatalf("grant cashier perms: %v", err)
	}
}

// seamOpenSession inserts one open cash session for the pharmacy env user
// (SQL — pola payOpenSession).
func seamOpenSession(t *testing.T, e *phEnv) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		"INSERT INTO cashier.cash_session (company_id, merchant_id, user_id, status, opening_float, opened_day) VALUES ($1,$2,$3,'open',0,$4)",
		e.companyID, e.merchantID, e.userID, payJakartaToday(t)); err != nil {
		t.Fatalf("open session: %v", err)
	}
}

// seamSeedPrices seeds rates for the given service items (rupiah) on a fresh
// price list and sets it as the merchant default (pola phSeedPrices, kode
// unik per admission — UNIQUE (merchant_id, code)).
func seamSeedPrices(t *testing.T, e *phEnv, admissionID string, rates map[string]string) {
	t.Helper()
	ctx := context.Background()
	tag := admissionID[:8]
	var rcID, listID string
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.rate_component (company_id, merchant_id, code, name) VALUES ($1,$2,$3,'Komponen Seam') RETURNING id::text",
		e.companyID, e.merchantID, "SEAMRC-"+tag).Scan(&rcID); err != nil {
		t.Fatalf("seed rate_component: %v", err)
	}
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.price_list (company_id, merchant_id, code, name) VALUES ($1,$2,$3,'Harga Seam') RETURNING id::text",
		e.companyID, e.merchantID, "SEAMPL-"+tag).Scan(&listID); err != nil {
		t.Fatalf("seed price_list: %v", err)
	}
	for svcID, amount := range rates {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO core.service_rate (company_id, merchant_id, service_item_id, rate_component_id, price_list_id, amount, effective_from)
			VALUES ($1,$2,$3,$4,$5,$6::numeric, CURRENT_DATE)`,
			e.companyID, e.merchantID, svcID, rcID, listID, amount); err != nil {
			t.Fatalf("seed service_rate %s: %v", svcID, err)
		}
	}
	if _, err := e.pool.Exec(ctx,
		"UPDATE core.merchant SET default_price_list_id = $1::uuid WHERE id = $2::uuid", listID, e.merchantID); err != nil {
		t.Fatalf("set default price list: %v", err)
	}
}

// seamSeedCharge seeds one manual charge of the given (priced) service item
// without splits — splitAccount at verify prices it and creates the patient
// split (recomputeAccount membangun ulang semua split).
func seamSeedCharge(t *testing.T, e *phEnv, admissionID, serviceItemID string) {
	t.Helper()
	ctx := context.Background()
	var acctID string
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO operations.billing_account (company_id, merchant_id, admission_id) VALUES ($1,$2,$3) RETURNING id::text",
		e.companyID, e.merchantID, admissionID).Scan(&acctID); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if _, err := e.pool.Exec(ctx,
		"INSERT INTO operations.charge (company_id, merchant_id, account_id, admission_id, service_item_id, quantity, service_date) VALUES ($1,$2,$3,$4,$5,1,CURRENT_DATE)",
		e.companyID, e.merchantID, acctID, admissionID, serviceItemID); err != nil {
		t.Fatalf("seed charge: %v", err)
	}
}
