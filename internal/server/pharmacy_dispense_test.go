//go:build integration

package server_test

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Test wave 3 farmasi rajal (plan-01 Task 7, spec
// 2026-12-22-farmasi-rajal-rebaseline §R2.5–§R2.8, AC-10): penyiapan racikan
// (TestPharmacyPrepare_Compounding, AC-11), periksa akhir (double check +
// guard ED), gerbang penyerahan (pay_first/blocked_c6/trust), narkotika
// (SIPA + pengambil), edukasi + FEFO, tagihan (1 charge/item + pharmacy_fee +
// harga ≤ HET, AC-50), retur kumulatif lintas request, dan salinan resep
// (AC-27).

// ---- fixtures ----

// phLotSeq unik-kan batch_no tiap lot seed (uq_lot per merchant+item+batch).
var phLotSeq atomic.Int64

// phSeedLot seeds one lot + purchase balance with an explicit expiry and
// quantity at the apotek location (committed runtime tx — RLS inventory).
func phSeedLot(t *testing.T, ctx context.Context, e *phEnv, itemID string, expiry time.Time, qty string) string {
	t.Helper()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{"SET LOCAL ROLE app_runtime",
		fmt.Sprintf("SELECT set_config('app.current_company_id', '%s', true)", e.companyID),
		fmt.Sprintf("SELECT set_config('app.current_merchant_id', '%s', true)", e.merchantID)} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("seed GUC: %v", err)
		}
	}
	var lotID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO inventory.lot (company_id, item_id, batch_no, expiry_date, is_recalled, recall_note)
		VALUES ($1,$2,$3, $4, false, '') RETURNING id::text`,
		e.companyID, itemID, "BATCH-D"+strconv.Itoa(int(phLotSeq.Add(1))), expiry).Scan(&lotID); err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.stock_balance (company_id, merchant_id, location_id, item_id, lot_id, source, status, quantity)
		VALUES ($1,$2,$3,$4,$5,'purchase','available',$6)`,
		e.companyID, e.merchantID, e.apotekID, itemID, lotID, qty); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
	return lotID
}

// phSeedSipa seeds one active SIPA staff credential for the owner user.
func phSeedSipa(t *testing.T, e *phEnv, license string) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO core.staff_credential (company_id, merchant_id, user_id, credential_kind, license_number, valid_until, created_by)
		VALUES ($1,$2,$3,'sipa',$4, CURRENT_DATE + 30, $3)`,
		e.companyID, e.merchantID, e.userID, license); err != nil {
		t.Fatalf("seed sipa: %v", err)
	}
}

// phSvcID resolves the service_item id linked to a formulary item.
func phSvcID(t *testing.T, e *phEnv, itemID string) string {
	t.Helper()
	var svcID string
	if err := e.pool.QueryRow(context.Background(),
		"SELECT service_item_id::text FROM inventory.merchant_item WHERE item_id = $1::uuid AND merchant_id = $2::uuid",
		itemID, e.merchantID).Scan(&svcID); err != nil {
		t.Fatalf("resolve service item: %v", err)
	}
	return svcID
}

// phSeedFeeService seeds one pharmacy_fee service item (tuslah/embalase) and
// returns its id.
func phSeedFeeService(t *testing.T, e *phEnv) string {
	t.Helper()
	var svcID string
	if err := e.pool.QueryRow(context.Background(),
		"INSERT INTO core.service_item (company_id, merchant_id, code, name, item_type) VALUES ($1,$2,$3,'Tuslah Embalase','pharmacy_fee') RETURNING id::text",
		e.companyID, e.merchantID, "SI-FEE-"+e.merchantID[:8]).Scan(&svcID); err != nil {
		t.Fatalf("seed pharmacy_fee service: %v", err)
	}
	return svcID
}

// phSeedPrices seeds one rate component + price list with per-service-item
// rates (rupiah) and sets it as the merchant default price list.
func phSeedPrices(t *testing.T, e *phEnv, rates map[string]string) {
	t.Helper()
	ctx := context.Background()
	var rcID, listID string
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.rate_component (company_id, merchant_id, code, name) VALUES ($1,$2,$3,'Komponen Dispense') RETURNING id::text",
		e.companyID, e.merchantID, "RC-DSP-"+e.merchantID[:8]).Scan(&rcID); err != nil {
		t.Fatalf("seed rate_component: %v", err)
	}
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.price_list (company_id, merchant_id, code, name) VALUES ($1,$2,$3,'Harga Dispense') RETURNING id::text",
		e.companyID, e.merchantID, "PL-DSP-"+e.merchantID[:8]).Scan(&listID); err != nil {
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

// phSetSetting updates one pharmacy merchant setting field via GET + PUT
// (optimistic locking on row_version).
func phSetSetting(t *testing.T, e *phEnv, mutate func(body map[string]any)) {
	t.Helper()
	status, out := qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/settings", nil)
	setting := payMapData(t, status, out, http.StatusOK)
	body := map[string]any{"row_version": setting["row_version"]}
	mutate(body)
	status, out = qeRequest(t, e.qeEnv, http.MethodPut, "/api/v1/pharmacy/settings", body)
	payMapData(t, status, out, http.StatusOK)
}

// phWithStockTx runs fn inside a committed-scope runtime tx (RLS inventory
// reads); the tx is always rolled back afterwards.
func phWithStockTx(t *testing.T, e *phEnv, fn func(ctx context.Context, tx pgx.Tx)) {
	t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin stock tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{"SET LOCAL ROLE app_runtime",
		fmt.Sprintf("SELECT set_config('app.current_company_id', '%s', true)", e.companyID),
		fmt.Sprintf("SELECT set_config('app.current_merchant_id', '%s', true)", e.merchantID)} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("stock GUC: %v", err)
		}
	}
	fn(ctx, tx)
}

// phMove is one stock_move row of a prescription ref.
type phMove struct {
	LotID      string
	Qty        float64
	MoveType   string
	ReversalOf string // "" bila NULL
}

// phMoves returns the stock_move rows of one ref_type + item for a
// prescription (dispense / prescription_return).
func phMoves(t *testing.T, e *phEnv, rxID, itemID, refType string) []phMove {
	t.Helper()
	out := []phMove{}
	phWithStockTx(t, e, func(ctx context.Context, tx pgx.Tx) {
		rows, err := tx.Query(ctx, `
			SELECT lot_id::text, quantity::text, move_type, COALESCE(reversal_of::text,'')
			FROM inventory.stock_move
			WHERE ref_id = $1::uuid AND ref_type = $2 AND item_id = $3::uuid
			ORDER BY created_at, id`, rxID, refType, itemID)
		if err != nil {
			t.Fatalf("query stock_move: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var m phMove
			var qty string
			if err := rows.Scan(&m.LotID, &qty, &m.MoveType, &m.ReversalOf); err != nil {
				t.Fatalf("scan stock_move: %v", err)
			}
			f, err := strconv.ParseFloat(qty, 64)
			if err != nil {
				t.Fatalf("parse move qty %q: %v", qty, err)
			}
			m.Qty = f
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate stock_move: %v", err)
		}
	})
	return out
}

// phBalanceQty returns the balance quantity of one (item, lot, status) slot
// and whether the row exists.
func phBalanceQty(t *testing.T, e *phEnv, itemID, lotID, status string) (float64, bool) {
	t.Helper()
	qty, found := 0.0, false
	phWithStockTx(t, e, func(ctx context.Context, tx pgx.Tx) {
		var raw string
		err := tx.QueryRow(ctx, `
			SELECT quantity::text FROM inventory.stock_balance
			WHERE item_id = $1::uuid AND lot_id = $2::uuid AND status = $3`,
			itemID, lotID, status).Scan(&raw)
		if err != nil {
			return // no row → found = false
		}
		f, errParse := strconv.ParseFloat(raw, 64)
		if errParse != nil {
			t.Fatalf("parse balance qty %q: %v", raw, errParse)
		}
		qty, found = f, true
	})
	return qty, found
}

// phToReady walks ordered → verified → prepared → ready (non-racikan rx).
func phToReady(t *testing.T, e *phEnv, rxID string) {
	t.Helper()
	phReviewsAll(t, e, rxID)
	status, out := phVerify(t, e, rxID, map[string]any{})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
		map[string]any{"blocks": []map[string]any{{"block_no": 1}}})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check",
		map[string]any{})
	payMapData(t, status, out, http.StatusOK)
}

// phDispense posts the dispense request and asserts the expected status.
func phDispense(t *testing.T, e *phEnv, rxID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/dispense", body)
}

// phStatus fetches the prescription status via the detail endpoint.
func phStatus(t *testing.T, e *phEnv, rxID string) string {
	t.Helper()
	status, out := qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/prescriptions/"+rxID, nil)
	detail := payMapData(t, status, out, http.StatusOK)
	header, _ := detail["prescription"].(map[string]any)
	got, _ := header["status"].(string)
	return got
}

// ---- @AC-11 penyiapan racikan + dispense per komponen ----

// TestPharmacyPrepare_Compounding @AC-11 — catatan peracikan wajib (400
// prescription incomplete), no-crush butuh override beralasan, dan dispense
// racikan 2 komponen menghasilkan stock_move ref_type dispense PER KOMPONEN
// dengan lot FEFO (ED terkecil) masing-masing.
func TestPharmacyPrepare_Compounding(t *testing.T) {
	e := phNewEnv(t, "prep")
	ctx := context.Background()
	adm := phAdmission(t, e, "prep", e.phySip)
	// Dua lot bebas dengan ED berbeda → FEFO harus memilih ED terkecil.
	lotEarly := phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(0, 1, 0), "100")
	lotLate := phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")
	lotKeras := phSeedLot(t, ctx, e, e.keras, time.Now().AddDate(1, 0, 0), "100")

	// Resep racikan 2 komponen.
	body := phOrderBody(adm, nil)
	body["apotek_location_id"] = e.apotekID
	body["blocks"] = []map[string]any{{
		"block_no": 1, "block_kind": "racikan", "racikan_name": "OBH Campur", "racikan_form": "sirup",
		"items": []map[string]any{phItem(e.bebas, 3), phItem(e.keras, 2)},
	}}
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)

	phReviewsAll(t, e, rxID)
	status, out = phVerify(t, e, rxID, map[string]any{})
	payMapData(t, status, out, http.StatusOK)

	// Tanpa catatan peracikan → 400 prescription incomplete.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
		map[string]any{"blocks": []map[string]any{{"block_no": 1}}})
	phWantError(t, status, out, http.StatusBadRequest, "prescription incomplete")

	// Catatan peracikan lengkap (isi minimum 2.54) — tapi item no_crush tanpa
	// override → 400 no crush override required.
	if _, err := e.pool.Exec(ctx, "UPDATE inventory.item SET no_crush = true WHERE id = $1::uuid", e.bebas); err != nil {
		t.Fatalf("set no_crush: %v", err)
	}
	comp := map[string]any{
		"perhitungan": "3x1 tablet = 9 tablet + 2x1 tablet = 6 tablet",
		"bahan": []map[string]any{
			{"item_id": e.bebas, "qty_taken": 9},
			{"item_id": e.keras, "qty_taken": 6},
		},
		"preparer_user_id": e.userID,
	}
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
		map[string]any{"blocks": []map[string]any{{"block_no": 1, "compounding": comp}}})
	phWantError(t, status, out, http.StatusBadRequest, "no crush override required")

	// Override beralasan → prepared.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
		map[string]any{
			"blocks":            []map[string]any{{"block_no": 1, "compounding": comp}},
			"no_crush_override": map[string]any{"reason": "pasien disfagia, disetujui apoteker"},
		})
	data := payMapData(t, status, out, http.StatusOK)
	if got, _ := data["status"].(string); got != "prepared" {
		t.Fatalf("prepare status = %v, want prepared", data["status"])
	}

	// Periksa akhir (tanpa high-alert → tanpa petugas kedua) → ready.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check",
		map[string]any{})
	payMapData(t, status, out, http.StatusOK)

	// Dispense → stok keluar PER KOMPONEN, lot FEFO masing-masing.
	status, out = phDispense(t, e, rxID, map[string]any{"education_note": "edukasi racikan"})
	payMapData(t, status, out, http.StatusOK)

	movesBebas := phMoves(t, e, rxID, e.bebas, "dispense")
	if len(movesBebas) != 1 {
		t.Fatalf("move dispense bebas = %d, want 1 (per komponen): %v", len(movesBebas), movesBebas)
	}
	if absF(movesBebas[0].Qty) != 3 || movesBebas[0].LotID != lotEarly {
		t.Fatalf("move bebas = %+v, want qty 3 lot FEFO ED terkecil %s", movesBebas[0], lotEarly)
	}
	movesKeras := phMoves(t, e, rxID, e.keras, "dispense")
	if len(movesKeras) != 1 {
		t.Fatalf("move dispense keras = %d, want 1 (per komponen): %v", len(movesKeras), movesKeras)
	}
	if absF(movesKeras[0].Qty) != 2 || movesKeras[0].LotID != lotKeras {
		t.Fatalf("move keras = %+v, want qty 2 lot %s", movesKeras[0], lotKeras)
	}
	if qty, ok := phBalanceQty(t, e, e.bebas, lotLate, "available"); !ok || qty != 100 {
		t.Fatalf("lot kedua bebas = %v/%v, want 100 (tidak tersentuh)", ok, qty)
	}
}

func absF(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// ---- @AC-10 periksa akhir: double check + guard ED ----

// TestPharmacyDispense_DoubleCheck @AC-10 — high-alert tanpa petugas kedua
// (atau petugas = peracik) → 400 double check required; lot FEFO ber-ED di
// bawah masa pakai → 400 expiry insufficient.
func TestPharmacyDispense_DoubleCheck(t *testing.T) {
	e := phNewEnv(t, "dcheck")
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, "UPDATE inventory.item SET is_high_alert = true WHERE id = $1::uuid", e.keras); err != nil {
		t.Fatalf("set high alert: %v", err)
	}

	t.Run("high_alert_needs_second_checker", func(t *testing.T) {
		adm := phAdmission(t, e, "dc-ha", e.phySip)
		phSeedLot(t, ctx, e, e.keras, time.Now().AddDate(1, 0, 0), "100")
		body := phOrderBody(adm, []map[string]any{phItem(e.keras, 2)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)

		phReviewsAll(t, e, rxID)
		status, out = phVerify(t, e, rxID, map[string]any{})
		payMapData(t, status, out, http.StatusOK)
		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
			map[string]any{"blocks": []map[string]any{{"block_no": 1}}})
		payMapData(t, status, out, http.StatusOK)

		// Tanpa petugas kedua → 400.
		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check",
			map[string]any{})
		phWantError(t, status, out, http.StatusBadRequest, "double check required")

		// Petugas kedua = peracik (actor prepare = owner) → tetap 400.
		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check",
			map[string]any{"second_checker_user_id": e.userID})
		phWantError(t, status, out, http.StatusBadRequest, "double check required")

		// Petugas kedua berbeda dari peracik → ready.
		other := "00000000-0000-0000-0000-000000000dc1"
		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check",
			map[string]any{"second_checker_user_id": other})
		data := payMapData(t, status, out, http.StatusOK)
		if got, _ := data["status"].(string); got != "ready" {
			t.Fatalf("double-check status = %v, want ready", data["status"])
		}
	})

	t.Run("expiry_insufficient", func(t *testing.T) {
		adm := phAdmission(t, e, "dc-ed", e.phySip)
		// ED = besok < hari ini + days(3) → guard ED.
		phSeedLot(t, ctx, e, e.keras, time.Now().AddDate(0, 0, 1), "100")
		body := phOrderBody(adm, []map[string]any{phItem(e.keras, 1)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)

		phReviewsAll(t, e, rxID)
		status, out = phVerify(t, e, rxID, map[string]any{})
		payMapData(t, status, out, http.StatusOK)
		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
			map[string]any{"blocks": []map[string]any{{"block_no": 1}}})
		payMapData(t, status, out, http.StatusOK)

		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check",
			map[string]any{"second_checker_user_id": "00000000-0000-0000-0000-000000000dc2"})
		phWantError(t, status, out, http.StatusBadRequest, "expiry insufficient")
		// Guard gagal → status tetap prepared.
		if got := phStatus(t, e, rxID); got != "prepared" {
			t.Fatalf("status setelah expiry insufficient = %s, want prepared", got)
		}
	})
}

// ---- @AC-10 gerbang penyerahan (release policy) ----

// TestPharmacyDispense_ReleaseGuard @AC-10 — pay_first + charge belum lunas →
// 409 payment required; blocked_c6 → boleh tanpa charge; external_out → bukan
// jalur dispense (409); trust → boleh. Cabang "lunas → boleh" = plan-03
// (setelah kasir) — sengaja TIDAK dites di sini.
func TestPharmacyDispense_ReleaseGuard(t *testing.T) {
	e := phNewEnv(t, "release")
	ctx := context.Background()
	svcBebas := phSvcID(t, e, e.bebas)
	phSeedPrices(t, e, map[string]string{svcBebas: "10000"}) // pasien menanggung penuh
	phSetSetting(t, e, func(b map[string]any) { b["release_policy"] = "pay_first" })

	orderKerasBebas := func(label string, qty float64) string {
		adm := phAdmission(t, e, label, e.phySip)
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, qty)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		id, _ := rx["id"].(string)
		return id
	}

	t.Run("pay_first_unpaid_409", func(t *testing.T) {
		rxID := orderKerasBebas("rel-unpaid", 2)
		phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")
		phToReady(t, e, rxID)
		status, out := phDispense(t, e, rxID, map[string]any{"education_note": "edukasi"})
		phWantError(t, status, out, http.StatusConflict, "payment required")
		if got := phStatus(t, e, rxID); got != "ready" {
			t.Fatalf("status = %s, want ready", got)
		}
	})

	t.Run("blocked_c6_allowed_without_charge", func(t *testing.T) {
		// Payer utama BPJS + kerja sama kapitasi → billing_blocked_c6 (C6).
		bpjs := pcCreatePayer(t, e.qeEnv, "BPJS-REL", "BPJS Kapitasi", "bpjs")
		if _, err := e.pool.Exec(ctx, "UPDATE core.merchant SET bpjs_cooperation = 'fktp_capitation' WHERE id = $1::uuid", e.merchantID); err != nil {
			t.Fatalf("set bpjs cooperation: %v", err)
		}
		adm := phAdmission(t, e, "rel-c6", e.phySip)
		if _, err := e.pool.Exec(ctx, "UPDATE operations.admission SET primary_payer_id = $1::uuid WHERE id = $2::uuid", bpjs, adm); err != nil {
			t.Fatalf("set primary payer: %v", err)
		}
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 1)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)

		phReviewsAll(t, e, rxID)
		status, out = phVerify(t, e, rxID, map[string]any{})
		data := payMapData(t, status, out, http.StatusOK)
		if blocked, _ := data["billing_blocked_c6"].(bool); !blocked {
			t.Fatalf("billing_blocked_c6 = %v, want true", data["billing_blocked_c6"])
		}
		if ch, _ := data["charges"].([]any); len(ch) != 0 {
			t.Fatalf("charges C6 = %d, want 0", len(ch))
		}
		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
			map[string]any{"blocks": []map[string]any{{"block_no": 1}}})
		payMapData(t, status, out, http.StatusOK)
		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check",
			map[string]any{})
		data = payMapData(t, status, out, http.StatusOK)
		if got, _ := data["status"].(string); got != "blocked_c6" {
			t.Fatalf("double-check status = %v, want blocked_c6", data["status"])
		}

		// pay_first tetap aktif → C6 tetap boleh dispense.
		phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")
		status, out = phDispense(t, e, rxID, map[string]any{"education_note": "edukasi C6"})
		payMapData(t, status, out, http.StatusOK)
	})

	t.Run("external_out_not_dispense_path", func(t *testing.T) {
		adm := phAdmission(t, e, "rel-ext", e.phySip)
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		body["is_external"] = true
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)
		status, out = phDispense(t, e, rxID, map[string]any{"education_note": "edukasi"})
		phWantError(t, status, out, http.StatusConflict, "invalid status transition")
	})

	t.Run("trust_allowed", func(t *testing.T) {
		phSetSetting(t, e, func(b map[string]any) { b["release_policy"] = "trust" })
		rxID := orderKerasBebas("rel-trust", 2)
		phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")
		phToReady(t, e, rxID)
		status, out := phDispense(t, e, rxID, map[string]any{"education_note": "edukasi trust"})
		payMapData(t, status, out, http.StatusOK)
	})
}

// ---- @AC-10 penyerahan narkotika: SIPA + identitas pengambil ----

// TestPharmacyDispense_Narcotic @AC-10 — tanpa SIPA aktif → 409 valid sipa
// required; tanpa identitas pengambil → 400 taker identity required; sukses →
// snapshot SIPA + taker tersimpan.
func TestPharmacyDispense_Narcotic(t *testing.T) {
	e := phNewEnv(t, "narkd")
	ctx := context.Background()
	adm := phAdmission(t, e, "narkd", e.phySip)
	phSeedLot(t, ctx, e, e.narkotika, time.Now().AddDate(1, 0, 0), "100")
	body := phOrderBody(adm, []map[string]any{phItem(e.narkotika, 1)})
	body["apotek_location_id"] = e.apotekID
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)

	phReviewsAll(t, e, rxID)
	status, out = phVerify(t, e, rxID, map[string]any{})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
		map[string]any{"blocks": []map[string]any{{"block_no": 1}}})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check",
		map[string]any{})
	payMapData(t, status, out, http.StatusOK)

	// SIPA kosong → 409 valid sipa required.
	status, out = phDispense(t, e, rxID, map[string]any{"education_note": "edukasi narkotika"})
	phWantError(t, status, out, http.StatusConflict, "valid sipa required")

	// SIPA ada tapi tanpa identitas pengambil → 400 taker identity required.
	phSeedSipa(t, e, "SIPA-DS-1")
	status, out = phDispense(t, e, rxID, map[string]any{"education_note": "edukasi narkotika"})
	phWantError(t, status, out, http.StatusBadRequest, "taker identity required")

	// Lengkap → dispensed + snapshot tersimpan.
	status, out = phDispense(t, e, rxID, map[string]any{
		"education_note": "edukasi narkotika",
		"taker":          map[string]any{"name": "Keluarga Pasien", "address": "Jl. Pengambil 1", "phone": "081700000001"},
	})
	payMapData(t, status, out, http.StatusOK)

	var sipa, takerName string
	if err := e.pool.QueryRow(ctx, `
		SELECT COALESCE(sipa_snapshot,''), COALESCE(taker_snapshot->>'name','')
		FROM pharmacy.prescription WHERE id = $1::uuid`, rxID).Scan(&sipa, &takerName); err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if sipa != "SIPA-DS-1" {
		t.Fatalf("sipa_snapshot = %q, want SIPA-DS-1", sipa)
	}
	if takerName != "Keluarga Pasien" {
		t.Fatalf("taker_snapshot.name = %q, want Keluarga Pasien", takerName)
	}
}

// ---- @AC-10 edukasi wajib + FEFO + guard stok ----

// TestPharmacyDispense_EducationStock @AC-10 — tanpa edukasi → 400 education
// required; stok kurang → 409 insufficient stock dengan status tetap ready dan
// saldo tidak berubah; sukses → stock_move ref_type dispense FEFO lot dengan
// ED terkecil.
func TestPharmacyDispense_EducationStock(t *testing.T) {
	e := phNewEnv(t, "edu")
	ctx := context.Background()
	lotEarly := phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(0, 1, 0), "100")
	lotLate := phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")

	order := func(label string, qty float64) string {
		adm := phAdmission(t, e, label, e.phySip)
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, qty)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		id, _ := rx["id"].(string)
		return id
	}

	rxOK := order("edu-ok", 5)
	rxShort := order("edu-short", 500) // stok total hanya 200
	phToReady(t, e, rxOK)
	phToReady(t, e, rxShort)

	// Tanpa edukasi → 400 education required.
	status, out := phDispense(t, e, rxOK, map[string]any{})
	phWantError(t, status, out, http.StatusBadRequest, "education required")

	// Stok kurang → 409, status tetap ready, saldo tidak berubah.
	status, out = phDispense(t, e, rxShort, map[string]any{"education_note": "edukasi"})
	phWantError(t, status, out, http.StatusConflict, "insufficient stock")
	if got := phStatus(t, e, rxShort); got != "ready" {
		t.Fatalf("status setelah stok kurang = %s, want ready", got)
	}
	for _, lot := range []string{lotEarly, lotLate} {
		if qty, ok := phBalanceQty(t, e, e.bebas, lot, "available"); !ok || qty != 100 {
			t.Fatalf("saldo lot %s = %v/%v, want 100 (tidak berubah)", lot[:8], ok, qty)
		}
	}

	// Sukses → FEFO lot ED terkecil.
	status, out = phDispense(t, e, rxOK, map[string]any{"education_note": "edukasi minum obat"})
	payMapData(t, status, out, http.StatusOK)
	moves := phMoves(t, e, rxOK, e.bebas, "dispense")
	if len(moves) != 1 {
		t.Fatalf("move dispense = %d, want 1 (lot FEFO pertama penuh): %v", len(moves), moves)
	}
	if absF(moves[0].Qty) != 5 || moves[0].LotID != lotEarly {
		t.Fatalf("move = %+v, want qty 5 lot ED terkecil %s", moves[0], lotEarly)
	}
	if qty, ok := phBalanceQty(t, e, e.bebas, lotEarly, "available"); !ok || qty != 95 {
		t.Fatalf("saldo lot awal = %v/%v, want 95", ok, qty)
	}
}

// ---- @AC-11 override lot FEFO beralasan ----

// TestPharmacyDispense_OverrideLot @AC-11 — override lot dipakai menggantikan
// pilihan FEFO; override ≠ FEFO tanpa alasan → 400 override needs a reason;
// lot yang bukan milik item resep → 400 override lot not allowed; sukses →
// move dispense keluar dari lot override, lot FEFO tidak tersentuh.
func TestPharmacyDispense_OverrideLot(t *testing.T) {
	e := phNewEnv(t, "ovr")
	ctx := context.Background()
	lotEarly := phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(0, 1, 0), "100")
	lotLate := phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")
	lotKeras := phSeedLot(t, ctx, e, e.keras, time.Now().AddDate(1, 0, 0), "100")

	adm := phAdmission(t, e, "ovr", e.phySip)
	body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
	body["apotek_location_id"] = e.apotekID
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)
	phToReady(t, e, rxID)

	// Override lot FEFO-pilihan tanpa alasan → 400 override needs a reason.
	status, out = phDispense(t, e, rxID, map[string]any{
		"education_note":  "edukasi",
		"override_lot_id": lotLate,
	})
	phWantError(t, status, out, http.StatusBadRequest, "override needs a reason")

	// Lot milik item lain (bukan kandidat item resep) → 400 override lot not
	// allowed, status tetap ready.
	status, out = phDispense(t, e, rxID, map[string]any{
		"education_note":  "edukasi",
		"override_lot_id": lotKeras,
		"override_reason": "ganti lot",
	})
	phWantError(t, status, out, http.StatusBadRequest, "override lot not allowed")
	if got := phStatus(t, e, rxID); got != "ready" {
		t.Fatalf("status setelah override lot not allowed = %s, want ready", got)
	}

	// Override lot lain beralasan → dispensed dari lot override.
	status, out = phDispense(t, e, rxID, map[string]any{
		"education_note":  "edukasi",
		"override_lot_id": lotLate,
		"override_reason": "ED lot FEFO terlalu dekat, pakai lot cadangan",
	})
	payMapData(t, status, out, http.StatusOK)
	moves := phMoves(t, e, rxID, e.bebas, "dispense")
	if len(moves) != 1 {
		t.Fatalf("move dispense = %d, want 1: %v", len(moves), moves)
	}
	if absF(moves[0].Qty) != 2 || moves[0].LotID != lotLate {
		t.Fatalf("move = %+v, want qty 2 dari lot override %s", moves[0], lotLate)
	}
	if qty, ok := phBalanceQty(t, e, e.bebas, lotEarly, "available"); !ok || qty != 100 {
		t.Fatalf("saldo lot FEFO %s = %v/%v, want 100 (tidak tersentuh)", lotEarly[:8], ok, qty)
	}
}

// ---- @AC-50 + @AC-10 tagihan: charge lines, pharmacy_fee, HET ----

// TestPharmacyBilling_ChargeLines @AC-50 — verify → 1 charge per item +
// pharmacy_fee terpisah; harga ≤ HET (unit 10000 di-cap ke HET 8000); detail
// resep memuat unit_price/price_total per item, tuslah_fee dan
// prescription_total.
func TestPharmacyBilling_ChargeLines(t *testing.T) {
	e := phNewEnv(t, "bill")
	ctx := context.Background()
	adm := phAdmission(t, e, "bill", e.phySip)

	svcBebas := phSvcID(t, e, e.bebas)
	svcKeras := phSvcID(t, e, e.keras)
	svcFee := phSeedFeeService(t, e)
	phSeedPrices(t, e, map[string]string{svcBebas: "10000", svcKeras: "20000", svcFee: "5000"})
	// resolvePrice hanya mengenali tipe 'drug' utk HET cap — service item seed
	// farmasi dibuat 'material' oleh phSeedItem → naikkan ke 'drug'.
	if _, err := e.pool.Exec(ctx,
		"UPDATE core.service_item SET item_type = 'drug' WHERE id IN ($1::uuid, $2::uuid)", svcBebas, svcKeras); err != nil {
		t.Fatalf("set item_type drug: %v", err)
	}
	// HET bebas = Rp8.000 (kolom numerik rupiah, numericToCents ×100) efektif
	// hari ini → unit price 10.000 di-cap ke 8.000 (qty 2 → 16.000).
	if _, err := e.pool.Exec(ctx,
		"UPDATE inventory.item SET het_amount = 8000, het_effective_from = CURRENT_DATE WHERE id = $1::uuid", e.bebas); err != nil {
		t.Fatalf("set het: %v", err)
	}

	body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2), phItem(e.keras, 1)})
	body["apotek_location_id"] = e.apotekID
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)

	phReviewsAll(t, e, rxID)
	status, out = phVerify(t, e, rxID, map[string]any{})
	data := payMapData(t, status, out, http.StatusOK)
	charges, _ := data["charges"].([]any)
	if len(charges) != 3 { // 2 item + 1 tuslah
		t.Fatalf("charges = %d, want 3 (2 item + pharmacy_fee): %v", len(charges), data["charges"])
	}
	var nActive int
	if err := e.pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM operations.charge WHERE source_ref = $1::uuid AND status = 'active'", rxID).Scan(&nActive); err != nil {
		t.Fatalf("count charges: %v", err)
	}
	if nActive != 3 {
		t.Fatalf("charge DB = %d, want 3", nActive)
	}

	// Detail resep: harga per item + tuslah + total (AC-50).
	status, out = qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/prescriptions/"+rxID, nil)
	detail := payMapData(t, status, out, http.StatusOK)
	header, _ := detail["prescription"].(map[string]any)
	items, _ := detail["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	byItem := map[string]map[string]any{}
	for _, raw := range items {
		m, _ := raw.(map[string]any)
		id, _ := m["item_id"].(string)
		byItem[id] = m
	}
	mBebas := byItem[e.bebas]
	mKeras := byItem[e.keras]
	// unit_price = amount/qty, HET-capped: 16000/2 = 8000 (≤ HET 8000).
	if got, _ := mBebas["unit_price"].(float64); got != 8000 {
		t.Fatalf("unit_price bebas = %v, want 8000 (HET cap)", mBebas["unit_price"])
	}
	if got, _ := mBebas["price_total"].(float64); got != 16000 {
		t.Fatalf("price_total bebas = %v, want 16000", mBebas["price_total"])
	}
	if got, _ := mKeras["unit_price"].(float64); got != 20000 {
		t.Fatalf("unit_price keras = %v, want 20000", mKeras["unit_price"])
	}
	if got, _ := mKeras["price_total"].(float64); got != 20000 {
		t.Fatalf("price_total keras = %v, want 20000", mKeras["price_total"])
	}
	if got, _ := header["tuslah_fee"].(float64); got != 5000 {
		t.Fatalf("tuslah_fee = %v, want 5000", header["tuslah_fee"])
	}
	if got, _ := header["prescription_total"].(float64); got != 41000 {
		t.Fatalf("prescription_total = %v, want 41000 (16000+20000+5000)", header["prescription_total"])
	}
}

// ---- @AC-10 retur: stok kembali, void charge, kumulatif lintas request ----

// TestPharmacyReturn_Stock @AC-10 — retur mengembalikan stok ke lot yang sama
// (move prescription_return dengan reversal_of), retur bertahap lintas
// request: 60 dispensed → 25 → 35 OK → 1 → 409 return qty exceeds dispensed;
// charge aktif di-void saat akun masih terbuka; kondisi karantina → saldo
// stock_balance status 'quarantine'; retur sebagian → status tetap dispensed.
func TestPharmacyReturn_Stock(t *testing.T) {
	e := phNewEnv(t, "ret")
	ctx := context.Background()
	lotBebas := phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")
	lotKeras := phSeedLot(t, ctx, e, e.keras, time.Now().AddDate(1, 0, 0), "100")

	// Resep 2 item non-racikan @60: item A (bebas) untuk retur bertahap,
	// item B (keras) untuk retur karantina.
	adm := phAdmission(t, e, "ret", e.phySip)
	body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 60), phItem(e.keras, 60)})
	body["apotek_location_id"] = e.apotekID
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)

	phDispenseTo(t, e, rxID)

	// Setelah dispense: saldo 40, move dispense tercatat.
	dispBebas := phMoves(t, e, rxID, e.bebas, "dispense")
	dispKeras := phMoves(t, e, rxID, e.keras, "dispense")
	if len(dispBebas) != 1 || len(dispKeras) != 1 {
		t.Fatalf("move dispense = %d/%d, want 1/1", len(dispBebas), len(dispKeras))
	}
	if q, ok := phBalanceQty(t, e, e.bebas, lotBebas, "available"); !ok || q != 40 {
		t.Fatalf("saldo bebas setelah dispense = %v/%v, want 40", ok, q)
	}
	var nCharges int
	if err := e.pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM operations.charge WHERE source_ref = $1::uuid AND status = 'active'", rxID).Scan(&nCharges); err != nil {
		t.Fatalf("count charges: %v", err)
	}
	if nCharges == 0 {
		t.Fatal("prasyarat gagal: dispensed rx harus punya charge aktif")
	}

	ret := func(itemID string, qty float64, condition string) (int, map[string]any) {
		return qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/return",
			map[string]any{"alasan": "pasien berhenti", "items": []map[string]any{
				{"item_id": itemID, "qty": qty, "condition": condition},
			}})
	}

	// Retur bertahap 1: 25 dari 60 → partial, status tetap dispensed.
	status, out = ret(e.bebas, 25, "layak")
	data := payMapData(t, status, out, http.StatusOK)
	if partial, _ := data["partial"].(bool); !partial {
		t.Fatalf("partial = %v, want true", data["partial"])
	}
	if got, _ := data["status"].(string); got != "dispensed" {
		t.Fatalf("status = %v, want dispensed", data["status"])
	}
	// Charge aktif di-void bila akun terbuka.
	if err := e.pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM operations.charge WHERE source_ref = $1::uuid AND status = 'active'", rxID).Scan(&nCharges); err != nil {
		t.Fatalf("count charges: %v", err)
	}
	if nCharges != 0 {
		t.Fatalf("charge aktif setelah retur = %d, want 0 (void)", nCharges)
	}
	phHasEvent(t, phEvents(t, e, rxID), "charge_voided")

	// Retur bertahap 2: 35 lagi → kumulatif 60 = dispensed → OK.
	status, out = ret(e.bebas, 35, "layak")
	payMapData(t, status, out, http.StatusOK)

	// Stok kembali ke lot yang sama (layak → available).
	retBebas := phMoves(t, e, rxID, e.bebas, "prescription_return")
	if len(retBebas) != 2 {
		t.Fatalf("move retur bebas = %d, want 2 (bertahap): %v", len(retBebas), retBebas)
	}
	for _, m := range retBebas {
		if m.LotID != lotBebas || m.ReversalOf == "" {
			t.Fatalf("move retur = %+v, want lot sama + reversal_of terisi", m)
		}
	}
	if q, ok := phBalanceQty(t, e, e.bebas, lotBebas, "available"); !ok || q != 100 {
		t.Fatalf("saldo bebas = %v/%v, want 100 (40+25+35)", ok, q)
	}

	// Retur item B seluruhnya karantina → saldo status 'quarantine'.
	status, out = ret(e.keras, 60, "karantina")
	payMapData(t, status, out, http.StatusOK)
	retKeras := phMoves(t, e, rxID, e.keras, "prescription_return")
	if len(retKeras) != 1 || retKeras[0].LotID != lotKeras {
		t.Fatalf("move retur keras = %v, want 1 lot sama", retKeras)
	}
	if q, ok := phBalanceQty(t, e, e.keras, lotKeras, "quarantine"); !ok || q != 60 {
		t.Fatalf("saldo keras quarantine = %v/%v, want 60", ok, q)
	}

	// Kedua item kembali penuh (A 60 layak + B 60 karantina) → status
	// 'returned'.
	if got := phStatus(t, e, rxID); got != "returned" {
		t.Fatalf("status = %s, want returned (A 60/60 + B 60/60)", got)
	}

	// Retur 1 lagi setelah penuh → tidak bisa (status bukan dispensed).
	// Kontrak kumulatif diuji pada resep yang MASIH dispensed: resep baru.
	rx2ID := func() string {
		adm2 := phAdmission(t, e, "ret2", e.phySip)
		b := phOrderBody(adm2, []map[string]any{phItem(e.bebas, 60)})
		b["apotek_location_id"] = e.apotekID
		st, o := phOrder(t, e, b)
		d := payMapData(t, st, o, http.StatusCreated)
		id, _ := d["id"].(string)
		return id
	}()
	phSeedLot(t, ctx, e, e.bebas, time.Now().AddDate(1, 0, 0), "100")
	phDispenseTo(t, e, rx2ID)

	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rx2ID+"/return",
		map[string]any{"alasan": "parsial 25", "items": []map[string]any{{"item_id": e.bebas, "qty": 25, "condition": "layak"}}})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rx2ID+"/return",
		map[string]any{"alasan": "parsial 35", "items": []map[string]any{{"item_id": e.bebas, "qty": 35, "condition": "layak"}}})
	data = payMapData(t, status, out, http.StatusOK)
	if partial, _ := data["partial"].(bool); !partial {
		t.Fatalf("rx2 partial = %v, want true (retur parsial bukan full)", data["partial"])
	}
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rx2ID+"/return",
		map[string]any{"alasan": "kelebihan 1", "items": []map[string]any{{"item_id": e.bebas, "qty": 1, "condition": "layak"}}})
	phWantError(t, status, out, http.StatusConflict, "return qty exceeds dispensed")
	// Retur total (60/60 kumulatif lintas request) → returned (basis
	// spec.md:211 + AC-21); retur 1 setelahnya → guard kumulatif 409.
	if got := phStatus(t, e, rx2ID); got != "returned" {
		t.Fatalf("rx2 status = %s, want returned (retur total 60/60, spec:211)", got)
	}
}

// ---- @AC-27 salinan resep ----

// TestPharmacyCopy_Salinan @AC-27 — narkotika ditolak (external narcotics not
// allowed); tanda det/nedet tersimpan per item; handover_mode 'internal' →
// 400 external out not allowed.
func TestPharmacyCopy_Salinan(t *testing.T) {
	e := phNewEnv(t, "copy2")
	phSeedSipa(t, e, "SIPA-CPY-1")

	order := func(label string, itemID string) string {
		adm := phAdmission(t, e, label, e.phySip)
		body := phOrderBody(adm, []map[string]any{phItem(itemID, 2)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		id, _ := rx["id"].(string)
		return id
	}

	// Narkotika → ditolak.
	rxNark := order("cp-nark", e.narkotika)
	status, out := qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxNark+"/copy",
		map[string]any{"items": []map[string]any{{"item_id": e.narkotika, "det": true}}})
	phWantError(t, status, out, http.StatusBadRequest, "external narcotics not allowed")

	// det/nedet tersimpan per item + status → external.
	order("cp-main", e.bebas)
	// blok kedua (keras) pada resep sama untuk membedakan det vs nedet.
	adm := phAdmission(t, e, "cp-two", e.phySip)
	body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2), phItem(e.keras, 2)})
	body["apotek_location_id"] = e.apotekID
	status, out = phOrder(t, e, body)
	rxTwo := payMapData(t, status, out, http.StatusCreated)
	rxTwoID, _ := rxTwo["id"].(string)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxTwoID+"/copy",
		map[string]any{"items": []map[string]any{
			{"item_id": e.bebas, "det": true},
			{"item_id": e.keras, "det": false},
		}})
	payMapData(t, status, out, http.StatusOK)
	if got := phItemLineStatus(t, e, rxTwoID, e.bebas); got != "copy_det" {
		t.Fatalf("line_status bebas = %q, want copy_det", got)
	}
	if got := phItemLineStatus(t, e, rxTwoID, e.keras); got != "copy_nedet" {
		t.Fatalf("line_status keras = %q, want copy_nedet", got)
	}
	if got := phStatus(t, e, rxTwoID); got != "external" {
		t.Fatalf("status = %s, want external", got)
	}

	// handover_mode 'internal' → 400 external out not allowed (AC-27).
	phSetSetting(t, e, func(b map[string]any) { b["handover_mode"] = "internal" })
	rxInt := order("cp-int", e.bebas)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxInt+"/copy",
		map[string]any{"items": []map[string]any{{"item_id": e.bebas, "det": true}}})
	phWantError(t, status, out, http.StatusBadRequest, "external out not allowed")
}
