//go:build integration

// internal/server/gizi_indicator_test.go
// Gizi-Stunting G3 Task 4 (spec 2026-12-02 §8.1): integration test endpoint
// indikator gizi — permission, window prevalensi P1, indikator mutu
// M1/M2/M4, breakdown wilayah drill + belum terpetakan, katalog regions,
// export CSV, validasi rentang tanggal.
//
// Fixture = pola incident_test.go:567-581 (permission quality.indicator.view)
// + fixture wilayah mini (code_system Kemendagri 2025, 4 konsep, 3 edge).
// Kurva referensi SINTETIS: z = (tb/80 − 1)/0.1 (LMS l=1 m=80 s=0.1).
package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yogisaka/nexqia-api/internal/auth"
)

// setupGiziIndicatorEnv = setupIncidentEnv (pool + router + owner seed —
// Owner punya quality.indicator.view dari migration 000115).
func setupGiziIndicatorEnv(t *testing.T, username string) (*incidentEnv, string) {
	t.Helper()
	e := setupIncidentEnv(t, username)
	// Migration 000115 memberi permission ke role Owner yang ADA SAAT
	// migrasi berjalan; tenant baru dibuat runtime → grant eksplisit (pola
	// migration 000115:53-57).
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO core.role_permission (role_id, permission_id)
		SELECT r.id, p.id FROM core.role r
		JOIN core.permission p ON p.code = 'quality.indicator.view'
		WHERE r.company_id = $1::uuid AND r.name = 'Owner'
		ON CONFLICT DO NOTHING`, e.companyID); err != nil {
		t.Fatalf("grant owner quality.indicator.view: %v", err)
	}
	// Token request = GenerateToken pola viewer (terbukti lolos cek
	// RequirePermissionForMerchant; token registrasi owner gagal cek role).
	tok := seedGiziIndicatorViewerToken(t, e, username+".indview", "quality.indicator.view")
	return e, tok
}

// giziIndicatorRequest wrapper incidentRequest (header tenant standar).
func giziIndicatorRequest(e *incidentEnv, token, merchantID, method, path string, body []byte) *httptest.ResponseRecorder {
	return incidentRequest(e, token, merchantID, method, path, body)
}

// giziIndicatorDates rentang uji valid: 4 hari terakhir (≤366 hari; semua
// fixture waktu relatif now jatuh di dalamnya).
func giziIndicatorDates() (from, to string) {
	now := time.Now()
	return now.AddDate(0, 0, -4).Format("2006-01-02"), now.Format("2006-01-02")
}

// giziIndicatorDatesQuery "date_from=..&date_to=..".
func giziIndicatorDatesQuery() string {
	from, to := giziIndicatorDates()
	return "date_from=" + from + "&date_to=" + to
}

// seedGiziIndicatorViewerToken — pola incident_test.go:567-581 dengan
// permission quality.indicator.view (variadic; tanpa argumen = tanpa izin).
func seedGiziIndicatorViewerToken(t *testing.T, e *incidentEnv, username string, perms ...string) string {
	t.Helper()
	ctx := context.Background()
	var personID, userID, roleID string
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.person (company_id, full_name, gender) VALUES ($1, $2, 'female') RETURNING id::text",
		e.companyID, "Gizi Viewer "+username).Scan(&personID); err != nil {
		t.Fatalf("seed viewer person: %v", err)
	}
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.app_user (company_id, person_id, username, password_hash, is_active) VALUES ($1, $2, $3, 'x-hash', true) RETURNING id::text",
		e.companyID, personID, username).Scan(&userID); err != nil {
		t.Fatalf("seed viewer user: %v", err)
	}
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.role (company_id, name, is_system, requires_physician_data) VALUES ($1, $2, false, false) RETURNING id::text",
		e.companyID, "Gizi Viewer Role "+username).Scan(&roleID); err != nil {
		t.Fatalf("seed viewer role: %v", err)
	}
	if len(perms) > 0 {
		if _, err := e.pool.Exec(ctx,
			"INSERT INTO core.role_permission (role_id, permission_id) SELECT $1, p.id FROM core.permission p WHERE p.code = ANY($2)",
			roleID, perms); err != nil {
			t.Fatalf("grant viewer role permissions: %v", err)
		}
	}
	if _, err := e.pool.Exec(ctx,
		"INSERT INTO core.user_merchant_role (user_id, merchant_id, role_id) VALUES ($1, $2, $3)",
		userID, e.merchantID, roleID); err != nil {
		t.Fatalf("assign viewer role at merchant: %v", err)
	}
	token, err := auth.GenerateToken(testJWTSecret, userID, e.companyID, e.merchantID, roleID, username, "gizi-viewer-device", time.Hour)
	if err != nil {
		t.Fatalf("generate viewer token: %v", err)
	}
	return token
}

// seedGiziRegionFixture — wilayah mini (33.22 kabupaten, 33.22.01 kecamatan,
// 33.22.01.01/02 desa + 3 edge hierarchy) + 3 person balita: A desa .01
// (tbu stunting), B desa .02 (tbu normal), C tanpa wilayah, pengukurannya
// 400 hari lalu (di luar window 12 bulan).
func seedGiziRegionFixture(t *testing.T, e *incidentEnv) {
	t.Helper()
	ctx := context.Background()
	pool := e.pool

	// Code system + konsep wilayah.
	var csID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO terminology.code_system (system_uri, name, version) VALUES ('http://www.kemendagri.go.id/region/2025', 'Wilayah Kemendagri', '2025') RETURNING id::text",
	).Scan(&csID); err != nil {
		t.Fatalf("seed code_system: %v", err)
	}
	seedConcept := func(code, display string) string {
		var id string
		if err := pool.QueryRow(ctx,
			"INSERT INTO terminology.concept (code_system_id, code, display) VALUES ($1::uuid, $2, $3) RETURNING id::text",
			csID, code, display).Scan(&id); err != nil {
			t.Fatalf("seed concept %s: %v", code, err)
		}
		return id
	}
	kabID := seedConcept("33.22", "Kabupaten Uji")
	kecID := seedConcept("33.22.01", "Kecamatan Uji")
	desaAID := seedConcept("33.22.01.01", "Desa Uji A")
	desaBID := seedConcept("33.22.01.02", "Desa Uji B")
	// 3 edge: kec→kab, desaA→kec, desaB→kec (kab tanpa parent provinsi).
	for _, edge := range [][2]string{{kecID, kabID}, {desaAID, kecID}, {desaBID, kecID}} {
		if _, err := pool.Exec(ctx,
			"INSERT INTO terminology.concept_hierarchy (parent_concept_id, child_concept_id) VALUES ($1::uuid, $2::uuid)",
			edge[0], edge[1]); err != nil {
			t.Fatalf("seed hierarchy edge: %v", err)
		}
	}

	// 3 person balita.
	seedPerson := func(label string, village *string) string {
		var id string
		if village != nil {
			if err := pool.QueryRow(ctx,
				"INSERT INTO core.person (company_id, full_name, gender, region_village_concept_id) VALUES ($1, $2, 'male', $3::uuid) RETURNING id::text",
				e.companyID, "Gizi Person "+label, *village).Scan(&id); err != nil {
				t.Fatalf("seed person %s: %v", label, err)
			}
			return id
		}
		if err := pool.QueryRow(ctx,
			"INSERT INTO core.person (company_id, full_name, gender) VALUES ($1, $2, 'male') RETURNING id::text",
			e.companyID, "Gizi Person "+label).Scan(&id); err != nil {
			t.Fatalf("seed person %s: %v", label, err)
		}
		return id
	}
	personA := seedPerson("A", &desaAID)
	personB := seedPerson("B", &desaBID)
	personC := seedPerson("C", nil)
	_, _, _ = personA, personB, personC

	// Kurva tbu SINTETIS: z = (tb/80 − 1)/0.1. tb 63 → z −2.13 = stunting;
	// tb 88 → z 1.00 = normal (band migration 000097).
	if _, err := pool.Exec(ctx, `
		INSERT INTO ref.growth_curve (indicator, gender, x_kind, x, l, m, s, source_name, source_version, source_url, downloaded_at)
		VALUES ('tbu', 'laki_laki', 'age_days', 548, 1, 80, 0.1, 'sintetis', 'gizi-g3-region', 'http://test.local/sintetis', now())`); err != nil {
		t.Fatalf("seed ref tbu: %v", err)
	}
	seedAnthro := func(personID string, tb float64, measuredAt time.Time) {
		if _, err := pool.Exec(ctx, `
			INSERT INTO clinical.anthropometry
				(company_id, merchant_id, person_id, admission_id, measured_at, gender, age_days, bb_kg, tb_cm)
			VALUES ($1::uuid, $2::uuid, $3::uuid, NULL, $4, 'laki_laki', 548, 9.0, $5)`,
			e.companyID, e.merchantID, personID, measuredAt, tb); err != nil {
			t.Fatalf("seed anthropometry %s: %v", personID, err)
		}
	}
	seedAnthro(personA, 63.0, time.Now())                     // stunting, dalam window
	seedAnthro(personB, 88.0, time.Now())                     // normal, dalam window
	seedAnthro(personC, 63.0, time.Now().AddDate(0, 0, -400)) // stunting, LUAR window
}

// seedGiziAdmission — person + department + admission langsung SQL.
func seedGiziAdmission(t *testing.T, e *incidentEnv, label string, admissionAt time.Time) (personID, admissionID, departmentID string) {
	t.Helper()
	ctx := context.Background()
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.department (company_id, merchant_id, code, name) VALUES ($1, $2, $3, $3) RETURNING id::text",
		e.companyID, e.merchantID, "GZD-"+label).Scan(&departmentID); err != nil {
		t.Fatalf("seed department %s: %v", label, err)
	}
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.person (company_id, full_name, gender) VALUES ($1, $2, 'male') RETURNING id::text",
		e.companyID, "Gizi Adm Person "+label).Scan(&personID); err != nil {
		t.Fatalf("seed person %s: %v", label, err)
	}
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO operations.admission
			(company_id, merchant_id, visit_no, person_id, admission_type, department_id, admission_at)
		VALUES ($1, $2, $3, $4::uuid, 'outpatient', $5::uuid, $6) RETURNING id::text`,
		e.companyID, e.merchantID, "GZV-"+label, personID, departmentID, admissionAt).Scan(&admissionID); err != nil {
		t.Fatalf("seed admission %s: %v", label, err)
	}
	return personID, admissionID, departmentID
}

// TestGiziIndicator_RoutesRequirePermission — 403 tanpa izin, 200 dengan
// quality.indicator.view (spec §8.1).
func TestGiziIndicator_RoutesRequirePermission(t *testing.T) {
	e, _ := setupGiziIndicatorEnv(t, "gizi.perm.owner")

	noPerm := seedGiziIndicatorViewerToken(t, e, "gizi.perm.noview")
	rec := giziIndicatorRequest(e, noPerm, "", http.MethodGet,
		"/api/v1/quality/gizi/population?"+giziIndicatorDatesQuery(), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("population tanpa izin = %d, ingin 403: %s", rec.Code, rec.Body.String())
	}

	withPerm := seedGiziIndicatorViewerToken(t, e, "gizi.perm.view", "quality.indicator.view")
	rec = giziIndicatorRequest(e, withPerm, "", http.MethodGet,
		"/api/v1/quality/gizi/population?"+giziIndicatorDatesQuery(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("population dengan izin = %d, ingin 200: %s", rec.Code, rec.Body.String())
	}
	rec = giziIndicatorRequest(e, withPerm, "", http.MethodGet,
		"/api/v1/quality/gizi/regions?level=kecamatan", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("regions dengan izin = %d, ingin 200: %s", rec.Code, rec.Body.String())
	}
}

// TestGiziIndicator_PopulationPrevalenceWindow — 3 person, 1 di luar window
// → P1 = 1/2 (50.0) dan meta.person_count = 2 (spec §8.3).
func TestGiziIndicator_PopulationPrevalenceWindow(t *testing.T) {
	e, tok := setupGiziIndicatorEnv(t, "gizi.pop.owner")
	seedGiziRegionFixture(t, e)

	rec := giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/population?"+giziIndicatorDatesQuery(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("population = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Indicators []struct {
				Code        string  `json:"code"`
				Numerator   float64 `json:"numerator"`
				Denominator float64 `json:"denominator"`
				Value       float64 `json:"value"`
			} `json:"indicators"`
		} `json:"data"`
		Meta struct {
			PersonCount int64 `json:"person_count"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.Body.String())
	}
	if resp.Meta.PersonCount != 2 {
		t.Fatalf("meta.person_count = %d, ingin 2 (person C di luar window 12 bln)", resp.Meta.PersonCount)
	}
	found := false
	for _, ind := range resp.Data.Indicators {
		if ind.Code != "prevalensi_stunting_balita" {
			continue
		}
		found = true
		// Definisi kontrak: num = band terakhir ∈ {stunting, sangat_pendek}
		// dalam window (A saja) = 1; den = person berpengukuran TB window
		// (A, B) = 2 → 50.0.
		if ind.Numerator != 1 || ind.Denominator != 2 || ind.Value != 50 {
			t.Fatalf("P1 = %v/%v = %v, ingin 1/2 = 50.0", ind.Numerator, ind.Denominator, ind.Value)
		}
	}
	if !found {
		t.Fatalf("prevalensi_stunting_balita tidak ada di indicators: %s", rec.Body.String())
	}
}

// TestGiziIndicator_QualityIndicators — M1 1/2, M2 1/2, M4 1/2 (spec §8.3):
// admission X screening 2 jam (num M1), Y screening 30 jam; order X 3 jam
// setelah asesmen (num M2), order Y 60 jam; episode X + form asuhan_gizi
// signed (num M4), episode Y tanpa form.
func TestGiziIndicator_QualityIndicators(t *testing.T) {
	e, tok := setupGiziIndicatorEnv(t, "gizi.quality.owner")
	ctx := context.Background()
	base := time.Now()

	admXAt := base.Add(-80 * time.Hour)
	admYAt := base.Add(-80 * time.Hour)
	_, admX, _ := seedGiziAdmission(t, e, "qx", admXAt)
	personY, admY, _ := seedGiziAdmission(t, e, "qy", admYAt)
	// Admission Z −40 hari (SELALU beda bulan vs X/Y — jarak ±36,7 hari):
	// skrining >24 jam → den M1 bulan lalu naik tanpa naikkan num, dan bulan
	// itu TANPA order/episode → guard trend bulan tanpa data → value null.
	_, admZ, _ := seedGiziAdmission(t, e, "qz", base.AddDate(0, 0, -40))
	admZPerson := personOfAdmissionGizi(t, e, admZ)

	// Skrining: X = +2 jam (≤24 jam), Y = +30 jam (>24 jam).
	seedScreening := func(admissionID, personID string, at time.Time) {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO clinical.nutrition_screening_result
				(company_id, merchant_id, person_id, admission_id, instrument, score, max_score,
				 interpretation, bands, payload, calculated_at, created_by)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'mst', 3, 7, 'sedang', '[]'::jsonb, '{}'::jsonb, $5, $6::uuid)`,
			e.companyID, e.merchantID, personID, admissionID, at, e.userID); err != nil {
			t.Fatalf("seed screening: %v", err)
		}
	}
	seedScreening(admX, personOfAdmissionGizi(t, e, admX), admXAt.Add(2*time.Hour))
	seedScreening(admY, personY, admYAt.Add(30*time.Hour))
	seedScreening(admZ, admZPerson, base.AddDate(0, 0, -40).Add(30*time.Hour))

	// Episode: X = −78 jam (sebelum order X), Y = −49 jam.
	seedEpisode := func(admissionID, personID string, startedAt time.Time) {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO clinical.nutrition_episode
				(company_id, merchant_id, person_id, admission_id, profile, status, started_at, created_by)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'dewasa', 'active', $5, $6::uuid)`,
			e.companyID, e.merchantID, personID, admissionID, startedAt, e.userID); err != nil {
			t.Fatalf("seed episode: %v", err)
		}
	}
	seedEpisode(admX, personOfAdmissionGizi(t, e, admX), admXAt.Add(2*time.Hour))
	seedEpisode(admY, personY, admYAt.Add(31*time.Hour))

	// Order: X dibuat 3 jam setelah asesmen X (screening +2 jam → +5 jam);
	// Y dibuat 50 jam setelah screening Y (di luar 48 jam) dan tetap di
	// dalam range (created_at = now; +60 jam bisa melewati midnight esok).
	var dietTypeID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO core.diet_type (company_id, merchant_id, code, name)
		VALUES ($1, $2, 'GZTEST', 'Diet Uji G3') RETURNING id::text`,
		e.companyID, e.merchantID).Scan(&dietTypeID); err != nil {
		t.Fatalf("seed diet_type: %v", err)
	}
	seedOrder := func(admissionID string, createdAt time.Time) {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO clinical.nutrition_order
				(company_id, merchant_id, admission_id, ordered_by, diet_type_id, created_at, created_by)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $4::uuid)`,
			e.companyID, e.merchantID, admissionID, e.userID, dietTypeID, createdAt); err != nil {
			t.Fatalf("seed order: %v", err)
		}
	}
	seedOrder(admX, admXAt.Add(5*time.Hour)) // 3 jam dari asesmen pertama
	seedOrder(admY, base)                    // 50 jam dari screening Y (−50 jam)

	// Form asuhan_gizi SIGNED pada admission X (num M4); Y tanpa form.
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO clinical_form.form_instance
			(company_id, merchant_id, admission_id, form_type, template_id, template_version,
			 form_data, status, filled_by, signed_by, signed_at, signature_hash)
		SELECT $1::uuid, $2::uuid, $3::uuid, 'asuhan_gizi', f.template_id, t.version,
		       '{"sections":{}}'::jsonb, 'signed', $4::uuid, $4::uuid, now(), 'test-hash-g3'
		FROM core.template_clinical_form f
		JOIN core.template t ON t.id = f.template_id
		WHERE f.form_type = 'asuhan_gizi' AND t.is_active
		  AND t.company_id IS NULL AND t.merchant_id IS NULL
		LIMIT 1`, e.companyID, e.merchantID, admX, e.userID); err != nil {
		t.Fatalf("seed form asuhan_gizi signed: %v", err)
	}

	// Range 71 hari (window trend lintas bulan; date_to +30 hari agar siklus
	// jatuh tempo K1 admission X/Y — admission −80 jam + interval rule dewasa
	// 14–28 hari — jatuh DI DALAM range untuk tren kontinuitas).
	rangeQ := "date_from=" + base.AddDate(0, 0, -40).Format("2006-01-02") +
		"&date_to=" + base.AddDate(0, 0, 30).Format("2006-01-02")
	rec := giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/quality?"+rangeQ, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("quality = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Indicators []struct {
				Code        string  `json:"code"`
				Numerator   float64 `json:"numerator"`
				Denominator float64 `json:"denominator"`
				Value       float64 `json:"value"`
			} `json:"indicators"`
			Trend map[string][]struct {
				Month string   `json:"month"`
				Value *float64 `json:"value"`
			} `json:"trend"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.Body.String())
	}
	want := map[string][2]float64{
		// Definisi kontrak: M1 num = screening ≤24 jam (X) = 1, den = screening
		// (X, Y, Z) = 3 — Z skrining +30 jam (>24 jam, hanya den);
		// M2 num = order ≤48 jam dari asesmen pertama (X) = 1, den = order = 2;
		// M4 num = episode + form signed (X) = 1, den = episode = 2.
		"mutu_ketepatan_asesmen":     {1, 3},
		"mutu_waktu_intervensi":      {1, 2},
		"mutu_kepatuhan_dokumentasi": {1, 2},
	}
	got := map[string][2]float64{}
	for _, ind := range resp.Data.Indicators {
		got[ind.Code] = [2]float64{ind.Numerator, ind.Denominator}
	}
	for code, wd := range want {
		g, ok := got[code]
		if !ok {
			t.Fatalf("%s tidak ada di indicators: %s", code, rec.Body.String())
		}
		if g[0] != wd[0] || g[1] != wd[1] {
			t.Fatalf("%s = %v/%v, ingin %v/%v", code, g[0], g[1], wd[0], wd[1])
		}
	}

	// Trend sparkline (kontrak 2026-12-03): asesmen ≥2 titik (admission lintas
	// bulan: X/Y bulan berjalan, Z bulan lalu); bulan Z tanpa order/episode →
	// guard titik null di intervensi/dokumentasi (null, bukan 0 — spec §9).
	ta := resp.Data.Trend["asesmen"]
	if len(ta) < 2 {
		t.Fatalf("trend.asesmen = %d titik, ingin ≥2 (admission lintas bulan): %s", len(ta), rec.Body.String())
	}
	for _, code := range []string{"intervensi", "dokumentasi"} {
		hasNull := false
		for _, p := range resp.Data.Trend[code] {
			if p.Value == nil {
				hasNull = true
			}
		}
		if !hasNull {
			t.Fatalf("trend.%s tidak punya titik null (bulan Z tanpa order/episode): %s", code, rec.Body.String())
		}
	}

	// Tren kontinuitas (kontrak 2026-12-03): siklus jatuh tempo X/Y (episode
	// aktif outpatient dewasa, interval 14–28 hari dari admission_at −80 jam)
	// jatuh DI DALAM range (date_to +30 hari) → ≥1 titik.
	kt := resp.Data.Trend["kontinuitas"]
	if len(kt) < 1 {
		t.Fatalf("trend.kontinuitas = %d titik, ingin ≥1 (jatuh tempo siklus Z dalam range): %s", len(kt), rec.Body.String())
	}

	// Tren cakupan skrining populasi (kontrak 2026-12-03): admission X/Y/Z
	// ber-skrining lintas 2 bulan → ≥1 titik; hanya bulan beraktivitas
	// (den>0) yang muncul → semua titik non-null (spec §9).
	recPop := giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/population?"+rangeQ, nil)
	if recPop.Code != http.StatusOK {
		t.Fatalf("population = %d: %s", recPop.Code, recPop.Body.String())
	}
	var respPop struct {
		Data struct {
			TrendCakupan []struct {
				Month string   `json:"month"`
				Value *float64 `json:"value"`
			} `json:"trend_cakupan"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recPop.Body.Bytes(), &respPop); err != nil {
		t.Fatalf("decode population: %v: %s", err, recPop.Body.String())
	}
	if len(respPop.Data.TrendCakupan) < 1 {
		t.Fatalf("trend_cakupan = %d titik, ingin ≥1: %s", len(respPop.Data.TrendCakupan), recPop.Body.String())
	}
	for _, p := range respPop.Data.TrendCakupan {
		if p.Value == nil {
			t.Fatalf("trend_cakupan punya titik null (bulan tanpa admission ≠ dikirim): %s", recPop.Body.String())
		}
	}
}

// personOfAdmissionGizi person dari admission (fixture helper).
func personOfAdmissionGizi(t *testing.T, e *incidentEnv, admissionID string) string {
	t.Helper()
	var personID string
	if err := e.pool.QueryRow(context.Background(),
		"SELECT person_id::text FROM operations.admission WHERE id = $1::uuid", admissionID).Scan(&personID); err != nil {
		t.Fatalf("person of admission: %v", err)
	}
	return personID
}

// TestGiziIndicator_BreakdownRegionDrill — kecamatan 1 baris (2 person) +
// belum terpetakan 1; desa parent_code → 2 baris (spec §8.1/§8.3).
func TestGiziIndicator_BreakdownRegionDrill(t *testing.T) {
	e, tok := setupGiziIndicatorEnv(t, "gizi.drill.owner")
	seedGiziRegionFixture(t, e)
	q := giziIndicatorDatesQuery()

	// Person D tanpa wilayah + pengukuran DALAM window → baris "Belum
	// terpetakan" (kontrak: baris belum terpetakan region_code NULL).
	var personD string
	if err := e.pool.QueryRow(context.Background(),
		"INSERT INTO core.person (company_id, full_name, gender) VALUES ($1, 'Gizi Person D', 'male') RETURNING id::text",
		e.companyID).Scan(&personD); err != nil {
		t.Fatalf("seed person D: %v", err)
	}
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO clinical.anthropometry
			(company_id, merchant_id, person_id, admission_id, measured_at, gender, age_days, bb_kg, tb_cm)
		VALUES ($1::uuid, $2::uuid, $3::uuid, NULL, now(), 'laki_laki', 548, 11.0, 88.0)`,
		e.companyID, e.merchantID, personD); err != nil {
		t.Fatalf("seed anthropometry D: %v", err)
	}

	// Level kecamatan (default).
	rec := giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/breakdown?dim=region&level=kecamatan&"+q, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("breakdown kecamatan = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []struct {
			Code        *string `json:"code"`
			Label       string  `json:"label"`
			Level       string  `json:"level"`
			PersonCount float64 `json:"person_count"`
			Indicators  map[string]struct {
				Value       *float64 `json:"value"`
				Numerator   float64  `json:"numerator"`
				Denominator float64  `json:"denominator"`
			} `json:"indicators"`
			ChildrenCount int64 `json:"children_count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.Body.String())
	}
	if len(resp.Data) != 2 {
		t.Fatalf("baris kecamatan = %d, ingin 2 (kecamatan + belum terpetakan): %s", len(resp.Data), rec.Body.String())
	}
	first := resp.Data[0]
	if first.Code == nil || *first.Code != "33.22.01" || first.Label != "Kecamatan Uji" || first.Level != "kecamatan" {
		t.Fatalf("baris pertama = %+v, ingin 33.22.01/Kecamatan Uji/kecamatan", first)
	}
	// 2 person A+B; A stunting → stunting 1/2 = 50.0; 2 desa anak.
	if first.PersonCount != 2 || first.ChildrenCount != 2 {
		t.Fatalf("kecamatan person_count=%v children_count=%v, ingin 2/2", first.PersonCount, first.ChildrenCount)
	}
	ind, ok := first.Indicators["prevalensi_stunting_balita"]
	if !ok || ind.Numerator != 1 || ind.Denominator != 2 || ind.Value == nil || *ind.Value != 50 {
		t.Fatalf("indikator kecamatan = %+v, ingin stunting 1/2 = 50.0", ind)
	}
	unmapped := resp.Data[1]
	if unmapped.Code != nil || unmapped.Label != "Belum terpetakan" || unmapped.PersonCount != 1 {
		t.Fatalf("baris belum terpetakan = %+v", unmapped)
	}

	// Drill ke desa via parent_code.
	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/breakdown?dim=region&level=desa&parent_code=33.22.01&"+q, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("breakdown desa = %d: %s", rec.Code, rec.Body.String())
	}
	resp.Data = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode desa: %v: %s", err, rec.Body.String())
	}
	if len(resp.Data) != 2 {
		t.Fatalf("baris desa = %d, ingin 2: %s", len(resp.Data), rec.Body.String())
	}
	codes := map[string]bool{}
	for _, r := range resp.Data {
		if r.Code == nil || r.PersonCount != 1 {
			t.Fatalf("baris desa = %+v, ingin 1 person per desa", r)
		}
		codes[*r.Code] = true
	}
	if !codes["33.22.01.01"] || !codes["33.22.01.02"] {
		t.Fatalf("kode desa = %v, ingin 33.22.01.01 + 33.22.01.02", codes)
	}

	// Keluarga indikator lain diterima (admission/bumil tanpa data → baris
	// kosong, bukan 400).
	for _, code := range []string{
		"cakupan_antropometri", "mutu_waktu_intervensi",
		"mutu_kepatuhan_dokumentasi", "prevalensi_kek_bumil", "prevalensi_lila_balita",
	} {
		rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
			"/api/v1/quality/gizi/breakdown?dim=region&level=kecamatan&code="+code+"&"+q, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("breakdown code=%s = %d: %s", code, rec.Code, rec.Body.String())
		}
	}

	// dim=unit masih jalan (tanpa admission → baris kosong).
	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/breakdown?dim=unit&"+q, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("breakdown unit = %d: %s", rec.Code, rec.Body.String())
	}

	// Kode di luar daftar → 400 indicator_not_supported_for_breakdown.
	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/breakdown?dim=region&code=kontinuitas_followup_gizi&"+q, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code tidak didukung = %d, ingin 400: %s", rec.Code, rec.Body.String())
	}
	if body := incidentError(t, rec); body != "indicator_not_supported_for_breakdown" {
		t.Fatalf("error = %q, ingin indicator_not_supported_for_breakdown", body)
	}
}

// TestGiziIndicator_RegionsCatalog — katalog wilayah: level kecamatan
// parent 33.22 → 1 baris 33.22.01 (spec §8.1).
func TestGiziIndicator_RegionsCatalog(t *testing.T) {
	e, tok := setupGiziIndicatorEnv(t, "gizi.regions.owner")
	seedGiziRegionFixture(t, e)

	rec := giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/regions?level=kecamatan&parent_code=33.22", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("regions = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []struct {
			Code  string `json:"code"`
			Label string `json:"label"`
			Level string `json:"level"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.Body.String())
	}
	if len(resp.Data) != 1 {
		t.Fatalf("baris regions = %d, ingin 1: %s", len(resp.Data), rec.Body.String())
	}
	r := resp.Data[0]
	if r.Code != "33.22.01" || r.Label != "Kecamatan Uji" || r.Level != "kecamatan" {
		t.Fatalf("regions[0] = %+v, ingin 33.22.01/Kecamatan Uji/kecamatan", r)
	}
}

// TestGiziIndicator_ExportCsv — view=population: BOM + header + jumlah
// baris = kpi+indicators; view=invalid → 400 (spec §8.1).
func TestGiziIndicator_ExportCsv(t *testing.T) {
	e, tok := setupGiziIndicatorEnv(t, "gizi.csv.owner")
	seedGiziRegionFixture(t, e)
	q := giziIndicatorDatesQuery()

	// Jumlah indikator = kpi + indicators dari endpoint population.
	rec := giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/population?"+q, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("population = %d: %s", rec.Code, rec.Body.String())
	}
	var pop struct {
		Data struct {
			Kpi        []any `json:"kpi"`
			Indicators []any `json:"indicators"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pop); err != nil {
		t.Fatalf("decode population: %v", err)
	}
	wantRows := len(pop.Data.Kpi) + len(pop.Data.Indicators)

	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/export.csv?view=population&"+q, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("export.csv = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/csv") {
		t.Fatalf("content-type = %q, ingin text/csv", ct)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "\xEF\xBB\xBF") {
		t.Fatalf("CSV tidak diawali BOM UTF-8")
	}
	lines := strings.Split(strings.TrimPrefix(body, "\xEF\xBB\xBF"), "\n")
	// Header kontrak export (Task 3) + baris data.
	if len(lines) < wantRows+1 {
		t.Fatalf("baris CSV = %d, ingin ≥ %d (header + %d data)", len(lines), wantRows+1, wantRows)
	}
	header := lines[0]
	for _, col := range []string{"indicator_code", "numerator", "denominator", "value", "window", "band_source"} {
		if !strings.Contains(header, col) {
			t.Fatalf("header CSV = %q, tidak memuat %q", header, col)
		}
	}
	dataLines := 0
	for _, l := range lines[1:] {
		if strings.TrimSpace(l) != "" {
			dataLines++
		}
	}
	if dataLines != wantRows {
		t.Fatalf("baris data CSV = %d, ingin %d (kpi+indicators)", dataLines, wantRows)
	}

	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/export.csv?view=invalid&"+q, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("view=invalid = %d, ingin 400", rec.Code)
	}
}

// TestGiziIndicator_DateRangeValidation — 400 hari → rentang_maks_366_hari;
// from>to → date_range_invalid (spec §8.1).
func TestGiziIndicator_DateRangeValidation(t *testing.T) {
	e, tok := setupGiziIndicatorEnv(t, "gizi.range.owner")

	rec := giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/population?date_from=2026-01-01&date_to=2027-02-05", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rentang 400 hari = %d, ingin 400", rec.Code)
	}
	if body := incidentError(t, rec); body != "rentang_maks_366_hari" {
		t.Fatalf("error = %q, ingin rentang_maks_366_hari", body)
	}

	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/population?date_from=2026-05-02&date_to=2026-05-01", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("from>to = %d, ingin 400", rec.Code)
	}
	if body := incidentError(t, rec); body != "date_range_invalid" {
		t.Fatalf("error = %q, ingin date_range_invalid", body)
	}
}

// TestGiziIndicator_RegionFilterDescendant — regresi review iterasi-2/4:
// (a) region_code kecamatan mencakup desa turunan (A+B terhitung, C luar
// window tidak); (b) meta unmapped_region_count = 0 saat filter aktif;
// (c) semua indikator populasi tetap dirender (den 0 → null, bukan hilang);
// (d) region_code unknown → 400 region_code_unknown; (e) export view=region
// level invalid → 400 level_invalid SEBELUM BOM (Content-Type tetap JSON);
// (f) trend_code non-antro → fallback stunting balita (meta echo).
func TestGiziIndicator_RegionFilterDescendant(t *testing.T) {
	e, tok := setupGiziIndicatorEnv(t, "gizi.regionfilter.owner")
	seedGiziRegionFixture(t, e)
	q := giziIndicatorDatesQuery()

	rec := giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/population?"+q+"&region_code=33.22.01", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("population kecamatan = %d: %s", rec.Code, rec.Body.String())
	}
	var pop struct {
		Data struct {
			Indicators []struct {
				Code        string   `json:"code"`
				Value       *float64 `json:"value"`
				Denominator float64  `json:"denominator"`
			} `json:"indicators"`
		} `json:"data"`
		Meta struct {
			PersonCount float64 `json:"person_count"`
			Unmapped    int64   `json:"unmapped_region_count"`
			TrendCode   string  `json:"trend_code"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pop); err != nil {
		t.Fatalf("decode population: %v: %s", err, rec.Body.String())
	}
	// (a) turunan: A (desa .01, stunting) + B (desa .02, normal) terhitung;
	// C (tanpa wilayah, luar window) tidak masuk.
	if pop.Meta.PersonCount != 2 {
		t.Fatalf("person_count kecamatan = %v, ingin 2 (turunan desa .01+.02)", pop.Meta.PersonCount)
	}
	// (b) filter aktif → unmapped 0.
	if pop.Meta.Unmapped != 0 {
		t.Fatalf("unmapped_region_count = %d saat filter aktif, ingin 0", pop.Meta.Unmapped)
	}
	// (c) baris den 0 tetap dirender (60d135d) — set kinerja lengkap.
	if len(pop.Data.Indicators) < 10 {
		t.Fatalf("indicators = %d, ingin ≥ 10 (den 0 tetap dirender)", len(pop.Data.Indicators))
	}

	// (d) region_code unknown → 400 region_code_unknown.
	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/population?"+q+"&region_code=33.99.99", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("region unknown = %d, ingin 400", rec.Code)
	}
	if body := incidentError(t, rec); body != "region_code_unknown" {
		t.Fatalf("error = %q, ingin region_code_unknown", body)
	}

	// (e) export view=region level invalid → 400 level_invalid, JSON murni
	// (validasi SEBELUM BOM — bukan 200 + CSV korup).
	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/export.csv?view=region&level=xyz&"+q, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("export level invalid = %d, ingin 400", rec.Code)
	}
	if body := incidentError(t, rec); body != "level_invalid" {
		t.Fatalf("error = %q, ingin level_invalid", body)
	}
	if ct := rec.Header().Get("Content-Type"); ct == "text/csv; charset=utf-8" {
		t.Fatalf("error level_invalid setelah BOM tertulis (Content-Type %s)", ct)
	}

	// (f) trend_code non-antro → fallback stunting balita (meta echo).
	rec = giziIndicatorRequest(e, tok, "", http.MethodGet,
		"/api/v1/quality/gizi/population?"+q+"&trend_code=mutu_ketepatan_asesmen", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("population trend_code mutu = %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pop); err != nil {
		t.Fatalf("decode population trend_code: %v", err)
	}
	if pop.Meta.TrendCode != "prevalensi_stunting_balita" {
		t.Fatalf("trend_code = %q, ingin fallback prevalensi_stunting_balita", pop.Meta.TrendCode)
	}
}
