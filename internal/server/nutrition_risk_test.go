//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestGiziRiskRules — rules engine risiko D5 (plan 2026-11-13-gizi-nutrition-
// care chunk 3 Task 2, spec §6 vektor LITERAL). Ekspektasi dihitung dari
// definisi kontrak (trigger/level §6 + band migration 000097), bukan output
// kode: (a) MST 3 → sedang; (b) balita bb 7.9→7.8 band bbu sedang → sedang
// (bb_stagnan + zscore_anak); (c) tanpa data → rendah; (d) bumil lila 22.1 +
// hb 10.3 → tinggi; (e) MST 5 → tinggi; (f) mnasf 6 → tinggi; (g) dewasa imt
// 24.8,24.9,24.9 + mst 2 → imt_flatten; (h) override tampil tanpa mengubah
// engine; (i) gate zscore_anak hanya profil balita.
func TestGiziRiskRules(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, userID, token := gzSeedEnv(t, ctx, pool, router, "risk")

	newEpisode := func(t *testing.T, label, profile string) (string, string) {
		t.Helper()
		_, admissionID := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, "gzr-"+label)
		rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "profile": profile,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("episode %s = %d: %s", label, rec.Code, rec.Body.String())
		}
		return admissionID, resp["data"].(map[string]any)["id"].(string)
	}
	getRisk := func(t *testing.T, admissionID string) map[string]any {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-episode?admission_id="+admissionID, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get episode = %d: %s", rec.Code, rec.Body.String())
		}
		risk, _ := resp["risk"].(map[string]any)
		return risk
	}
	// epRowVersion membaca row_version AKTUAL episode dari respons GET —
	// create 2-write (link via trg_touch_row) menaikkan di atas 1, jadi
	// PATCH optimistic-lock tidak boleh hard-code 1.
	epRowVersion := func(t *testing.T, admissionID string) float64 {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-episode?admission_id="+admissionID, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get episode = %d: %s", rec.Code, rec.Body.String())
		}
		return resp["episode"].(map[string]any)["row_version"].(float64)
	}
	hasTrigger := func(t *testing.T, risk map[string]any, code string) bool {
		t.Helper()
		for _, raw := range risk["triggers"].([]any) {
			if tr := raw.(map[string]any); tr["code"] == code {
				return true
			}
		}
		return false
	}
	postAnthro := func(t *testing.T, admissionID string, offset time.Duration, bb float64, extras map[string]any) {
		t.Helper()
		body := map[string]any{
			"admission_id": admissionID,
			"measured_at":  time.Now().Add(-offset).Format(time.RFC3339),
			"bb_kg":        bb, "tb_cm": 158.0,
		}
		if extras != nil {
			body["extras"] = extras
		}
		if rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/anthropometry", token, companyID, merchantID, body); rec.Code != http.StatusCreated {
			t.Fatalf("anthro = %d: %s", rec.Code, rec.Body.String())
		}
	}
	postForm := func(t *testing.T, admissionID, formType string, formData map[string]any) {
		t.Helper()
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/forms", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "form_type": formType, "form_data": formData,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("form %s = %d: %s", formType, rec.Code, rec.Body.String())
		}
	}
	rulesSnapshot := func(t *testing.T, admissionID string) (int, int, string, map[string]any) {
		t.Helper()
		var n, score, maxScore int
		var interp, payloadRaw string
		if err := pool.QueryRow(ctx,
			`SELECT (SELECT count(*) FROM clinical.nutrition_screening_result
			   WHERE admission_id = $1::uuid AND instrument = 'rules'),
			       score, max_score, interpretation, payload::text
			 FROM clinical.nutrition_screening_result
			 WHERE admission_id = $1::uuid AND instrument = 'rules'`,
			admissionID).Scan(&n, &score, &maxScore, &interp, &payloadRaw); err != nil || n != 1 {
			t.Fatalf("rules snapshot rows=%d (%v), want 1", n, err)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(payloadRaw), &payload); err != nil {
			t.Fatalf("payload %s: %v", payloadRaw, err)
		}
		return score, maxScore, interp, payload
	}

	t.Run("a mst 3 sedang", func(t *testing.T) {
		admissionID, _ := newEpisode(t, "a", "dewasa")
		postForm(t, admissionID, "ases_gizi_skrining", gzMSTForm(3))
		risk := getRisk(t, admissionID)
		if risk["level"] != "sedang" || !hasTrigger(t, risk, "mst") {
			t.Fatalf("(a) risk = %v, want sedang + mst", risk)
		}
		// Hook skrining menulis snapshot rules dalam tx yang sama.
		score, maxScore, interp, payload := rulesSnapshot(t, admissionID)
		// max_score 10 sejak rules anak (plan 2026-11-18-anak-a1-1-be Task 3).
		if score != 1 || maxScore != 10 || interp != "sedang" {
			t.Fatalf("(a) snapshot = %d/%d/%s, want 1/10/sedang", score, maxScore, interp)
		}
		if payload["reason"] == "" || payload["triggers"] == nil {
			t.Fatalf("(a) payload = %v, want triggers+reason", payload)
		}
	})

	t.Run("b balita stagnan zscore sedang", func(t *testing.T) {
		gzSeedBBURef(t, ctx, pool) // z(7.9)=-2.10, z(7.8)=-2.20 → band gizi_kurang (sedang)
		personID, admissionID := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "gzrb")
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "profile": "balita",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("episode balita = %d: %s", rec.Code, rec.Body.String())
		}
		postAnthro(t, admissionID, 24*time.Hour, 7.9, nil)
		postAnthro(t, admissionID, 0, 7.8, nil)
		risk := getRisk(t, admissionID)
		if risk["level"] != "sedang" || !hasTrigger(t, risk, "bb_stagnan") || !hasTrigger(t, risk, "zscore_anak") {
			t.Fatalf("(b) risk = %v, want sedang + bb_stagnan + zscore_anak", risk)
		}
		score, _, interp, _ := rulesSnapshot(t, admissionID)
		if score != 2 || interp != "sedang" { // bb_stagnan + zscore_anak
			t.Fatalf("(b) snapshot = score %d interp %s, want 2/sedang", score, interp)
		}
		_ = personID
	})

	t.Run("c tanpa data rendah", func(t *testing.T) {
		admissionID, _ := newEpisode(t, "c", "dewasa")
		risk := getRisk(t, admissionID)
		if risk["level"] != "rendah" || len(risk["triggers"].([]any)) != 0 {
			t.Fatalf("(c) risk = %v, want rendah tanpa trigger", risk)
		}
	})

	t.Run("d bumil lila hb tinggi", func(t *testing.T) {
		admissionID, _ := newEpisode(t, "d", "bumil")
		postAnthro(t, admissionID, time.Hour, 60.0, map[string]any{"lila_cm": 22.1})
		postForm(t, admissionID, "asuhan_gizi", map[string]any{"sections": map[string]any{
			"biokimia": []map[string]any{{"item": "hb", "nilai": 10.3}},
		}})
		risk := getRisk(t, admissionID)
		if risk["level"] != "tinggi" || !hasTrigger(t, risk, "lila_kek") || !hasTrigger(t, risk, "hb_rendah") {
			t.Fatalf("(d) risk = %v, want tinggi + lila_kek + hb_rendah", risk)
		}
	})

	t.Run("e mst 5 tinggi", func(t *testing.T) {
		admissionID, _ := newEpisode(t, "e", "dewasa")
		postForm(t, admissionID, "ases_gizi_skrining", gzMSTForm(5))
		risk := getRisk(t, admissionID)
		if risk["level"] != "tinggi" {
			t.Fatalf("(e) risk = %v, want tinggi", risk)
		}
	})

	t.Run("f mnasf 6 tinggi", func(t *testing.T) {
		admissionID, _ := newEpisode(t, "f", "lansia")
		postForm(t, admissionID, "ases_gizi_mnasf", gzMnasfForm(6, "malnutrisi"))
		risk := getRisk(t, admissionID)
		if risk["level"] != "tinggi" || !hasTrigger(t, risk, "mnasf") {
			t.Fatalf("(f) risk = %v, want tinggi + mnasf", risk)
		}
	})

	t.Run("g dewasa imt flatten", func(t *testing.T) {
		admissionID, _ := newEpisode(t, "g", "dewasa")
		// imt: 62/1.58²=24.8; 62.2/1.58²=24.9 (dua kali → pasangan |Δ|<=0,1).
		postAnthro(t, admissionID, 72*time.Hour, 62.0, nil)
		postAnthro(t, admissionID, 48*time.Hour, 62.2, nil)
		postAnthro(t, admissionID, 24*time.Hour, 62.2, nil)
		postForm(t, admissionID, "ases_gizi_skrining", gzMSTForm(2))
		risk := getRisk(t, admissionID)
		if !hasTrigger(t, risk, "imt_flatten") || risk["level"] != "sedang" {
			t.Fatalf("(g) risk = %v, want sedang + imt_flatten", risk)
		}
	})

	t.Run("h override tanpa ubah engine", func(t *testing.T) {
		admissionID, episodeID := newEpisode(t, "h", "dewasa")
		risk := getRisk(t, admissionID)
		if risk["level"] != "rendah" || risk["override"] != nil {
			t.Fatalf("(h) awal = %v, want rendah tanpa override", risk)
		}
		rec, _ := cfDo(t, router, http.MethodPatch, "/api/v1/clinical/nutrition-episode/"+episodeID, token, companyID, merchantID, map[string]any{
			"row_version": epRowVersion(t, admissionID), "risk_override": "tinggi",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("patch override = %d: %s", rec.Code, rec.Body.String())
		}
		risk = getRisk(t, admissionID)
		if risk["override"] != "tinggi" || risk["level"] != "rendah" {
			t.Fatalf("(h) risk = %v, want override tinggi + engine rendah", risk)
		}
		if _, _, interp, _ := rulesSnapshot(t, admissionID); interp != "rendah" {
			t.Fatalf("(h) snapshot interp = %s, want rendah (engine tak berubah)", interp)
		}
	})

	t.Run("i gate zscore_anak", func(t *testing.T) {
		admissionID, episodeID := newEpisode(t, "i", "dewasa")
		// Ref bbu sintetis sudah di-seed subtest (b) — DB satu pool; INSERT
		// kedua bentrok unique (indicator, gender, x, source_version).
		// Baris antropometri band anak disisipkan langsung SQL (kontrak):
		// trigger snapshot menghitung z -2.20 + band gizi_kurang (sedang).
		if _, err := pool.Exec(ctx, `
			INSERT INTO clinical.anthropometry
				(company_id, merchant_id, person_id, admission_id, measured_at,
				 gender, age_days, bb_kg, tb_cm, source_ref, created_by)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, now(), 'laki_laki',
			        548, 7.8, 75.0, 'gizi_tab', $5::uuid)`,
			companyID, merchantID, personOfAdmission(t, ctx, pool, admissionID), admissionID, userID); err != nil {
			t.Fatalf("insert anthro SQL: %v", err)
		}
		// Episode dewasa → gate: zscore_anak TIDAK aktif.
		risk := getRisk(t, admissionID)
		if hasTrigger(t, risk, "zscore_anak") {
			t.Fatalf("(i) dewasa risk = %v, want tanpa zscore_anak", risk)
		}
		// Episode sama, profil balita → trigger aktif.
		rec, _ := cfDo(t, router, http.MethodPatch, "/api/v1/clinical/nutrition-episode/"+episodeID, token, companyID, merchantID, map[string]any{
			"row_version": epRowVersion(t, admissionID), "profile": "balita",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("patch profil = %d: %s", rec.Code, rec.Body.String())
		}
		risk = getRisk(t, admissionID)
		if !hasTrigger(t, risk, "zscore_anak") || risk["level"] != "sedang" {
			t.Fatalf("(i) balita risk = %v, want sedang + zscore_anak", risk)
		}
	})

	t.Run("risk terisi", func(t *testing.T) {
		// Kontrak TestGiziNutritionEpisodeAPI +sub: struktur risk GET lengkap.
		admissionID, _ := newEpisode(t, "rt", "dewasa")
		postForm(t, admissionID, "ases_gizi_skrining", gzMSTForm(2))
		risk := getRisk(t, admissionID)
		for _, key := range []string{"level", "override", "triggers", "reason"} {
			if _, ok := risk[key]; !ok {
				t.Fatalf("risk tanpa key %s: %v", key, risk)
			}
		}
		if risk["level"] != "sedang" {
			t.Fatalf("risk terisi = %v, want sedang", risk)
		}
	})
}

// gzSeedAnakCurve inserts ONE synthetic growth_curve row (l=1) for the anak
// rules tests — z = (val/m - 1)/s by the LMS definition (gender laki_laki).
func gzSeedAnakCurve(t *testing.T, ctx context.Context, pool *pgxpool.Pool, indicator string, x int64, m, s float64) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO ref.growth_curve (indicator, gender, x_kind, x, l, m, s, source_name, source_version, source_url, downloaded_at)
		VALUES ($1, 'laki_laki', 'age_days', $2, 1, $3, $4, 'sintetis', 'gz-anak-test', 'http://test.local/sintetis', now())`,
		indicator, x, m, s); err != nil {
		t.Fatalf("seed ref %s: %v", indicator, err)
	}
}

// gzSeedAnakAge inserts a male person with birth_date = today-ageDays days
// and an outpatient admission (pola gzSeedBalita dengan usia param).
func gzSeedAnakAge(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, token, companyID, merchantID, label string, ageDays int) (string, string) {
	t.Helper()
	birth := time.Now().AddDate(0, 0, -ageDays).Format("2006-01-02")
	var personID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO core.person (company_id, full_name, gender, birth_date) VALUES ($1, $2, 'male', $3) RETURNING id::text",
		companyID, "Gizi Anak "+label, birth).Scan(&personID); err != nil {
		t.Fatalf("seed anak person: %v", err)
	}
	admissionID, _ := seedAuditPersonAdmission(t, ctx, pool, router, token, companyID, merchantID, personID, "gza-"+label)
	return personID, admissionID
}

// TestNutritionRiskAnak — rules anak (plan 2026-11-18-anak-a1-1-be Task 3,
// D-KA-12; ekspektasi z dihitung dari rumus LMS fixture, bukan output kode).
// Fixture anak 84 bln (age_days 2557, sinkron am = floor/30.4375): tbu ref
// m=120 s=0.02 (z(120)=0.00, z(118.8)=-0.50 → Δ=-0.50 ≤ tbuMenurunDelta);
// imtu ref m=16 s=0.1 (z(12.5)=-2.19 <-2, z(12.8)=-0.20). Gate: balita
// <61 bln & dewasa TIDAK memicu; snapshot 'rules' max_score 10.
func TestNutritionRiskAnak(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "riskanak")

	newAnakEpisode := func(t *testing.T, label string) string {
		t.Helper()
		_, admissionID := gzSeedAnakAge(t, ctx, pool, router, token, companyID, merchantID, label, 2557)
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "profile": "anak",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("episode anak %s = %d: %s", label, rec.Code, rec.Body.String())
		}
		return admissionID
	}
	postAnthro := func(t *testing.T, admissionID string, offset time.Duration, bb, tb float64) {
		t.Helper()
		body := map[string]any{
			"admission_id": admissionID,
			"measured_at":  time.Now().Add(-offset).Format(time.RFC3339),
			"bb_kg":        bb, "tb_cm": tb,
		}
		if rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/anthropometry", token, companyID, merchantID, body); rec.Code != http.StatusCreated {
			t.Fatalf("anthro = %d: %s", rec.Code, rec.Body.String())
		}
	}
	getRisk := func(t *testing.T, admissionID string) map[string]any {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-episode?admission_id="+admissionID, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get episode = %d: %s", rec.Code, rec.Body.String())
		}
		risk, _ := resp["risk"].(map[string]any)
		return risk
	}
	hasTrigger := func(t *testing.T, risk map[string]any, code string) bool {
		t.Helper()
		for _, raw := range risk["triggers"].([]any) {
			if tr := raw.(map[string]any); tr["code"] == code {
				return true
			}
		}
		return false
	}
	rulesRow := func(t *testing.T, admissionID string) (int, int, string) {
		t.Helper()
		var score, maxScore int
		var interp string
		if err := pool.QueryRow(ctx,
			`SELECT score, max_score, interpretation FROM clinical.nutrition_screening_result
			 WHERE admission_id = $1::uuid AND instrument = 'rules'`,
			admissionID).Scan(&score, &maxScore, &interp); err != nil {
			t.Fatalf("rules snapshot: %v", err)
		}
		return score, maxScore, interp
	}

	// (a) anak 84 bln: tbu 120→118.8 → Δ z = -0.50 ≤ -0.5 → tbu_menurun;
	// imtu 12.5→12.8 → Δ +1.99 & terakhir -0.20 → TANPA imtu_buruk.
	gzSeedAnakCurve(t, ctx, pool, "tbu", 2557, 120, 0.02)
	gzSeedAnakCurve(t, ctx, pool, "imtu", 2557, 16, 0.1)
	a := newAnakEpisode(t, "a")
	postAnthro(t, a, 24*time.Hour, 18.0, 120.0)
	postAnthro(t, a, 0, 18.0, 118.8)
	risk := getRisk(t, a)
	if !hasTrigger(t, risk, "tbu_menurun") {
		t.Fatalf("(a) risk = %v, want tbu_menurun", risk)
	}
	if hasTrigger(t, risk, "imtu_buruk") {
		t.Fatalf("(a) risk = %v, want tanpa imtu_buruk", risk)
	}
	score, maxScore, interp := rulesRow(t, a)
	if maxScore != 10 || interp != "sedang" {
		t.Fatalf("(a) rules = %d/%d/%s, want max 10 sedang", score, maxScore, interp)
	}

	// (b) imtu_buruk via z IMT/U terbaru < -2 (ATAU-branch): imt 12.5 dua
	// kali → z -2.19 < -2 (Δ 0 tak memicu delta-branch).
	b := newAnakEpisode(t, "b")
	postAnthro(t, b, 24*time.Hour, 18.0, 120.0)
	postAnthro(t, b, 0, 18.0, 120.0)
	risk = getRisk(t, b)
	if !hasTrigger(t, risk, "imtu_buruk") || hasTrigger(t, risk, "tbu_menurun") {
		t.Fatalf("(b) risk = %v, want imtu_buruk tanpa tbu_menurun", risk)
	}

	// (c) gate balita <61 bln: tbu ref di x=548 (m=75 s=0.02), z 0→-0.67
	// (Δ ≤ -0.5) TAPI usia 18 bln < 61 → TANPA tbu_menurun.
	gzSeedAnakCurve(t, ctx, pool, "tbu", 548, 75, 0.02)
	_, cAdm := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "gate")
	rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
		"admission_id": cAdm, "profile": "balita",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("episode balita = %d: %s", rec.Code, rec.Body.String())
	}
	postAnthro(t, cAdm, 24*time.Hour, 9.0, 75.0)
	postAnthro(t, cAdm, 0, 9.2, 74.0)
	risk = getRisk(t, cAdm)
	if hasTrigger(t, risk, "tbu_menurun") || hasTrigger(t, risk, "imtu_buruk") {
		t.Fatalf("(c) balita <61 bln risk = %v, want tanpa rules anak", risk)
	}

	// (d) dewasa: tanpa age_days (DOB NULL) → seri z anak tak pernah ada.
	_, dAdm := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, "gzkad")
	rec, _ = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
		"admission_id": dAdm, "profile": "dewasa",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("episode dewasa = %d: %s", rec.Code, rec.Body.String())
	}
	postAnthro(t, dAdm, 24*time.Hour, 62.0, 158.0)
	postAnthro(t, dAdm, 0, 60.0, 157.0)
	risk = getRisk(t, dAdm)
	if hasTrigger(t, risk, "tbu_menurun") || hasTrigger(t, risk, "zscore_anak") {
		t.Fatalf("(d) dewasa risk = %v, want tanpa rules anak", risk)
	}
}

// personOfAdmission membaca person_id admission untuk fixture SQL langsung.
func personOfAdmission(t *testing.T, ctx context.Context, pool *pgxpool.Pool, admissionID string) string {
	t.Helper()
	var personID string
	if err := pool.QueryRow(ctx,
		"SELECT person_id::text FROM operations.admission WHERE id = $1::uuid", admissionID).
		Scan(&personID); err != nil {
		t.Fatalf("person admission: %v", err)
	}
	return personID
}

// TestEvaluateGiziRiskHbTrimester — hb_rendah trimester-aware (plan
// 2026-11-16-gizi-maternal-1-be-hook Task 3, spec §5): cutoff <10,5 bila mgg
// extras antropometri terbaru 14–27 (t2), tetap <11 bila mgg 8 (t1).
// Ekspektasi: hb 10,8+mgg 20 → tanpa hb_rendah (10,8 ≥ 10,5); hb 10,8+mgg 8
// → hb_rendah (10,8 < 11); hb 10,2+mgg 20 → hb_rendah (10,2 < 10,5).
func TestEvaluateGiziRiskHbTrimester(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "riskhb")

	newBumilEpisode := func(t *testing.T, label string) string {
		t.Helper()
		_, admissionID := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, "gzrh-"+label)
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "profile": "bumil",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("episode %s = %d: %s", label, rec.Code, rec.Body.String())
		}
		return admissionID
	}
	postAnthroMgg := func(t *testing.T, admissionID string, mgg float64) {
		t.Helper()
		body := map[string]any{
			"admission_id": admissionID,
			"measured_at":  time.Now().Format(time.RFC3339),
			"bb_kg":        60.0, "tb_cm": 158.0,
			"extras": map[string]any{"mgg": mgg},
		}
		if rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/anthropometry", token, companyID, merchantID, body); rec.Code != http.StatusCreated {
			t.Fatalf("anthro mgg %.0f = %d: %s", mgg, rec.Code, rec.Body.String())
		}
	}
	postHb := func(t *testing.T, admissionID string, hb float64) {
		t.Helper()
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/forms", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "form_type": "asuhan_gizi",
			"form_data": map[string]any{"sections": map[string]any{
				"biokimia": []map[string]any{{"item": "hb", "nilai": hb}},
			}},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("form asuhan_gizi hb %.1f = %d: %s", hb, rec.Code, rec.Body.String())
		}
	}
	hasHbRendah := func(t *testing.T, admissionID string) bool {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-episode?admission_id="+admissionID, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get episode = %d: %s", rec.Code, rec.Body.String())
		}
		risk, _ := resp["risk"].(map[string]any)
		for _, raw := range risk["triggers"].([]any) {
			if tr := raw.(map[string]any); tr["code"] == "hb_rendah" {
				return true
			}
		}
		return false
	}

	// (a) hb 10,8 + mgg 20 (t2, cutoff 10,5) → TANPA hb_rendah.
	a := newBumilEpisode(t, "a")
	postAnthroMgg(t, a, 20)
	postHb(t, a, 10.8)
	if hasHbRendah(t, a) {
		t.Fatalf("(a) hb 10.8 mgg 20 = ada hb_rendah, want tidak ada")
	}

	// (b) hb 10,8 + mgg 8 (t1, cutoff 11) → hb_rendah.
	b := newBumilEpisode(t, "b")
	postAnthroMgg(t, b, 8)
	postHb(t, b, 10.8)
	if !hasHbRendah(t, b) {
		t.Fatalf("(b) hb 10.8 mgg 8 = tanpa hb_rendah, want ada")
	}

	// (c) hb 10,2 + mgg 20 (t2) → hb_rendah.
	c := newBumilEpisode(t, "c")
	postAnthroMgg(t, c, 20)
	postHb(t, c, 10.2)
	if !hasHbRendah(t, c) {
		t.Fatalf("(c) hb 10.2 mgg 20 = tanpa hb_rendah, want ada")
	}
}

// TestNutritionRiskBalitaHb — rule anemia balita (plan 2026-11-19-gizi-
// balita-1-be Task 3, D-BT-02): hb_rendah balita HANYA bila usia efektif
// am = floor(age_days/30.4375) di 6–59 bln DAN Hb < 11 → level sedang.
// Ekspektasi dari kontrak: (d) balita 548 hari = 18 bln, Hb 9.8 → pemicu
// hb_rendah sedang label "Hb < 11 g/dL (balita 6–59 bln)"; (e) Hb 11.5
// (≥ 11) → tanpa pemicu; (f) balita 122 hari = 4 bln (< 6), Hb 9.8 →
// tanpa pemicu (gate 6–59). Cabang bumil trimester tak tersentuh
// (TestEvaluateGiziRiskHbTrimester).
func TestNutritionRiskBalitaHb(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "riskhbb")

	newBalita := func(t *testing.T, label string, ageDays int) string {
		t.Helper()
		_, admissionID := gzSeedAnakAge(t, ctx, pool, router, token, companyID, merchantID, label, ageDays)
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "profile": "balita",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("episode %s = %d: %s", label, rec.Code, rec.Body.String())
		}
		return admissionID
	}
	postAnthro := func(t *testing.T, admissionID string) {
		t.Helper()
		body := map[string]any{
			"admission_id": admissionID,
			"measured_at":  time.Now().Format(time.RFC3339),
			"bb_kg":        9.0, "tb_cm": 75.0,
		}
		if rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/anthropometry", token, companyID, merchantID, body); rec.Code != http.StatusCreated {
			t.Fatalf("anthro = %d: %s", rec.Code, rec.Body.String())
		}
	}
	postHb := func(t *testing.T, admissionID string, hb float64) {
		t.Helper()
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/forms", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "form_type": "asuhan_gizi",
			"form_data": map[string]any{"sections": map[string]any{
				"biokimia": []map[string]any{{"item": "hb", "nilai": hb}},
			}},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("form asuhan_gizi hb %.1f = %d: %s", hb, rec.Code, rec.Body.String())
		}
	}
	getRisk := func(t *testing.T, admissionID string) map[string]any {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-episode?admission_id="+admissionID, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get episode = %d: %s", rec.Code, rec.Body.String())
		}
		risk, _ := resp["risk"].(map[string]any)
		return risk
	}
	hbTrigger := func(t *testing.T, risk map[string]any) map[string]any {
		t.Helper()
		for _, raw := range risk["triggers"].([]any) {
			if tr := raw.(map[string]any); tr["code"] == "hb_rendah" {
				return tr
			}
		}
		return nil
	}

	// (d) balita 18 bln + Hb 9.8 → hb_rendah sedang.
	d := newBalita(t, "hb18", 548)
	postAnthro(t, d)
	postHb(t, d, 9.8)
	risk := getRisk(t, d)
	tr := hbTrigger(t, risk)
	if tr == nil || risk["level"] != "sedang" || tr["risk"] != "sedang" ||
		tr["label"] != "Hb < 11 g/dL (balita 6–59 bln)" {
		t.Fatalf("(d) risk = %v, want hb_rendah sedang label balita", risk)
	}

	// (e) balita 18 bln + Hb 11.5 → tanpa pemicu.
	e := newBalita(t, "hbok", 548)
	postAnthro(t, e)
	postHb(t, e, 11.5)
	if risk = getRisk(t, e); hbTrigger(t, risk) != nil {
		t.Fatalf("(e) risk = %v, want tanpa hb_rendah (Hb 11.5)", risk)
	}

	// (f) balita 4 bln + Hb 9.8 → tanpa pemicu (di luar 6–59).
	f := newBalita(t, "hb4", 122)
	postAnthro(t, f)
	postHb(t, f, 9.8)
	if risk = getRisk(t, f); hbTrigger(t, risk) != nil {
		t.Fatalf("(f) risk = %v, want tanpa hb_rendah (usia 4 bln)", risk)
	}
}

// gziDeterminantTrigger cari trigger by code, return map-nya (nil bila tak ada).
func gziDeterminantTrigger(t *testing.T, risk map[string]any, code string) map[string]any {
	t.Helper()
	raw, ok := risk["triggers"].([]any)
	if !ok {
		return nil
	}
	for _, tr := range raw {
		if m, ok := tr.(map[string]any); ok && m["code"] == code {
			return m
		}
	}
	return nil
}

// gziSeedWash INSERT clinical.person_environment_context dengan baseline
// "baik" (sumber pipa, jamban_sendiri+tangki_septik, semua boolean true) —
// field di `edits` menimpa nilai baseline per kolom (definisi buruk/cukup
// literal spec §6.6).
func gziSeedWash(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID, personID string, edits map[string]any) {
	t.Helper()
	vals := map[string]any{
		"sumber_air_minum": "pipa", "jamban": "jamban_sendiri",
		"jamban_penampung": "tangki_septik", "kloset_anti_vektor": true,
		"olah_air_rebus": true, "olah_air_endap_saring": true, "olah_air_wadah_aman": true,
		"ctps_tempat": true, "ctps_air_mengalir": true, "ctps_sabun": true,
		"sampah_tidak_serakan": true, "sampah_tempat_tertutup": true, "sampah_pilah": true,
		"sampah_tidak_bakar": true, "sampah_tidak_buang_sungai": true,
		"limbah_tidak_genangan": true, "limbah_saluran_kedap": true, "limbah_sumur_resapan": true,
	}
	for k, v := range edits {
		vals[k] = v
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO clinical.person_environment_context
		  (company_id, person_id, sumber_air_minum, jamban, jamban_penampung,
		   kloset_anti_vektor, olah_air_rebus, olah_air_endap_saring, olah_air_wadah_aman,
		   ctps_tempat, ctps_air_mengalir, ctps_sabun,
		   sampah_tidak_serakan, sampah_tempat_tertutup, sampah_pilah,
		   sampah_tidak_bakar, sampah_tidak_buang_sungai,
		   limbah_tidak_genangan, limbah_saluran_kedap, limbah_sumur_resapan,
		   source_ref, recorded_at, recorded_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,'test',now(),'00000000-0000-0000-0000-000000000000')
		ON CONFLICT (company_id, person_id) DO NOTHING`,
		companyID, personID,
		vals["sumber_air_minum"], vals["jamban"], vals["jamban_penampung"],
		vals["kloset_anti_vektor"], vals["olah_air_rebus"], vals["olah_air_endap_saring"], vals["olah_air_wadah_aman"],
		vals["ctps_tempat"], vals["ctps_air_mengalir"], vals["ctps_sabun"],
		vals["sampah_tidak_serakan"], vals["sampah_tempat_tertutup"], vals["sampah_pilah"],
		vals["sampah_tidak_bakar"], vals["sampah_tidak_buang_sungai"],
		vals["limbah_tidak_genangan"], vals["limbah_saluran_kedap"], vals["limbah_sumur_resapan"]); err != nil {
		t.Fatalf("seed wash: %v", err)
	}
}

// gziSeedDiagnosis INSERT clinical.diagnosis satu baris (kolom NOT NULL
// minimal) untuk person admission terkait.
func gziSeedDiagnosis(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID, merchantID, userID, admissionID, conceptID, code, display string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO clinical.diagnosis
		  (company_id, merchant_id, admission_id, dx_role, concept_id,
		   primary_system, primary_code, primary_display, created_by)
		VALUES ($1,$2,$3,'primary',$4,'icd10',$5,$6,$7)`,
		companyID, merchantID, admissionID, conceptID, code, display, userID); err != nil {
		t.Fatalf("seed diagnosis %s: %v", code, err)
	}
}

// Konsep/system uji determinan (test DB hanya migrations — tanpa seed
// katalog, jadi fixture insert sendiri). gziConceptDx = konsep diagnosis,
// gziConceptEdu = konsep pendidikan display 'S1'.
const (
	gziSystemID   = "00000000-0000-0000-0002-000000000099"
	gziConceptDx  = "00000000-0000-0000-0003-000000000098"
	gziConceptEdu = "00000000-0000-0000-0003-000000000099"
	gziPayerID    = "00000000-0000-0000-0013-000000000099"
)

func gziSeedConcepts(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO terminology.code_system (id, system_uri, name, version)
		VALUES ($1,'urn:test:gizi-det','gizi-det-test','1.0')
		ON CONFLICT (id) DO NOTHING`, gziSystemID); err != nil {
		t.Fatalf("seed code_system: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO terminology.concept (id, code_system_id, code, display)
		VALUES ($1,$2,'DX-TEST','Test'), ($3,$2,'EDU-TEST-S1','S1')
		ON CONFLICT (id) DO NOTHING`, gziConceptDx, gziSystemID, gziConceptEdu); err != nil {
		t.Fatalf("seed concept: %v", err)
	}
}

// gziSeedPayer payer self_pay untuk test penjamin admission terakhir.
func gziSeedPayer(t *testing.T, ctx context.Context, pool *pgxpool.Pool, companyID, merchantID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO core.payer (id, company_id, merchant_id, code, name, payer_type)
		VALUES ($1,$2,$3,'UMUM-TEST','Pasien Umum','self_pay')
		ON CONFLICT (id) DO NOTHING`, gziPayerID, companyID, merchantID); err != nil {
		t.Fatalf("seed payer: %v", err)
	}
}

// TestGiziDeterminantWash — trigger wash_buruk 3 kondisi literal §6.6 +
// tanpa-baris + baik + cukup (cukup BUKAN pemicu). Profil dewasa (tanpa DOB)
// supaya domain imunisasi tidak ikut; person tanpa diagnosis → sos-ek/infeksi
// tidak aktif, jadi level murni dari WASH.
func TestGiziDeterminantWash(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "detwash")

	newEpisode := func(t *testing.T, label string) string {
		t.Helper()
		_, admissionID := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, "gdw-"+label)
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "profile": "dewasa"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("episode %s = %d", label, rec.Code)
		}
		return admissionID
	}
	getRisk := func(t *testing.T, admissionID string) map[string]any {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-episode?admission_id="+admissionID, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get risk = %d: %s", rec.Code, rec.Body.String())
		}
		return resp["risk"].(map[string]any)
	}

	cases := []struct {
		name  string
		edits map[string]any
		seed  bool
		buruk bool
		level string
	}{
		{"a sumber air tak terlindungi", map[string]any{"sumber_air_minum": "sungai_mata_air_tak_terlindungi"}, true, true, "sedang"},
		{"b jamban sembarangan", map[string]any{"jamban": "sembarangan", "jamban_penampung": nil}, true, true, "sedang"},
		{"c olah air rebus+wadah false", map[string]any{"olah_air_rebus": false, "olah_air_wadah_aman": false}, true, true, "sedang"},
		{"d wash baik", nil, true, false, "rendah"},
		{"e tanpa baris context", nil, false, false, "rendah"},
		{"f wash cukup bukan pemicu", map[string]any{"kloset_anti_vektor": false}, true, false, "rendah"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			admissionID := newEpisode(t, fmt.Sprintf("c%d", i))
			if tc.seed {
				personID := personOfAdmission(t, ctx, pool, admissionID)
				gziSeedWash(t, ctx, pool, companyID, personID, tc.edits)
			}
			risk := getRisk(t, admissionID)
			tr := gziDeterminantTrigger(t, risk, "wash_buruk")
			if tc.buruk && tr == nil {
				t.Fatalf("(%s) risk = %v, want wash_buruk", tc.name, risk)
			}
			if !tc.buruk && tr != nil {
				t.Fatalf("(%s) risk = %v, want tanpa wash_buruk", tc.name, risk)
			}
			if tc.buruk && tr["label"] != "WASH buruk" {
				t.Fatalf("(%s) label = %v, want 'WASH buruk'", tc.name, tr["label"])
			}
			if risk["level"] != tc.level {
				t.Fatalf("(%s) level = %v, want %s", tc.name, risk["level"], tc.level)
			}
		})
	}
}

// TestGiziDeterminantInfeksiSosEk — infeksi aktif (A/B ≤30 hari) label
// "Infeksi: {display} aktif"; riwayat (A/B >30 hari ≤1 tahun) display-only
// label "Infeksi riwayat" TANPA nama diagnosis; sos_ek_rentan = admission
// terakhir primary_payer_id IS NULL dengan label "Sos-ek: umum · {pendidikan}"
// / "Sos-ek: umum" (pendidikan kosong). Ekspektasi dihitung dari definisi
// §6.6, bukan output kode.
func TestGiziDeterminantInfeksiSosEk(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, userID, token := gzSeedEnv(t, ctx, pool, router, "detinf")
	gziSeedConcepts(t, ctx, pool)
	gziSeedPayer(t, ctx, pool, companyID, merchantID)

	newEpisode := func(t *testing.T, label string) string {
		t.Helper()
		_, admissionID := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, "gdi-"+label)
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "profile": "dewasa"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("episode %s = %d", label, rec.Code)
		}
		return admissionID
	}
	getRisk := func(t *testing.T, admissionID string) map[string]any {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-episode?admission_id="+admissionID, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get risk = %d: %s", rec.Code, rec.Body.String())
		}
		return resp["risk"].(map[string]any)
	}

	// (a) infeksi aktif: dx A09 hari ini (admission_at sekarang < 30 hari) →
	// pemicu "Infeksi: Diare aktif" + level sedang; admission tanpa penjamin
	// (payer di-NULL-kan — fixture cfSeedAdmission selalu set self_pay) →
	// sos-ek ikut terdeteksi (pendidikan kosong → "Sos-ek: umum").
	a := newEpisode(t, "a")
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET primary_payer_id = NULL WHERE id = $1::uuid`, a); err != nil {
		t.Fatalf("null-kan payer: %v", err)
	}
	gziSeedDiagnosis(t, ctx, pool, companyID, merchantID, userID, a, gziConceptDx, "A09", "Diare")
	risk := getRisk(t, a)
	if tr := gziDeterminantTrigger(t, risk, "infeksi_aktif"); tr == nil || tr["label"] != "Infeksi: Diare aktif" {
		t.Fatalf("(a) risk = %v, want infeksi_aktif 'Infeksi: Diare aktif'", risk)
	}
	if tr := gziDeterminantTrigger(t, risk, "sos_ek_rentan"); tr == nil || tr["label"] != "Sos-ek: umum" {
		t.Fatalf("(a) sos-ek = %v, want 'Sos-ek: umum'", risk["triggers"])
	}
	if risk["level"] != "sedang" {
		t.Fatalf("(a) level = %v, want sedang", risk["level"])
	}

	// (b) infeksi riwayat: admission_at 200 hari lalu (dalam 1 tahun) →
	// display-only "Infeksi riwayat" (tanpa nama diagnosis); penjamin diisi
	// (payer seed self_pay) → TANPA sos-ek → level tetap rendah (display-only
	// tidak menaikkan level).
	b := newEpisode(t, "b")
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET admission_at = now() - interval '200 days', primary_payer_id = $2::uuid WHERE id = $1::uuid`, b, gziPayerID); err != nil {
		t.Fatalf("set admission lama+payer: %v", err)
	}
	gziSeedDiagnosis(t, ctx, pool, companyID, merchantID, userID, b, gziConceptDx, "B01", "Tifoid")
	risk = getRisk(t, b)
	tr := gziDeterminantTrigger(t, risk, "infeksi_riwayat")
	if tr == nil || tr["label"] != "Infeksi riwayat" || tr["display_only"] != true {
		t.Fatalf("(b) risk = %v, want infeksi_riwayat display-only 'Infeksi riwayat'", risk)
	}
	if gziDeterminantTrigger(t, risk, "infeksi_aktif") != nil {
		t.Fatalf("(b) risk = %v, want tanpa infeksi_aktif", risk)
	}
	if gziDeterminantTrigger(t, risk, "sos_ek_rentan") != nil {
		t.Fatalf("(b) risk = %v, want tanpa sos_ek_rentan (payer terisi)", risk)
	}
	if risk["level"] != "rendah" {
		t.Fatalf("(b) level = %v, want rendah (riwayat display-only)", risk["level"])
	}

	// (c) sos-ek dengan pendidikan: dx non-A/B (E11) → tanpa infeksi; person
	// education EDU-S1 (display seed 'S1') + payer NULL → label
	// "Sos-ek: umum · S1", level sedang.
	c := newEpisode(t, "c")
	personC := personOfAdmission(t, ctx, pool, c)
	if _, err := pool.Exec(ctx, `UPDATE core.person SET education_concept_id = $2::uuid WHERE id = $1::uuid`, personC, gziConceptEdu); err != nil {
		t.Fatalf("set pendidikan: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET primary_payer_id = NULL WHERE id = $1::uuid`, c); err != nil {
		t.Fatalf("null-kan payer: %v", err)
	}
	gziSeedDiagnosis(t, ctx, pool, companyID, merchantID, userID, c, gziConceptDx, "E11", "Diabetes")
	risk = getRisk(t, c)
	if tr := gziDeterminantTrigger(t, risk, "sos_ek_rentan"); tr == nil || tr["label"] != "Sos-ek: umum · S1" {
		t.Fatalf("(c) risk = %v, want sos_ek_rentan 'Sos-ek: umum · S1'", risk)
	}
	if gziDeterminantTrigger(t, risk, "infeksi_aktif") != nil || gziDeterminantTrigger(t, risk, "infeksi_riwayat") != nil {
		t.Fatalf("(c) risk = %v, want tanpa domain infeksi (dx non-A/B)", risk)
	}
	if risk["level"] != "sedang" {
		t.Fatalf("(c) level = %v, want sedang", risk["level"])
	}
}
