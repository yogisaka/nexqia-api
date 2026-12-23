//go:build integration

package server_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPharmacyOrder_* / TestPharmacyWorklist_* / TestPharmacyExternal_* /
// TestPharmacyIterate_* / TestPharmacyTemplate_* cover farmasi rajal wave 1
// (spec 2026-12-22-farmasi-rajal-rebaseline §R2/§R2b, AC-2 & AC-27): order
// guards with their six 400 literals, daily RX numbering on the merchant
// timezone, worklist ordering/filter/flags, external-in requirements,
// dispense→iterate link with quota, external-out handover policy and the
// private prescription-template ownership.

// ---- fixtures ----

// phEnv is one pharmacy test world: merchant env + apotek location + four
// formulary items (bebas min_fraction=1, keras min_fraction=0.5, narkotika
// min_fraction=0.5 for the controlled-drug guards, and one non-prescribable)
// + two physicians (with and without SIP) + the owner user id.
type phEnv struct {
	*qeEnv
	userID    string
	apotekID  string
	bebas     string
	keras     string
	narkotika string
	nonRx     string
	phySip    string
	phyNoSip  string
}

// phNewEnv builds phEnv on top of payNewEnv (Asia/Jakarta, high rate limit).
func phNewEnv(t *testing.T, label string) *phEnv {
	t.Helper()
	env := &phEnv{qeEnv: payNewEnv(t, "ph."+label)}
	ctx := context.Background()
	if err := env.pool.QueryRow(ctx,
		"SELECT id::text FROM core.app_user WHERE company_id = $1 ORDER BY created_at LIMIT 1",
		env.companyID).Scan(&env.userID); err != nil {
		t.Fatalf("find owner user: %v", err)
	}
	if err := env.pool.QueryRow(ctx,
		"INSERT INTO core.location (company_id, merchant_id, kind, code, name) VALUES ($1,$2,'room',('APT-'||$3),'Apotek') RETURNING id::text",
		env.companyID, env.merchantID, label).Scan(&env.apotekID); err != nil {
		t.Fatalf("seed apotek location: %v", err)
	}

	unit := phUnitID(t, ctx, env.pool, "tablet")
	env.bebas = phSeedItem(t, ctx, env, "bebas-"+label, "Paracetamol Bebas "+label, "drug", "bebas", "1", "931000101", unit, true)
	env.keras = phSeedItem(t, ctx, env, "keras-"+label, "Antibiotik Keras "+label, "drug", "keras", "0.5", "931000102", unit, true)
	// drugClassesControlled hanya mengenali narkotika/psikotropika/prekursor —
	// guard iter/arsip narkotika butuh drug_class 'narkotika' eksplisit.
	env.narkotika = phSeedItem(t, ctx, env, "nark-"+label, "Morfin "+label, "drug", "narkotika", "0.5", "931000103", unit, true)
	env.nonRx = phSeedItem(t, ctx, env, "nonrx-"+label, "Alat Suntik "+label, "material", "", "1", "", unit, false)
	env.phySip = phSeedPhysician(t, ctx, env, label+"-sip", "SIP-"+label)
	env.phyNoSip = phSeedPhysician(t, ctx, env, label+"-nosip", "")
	return env
}

func phUnitID(t *testing.T, ctx context.Context, pool *pgxpool.Pool, code string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, "SELECT id::text FROM inventory.unit WHERE code = $1", code).Scan(&id); err != nil {
		t.Fatalf("resolve unit %s: %v", code, err)
	}
	return id
}

// phSeedItem inserts one inventory.item (+ service_item + merchant_item formulary
// row when prescribable) and returns the item id.
func phSeedItem(t *testing.T, ctx context.Context, e *phEnv, code, name, itemKind, drugClass, minFraction, kfa, unitID string, prescribable bool) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class, min_fraction, is_prescribable)
		VALUES ($1,$2,$3,$4,CASE WHEN $4 = 'drug' THEN 'generic' ELSE 'bmhp' END,$5,NULLIF($6,''),NULLIF($7,''),NULLIF($8,'')::numeric,$9)
		RETURNING id::text`,
		e.companyID, "PH-"+code, name, itemKind, unitID, kfa, drugClass, minFraction, prescribable).Scan(&id); err != nil {
		t.Fatalf("seed item %s: %v", code, err)
	}
	if !prescribable {
		return id
	}
	var svcID string
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.service_item (company_id, merchant_id, code, name, item_type) VALUES ($1,$2,$3,$3,'material') RETURNING id::text",
		e.companyID, e.merchantID, "SI-"+code).Scan(&svcID); err != nil {
		t.Fatalf("seed service_item %s: %v", code, err)
	}
	if _, err := e.pool.Exec(ctx,
		"INSERT INTO inventory.merchant_item (company_id, merchant_id, item_id, service_item_id) VALUES ($1,$2,$3,$4)",
		e.companyID, e.merchantID, id, svcID); err != nil {
		t.Fatalf("seed merchant_item %s: %v", code, err)
	}
	return id
}

// phSeedPhysician seeds a doctor person + physician row (optional SIP number).
func phSeedPhysician(t *testing.T, ctx context.Context, e *phEnv, label, sip string) string {
	t.Helper()
	var personID string
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.person (company_id, full_name, gender, phone, address) VALUES ($1,$2,'male','0812000000'||$3,'Jl. Farmasi 1') RETURNING id::text",
		e.companyID, "Dr. "+label, label).Scan(&personID); err != nil {
		t.Fatalf("seed physician person %s: %v", label, err)
	}
	var phyID string
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.physician (company_id, merchant_id, person_id, sip_number) VALUES ($1,$2,$3,NULLIF($4,'')) RETURNING id::text",
		e.companyID, e.merchantID, personID, sip).Scan(&phyID); err != nil {
		t.Fatalf("seed physician %s: %v", label, err)
	}
	return phyID
}

// phAdmission seeds a person + active admission with the given physician and
// returns the admission id.
func phAdmission(t *testing.T, e *phEnv, label, physicianID string) string {
	t.Helper()
	personID := pcNewPerson(t, e.qeEnv, "Pasien "+label)
	mergeSeedAdmission(t, context.Background(), e.pool, e.companyID, e.merchantID, personID, "PH"+label)
	var admissionID string
	if err := e.pool.QueryRow(context.Background(),
		"SELECT id::text FROM operations.admission WHERE merchant_id = $1 AND person_id = $2 ORDER BY created_at DESC LIMIT 1",
		e.merchantID, personID).Scan(&admissionID); err != nil {
		t.Fatalf("find admission: %v", err)
	}
	if physicianID != "" {
		if _, err := e.pool.Exec(context.Background(),
			"UPDATE operations.admission SET physician_id = $1 WHERE id = $2", physicianID, admissionID); err != nil {
			t.Fatalf("attach physician: %v", err)
		}
	}
	return admissionID
}

// phItem builds one non-racikan item line.
func phItem(itemID string, qty float64) map[string]any {
	return map[string]any{
		"item_id": itemID, "dose": "1 tablet", "route": "oral",
		"frequency": "3x1", "days": 3, "quantity": qty,
	}
}

// phOrderBody builds a default valid order payload for one admission.
func phOrderBody(admissionID string, items []map[string]any) map[string]any {
	return map[string]any{
		"admission_id":       admissionID,
		"apotek_location_id": "", // diisi pemanggil (set apotek_location_id)
		"patient_weight_kg":  62.5,
		"blocks": []map[string]any{{
			"block_no": 1, "block_kind": "non_racikan", "items": items,
		}},
	}
}

// phOrder posts the order and asserts the expected status.
func phOrder(t *testing.T, e *phEnv, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions", body)
}

// phWantError asserts status + error literal and returns the message.
func phWantError(t *testing.T, status int, out map[string]any, want int, literal string) string {
	t.Helper()
	if status != want {
		t.Fatalf("status = %d, want %d: %v", status, want, out)
	}
	msg, _ := out["error"].(string)
	if msg != literal {
		t.Fatalf("error = %q, want %q", msg, literal)
	}
	return msg
}

// phReviewsAll submits all mandatory assessment items as 'sesuai' (verify guard).
func phReviewsAll(t *testing.T, e *phEnv, rxID string) {
	t.Helper()
	reviews := []map[string]any{}
	for _, gk := range [][2]string{
		{"administrasi", "nama_pasien"}, {"administrasi", "umur"},
		{"administrasi", "jenis_kelamin"}, {"administrasi", "berat_tinggi_badan"},
		{"administrasi", "identitas_paraf_dokter"}, {"administrasi", "tanggal_resep_unit_asal"},
		{"farmasetik", "nama_bentuk_kekuatan"}, {"farmasetik", "dosis_jumlah"},
		{"farmasetik", "stabilitas"}, {"farmasetik", "aturan_pakai"},
		{"klinis", "indikasi"}, {"klinis", "duplikasi"}, {"klinis", "alergi_rotd"},
		{"klinis", "kontraindikasi"}, {"klinis", "interaksi"}, {"klinis", "kesesuaian_rute"},
		{"skrining", "keaslian"}, {"skrining", "kewajaran"},
	} {
		reviews = append(reviews, map[string]any{
			"group_name": gk[0], "item_key": gk[1], "result": "sesuai", "resolved": true,
		})
	}
	status, out := qeRequest(t, e.qeEnv, http.MethodPost,
		"/api/v1/pharmacy/prescriptions/"+rxID+"/review", map[string]any{"reviews": reviews})
	payMapData(t, status, out, http.StatusOK)
}

// phSeedStock seeds one lot + purchase balance for itemID at the apotek
// location inside a committed runtime tx (RLS inventory tables).
func phSeedStock(t *testing.T, ctx context.Context, e *phEnv, itemID string) {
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
		VALUES ($1,$2,'BATCH-PH', $3, false, '') RETURNING id::text`,
		e.companyID, itemID, time.Now().AddDate(1, 0, 0)).Scan(&lotID); err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.stock_balance (company_id, merchant_id, location_id, item_id, lot_id, source, status, quantity)
		VALUES ($1,$2,$3,$4,$5,'purchase','available',100.000)`,
		e.companyID, e.merchantID, e.apotekID, itemID, lotID); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
}

// phDispenseTo walks ordered → verified → prepared → ready → dispensed
// (trust release policy; item must have stock at the apotek location).
func phDispenseTo(t *testing.T, e *phEnv, rxID string) {
	t.Helper()
	phReviewsAll(t, e, rxID)
	status, out := qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/verify", map[string]any{})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/prepare",
		map[string]any{"blocks": []map[string]any{{"block_no": 1}}})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/double-check", map[string]any{})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/dispense",
		map[string]any{"education_note": "edukasi minum obat"})
	payMapData(t, status, out, http.StatusOK)
}

// ---- @AC-2 guards ----

// TestPharmacyOrder_Guards — the six 400 order guards: not prescribable,
// invalid quantity fraction, iter on narcotics, incomplete prescription,
// prescriber sip required for narcotics, admission required.
func TestPharmacyOrder_Guards(t *testing.T) {
	e := phNewEnv(t, "guards")
	adm := phAdmission(t, e, "guard", e.phySip)

	t.Run("not_prescribable", func(t *testing.T) {
		body := phOrderBody(adm, []map[string]any{phItem(e.nonRx, 1)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		phWantError(t, status, out, http.StatusBadRequest, "item not prescribable")
	})

	t.Run("fraction", func(t *testing.T) {
		body := phOrderBody(adm, []map[string]any{phItem(e.keras, 0.75)}) // 0.75/0.5 bukan kelipatan
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		phWantError(t, status, out, http.StatusBadRequest, "invalid quantity fraction")
	})

	t.Run("iter_narcotic", func(t *testing.T) {
		body := phOrderBody(adm, []map[string]any{phItem(e.narkotika, 1)})
		body["apotek_location_id"] = e.apotekID
		body["iter_requested"] = true
		status, out := phOrder(t, e, body)
		phWantError(t, status, out, http.StatusBadRequest, "iter not allowed for narcotics")
	})

	t.Run("incomplete", func(t *testing.T) {
		// Dokter tanpa SIP → snapshot penulis tidak lengkap.
		adm2 := phAdmission(t, e, "guard-nosip", e.phyNoSip)
		body := phOrderBody(adm2, []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		phWantError(t, status, out, http.StatusBadRequest, "prescription incomplete")
	})

	t.Run("sip_required", func(t *testing.T) {
		// Narkotika + penulis tanpa SIP → 400 prescriber sip required.
		adm3 := phAdmission(t, e, "guard-nark", e.phyNoSip)
		body := phOrderBody(adm3, []map[string]any{phItem(e.narkotika, 1)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		phWantError(t, status, out, http.StatusBadRequest, "prescriber sip required")
	})

	t.Run("admission_required", func(t *testing.T) {
		body := phOrderBody("00000000-0000-0000-0000-0000000000ad", []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		phWantError(t, status, out, http.StatusBadRequest, "admission required")
	})
}

// ---- @AC-2 numbering ----

// TestPharmacyOrder_Numbering — RX-<merchant local day>-0001/0002 on the same
// day; moving a prescription's created_at two days back resets the sequence
// (count is scoped to since = txDayStart in the merchant timezone).
func TestPharmacyOrder_Numbering(t *testing.T) {
	e := phNewEnv(t, "number")
	adm := phAdmission(t, e, "num", e.phySip)

	order := func() map[string]any {
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		return payMapData(t, status, out, http.StatusCreated)
	}
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	y, m, d := time.Now().In(loc).Date()
	prefix := fmt.Sprintf("RX-%04d%02d%02d-", y, m, d)

	first := order()
	if got := first["prescription_no"]; got != prefix+"0001" {
		t.Fatalf("first no = %v, want %s0001", got, prefix)
	}
	second := order()
	if got := second["prescription_no"]; got != prefix+"0002" {
		t.Fatalf("second no = %v, want %s0002", got, prefix)
	}

	// Hari beda: simulasikan dua order ini sebagai order KEMARIN — created_at
	// dan prescription_no digeser ke tanggal kemarin (nomor baris lama tetap
	// ada, tidak bentrok UNIQUE) → hitungan harian (sejak txDayStart zona
	// merchant) reset, order berikutnya kembali 0001.
	yDate := time.Now().In(loc).AddDate(0, 0, -1).Format("20060102")
	for i, rx := range []map[string]any{first, second} {
		id, _ := rx["id"].(string)
		if _, err := e.pool.Exec(context.Background(),
			"UPDATE pharmacy.prescription SET created_at = created_at - interval '1 day', prescription_no = $2 WHERE id = $1",
			id, fmt.Sprintf("RX-%s-%04d", yDate, i+1)); err != nil {
			t.Fatalf("shift rx to yesterday: %v", err)
		}
	}
	third := order()
	if got := third["prescription_no"]; got != prefix+"0001" {
		t.Fatalf("third no = %v, want %s0001 (reset harian)", got, prefix)
	}
}

// ---- @AC-2 worklist ----

// TestPharmacyWorklist_Order — CITO first, then waiting desc; status /
// admission_id / narcotic_archive filters; meta.total; list flag fields.
func TestPharmacyWorklist_Order(t *testing.T) {
	e := phNewEnv(t, "wl")
	admA := phAdmission(t, e, "wl-a", e.phySip)
	admB := phAdmission(t, e, "wl-b", e.phySip)
	admC := phAdmission(t, e, "wl-c", e.phySip)
	admD := phAdmission(t, e, "wl-d", e.phySip)

	order := func(adm string, items []map[string]any, mutate func(map[string]any)) string {
		body := phOrderBody(adm, items)
		body["apotek_location_id"] = e.apotekID
		if mutate != nil {
			mutate(body)
		}
		status, out := phOrder(t, e, body)
		data := payMapData(t, status, out, http.StatusCreated)
		id, _ := data["id"].(string)
		return id
	}
	idA := order(admA, []map[string]any{phItem(e.bebas, 2)}, func(b map[string]any) {
		b["iter_requested"] = true
		b["is_chronic"] = true
		b["is_prb"] = true
	})
	idB := order(admB, []map[string]any{phItem(e.bebas, 2)}, func(b map[string]any) { b["is_cito"] = true })
	idC := order(admC, []map[string]any{phItem(e.narkotika, 1)}, nil) // narkotika + SIP → 201
	idD := order(admD, nil, func(b map[string]any) {
		b["blocks"] = []map[string]any{{
			"block_no": 1, "block_kind": "racikan", "racikan_name": "OBH", "racikan_form": "sirup",
			"items": []map[string]any{phItem(e.bebas, 3)},
		}}
	})

	// Deterministik: A(-5m) → C(-3m) → D(-2m); B CITO (-4m) tetap paling
	// depan. Non-CITO waiting DESC (FIFO — tunggu terlama lebih dulu):
	// A(5m) → C(3m) → D(2m).
	ctx := context.Background()
	for id, back := range map[string]int{idA: 5, idB: 4, idC: 3, idD: 2} {
		if _, err := e.pool.Exec(ctx,
			"UPDATE pharmacy.prescription SET created_at = now() - make_interval(mins => $1::int) WHERE id = $2",
			back, id); err != nil {
			t.Fatalf("shift created_at %s: %v", id, err)
		}
	}

	list := func(query string) ([]map[string]any, int) {
		t.Helper()
		status, out := qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/prescriptions"+query, nil)
		if status != http.StatusOK {
			t.Fatalf("list status = %d: %v", status, out)
		}
		rows := payDataSlice(t, out)
		meta, _ := out["meta"].(map[string]any)
		total, _ := meta["total"].(float64)
		return rows, int(total)
	}

	rows, total := list("")
	if total != 4 {
		t.Fatalf("meta.total = %d, want 4", total)
	}
	wantOrder := []string{idB, idA, idC, idD}
	for i, want := range wantOrder {
		if len(rows) <= i {
			t.Fatalf("row %d missing: %v", i, rows)
		}
		if got, _ := rows[i]["id"].(string); got != want {
			t.Fatalf("row %d = %s, want %s", i, got, want)
		}
	}
	// Flag list wajib hadir di baris (iter_requested/is_chronic/is_prb/
	// has_compounded/escalation_due).
	rowA := rows[1]
	for _, key := range []string{"iter_requested", "is_chronic", "is_prb", "has_compounded", "escalation_due"} {
		if _, ok := rowA[key]; !ok {
			t.Fatalf("list row missing flag %q: %v", key, rowA)
		}
	}
	if v, _ := rowA["iter_requested"].(bool); !v {
		t.Fatalf("iter_requested = %v, want true", rowA["iter_requested"])
	}
	if v, _ := rows[3]["has_compounded"].(bool); !v {
		t.Fatalf("has_compounded racikan = %v, want true", rows[3]["has_compounded"])
	}

	// Filter status: batalkan D → hanya muncul di status=cancelled.
	status, out := qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+idD+"/cancel",
		map[string]any{"reason": "tes batal", "cancel_actor": "patient"})
	payMapData(t, status, out, http.StatusOK)

	rows, _ = list("?status=cancelled")
	if len(rows) != 1 {
		t.Fatalf("status=cancelled rows = %d, want 1", len(rows))
	}
	if got, _ := rows[0]["id"].(string); got != idD {
		t.Fatalf("cancelled row = %s, want %s", got, idD)
	}

	rows, _ = list("?narcotic_archive=true")
	if len(rows) != 1 {
		t.Fatalf("narcotic_archive rows = %d, want 1", len(rows))
	}
	if got, _ := rows[0]["id"].(string); got != idC {
		t.Fatalf("narcotic row = %s, want %s", got, idC)
	}

	rows, total = list("?admission_id=" + admA)
	if len(rows) != 1 || total != 1 {
		t.Fatalf("admission_id filter rows=%d total=%d, want 1/1", len(rows), total)
	}
	if got, _ := rows[0]["id"].(string); got != idA {
		t.Fatalf("admission row = %s, want %s", got, idA)
	}
}

// ---- @AC-2 resep luar ----

// TestPharmacyExternal_Required — scan/identity/origin/umur literals, default
// narcotic rejection, and the successful external_in order.
func TestPharmacyExternal_Required(t *testing.T) {
	e := phNewEnv(t, "ext")
	adm := phAdmission(t, e, "ext", "")

	var mediaID string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO core.media (company_id, merchant_id, storage_provider, storage_key, original_filename, mime_type, size_bytes, checksum_sha256, status, uploaded_by)
		VALUES ($1,$2,'s3_cdn','merchant/rx-scan-ext','resep-luar.pdf','application/pdf',2048,'ph-ext-scan','ready',$3)
		RETURNING id::text`,
		e.companyID, e.merchantID, e.userID).Scan(&mediaID); err != nil {
		t.Fatalf("seed media: %v", err)
	}

	loc, _ := time.LoadLocation("Asia/Jakarta")
	today := time.Now().In(loc).Format("2006-01-02")
	yesterday := time.Now().In(loc).AddDate(0, 0, -1).Format("2006-01-02")

	post := func(body map[string]any) (int, map[string]any) {
		return qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/external", body)
	}
	base := func() map[string]any {
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		body["external_scan_media_id"] = mediaID
		body["prescriber"] = map[string]any{"name": "Dr. Luar", "sip": "SIP-LUAR", "address": "Jl. Luar 2", "phone": "081300000001"}
		body["origin"] = map[string]any{"kind": "klinik", "name": "Klinik Sebelah", "address": "Jl. Sebelah 3", "license_no": "LIC-1"}
		body["external_rx_date"] = today
		return body
	}

	status, out := post(func() map[string]any { b := base(); delete(b, "external_scan_media_id"); return b }())
	phWantError(t, status, out, http.StatusBadRequest, "external scan required")

	status, out = post(func() map[string]any { b := base(); delete(b, "prescriber"); return b }())
	phWantError(t, status, out, http.StatusBadRequest, "external identity required")

	status, out = post(func() map[string]any { b := base(); delete(b, "origin"); return b }())
	phWantError(t, status, out, http.StatusBadRequest, "external origin required")

	status, out = post(func() map[string]any { b := base(); b["external_rx_date"] = yesterday; return b }())
	phWantError(t, status, out, http.StatusBadRequest, "external rx too old")

	// Narkotika: allow_external_narcotic default false → ditolak.
	status, out = post(func() map[string]any {
		b := base()
		b["blocks"] = []map[string]any{{"block_no": 1, "block_kind": "non_racikan", "items": []map[string]any{phItem(e.narkotika, 1)}}}
		return b
	}())
	phWantError(t, status, out, http.StatusBadRequest, "external narcotics not allowed")

	// Sukses → kind external_in.
	status, out = post(base())
	data := payMapData(t, status, out, http.StatusCreated)
	if got, _ := data["kind"].(string); got != "external_in" {
		t.Fatalf("kind = %v, want external_in", data["kind"])
	}
	if got, _ := data["status"].(string); got != "ordered" {
		t.Fatalf("status = %v, want ordered", data["status"])
	}
}

// ---- @AC-2 iterate ----

// TestPharmacyIterate_Link — dispensed + iter_requested resep diiterasi →
// resep baru tertaut (copied_from_id + iter_no 1); kuota habis → iter not
// available.
func TestPharmacyIterate_Link(t *testing.T) {
	e := phNewEnv(t, "iter")
	adm := phAdmission(t, e, "iter", e.phySip)
	phSeedStock(t, context.Background(), e, e.bebas)

	body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 3)})
	body["apotek_location_id"] = e.apotekID
	body["iter_requested"] = true
	quota := 1
	body["iter_quota"] = quota
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)

	phDispenseTo(t, e, rxID)

	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/iterate",
		map[string]any{"admission_id": adm})
	iter := payMapData(t, status, out, http.StatusCreated)
	if got, _ := iter["copied_from_id"].(string); got != rxID {
		t.Fatalf("copied_from_id = %v, want %s", iter["copied_from_id"], rxID)
	}
	if got, _ := iter["iter_no"].(float64); got != 1 {
		t.Fatalf("iter_no = %v, want 1", iter["iter_no"])
	}
	if got, _ := iter["status"].(string); got != "ordered" {
		t.Fatalf("iter status = %v, want ordered", iter["status"])
	}
	if got, _ := iter["iter_requested"].(bool); !got {
		t.Fatalf("iter_requested = %v, want true", iter["iter_requested"])
	}

	// Kuota habis: guard `iterNo >= quota` membaca iter_no milik resep SUMBER
	// (pharmacy_prescription.go:1216-1224), jadi iterasi berikutnya dilakukan
	// terhadap resep HASIL (iter_no=1, quota=1) — dispense dulu, lalu iterate.
	newID, _ := iter["id"].(string)
	phDispenseTo(t, e, newID)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+newID+"/iterate",
		map[string]any{"admission_id": adm})
	phWantError(t, status, out, http.StatusBadRequest, "iter not available")
}

// ---- @AC-27 external-out policy ----

// TestPharmacyOrder_ExternalPolicy — is_external dengan handover_mode
// 'internal' → 400; 'both' → 201 kind external_out tanpa charge; verify
// external_out → 400; /copy → status 'external' + event copy_issued.
func TestPharmacyOrder_ExternalPolicy(t *testing.T) {
	e := phNewEnv(t, "pol")
	adm := phAdmission(t, e, "pol", e.phySip)

	// SIPA apoteker penerbit utk /copy.
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO core.staff_credential (company_id, merchant_id, user_id, credential_kind, license_number, valid_until, created_by)
		VALUES ($1,$2,$3,'sipa','SIPA-POL-1', CURRENT_DATE + 30, $3)`,
		e.companyID, e.merchantID, e.userID); err != nil {
		t.Fatalf("seed sipa: %v", err)
	}

	putSetting := func(handover string, rv float64) {
		t.Helper()
		status, out := qeRequest(t, e.qeEnv, http.MethodPut, "/api/v1/pharmacy/settings",
			map[string]any{"handover_mode": handover, "row_version": int(rv)})
		payMapData(t, status, out, http.StatusOK)
	}
	getSettingRV := func() float64 {
		t.Helper()
		status, out := qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/settings", nil)
		s := payMapData(t, status, out, http.StatusOK)
		rv, _ := s["row_version"].(float64)
		return rv
	}

	body := func() map[string]any {
		b := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
		b["apotek_location_id"] = e.apotekID
		b["is_external"] = true
		return b
	}

	// handover_mode 'internal' → 400.
	putSetting("internal", getSettingRV())
	status, out := phOrder(t, e, body())
	phWantError(t, status, out, http.StatusBadRequest, "external out not allowed")

	// handover_mode 'both' → 201 kind external_out.
	putSetting("both", getSettingRV())
	status, out = phOrder(t, e, body())
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)
	if got, _ := rx["kind"].(string); got != "external_out" {
		t.Fatalf("kind = %v, want external_out", rx["kind"])
	}

	// TANPA charge: tidak ada operasional charge dengan source_ref = id resep.
	var charges int
	if err := e.pool.QueryRow(context.Background(),
		"SELECT COUNT(*) FROM operations.charge WHERE source_ref = $1::uuid", rxID).Scan(&charges); err != nil {
		t.Fatalf("count charges: %v", err)
	}
	if charges != 0 {
		t.Fatalf("external_out charges = %d, want 0", charges)
	}

	// verify external_out → 400.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/verify", map[string]any{})
	phWantError(t, status, out, http.StatusBadRequest, "external out not allowed")

	// /copy → status 'external' + event copy_issued.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/copy",
		map[string]any{"items": []map[string]any{{"item_id": e.bebas, "det": true}}})
	payMapData(t, status, out, http.StatusOK)

	status, out = qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/prescriptions/"+rxID, nil)
	detail := payMapData(t, status, out, http.StatusOK)
	header, _ := detail["prescription"].(map[string]any)
	if got, _ := header["status"].(string); got != "external" {
		t.Fatalf("copy status = %v, want external", header["status"])
	}
	events, _ := detail["events"].([]any)
	found := false
	for _, ev := range events {
		if m, ok := ev.(map[string]any); ok && m["kind"] == "copy_issued" {
			found = true
		}
	}
	if !found {
		t.Fatalf("copy_issued event tidak ditemukan: %v", events)
	}
}

// ---- @AC-45 template ownership ----

// TestPharmacyTemplate_Ownership — template pribadi: list hanya pemilik,
// delete oleh user lain → 404, delete pemilik → hilang dari list, item
// non-prescribable → 400.
func TestPharmacyTemplate_Ownership(t *testing.T) {
	e := phNewEnv(t, "tpl")
	other := payNewEnv(t, "ph.tplother") // user lain (merchant berbeda)

	tplBody := func(itemID string) map[string]any {
		return map[string]any{
			"name": "Template " + itemID[:8], "note": "rutin",
			"blocks": []map[string]any{{
				"block_no": 1, "block_kind": "non_racikan",
				"items": []map[string]any{phItem(itemID, 2)},
			}},
		}
	}
	list := func(env *qeEnv) []map[string]any {
		t.Helper()
		status, out := qeRequest(t, env, http.MethodGet, "/api/v1/pharmacy/templates", nil)
		if status != http.StatusOK {
			t.Fatalf("list status = %d: %v", status, out)
		}
		return payDataSlice(t, out)
	}

	// Item non-prescribable → 400.
	status, out := qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/templates", tplBody(e.nonRx))
	phWantError(t, status, out, http.StatusBadRequest, "item not prescribable")

	// Pemilik buat → list pemilik 1, list user lain kosong.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/templates", tplBody(e.bebas))
	created := payMapData(t, status, out, http.StatusCreated)
	tplID, _ := created["id"].(string)

	ownerRows := list(e.qeEnv)
	if len(ownerRows) != 1 {
		t.Fatalf("owner list = %d rows, want 1", len(ownerRows))
	}
	if rows := list(other); len(rows) != 0 {
		t.Fatalf("other user list = %d rows, want 0", len(rows))
	}

	// Delete oleh bukan pemilik → 404 template not found.
	status, out = qeRequest(t, other, http.MethodDelete, "/api/v1/pharmacy/templates/"+tplID, nil)
	phWantError(t, status, out, http.StatusNotFound, "template not found")

	// Delete pemilik → hilang dari list.
	status, out = qeRequest(t, e.qeEnv, http.MethodDelete, "/api/v1/pharmacy/templates/"+tplID, nil)
	payMapData(t, status, out, http.StatusOK)
	if rows := list(e.qeEnv); len(rows) != 0 {
		t.Fatalf("owner list after delete = %d rows, want 0", len(rows))
	}
}
