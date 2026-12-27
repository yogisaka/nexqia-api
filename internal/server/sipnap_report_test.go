//go:build integration

package server_test

// TestSipnap* — Laporan SIPNAP (spec 2026-12-27-sipnap-bulanan): migrasi, agregat ringkasan, laporan khusus, pelaporan.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// @AC-6 — migrasi 000143: skema reporting, izin reporting.sipnap.view, tabel pelaporan, RLS, grant runtime.
func TestSipnapMigration_SchemaPermissionTable(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)

	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.schemata WHERE schema_name = 'reporting'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("skema reporting: err=%v count=%d", err, n)
	}

	var id string
	if err := pool.QueryRow(ctx, "SELECT id::text FROM core.permission WHERE code = 'reporting.sipnap.view'").Scan(&id); err != nil || id != "00000000-0000-0000-0004-000000000078" {
		t.Fatalf("izin reporting.sipnap.view: err=%v id=%s", err, id)
	}

	if err := pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'reporting' AND table_name = 'sipnap_submission'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("tabel reporting.sipnap_submission: err=%v count=%d", err, n)
	}

	if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_policies WHERE schemaname = 'reporting' AND policyname = 'sipnap_submission_isolation'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("policy sipnap_submission_isolation: err=%v count=%d", err, n)
	}

	if err := pool.QueryRow(ctx, "SELECT count(*) FROM core.template_role_permission tr JOIN core.permission p ON p.id = tr.permission_id WHERE p.code = 'reporting.sipnap.view'").Scan(&n); err != nil || n < 1 {
		t.Fatalf("template_role_permission reporting.sipnap.view: err=%v count=%d", err, n)
	}

	var ok bool
	if err := pool.QueryRow(ctx, "SELECT has_schema_privilege('app_runtime', 'reporting', 'USAGE')").Scan(&ok); err != nil || !ok {
		t.Fatalf("has_schema_privilege app_runtime reporting USAGE: err=%v ok=%v", err, ok)
	}
}

// ---- fixtures ----

// sipnapKfaSeq unik-kan kode KFA antar item uji (chk_item_kfa).
var sipnapKfaSeq atomic.Int64

// sipnapItem membuat item formularium golongan khusus (salin langkah item
// narkotika phNewEnv via phSeedItem: item + service_item + merchant_item) dan
// mengembalikan item_id.
func sipnapItem(t *testing.T, e *phEnv, code, name, drugClass string) string {
	t.Helper()
	ctx := context.Background()
	unit := phUnitID(t, ctx, e.pool, "tablet")
	// chk_item_kfa: item drug wajib kode KFA valid — unik-kan antar item.
	kfa := fmt.Sprintf("931%06d", sipnapKfaSeq.Add(1))
	return phSeedItem(t, ctx, e, code, name, "drug", drugClass, "0.5", kfa, unit, true)
}

// sipnapMove menyisipkan SATU inventory.stock_move langsung lewat transaksi
// runtime (pola phSeedLot) — laporan hanya membaca, move disisipkan langsung
// agar angka deterministik.
func sipnapMove(t *testing.T, e *phEnv, itemID, lotID, moveType, refType string, refID *string, qty, moveDate string) {
	t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin move tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{"SET LOCAL ROLE app_runtime",
		fmt.Sprintf("SELECT set_config('app.current_company_id', '%s', true)", e.companyID),
		fmt.Sprintf("SELECT set_config('app.current_merchant_id', '%s', true)", e.merchantID)} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("move GUC: %v", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.stock_move (company_id, merchant_id, move_date, move_type, location_id, item_id, lot_id, source, status, quantity, ref_type, ref_id, created_by)
		VALUES ($1,$2,$3::date,$4,$5::uuid,$6::uuid,$7::uuid,'purchase','available',$8::numeric,$9::text,$10::uuid,$11::uuid)`,
		e.companyID, e.merchantID, moveDate, moveType, e.apotekID, itemID, lotID, qty, refType, refID, e.userID); err != nil {
		t.Fatalf("insert stock_move %s %s %s: %v", itemID, moveType, moveDate, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit move: %v", err)
	}
}

// sipnapDestruction inserts one posted inventory.destruction per DDL
// 000081:52-75 (chk_destruction_posted: posted → posted_at NOT NULL) and
// returns its id.
func sipnapDestruction(t *testing.T, e *phEnv, destructionNo string, occurred time.Time) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO inventory.destruction (company_id, merchant_id, destruction_no, occurred_on, location_id, method, witnesses, status, posted_at, posted_by, created_by)
		VALUES ($1,$2,$3,$4::date,$5::uuid,'dimusnahkan','[{"name":"Saksi A"},{"name":"Saksi B"}]'::jsonb,'posted',$6,$7,$7) RETURNING id::text`,
		e.companyID, e.merchantID, destructionNo, occurred.Format("2006-01-02"), e.apotekID, occurred, e.userID).Scan(&id); err != nil {
		t.Fatalf("seed destruction %s: %v", destructionNo, err)
	}
	return id
}

// sipnapGrant grants reporting.sipnap.view to the owner user's default role
// for the merchant (pola cashier_report_test.go:780).
func sipnapGrant(t *testing.T, e *phEnv) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		"INSERT INTO core.role_permission (role_id, permission_id) SELECT core.default_user_role($1::uuid,$2::uuid), id FROM core.permission WHERE code='reporting.sipnap.view' ON CONFLICT DO NOTHING",
		e.userID, e.merchantID); err != nil {
		t.Fatalf("grant sipnap: %v", err)
	}
}

// sipnapGet performs an authenticated GET /reports/sipnap/summary for the env
// owner (header X-Merchant-ID/X-Company-ID ditambahkan qeRequest).
func sipnapGet(t *testing.T, e *phEnv, query string) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/reports/sipnap/summary?"+query, nil)
}

// sipnapReq performs an authenticated request to an arbitrary SIPNAP path:
// map[string]any → json.Marshal + header Content-Type application/json;
// string → dikirim MENTAH sebagai body (kasus invalid body); nil → tanpa body.
func sipnapReq(t *testing.T, e *phEnv, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rdr = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("X-Company-ID", e.companyID)
	req.Header.Set("X-Merchant-ID", e.merchantID)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// sipnapFlattenRows menggabungkan rows dari semua groups (urutan asli).
func sipnapFlattenRows(t *testing.T, data map[string]any) []map[string]any {
	t.Helper()
	groups, _ := data["groups"].([]any)
	var out []map[string]any
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		rows, _ := gm["rows"].([]any)
		for _, r := range rows {
			rm, _ := r.(map[string]any)
			out = append(out, rm)
		}
	}
	return out
}

// TestSipnapReport_Summary — @AC-1 @AC-2 @AC-3 @AC-6 @AC-10: agregat
// ringkasan per sediaan (saldo identitas, klasifikasi grup, nihil, BAP
// pemusnahan, izin + audit, isolasi merchant).
func TestSipnapReport_Summary(t *testing.T) {
	jak, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	now := time.Now().In(jak)
	firstOf := func(ts time.Time) time.Time { return time.Date(ts.Year(), ts.Month(), 1, 0, 0, 0, 0, jak) }
	pm := firstOf(now).AddDate(0, -1, 0) // bulan lalu (periode uji)
	year, month := pm.Year(), int(pm.Month())
	D := func(n int) string { return fmt.Sprintf("%04d-%02d-%02d", year, month, n) }
	PREV := func(n int) string {
		pm2 := pm.AddDate(0, -1, 0)
		return fmt.Sprintf("%04d-%02d-%02d", pm2.Year(), int(pm2.Month()), n)
	}
	lastDay := firstOf(pm).AddDate(0, 1, -1).Day()
	dueDate := fmt.Sprintf("%04d-%02d-10", firstOf(pm).AddDate(0, 1, 0).Year(), int(firstOf(pm).AddDate(0, 1, 0).Month()))

	e := phNewEnv(t, "sipnap.summary")
	// phNewEnv menerima satu item narkotika bawaan ("Morfin "+label) yang akan
	// ikut ke query ringkasan — geser golongannya agar tepat 7 item kontrak.
	if _, err := e.pool.Exec(context.Background(),
		"UPDATE inventory.item SET drug_class = 'keras' WHERE id = $1", e.narkotika); err != nil {
		t.Fatalf("geser drug_class item bawaan phNewEnv: %v", err)
	}

	// @AC-6: tanpa izin reporting.sipnap.view → 403. Role Owner sistem
	// membawa semua izin, jadi pola goods_receipt_test.go:626: revoke dulu.
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM core.role_permission rp
		USING core.role r, core.permission p
		WHERE rp.role_id = r.id AND rp.permission_id = p.id
		  AND r.name = 'Owner' AND r.is_system AND p.code = 'reporting.sipnap.view'`); err != nil {
		t.Fatalf("revoke permission: %v", err)
	}
	status, out := sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d", year, month))
	if status != http.StatusForbidden {
		t.Fatalf("403 tanpa izin = %d %v", status, out)
	}

	sipnapGrant(t, e)

	// Langkah 1: 7 item + lot.
	morfin := sipnapItem(t, e, "SIP-MORFIN", "Morfin sulfat injeksi [10 mg/ml]", "narkotika")
	petidin := sipnapItem(t, e, "SIP-PETIDIN", "Petidin injeksi [50 mg/ml]", "narkotika")
	codein := sipnapItem(t, e, "SIP-CODEIN", "Kodein tablet", "narkotika")
	alprazolam := sipnapItem(t, e, "SIP-ALPRAZ", "Alprazolam 0,5 mg tablet", "psikotropika")
	midazolam := sipnapItem(t, e, "SIP-MIDAZ", "Midazolam injeksi [5 mg/ml]", "psikotropika")
	kalium := sipnapItem(t, e, "SIP-KALIUM", "Kalium permanganat", "prekursor")
	aseton := sipnapItem(t, e, "SIP-ASETON", "Aseton (teknis)", "prekursor")
	lotMorfin := phSeedLot(t, context.Background(), e, morfin, time.Now().AddDate(1, 0, 0), "1000")
	lotPetidin := phSeedLot(t, context.Background(), e, petidin, time.Now().AddDate(1, 0, 0), "1000")
	_ = phSeedLot(t, context.Background(), e, codein, time.Now().AddDate(1, 0, 0), "1000") // codein tanpa move sama sekali
	lotAlpraz := phSeedLot(t, context.Background(), e, alprazolam, time.Now().AddDate(1, 0, 0), "1000")
	lotMidaz := phSeedLot(t, context.Background(), e, midazolam, time.Now().AddDate(1, 0, 0), "1000")
	lotKalium := phSeedLot(t, context.Background(), e, kalium, time.Now().AddDate(1, 0, 0), "1000")
	lotAseton := phSeedLot(t, context.Background(), e, aseton, time.Now().AddDate(1, 0, 0), "1000")

	// Langkah 2: move (tipe; ref_type; qty; tanggal).
	sipnapMove(t, e, morfin, lotMorfin, "receipt", "", nil, "20", PREV(10))
	sipnapMove(t, e, morfin, lotMorfin, "receipt", "", nil, "50", D(2))
	sipnapMove(t, e, morfin, lotMorfin, "issue", "dispense", nil, "-3", D(14))

	destID := sipnapDestruction(t, e, "BAP-202612-01", time.Date(year, time.Month(month), 26, 10, 0, 0, 0, jak))
	sipnapMove(t, e, petidin, lotPetidin, "receipt", "", nil, "10", PREV(5))
	sipnapMove(t, e, petidin, lotPetidin, "receipt", "", nil, "20", D(3))
	sipnapMove(t, e, petidin, lotPetidin, "issue", "dispense", nil, "-1", D(18))
	sipnapMove(t, e, petidin, lotPetidin, "destruction", "destruction", &destID, "-2", D(26))

	sipnapMove(t, e, alprazolam, lotAlpraz, "receipt", "", nil, "60", PREV(1))
	sipnapMove(t, e, alprazolam, lotAlpraz, "receipt", "", nil, "100", D(5))
	sipnapMove(t, e, alprazolam, lotAlpraz, "issue", "dispense", nil, "-120", D(9))
	sipnapMove(t, e, alprazolam, lotAlpraz, "count", "", nil, "-2", D(18))

	sipnapMove(t, e, midazolam, lotMidaz, "receipt", "", nil, "15", PREV(1))
	sipnapMove(t, e, midazolam, lotMidaz, "issue", "dispense", nil, "-9", D(11))
	sipnapMove(t, e, midazolam, lotMidaz, "supplier_return", "", nil, "-3", D(22))

	sipnapMove(t, e, kalium, lotKalium, "receipt", "", nil, "5", PREV(1))
	sipnapMove(t, e, kalium, lotKalium, "receipt", "", nil, "10", D(6))
	sipnapMove(t, e, kalium, lotKalium, "issue", "usage", nil, "-6", D(12))

	sipnapMove(t, e, aseton, lotAseton, "receipt", "", nil, "4", PREV(1))
	sipnapMove(t, e, aseton, lotAseton, "transfer_in", "", nil, "3", D(4))
	sipnapMove(t, e, aseton, lotAseton, "transfer_out", "", nil, "-5", D(20))

	// Langkah 3 (harapan) + langkah 4: GET periode uji.
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d", year, month))
	if status != http.StatusOK {
		t.Fatalf("200 summary = %d %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	period, _ := data["period"].(map[string]any)
	if period["status"] != "periodik" {
		t.Fatalf("period.status = %v, want periodik", period["status"])
	}
	if period["due_date"] != dueDate {
		t.Fatalf("period.due_date = %v, want %s", period["due_date"], dueDate)
	}
	if period["start_date"] != D(1) {
		t.Fatalf("period.start_date = %v, want %s", period["start_date"], D(1))
	}
	if period["end_date"] != D(lastDay) {
		t.Fatalf("period.end_date = %v, want %s", period["end_date"], D(lastDay))
	}
	stats, _ := data["stats"].(map[string]any)
	if stats["moving_items"] != float64(6) || stats["total_items"] != float64(7) {
		t.Fatalf("stats = %v, want moving 6 total 7", stats)
	}
	if data["total"] != float64(7) {
		t.Fatalf("total = %v, want 7", data["total"])
	}

	// AC-10: grup berurutan tepat narkotika, psikotropika, prekursor; grup
	// prekursor berisi PERSIS kalium + aseton.
	groups, _ := data["groups"].([]any)
	var classSeq []string
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		classSeq = append(classSeq, gm["drug_class"].(string))
	}
	wantSeq := []string{"narkotika", "psikotropika", "prekursor"}
	if len(classSeq) != len(wantSeq) {
		t.Fatalf("groups = %v, want %v", classSeq, wantSeq)
	}
	for i := range wantSeq {
		if classSeq[i] != wantSeq[i] {
			t.Fatalf("groups[%d] = %s, want %s", i, classSeq[i], wantSeq[i])
		}
	}
	preRows, _ := groups[len(groups)-1].(map[string]any)["rows"].([]any)
	preNames := map[string]bool{}
	for _, r := range preRows {
		rm, _ := r.(map[string]any)
		preNames[rm["name"].(string)] = true
	}
	// AC-10: PERSIS kalium + aseton (urutan dalam grup tidak dikontrak).
	if len(preNames) != 2 || !preNames["Kalium permanganat"] || !preNames["Aseton (teknis)"] {
		t.Fatalf("prekursor rows = %v, want kalium + aseton saja", preNames)
	}

	// Tabel harapan per item (opening,in_pbf,in_facility,out_rx,out_facility,supplier_return,destroyed,adjustment,closing).
	qtyKeys := []string{"opening", "in_pbf", "in_facility", "out_rx", "out_facility", "supplier_return", "destroyed", "adjustment", "closing"}
	exp := map[string][]string{
		"Morfin sulfat injeksi [10 mg/ml]": {"20", "50", "0", "3", "0", "0", "0", "0", "67"},
		"Petidin injeksi [50 mg/ml]":       {"10", "20", "0", "1", "0", "0", "2", "0", "27"},
		"Kodein tablet":                    {"0", "0", "0", "0", "0", "0", "0", "0", "0"},
		"Alprazolam 0,5 mg tablet":         {"60", "100", "0", "120", "0", "0", "0", "-2", "38"},
		"Midazolam injeksi [5 mg/ml]":      {"15", "0", "0", "9", "0", "3", "0", "0", "3"},
		"Kalium permanganat":               {"5", "10", "0", "0", "6", "0", "0", "0", "9"},
		"Aseton (teknis)":                  {"4", "0", "3", "0", "5", "0", "0", "0", "2"},
	}
	expMoved := map[string]bool{
		"Morfin sulfat injeksi [10 mg/ml]": true, "Petidin injeksi [50 mg/ml]": true,
		"Kodein tablet": false, "Alprazolam 0,5 mg tablet": true,
		"Midazolam injeksi [5 mg/ml]": true, "Kalium permanganat": true, "Aseton (teknis)": true,
	}
	rows := sipnapFlattenRows(t, data)
	if len(rows) != 7 {
		t.Fatalf("rows = %d, want 7", len(rows))
	}
	seen := map[string]bool{}
	for _, r := range rows {
		name, _ := r["name"].(string)
		want, ok := exp[name]
		if !ok {
			t.Fatalf("baris tak diharapkan: %s", name)
		}
		seen[name] = true
		for i, k := range qtyKeys {
			if r[k] != want[i] {
				t.Fatalf("%s.%s = %v, want %s", name, k, r[k], want[i])
			}
		}
		if r["moved"] != expMoved[name] {
			t.Fatalf("%s.moved = %v, want %v", name, r["moved"], expMoved[name])
		}
		// Identitas saldo: closing = opening + in_pbf + in_facility − out_rx −
		// out_facility − supplier_return − destroyed + adjustment.
		val := func(k string) *big.Rat {
			rt, ok := new(big.Rat).SetString(r[k].(string))
			if !ok {
				t.Fatalf("%s.%s bukan desimal: %v", name, k, r[k])
			}
			return rt
		}
		sum := new(big.Rat)
		for _, k := range []string{"opening", "in_pbf", "in_facility"} {
			sum.Add(sum, val(k))
		}
		for _, k := range []string{"out_rx", "out_facility", "supplier_return", "destroyed"} {
			sum.Sub(sum, val(k))
		}
		sum.Add(sum, val("adjustment"))
		if sum.Cmp(val("closing")) != 0 {
			t.Fatalf("%s identitas saldo: %v != closing %v", name, sum, r["closing"])
		}
		// unit = STRING tidak kosong (bukan objek pgtype).
		unit, ok := r["unit"].(string)
		if !ok || unit == "" {
			t.Fatalf("%s.unit = %#v, want string tidak kosong", name, r["unit"])
		}
		dests, _ := r["destructions"].([]any)
		if name == "Petidin injeksi [50 mg/ml]" {
			// @AC-3: pemusnahan dengan No BAP + tgl BAP + jumlah.
			if len(dests) != 1 {
				t.Fatalf("petidin.destructions = %v, want 1 entri", dests)
			}
			dm, _ := dests[0].(map[string]any)
			if dm["destruction_no"] != "BAP-202612-01" || dm["occurred_on"] != D(26) || dm["qty"] != "2" {
				t.Fatalf("petidin.destructions[0] = %v", dm)
			}
		} else if len(dests) != 0 {
			t.Fatalf("%s.destructions = %v, want kosong", name, dests)
		}
	}
	for name := range exp {
		if !seen[name] {
			t.Fatalf("baris hilang: %s", name)
		}
	}

	totals, _ := data["totals"].(map[string]any)
	wantTotals := map[string]string{"opening": "114", "in_pbf": "180", "in_facility": "3", "out_rx": "133", "out_facility": "11", "supplier_return": "3", "destroyed": "2", "adjustment": "-2", "closing": "146"}
	for k, v := range wantTotals {
		if totals[k] != v {
			t.Fatalf("totals.%s = %v, want %s", k, totals[k], v)
		}
	}
	if data["submission"] != nil {
		t.Fatalf("submission = %v, want nil", data["submission"])
	}
	facility, _ := data["facility"].(map[string]any)
	fname, _ := facility["name"].(string)
	if fname == "" {
		t.Fatalf("facility.name kosong: %v", facility)
	}

	// Langkah 4b @AC-1: stok awal bulan berjalan = saldo akhir bulan lalu.
	nowY, nowM := now.Year(), int(now.Month())
	thisMonth := fmt.Sprintf("%04d-%02d-01", nowY, nowM)
	sipnapMove(t, e, morfin, lotMorfin, "receipt", "", nil, "7", thisMonth)
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d", nowY, nowM))
	if status != http.StatusOK {
		t.Fatalf("200 bulan M = %d %v", status, out)
	}
	dataM, _ := out["data"].(map[string]any)
	periodM, _ := dataM["period"].(map[string]any)
	if periodM["status"] != "periodik" {
		t.Fatalf("period M status = %v, want periodik", periodM["status"])
	}
	for _, r := range sipnapFlattenRows(t, dataM) {
		name := r["name"].(string)
		switch name {
		case "Morfin sulfat injeksi [10 mg/ml]":
			if r["opening"] != "67" {
				t.Fatalf("morfin M opening = %v, want 67", r["opening"])
			}
		case "Petidin injeksi [50 mg/ml]":
			if r["opening"] != "27" {
				t.Fatalf("petidin M opening = %v, want 27", r["opening"])
			}
		case "Midazolam injeksi [5 mg/ml]":
			if r["opening"] != "3" {
				t.Fatalf("midazolam M opening = %v, want 3", r["opening"])
			}
		case "Alprazolam 0,5 mg tablet":
			if r["opening"] != "38" {
				t.Fatalf("alprazolam M opening = %v, want 38", r["opening"])
			}
		}
	}
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d", year, month))
	if status != http.StatusOK {
		t.Fatalf("200 periode uji ulang = %d %v", status, out)
	}
	for _, r := range sipnapFlattenRows(t, out["data"].(map[string]any)) {
		if r["name"] == "Morfin sulfat injeksi [10 mg/ml]" && r["in_pbf"] != "50" {
			t.Fatalf("morfin M-1 in_pbf = %v, want tetap 50 (move bulan M tidak bocor)", r["in_pbf"])
		}
	}

	// Langkah 4c @AC-2: periode nihil (M−3).
	pm3 := pm.AddDate(0, -2, 0)
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d", pm3.Year(), int(pm3.Month())))
	if status != http.StatusOK {
		t.Fatalf("200 nihil = %d %v", status, out)
	}
	dataN, _ := out["data"].(map[string]any)
	periodN, _ := dataN["period"].(map[string]any)
	if periodN["status"] != "nihil" {
		t.Fatalf("period nihil status = %v, want nihil", periodN["status"])
	}
	statsN, _ := dataN["stats"].(map[string]any)
	if statsN["moving_items"] != float64(0) {
		t.Fatalf("nihil moving_items = %v, want 0", statsN["moving_items"])
	}
	for _, r := range sipnapFlattenRows(t, dataN) {
		if r["moved"] != false || r["opening"] != "0" || r["closing"] != "0" {
			t.Fatalf("nihil baris %v = %v", r["name"], r)
		}
	}

	// Langkah 4d: paginasi.
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d&limit=2&offset=0", year, month))
	if status != http.StatusOK {
		t.Fatalf("200 limit=2 = %d %v", status, out)
	}
	if rows := sipnapFlattenRows(t, out["data"].(map[string]any)); len(rows) != 2 {
		t.Fatalf("limit=2 rows = %d, want 2", len(rows))
	}
	if out["data"].(map[string]any)["total"] != float64(7) {
		t.Fatalf("limit=2 total = %v, want 7", out["data"].(map[string]any)["total"])
	}
	if t2 := out["data"].(map[string]any)["totals"].(map[string]any); t2["closing"] != "146" {
		t.Fatalf("limit=2 totals.closing = %v, want tetap 146", t2["closing"])
	}
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d&limit=101", year, month))
	if status != http.StatusOK {
		t.Fatalf("200 limit=101 = %d %v", status, out)
	}

	// Langkah 4e: validasi periode.
	status, out = sipnapGet(t, e, "year=abc&month=5")
	if status != http.StatusBadRequest || out["error"] != "invalid period" {
		t.Fatalf("400 year=abc = %d %v", status, out)
	}
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=13", nowY))
	if status != http.StatusBadRequest || out["error"] != "invalid period" {
		t.Fatalf("400 month=13 = %d %v", status, out)
	}

	// Langkah 4f @AC-6: audit — panggilan 200 menulis access log.
	var logN int
	if err := e.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM core.access_log WHERE resource = 'reporting_sipnap' AND action = 'view'").Scan(&logN); err != nil {
		t.Fatalf("count access_log: %v", err)
	}
	if logN < 1 {
		t.Fatalf("access_log reporting_sipnap/view = %d, want >= 1", logN)
	}

	// Isolasi merchant kedua: env baru (company/merchant lain) melihat nol —
	// createTenantMerchant butuh refresh cookie yang tidak diekspos phEnv.
	e2 := phNewEnv(t, "sipnap.summary.m2") // label tanpa '-' (username lowercase+digit+titik)
	if _, err := e2.pool.Exec(context.Background(),
		"UPDATE inventory.item SET drug_class = 'keras' WHERE id = $1", e2.narkotika); err != nil {
		t.Fatalf("geser drug_class item bawaan merchant2: %v", err)
	}
	sipnapGrant(t, e2)
	status, out = sipnapGet(t, e2, fmt.Sprintf("year=%d&month=%d", year, month))
	if status != http.StatusOK {
		t.Fatalf("200 merchant2 = %d %v", status, out)
	}
	data2, _ := out["data"].(map[string]any)
	if data2["total"] != float64(0) {
		t.Fatalf("merchant2 total = %v, want 0", data2["total"])
	}
	groups2, _ := data2["groups"].([]any)
	if len(groups2) != 0 {
		t.Fatalf("merchant2 groups = %v, want kosong", groups2)
	}
}

// sipnapDispenseSpecial runs one REAL narkotika handover through the pharmacy
// flow (order → ready → dispense with taker identity) for one person+visit and
// returns (rxID, prescription_no, person_id).
func sipnapDispenseSpecial(t *testing.T, e *phEnv, label, patientName, mrn string, address *string, qty float64) (string, string, string) {
	t.Helper()
	ctx := context.Background()
	personID, adm := bilNewPersonAndVisit(t, e.qeEnv, "sipnap-"+label, patientName)
	if _, err := e.pool.Exec(ctx,
		"UPDATE core.person SET medical_record_no = $2, address = $3 WHERE id = $1",
		personID, mrn, address); err != nil {
		t.Fatalf("set pasien mrn/address: %v", err)
	}
	if _, err := e.pool.Exec(ctx,
		"UPDATE operations.admission SET physician_id = $1 WHERE id = $2", e.phySip, adm); err != nil {
		t.Fatalf("attach prescriber: %v", err)
	}
	body := phOrderBody(adm, []map[string]any{phItem(e.narkotika, qty)})
	body["apotek_location_id"] = e.apotekID
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)
	rxNo, _ := rx["prescription_no"].(string)
	phToReady(t, e, rxID)
	status, out = phDispense(t, e, rxID, map[string]any{
		"education_note": "edukasi",
		"taker":          map[string]any{"name": "Pengambil " + label, "address": "Jl. Pengambil 1", "phone": "08170000000" + label},
	})
	payMapData(t, status, out, http.StatusOK)
	return rxID, rxNo, personID
}

// TestSipnapReport_SpecialRows @AC-4 — laporan khusus morfin/petidin: dua
// penyerahan nyata bulan berjalan, baris urut terbaru dulu dengan `remaining`
// sisa ledger tepat setelah tiap penyerahan, identitas pasien/dokter/item,
// paginasi, periode kosong, validasi periode dan 403 tanpa izin.
func TestSipnapReport_SpecialRows(t *testing.T) {
	jak, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	now := time.Now().In(jak)
	period := fmt.Sprintf("%04d-%02d-01", now.Year(), int(now.Month()))

	e := phNewEnv(t, "sipnap.special")
	sipnapGrant(t, e)
	item := e.narkotika

	// Sisipkan ingredient morfin (kode ^91[0-9]{6,}$, 000067:116).
	if _, err := e.pool.Exec(context.Background(),
		"INSERT INTO inventory.item_ingredient (company_id, item_id, ingredient_code, ingredient_name) VALUES ($1,$2,'910000001','Morfin sulfat')",
		e.companyID, item); err != nil {
		t.Fatalf("seed ingredient: %v", err)
	}

	// Saldo ledger: penerimaan +100 pada 1 bulan berjalan (sebelum penyerahan).
	lot := phSeedLot(t, context.Background(), e, item, time.Now().AddDate(1, 0, 0), "1000")
	sipnapMove(t, e, item, lot, "receipt", "goods_receipt", nil, "+100", period)

	// Prasyarat alur farmasi: SIPA aktif + release policy trust.
	phSeedSipa(t, e, "SIPA-SIPNAP-SP1")
	phSetSetting(t, e, func(b map[string]any) { b["release_policy"] = "trust" })

	addrA := "Jl. Pasien SIPNAP A"
	_, rxNoA, personA := sipnapDispenseSpecial(t, e, "pa", "Pasien SIPNAP A", "RM-SIP-A", &addrA, 2)
	time.Sleep(1100 * time.Millisecond) // dispensed_at berbeda → urutan deterministik
	_, rxNoB, personB := sipnapDispenseSpecial(t, e, "pb", "Pasien SIPNAP B", "RM-SIP-B", nil, 1)

	// Nama dokter prescriber (snapshot identitas — bukan incomplete()).
	var docName string
	if err := e.pool.QueryRow(context.Background(),
		"SELECT p.full_name FROM core.physician ph JOIN core.person p ON p.id = ph.person_id WHERE ph.id = $1::uuid",
		e.phySip).Scan(&docName); err != nil {
		t.Fatalf("resolve prescriber: %v", err)
	}

	// Penyerahan A mengambil address dari core.person; B explicit NULL → nil.
	var addrAdb, addrBdb any
	if err := e.pool.QueryRow(context.Background(),
		"SELECT address FROM core.person WHERE id = $1::uuid", personA).Scan(&addrAdb); err != nil {
		t.Fatalf("read address A: %v", err)
	}
	if err := e.pool.QueryRow(context.Background(),
		"SELECT address FROM core.person WHERE id = $1::uuid", personB).Scan(&addrBdb); err != nil {
		t.Fatalf("read address B: %v", err)
	}

	getSpecial := func(query string) (int, map[string]any) {
		t.Helper()
		return sipnapReq(t, e, http.MethodGet, "/api/v1/reports/sipnap/special?"+query, nil)
	}
	status, out := getSpecial(fmt.Sprintf("year=%d&month=%d", now.Year(), int(now.Month())))
	if status != http.StatusOK {
		t.Fatalf("200 special = %d %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	if data["total"] != float64(2) {
		t.Fatalf("total = %v, want 2", data["total"])
	}
	rowsRaw, _ := data["rows"].([]any)
	if len(rowsRaw) != 2 {
		t.Fatalf("rows = %d, want 2", len(rowsRaw))
	}
	rowAt := func(i int) map[string]any { return rowsRaw[i].(map[string]any) }
	// ORDER BY dispensed_at DESC: rows[0] = TERBARU (B), rows[1] = PERTAMA (A).
	if rowAt(0)["qty"] != "1" || rowAt(0)["remaining"] != "97" {
		t.Fatalf("rows[0] qty/remaining = %v/%v, want 1/97", rowAt(0)["qty"], rowAt(0)["remaining"])
	}
	if rowAt(1)["qty"] != "2" || rowAt(1)["remaining"] != "98" {
		t.Fatalf("rows[1] qty/remaining = %v/%v, want 2/98", rowAt(1)["qty"], rowAt(1)["remaining"])
	}
	if rowAt(0)["prescription_no"] != rxNoB || rowAt(1)["prescription_no"] != rxNoA {
		t.Fatalf("prescription_no = %v/%v, want %s/%s", rowAt(0)["prescription_no"], rowAt(1)["prescription_no"], rxNoB, rxNoA)
	}
	d0 := rowAt(0)["dispensed_at"].(string)
	d1 := rowAt(1)["dispensed_at"].(string)
	ts0, err0 := time.Parse(time.RFC3339, d0)
	ts1, err1 := time.Parse(time.RFC3339, d1)
	if err0 != nil || err1 != nil || !ts0.After(ts1) {
		t.Fatalf("dispensed_at RFC3339 urut = %v(%v) / %v(%v)", d0, err0, d1, err1)
	}
	// rows[0] = pasien B (address NULL ↔ nil), rows[1] = pasien A.
	p0 := rowAt(0)["patient"].(map[string]any)
	if p0["name"] != "Pasien SIPNAP B" || p0["medical_record_no"] != "RM-SIP-B" || p0["address"] != addrBdb {
		t.Fatalf("rows[0].patient = %v (db address %v)", p0, addrBdb)
	}
	p1 := rowAt(1)["patient"].(map[string]any)
	if p1["name"] != "Pasien SIPNAP A" || p1["medical_record_no"] != "RM-SIP-A" || p1["address"] != addrAdb {
		t.Fatalf("rows[1].patient = %v (db address %v)", p1, addrAdb)
	}
	doc0 := rowAt(0)["doctor"].(map[string]any)
	doc1 := rowAt(1)["doctor"].(map[string]any)
	if doc0["name"] != docName || doc1["name"] != docName {
		t.Fatalf("doctor.name = %v/%v, want %s", doc0["name"], doc1["name"], docName)
	}
	if doc0["address"] == nil || doc1["address"] == nil {
		t.Fatalf("doctor.address kosong: %v / %v", doc0, doc1)
	}
	for _, r := range []map[string]any{rowAt(0), rowAt(1)} {
		im := r["item"].(map[string]any)
		if im["id"] != item {
			t.Fatalf("item.id = %v, want %s", im["id"], item)
		}
	}

	// Ringkasan periode sama: baris item closing = sisa terakhir (97).
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d", now.Year(), int(now.Month())))
	if status != http.StatusOK {
		t.Fatalf("200 summary = %d %v", status, out)
	}
	closingOK := false
	for _, r := range sipnapFlattenRows(t, out["data"].(map[string]any)) {
		if r["item_id"] == item {
			if r["closing"] != "97" {
				t.Fatalf("summary closing = %v, want 97", r["closing"])
			}
			closingOK = true
		}
	}
	if !closingOK {
		t.Fatalf("summary tanpa baris item %s", item)
	}

	// Paginasi: limit=1 → 1 baris, total tetap 2.
	status, out = getSpecial(fmt.Sprintf("year=%d&month=%d&limit=1", now.Year(), int(now.Month())))
	if status != http.StatusOK {
		t.Fatalf("200 limit=1 = %d %v", status, out)
	}
	dataL, _ := out["data"].(map[string]any)
	if dataL["total"] != float64(2) {
		t.Fatalf("limit=1 total = %v, want 2", dataL["total"])
	}
	if rowsL, _ := dataL["rows"].([]any); len(rowsL) != 1 {
		t.Fatalf("limit=1 rows = %d, want 1", len(rowsL))
	}

	// Periode bulan lalu → kosong.
	pm := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, jak).AddDate(0, -1, 0)
	status, out = getSpecial(fmt.Sprintf("year=%d&month=%d", pm.Year(), int(pm.Month())))
	if status != http.StatusOK {
		t.Fatalf("200 bulan lalu = %d %v", status, out)
	}
	dataP, _ := out["data"].(map[string]any)
	if dataP["total"] != float64(0) {
		t.Fatalf("bulan lalu total = %v, want 0", dataP["total"])
	}
	if rowsP, _ := dataP["rows"].([]any); len(rowsP) != 0 {
		t.Fatalf("bulan lalu rows = %v, want kosong", rowsP)
	}

	// Validasi periode.
	status, out = getSpecial("year=abc&month=1")
	if status != http.StatusBadRequest || out["error"] != "invalid period" {
		t.Fatalf("400 year=abc = %d %v", status, out)
	}

	// 403 tanpa izin (pola Summary 4f).
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM core.role_permission rp
		USING core.role r, core.permission p
		WHERE rp.role_id = r.id AND rp.permission_id = p.id
		  AND r.name = 'Owner' AND r.is_system AND p.code = 'reporting.sipnap.view'`); err != nil {
		t.Fatalf("revoke permission: %v", err)
	}
	status, out = getSpecial(fmt.Sprintf("year=%d&month=%d", now.Year(), int(now.Month())))
	if status != http.StatusForbidden {
		t.Fatalf("403 tanpa izin = %d %v", status, out)
	}
}

// TestSipnapReport_SpecialSubmission @AC-7 @AC-13 — pelaporan periode: upsert
// idempoten, due date + late, riwayat 12 bulan, sisipan late P−1, validasi
// payload, dan access log mark_reported.
func TestSipnapReport_SpecialSubmission(t *testing.T) {
	jak, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	now := time.Now().In(jak)
	firstOf := func(ts time.Time) time.Time { return time.Date(ts.Year(), ts.Month(), 1, 0, 0, 0, 0, jak) }
	pm := firstOf(now).AddDate(0, -1, 0) // periode uji P = bulan lalu
	pYear, pMonth := pm.Year(), int(pm.Month())
	next := firstOf(pm).AddDate(0, 1, 0)
	dueP := fmt.Sprintf("%04d-%02d-10", next.Year(), int(next.Month()))

	e := phNewEnv(t, "sipnap.submission")
	sipnapGrant(t, e)

	// Langkah 1: PUT pertama periode P.
	status, out := sipnapReq(t, e, http.MethodPut, "/api/v1/reports/sipnap/submissions", map[string]any{
		"year": pYear, "month": pMonth, "status": "periodik", "note": "Disalin ke Web Form SIPNAP",
	})
	if status != http.StatusOK {
		t.Fatalf("200 PUT = %d %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	if data["status"] != "periodik" || data["note"] != "Disalin ke Web Form SIPNAP" {
		t.Fatalf("data.status/note = %v/%v", data["status"], data["note"])
	}
	if sub, _ := data["submitted_by"].(map[string]any); sub["name"].(string) == "" {
		t.Fatalf("submitted_by.name kosong: %v", data["submitted_by"])
	}
	if data["due_date"] != dueP {
		t.Fatalf("due_date = %v, want %s", data["due_date"], dueP)
	}
	subAt, err := time.Parse(time.RFC3339, data["submitted_at"].(string))
	if err != nil {
		t.Fatalf("submitted_at bukan RFC3339: %v", err)
	}
	// late = tanggal submit zona Jakarta > due_date (dihitung ulang di test).
	wantLate := subAt.In(jak).Format("2006-01-02") > dueP
	if data["late"] != wantLate {
		t.Fatalf("late = %v, want %v (submit %s vs due %s)", data["late"], wantLate, subAt.In(jak), dueP)
	}
	var n int
	if err := e.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM reporting.sipnap_submission WHERE merchant_id = $1::uuid", e.merchantID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("count submission = %d err=%v, want 1", n, err)
	}
	firstAt := subAt

	// Langkah 2: PUT kedua (idempoten) — status nihil, note blank → nil.
	status, out = sipnapReq(t, e, http.MethodPut, "/api/v1/reports/sipnap/submissions", map[string]any{
		"year": pYear, "month": pMonth, "status": "nihil", "note": "   ",
	})
	if status != http.StatusOK {
		t.Fatalf("200 PUT kedua = %d %v", status, out)
	}
	data, _ = out["data"].(map[string]any)
	if data["status"] != "nihil" || data["note"] != nil {
		t.Fatalf("PUT2 status/note = %v/%v, want nihil/nil", data["status"], data["note"])
	}
	subAt2, err := time.Parse(time.RFC3339, data["submitted_at"].(string))
	if err != nil || subAt2.Before(firstAt) {
		t.Fatalf("PUT2 submitted_at = %v (%v), want >= %v", data["submitted_at"], err, firstAt)
	}
	if err := e.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM reporting.sipnap_submission WHERE merchant_id = $1::uuid", e.merchantID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("count tetap = %d err=%v, want 1 (idempoten)", n, err)
	}

	// Langkah 3: riwayat 12 periode.
	status, out = sipnapReq(t, e, http.MethodGet, "/api/v1/reports/sipnap/submissions", nil)
	if status != http.StatusOK {
		t.Fatalf("200 submissions = %d %v", status, out)
	}
	data, _ = out["data"].(map[string]any)
	if name, _ := data["merchant_name"].(string); name == "" {
		t.Fatalf("merchant_name kosong: %v", data)
	}
	rowsRaw, _ := data["rows"].([]any)
	if len(rowsRaw) != 12 {
		t.Fatalf("rows = %d, want 12", len(rowsRaw))
	}
	rows := make([]map[string]any, len(rowsRaw))
	for i, r := range rowsRaw {
		rows[i] = r.(map[string]any)
	}
	from := firstOf(now).AddDate(0, -11, 0)
	if rows[0]["year"] != float64(now.Year()) || rows[0]["month"] != float64(int(now.Month())) {
		t.Fatalf("rows[0] = %v/%v, want bulan berjalan", rows[0]["year"], rows[0]["month"])
	}
	if rows[11]["year"] != float64(from.Year()) || rows[11]["month"] != float64(int(from.Month())) {
		t.Fatalf("rows[11] = %v/%v, want %d-%d", rows[11]["year"], rows[11]["month"], from.Year(), int(from.Month()))
	}
	for _, r := range rows {
		isP := r["year"] == float64(pYear) && r["month"] == float64(pMonth)
		if isP {
			if r["status"] != "nihil" {
				t.Fatalf("baris P status = %v, want nihil", r["status"])
			}
			continue
		}
		if r["status"] != nil || r["submitted_at"] != nil || r["late"] != false {
			t.Fatalf("baris %v-%v = %v, want tanpa submission", r["year"], r["month"], r)
		}
	}

	// Langkah 4 @AC-13: sisipkan baris P−1 lewat SQL — submit due+1 hari → late.
	pmPrev := pm.AddDate(0, -1, 0)
	duePrev := firstOf(pmPrev).AddDate(0, 1, 9)
	lateAt := time.Date(duePrev.Year(), duePrev.Month(), duePrev.Day(), 12, 0, 0, 0, jak).AddDate(0, 0, 1)
	tx, err := e.pool.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin late tx: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, q := range []string{"SET LOCAL ROLE app_runtime",
		fmt.Sprintf("SELECT set_config('app.current_company_id', '%s', true)", e.companyID),
		fmt.Sprintf("SELECT set_config('app.current_merchant_id', '%s', true)", e.merchantID)} {
		if _, err := tx.Exec(context.Background(), q); err != nil {
			t.Fatalf("late GUC: %v", err)
		}
	}
	if _, err := tx.Exec(context.Background(), `
		INSERT INTO reporting.sipnap_submission (company_id, merchant_id, period_year, period_month, status, submitted_at, submitted_by, created_by)
		VALUES ($1,$2,$3,$4,'periodik',$5,$6,$6)`,
		e.companyID, e.merchantID, pmPrev.Year(), int(pmPrev.Month()), lateAt, e.userID); err != nil {
		t.Fatalf("insert late submission: %v", err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatalf("commit late tx: %v", err)
	}
	status, out = sipnapReq(t, e, http.MethodGet, "/api/v1/reports/sipnap/submissions", nil)
	if status != http.StatusOK {
		t.Fatalf("200 submissions ulang = %d %v", status, out)
	}
	lateOK := false
	for _, r := range out["data"].(map[string]any)["rows"].([]any) {
		rm := r.(map[string]any)
		if rm["year"] == float64(pmPrev.Year()) && rm["month"] == float64(int(pmPrev.Month())) {
			if rm["late"] != true || rm["status"] != "periodik" {
				t.Fatalf("baris P-1 late/status = %v/%v, want true/periodik", rm["late"], rm["status"])
			}
			lateOK = true
		}
	}
	if !lateOK {
		t.Fatalf("baris P-1 hilang dari submissions")
	}
	status, out = sipnapGet(t, e, fmt.Sprintf("year=%d&month=%d", pmPrev.Year(), int(pmPrev.Month())))
	if status != http.StatusOK {
		t.Fatalf("200 summary P-1 = %d %v", status, out)
	}
	sub, _ := out["data"].(map[string]any)["submission"].(map[string]any)
	if sub == nil || sub["late"] != true {
		t.Fatalf("summary P-1 submission.late = %v, want true", sub)
	}

	// Langkah 5: validasi payload.
	status, out = sipnapReq(t, e, http.MethodPut, "/api/v1/reports/sipnap/submissions", map[string]any{
		"year": pYear, "month": pMonth, "status": "bogus",
	})
	if status != http.StatusBadRequest || out["error"] != "invalid status" {
		t.Fatalf("400 bogus = %d %v", status, out)
	}
	status, out = sipnapReq(t, e, http.MethodPut, "/api/v1/reports/sipnap/submissions", map[string]any{
		"year": pYear, "month": pMonth, "status": "periodik", "note": strings.Repeat("a", 501),
	})
	if status != http.StatusBadRequest || out["error"] != "note too long" {
		t.Fatalf("400 note = %d %v", status, out)
	}
	nx := firstOf(now).AddDate(0, 1, 0)
	status, out = sipnapReq(t, e, http.MethodPut, "/api/v1/reports/sipnap/submissions", map[string]any{
		"year": nx.Year(), "month": int(nx.Month()), "status": "periodik",
	})
	if status != http.StatusBadRequest || out["error"] != "period in the future" {
		t.Fatalf("400 future = %d %v", status, out)
	}
	status, out = sipnapReq(t, e, http.MethodPut, "/api/v1/reports/sipnap/submissions", map[string]any{
		"year": now.Year(), "month": 13, "status": "periodik",
	})
	if status != http.StatusBadRequest || out["error"] != "invalid period" {
		t.Fatalf("400 month=13 = %d %v", status, out)
	}
	// Body bukan JSON — dikirim MENTAH lewat helper.
	status, out = sipnapReq(t, e, http.MethodPut, "/api/v1/reports/sipnap/submissions", "{")
	if status != http.StatusBadRequest || out["error"] != "invalid body" {
		t.Fatalf("400 raw body = %d %v", status, out)
	}

	// Langkah 6: access log mark_reported.
	if err := e.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM core.access_log WHERE resource = 'reporting_sipnap' AND action = 'mark_reported'").Scan(&n); err != nil || n < 1 {
		t.Fatalf("access_log mark_reported = %d err=%v, want >= 1", n, err)
	}

	// 403 tanpa izin.
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM core.role_permission rp
		USING core.role r, core.permission p
		WHERE rp.role_id = r.id AND rp.permission_id = p.id
		  AND r.name = 'Owner' AND r.is_system AND p.code = 'reporting.sipnap.view'`); err != nil {
		t.Fatalf("revoke permission: %v", err)
	}
	status, out = sipnapReq(t, e, http.MethodPut, "/api/v1/reports/sipnap/submissions", map[string]any{
		"year": pYear, "month": pMonth, "status": "periodik",
	})
	if status != http.StatusForbidden {
		t.Fatalf("403 tanpa izin = %d %v", status, out)
	}
}
