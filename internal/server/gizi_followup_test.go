//go:build integration

package server_test

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// G1 worklist follow-up + summary + determinan + WASH (plan
// 2026-11-27-gizi-stunting-g1-api Task 4, spec §6.2-§6.5). Fixture reuse
// helper shared (newTestPostgresPool, gzSeedEnv, gzSeedBalita,
// gzSeedKehamilanCycle, cfSeedAdmission, seedAuditPersonAdmission,
// gziSeedDiagnosis/gziSeedWash). Nilai ekspektasi dihitung dari DEFINISI
// kontrak (rule interval migration 000111 + resolver §6.2), bukan output
// handler: admission_at di-set date_trunc('day', now()) − N hari supaya
// hari_terlambat = N − interval_days persis (tanpa pecahan jam).

// gzFupEpisode buat person+admission+episode gizi (pola newEpisode).
func gzFupEpisode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, token, companyID, merchantID, label, profile string) (string, string, string) {
	t.Helper()
	personID, admissionID := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, label)
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
		"admission_id": admissionID, "profile": profile,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("episode %s = %d: %s", label, rec.Code, rec.Body.String())
	}
	return personID, admissionID, resp["data"].(map[string]any)["id"].(string)
}

// gzPersonOfAdmission baca person_id dari admission.
func gzPersonOfAdmission(t *testing.T, ctx context.Context, pool *pgxpool.Pool, admissionID string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx,
		`SELECT person_id::text FROM operations.admission WHERE id = $1::uuid`, admissionID).Scan(&id); err != nil {
		t.Fatalf("person of admission %s: %v", admissionID, err)
	}
	return id
}

// gzJakarta lokasi merchant test (core.merchant.timezone default Asia/Jakarta)
// untuk menghitung ekspektasi tanggal dari definisi kontrak.
var gzJakarta, gzJakartaErr = time.LoadLocation("Asia/Jakarta")

// gzLocalDay hari-ini (midnight) zona merchant — anchor ekspektasi tanggal.
func gzLocalDay() time.Time {
	if gzJakartaErr != nil {
		panic(gzJakartaErr)
	}
	return localMidnight(gzJakarta)
}

func localMidnight(loc *time.Location) time.Time {
	y, m, d := time.Now().In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// gziConceptJob konsep pekerjaan display 'Petani' (temuan #1 — sos_ek
// .pekerjaan). code_system reuse gziSystemID (nutrition_risk_test.go, satu
// package test); id beda dari gziConceptDx/gziConceptEdu.
const gziConceptJob = "00000000-0000-0000-0003-000000000097"

// TestGiziFollowupResolver — worklist membership + resolver 3 anchor +
// status/hari_terlambat + urutan + filter + pagination meta (spec §6.2).
func TestGiziFollowupResolver(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, userID, token := gzSeedEnv(t, ctx, pool, router, "fup")

	// P1 balita terlambat interval (rendah → 28 hari): admission_at
	// d0−45 → due d0−17 → hari 17 terlambat.
	p1, adm1, _ := gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fup1", "balita")
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET admission_at = date_trunc('day', now()) - interval '45 days' WHERE id = $1::uuid`, adm1); err != nil {
		t.Fatalf("set admission lama: %v", err)
	}

	// P2 balita menunggu (due depan, hari 0).
	_, _, _ = gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fup2", "balita")

	// P3 bumil ikut_anc: siklus kehamilan aktif dibuat SEBELUM episode →
	// create episode bumil auto-link (Task 3), lalu ANC visit d0+5 →
	// cycle "Episode kehamilan #1" + kunjungan_count = 1 ANC visit.
	_, adm3, _ := gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fup3", "dewasa")
	p3 := gzPersonOfAdmission(t, ctx, pool, adm3)
	if _, err := pool.Exec(ctx, `UPDATE clinical.nutrition_episode SET profile = 'bumil' WHERE admission_id = $1::uuid`, adm3); err != nil {
		t.Fatalf("set bumil: %v", err)
	}
	cycle3 := gzSeedKehamilanCycle(t, ctx, pool, companyID, merchantID, p3)
	if _, err := pool.Exec(ctx, `UPDATE clinical.nutrition_episode SET care_episode_id = $2::uuid WHERE admission_id = $1::uuid`, adm3, cycle3); err != nil {
		t.Fatalf("link kehamilan: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO clinical.midwifery_anc_visit
		  (company_id, merchant_id, care_episode_id, admission_id, visited_at, next_visit_date)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, now(), current_date + 5)`,
		companyID, merchantID, cycle3, adm3); err != nil {
		t.Fatalf("seed anc visit: %v", err)
	}

	// P4 bumil tanpa siklus (pra-G1 / tanpa episode kehamilan aktif):
	// episode langsung SQL care_episode_id NULL → tampil cycle null +
	// belum_dijadwalkan (anchor anc tanpa jadwal).
	p4, adm4 := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, "fup4")
	if _, err := pool.Exec(ctx, `
		INSERT INTO clinical.nutrition_episode
		  (company_id, merchant_id, person_id, admission_id, profile, status, started_at, created_by)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'bumil', 'active', now(), $5::uuid)`,
		companyID, merchantID, p4, adm4, userID); err != nil {
		t.Fatalf("seed episode bumil pra-G1: %v", err)
	}

	// P5 episode lama pra-G1 (care_episode_id NULL, dewasa, interval) +
	// payer di-NULL-kan → chip sos_ek "Sos-ek: umum" (rentan, temuan #2).
	p5, adm5, _ := gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fup5", "dewasa")
	if _, err := pool.Exec(ctx, `
		UPDATE clinical.nutrition_episode SET care_episode_id = NULL
		WHERE person_id = $1::uuid`, p5); err != nil {
		t.Fatalf("null siklus p5: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET primary_payer_id = NULL WHERE id = $1::uuid`, adm5); err != nil {
		t.Fatalf("null payer p5: %v", err)
	}

	// P6 inpatient ranap_h3: admission_at d0−10 → due d0−7 → hari 7 terlambat.
	// Form asuhan_gizi di-seed SQL langsung: POST /clinical/forms menolak
	// admission inpatient (gate "cppt fase 1 hanya rawat jalan").
	_, adm6, _ := gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fup6", "dewasa")
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET admission_type = 'inpatient', admission_at = date_trunc('day', now()) - interval '10 days' WHERE id = $1::uuid`, adm6); err != nil {
		t.Fatalf("set inpatient p6: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO clinical_form.form_instance
		  (company_id, merchant_id, admission_id, form_type, template_id, template_version,
		   form_data, status, filled_by)
		SELECT $1::uuid, $2::uuid, $3::uuid, 'asuhan_gizi', f.template_id, t.version,
		       '{"sections":{"me_reassessment":["ranap_h3"]}}'::jsonb, 'draft', $4::uuid
		FROM core.template_clinical_form f
		JOIN core.template t ON t.id = f.template_id
		WHERE f.form_type = 'asuhan_gizi' AND t.is_active
		  AND t.company_id IS NULL AND t.merchant_id IS NULL
		LIMIT 1`, companyID, merchantID, adm6, userID); err != nil {
		t.Fatalf("seed form asuhan_gizi p6: %v", err)
	}

	// P7 inpatient TANPA form me_reassessment → menunggu (due null).
	_, adm7, _ := gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fup7", "dewasa")
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET admission_type = 'inpatient' WHERE id = $1::uuid`, adm7); err != nil {
		t.Fatalf("set inpatient p7: %v", err)
	}

	// P8 episode menaut siklus CLOSED → TIDAK tampil.
	p8, adm8, _ := gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fup8", "balita")
	_ = p8
	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-episode?admission_id="+adm8, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get p8 = %d", rec.Code)
	}
	cycle8 := resp["episode"].(map[string]any)["care_episode_id"].(string)
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-cycle/"+cycle8+"/close", token, companyID, merchantID, map[string]any{
		"confirm": true, "reason": "rujuk",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("close cycle p8 = %d: %s", rec.Code, rec.Body.String())
	}

	// GET tanpa filter: 7 baris (P1..P7; P8 hidden), urutan hari DESC.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("worklist = %d: %s", rec.Code, rec.Body.String())
	}
	items := resp["data"].([]any)
	meta := resp["meta"].(map[string]any)
	if meta["total"].(float64) != 7 || len(items) != 7 {
		t.Fatalf("meta = %v, len = %d, want 7", meta, len(items))
	}
	first := items[0].(map[string]any)
	second := items[1].(map[string]any)
	// Ekspektasi dari DEFINISI §6.2: admission_at = date_trunc('day', now())
	// sesi DB UTC → hari-WIB = tanggal UTC hari ini (07:00 WIB); jatuh_tempo
	// = hari-WIB dari (admission_at + interval rule); hari_terlambat =
	// hari-WIB ini − jatuh_tempo (45−28 dan 10−3 relatif hari UTC).
	txDayJkt := gzLocalDay()
	dueDay := func(offset, interval int) time.Time {
		d := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -offset+interval).In(gzJakarta)
		y, m, dd := d.Date()
		return time.Date(y, m, dd, 0, 0, 0, 0, gzJakarta)
	}
	hariAt := func(due time.Time) int { return int(txDayJkt.Sub(due).Hours() / 24) }
	hariP1 := hariAt(dueDay(45, 28))
	jatuhP1 := dueDay(45, 28).Format("2006-01-02")
	hariP6 := hariAt(dueDay(10, 3))
	if first["person_id"] != p1 || first["status"] != "terlambat" ||
		first["hari_terlambat"].(float64) != float64(hariP1) || first["jatuh_tempo"] != jatuhP1 {
		t.Fatalf("baris 1 = %v, want P1 terlambat %d jatuh_tempo %s", first, hariP1, jatuhP1)
	}
	if second["status"] != "terlambat" || second["hari_terlambat"].(float64) != float64(hariP6) ||
		second["anchor"] != "me_reassessment" ||
		second["jatuh_tempo"] != dueDay(10, 3).Format("2006-01-02") {
		t.Fatalf("baris 2 = %v, want P6 terlambat %d ranap_h3", second, hariP6)
	}
	if first["episode_admission_id"] == nil || first["risk"].(map[string]any)["level"] != "rendah" {
		t.Fatalf("baris 1 field = %v", first)
	}
	// Temuan #5: baris gizi (P1 balita) → cycle.kind 'gizi'.
	if c1 := first["cycle"]; c1 == nil || c1.(map[string]any)["kind"] != "gizi" {
		t.Fatalf("cycle P1 = %v, want kind 'gizi'", first["cycle"])
	}
	// Determinan chip P1: wash placeholder tampil, imunisasi riwayat kosong
	// → belum_diisi (temuan #3), sos_ek tercatat (payer seed).
	wantWash, wantImun := false, false
	var sosLabel string
	for _, raw := range first["determinan"].([]any) {
		chip := raw.(map[string]any)
		if chip["domain"] == "wash" {
			wantWash = chip["status"] == "belum_diisi" && chip["label"] == "WASH belum diisi"
		}
		if chip["domain"] == "imunisasi" {
			wantImun = chip["status"] == "belum_diisi" && chip["label"] == "Imunisasi: belum diisi"
		}
		if chip["domain"] == "sos_ek" {
			sosLabel = chip["label"].(string)
		}
	}
	if !wantWash || !wantImun || !strings.HasPrefix(sosLabel, "Sos-ek: APSP-cf-fup1") {
		t.Fatalf("chip P1 wash=%v imun=%v sos_ek=%q", wantWash, wantImun, sosLabel)
	}
	// P5 (payer NULL) chip sos_ek "Sos-ek: —" + cycle null.
	var p5Item map[string]any
	for _, raw := range items {
		if it := raw.(map[string]any); it["person_id"] == p5 {
			p5Item = it
		}
	}
	if p5Item == nil || p5Item["cycle"] != nil || p5Item["status"] != "menunggu" {
		t.Fatalf("P5 = %v, want cycle null + menunggu", p5Item)
	}
	sosOK := false
	for _, raw := range p5Item["determinan"].([]any) {
		// Temuan #2: payer NULL pada admission TERAKHIR person = rentan
		// "Sos-ek: umum" (sebelumnya baru terlihat bila ada diagnosis).
		if chip := raw.(map[string]any); chip["domain"] == "sos_ek" && chip["label"] == "Sos-ek: umum" {
			sosOK = true
		}
	}
	if !sosOK {
		t.Fatalf("chip sos_ek P5 = %v, want 'Sos-ek: umum'", p5Item["determinan"])
	}

	// P3 bumil menaut kehamilan: cycle ordinal 1 + ikut_anc (due d0+5).
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?person_id="+p3, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("worklist person_id = %d", rec.Code)
	}
	items = resp["data"].([]any)
	if len(items) != 1 {
		t.Fatalf("person_id filter = %d baris", len(items))
	}
	p3Item := items[0].(map[string]any)
	if p3Item["status"] != "ikut_anc" || p3Item["anchor"] != "anc" {
		t.Fatalf("P3 = %v, want ikut_anc/anc", p3Item)
	}
	// Temuan #4: baris bumil → TIDAK ada chip imunisasi.
	for _, raw := range p3Item["determinan"].([]any) {
		if chip := raw.(map[string]any); chip["domain"] == "imunisasi" {
			t.Fatalf("P3 bumil punya chip imunisasi: %v", p3Item["determinan"])
		}
	}
	cyc := p3Item["cycle"].(map[string]any)
	if cyc["ordinal_no"].(float64) != 1 || cyc["kunjungan_count"].(float64) != 1 || cyc["started_at"] == nil ||
		cyc["kind"] != "kehamilan" { // temuan #5: cycle.kind = kind care_episode
		t.Fatalf("cycle P3 = %v, want Episode kehamilan #1 kind kehamilan", cyc)
	}

	// P4 bumil tanpa siklus → belum_dijadwalkan, cycle null.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?person_id="+p4, token, companyID, merchantID, nil)
	items = resp["data"].([]any)
	if len(items) != 1 {
		t.Fatalf("P4 baris = %d", len(items))
	}
	p4Item := items[0].(map[string]any)
	if p4Item["cycle"] != nil || p4Item["status"] != "belum_dijadwalkan" || p4Item["hari_terlambat"] != nil {
		t.Fatalf("P4 = %v, want belum_dijadwalkan/cycle null/hari null", p4Item)
	}

	// Filter late + profile + q.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?late=terlambat", token, companyID, merchantID, nil)
	if n := len(resp["data"].([]any)); n != 2 {
		t.Fatalf("late=terlambat = %d, want 2", n)
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?late=late14", token, companyID, merchantID, nil)
	items = resp["data"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["person_id"] != p1 {
		t.Fatalf("late=late14 = %v", items)
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?late=menunggu", token, companyID, merchantID, nil)
	if n := len(resp["data"].([]any)); n != 3 { // P2, P5, P7
		t.Fatalf("late=menunggu = %d, want 3", n)
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?risk=tinggi", token, companyID, merchantID, nil)
	if n := len(resp["data"].([]any)); n != 0 {
		t.Fatalf("risk=tinggi = %d, want 0 (semua rendah)", n)
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?q=fup1", token, companyID, merchantID, nil)
	if items = resp["data"].([]any); len(items) != 1 || items[0].(map[string]any)["person_id"] != p1 {
		t.Fatalf("q=fup1 = %d baris", len(items))
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?profile=bumil", token, companyID, merchantID, nil)
	if n := len(resp["data"].([]any)); n != 2 {
		t.Fatalf("profile=bumil = %d, want 2 (P3+P4)", n)
	}

	// Pagination meta: limit/offset.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?limit=3&offset=0", token, companyID, merchantID, nil)
	meta = resp["meta"].(map[string]any)
	if meta["limit"].(float64) != 3 || meta["offset"].(float64) != 0 || meta["total"].(float64) != 7 || len(resp["data"].([]any)) != 3 {
		t.Fatalf("meta pagination = %v", meta)
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup?limit=3&offset=6", token, companyID, merchantID, nil)
	if n := len(resp["data"].([]any)); n != 1 || resp["meta"].(map[string]any)["offset"].(float64) != 6 {
		t.Fatalf("offset 6 = %d baris %v", n, resp["meta"])
	}
}

// TestGiziFollowupCache — cache resolve worklist/summary per merchant (plan
// 2026-11-28-gizi-stunting-g1-review-fixes Task 2 revisi, kontrak disetujui
// user): (a) dua panggilan summary berturut-turut hasil identik (cache hit);
// (b) data baru terlihat (fingerprint membatalkan walau dalam TTL);
// (c) setelah reset cache jalur test hasil tetap identik; (d) worklist dan
// summary dari SATU sumber — meta.total sama.
func TestGiziFollowupCache(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "fcache")
	server.ResetGiziFollowupCacheForTest()
	defer server.ResetGiziFollowupCacheForTest()

	summary := func(t *testing.T) (float64, float64) {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup/summary", token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("summary = %d: %s", rec.Code, rec.Body.String())
		}
		sum := resp["data"].(map[string]any)
		return sum["total"].(float64), sum["late_14plus"].(float64)
	}

	// Seed 1 person terlambat (balita rendah interval 28 hari; admission_at
	// d0−45 → due d0−17 → hari 17 ≥ 14).
	_, admA, _ := gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fcache-a", "balita")
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET admission_at = date_trunc('day', now()) - interval '45 days' WHERE id = $1::uuid`, admA); err != nil {
		t.Fatalf("set admission lama: %v", err)
	}

	// (a) cache hit: dua panggilan berturut-turut identik.
	t1, l1 := summary(t)
	t2, l2 := summary(t)
	if t1 != 1 || l1 != 1 || t2 != t1 || l2 != l1 {
		t.Fatalf("summary = %v/%v lalu %v/%v, want 1/1 identik (cache)", t1, l1, t2, l2)
	}

	// (b) data baru terlihat tanpa reset (fingerprint baris berubah).
	gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fcache-b", "balita")
	t3, l3 := summary(t)
	if t3 != 2 || l3 != 1 {
		t.Fatalf("summary setelah data baru = %v/%v, want 2/1", t3, l3)
	}

	// (c) reset cache jalur test → hasil tetap identik.
	server.ResetGiziFollowupCacheForTest()
	t4, l4 := summary(t)
	if t4 != 2 || l4 != 1 || t4 != t3 || l4 != l3 {
		t.Fatalf("summary pasca reset = %v/%v, want identik 2/1", t4, l4)
	}

	// (d) worklist satu sumber dengan summary: total sama, dua panggilan
	// identik (cache; tanpa mutasi slice ter-cache antar request).
	worklistTotal := func(t *testing.T) int {
		t.Helper()
		rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup", token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("worklist = %d: %s", rec.Code, rec.Body.String())
		}
		if resp["meta"].(map[string]any)["total"].(float64) != float64(len(resp["data"].([]any))) {
			t.Fatalf("meta.total != len(data): %v", resp["meta"])
		}
		return len(resp["data"].([]any))
	}
	w1, w2 := worklistTotal(t), worklistTotal(t)
	if w1 != 2 || w2 != w1 || float64(w1) != t3 {
		t.Fatalf("worklist = %d lalu %d, want 2 identik dengan summary %v", w1, w2, t3)
	}
}

// TestGiziFollowupSummary — bell total/late_14plus (spec §6.3).
func TestGiziFollowupSummary(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "fupsum")

	// Kosong → 0/0.
	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup/summary", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("summary kosong = %d: %s", rec.Code, rec.Body.String())
	}
	sum := resp["data"].(map[string]any)
	if sum["total"].(float64) != 0 || sum["late_14plus"].(float64) != 0 {
		t.Fatalf("summary kosong = %v, want 0/0", sum)
	}

	// 2 person: satu terlambat 17 hari (≥14), satu menunggu.
	_, admA, _ := gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fsum-a", "balita")
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET admission_at = date_trunc('day', now()) - interval '45 days' WHERE id = $1::uuid`, admA); err != nil {
		t.Fatalf("set admission lama: %v", err)
	}
	gzFupEpisode(t, ctx, pool, router, token, companyID, merchantID, "fsum-b", "balita")

	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-followup/summary", token, companyID, merchantID, nil)
	sum = resp["data"].(map[string]any)
	if sum["total"].(float64) != 2 || sum["late_14plus"].(float64) != 1 {
		t.Fatalf("summary = %v, want total 2 late_14plus 1", sum)
	}
}

// TestGiziDeterminantsEndpoint — strip determinan per person (spec §6.4):
// 4 domain selalu ada, wash belum diisi TETAP tampil, label STRIP literal,
// nilai sumber literal.
func TestGiziDeterminantsEndpoint(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, userID, token := gzSeedEnv(t, ctx, pool, router, "fdet")
	gziSeedConcepts(t, ctx, pool)

	// Person 1: balita 548 hari (usia 18 bln), dx A09 hari ini (aktif),
	// pendidikan S1, payer seed (tercatat), WASH belum diisi.
	p1, adm1 := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "fdet1")
	if _, err := pool.Exec(ctx, `UPDATE core.person SET education_concept_id = $2::uuid WHERE id = $1::uuid`, p1, gziConceptEdu); err != nil {
		t.Fatalf("set pendidikan: %v", err)
	}
	// Pekerjaan (temuan #1): konsep job + job_concept_id person — display
	// 'Petani' direspons sos_ek.pekerjaan.
	if _, err := pool.Exec(ctx, `
		INSERT INTO terminology.concept (id, code_system_id, code, display)
		VALUES ($1,$2,'JOB-TEST','Petani') ON CONFLICT (id) DO NOTHING`, gziConceptJob, gziSystemID); err != nil {
		t.Fatalf("seed konsep pekerjaan: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE core.person SET job_concept_id = $2::uuid WHERE id = $1::uuid`, p1, gziConceptJob); err != nil {
		t.Fatalf("set pekerjaan: %v", err)
	}
	gziSeedDiagnosis(t, ctx, pool, companyID, merchantID, userID, adm1, gziConceptDx, "A09", "Diare")
	// Gate profil (#4): domain imunisasi butuh episode gizi AKTIF balita.
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
		"admission_id": adm1, "profile": "balita",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("episode fdet1 = %d: %s", rec.Code, rec.Body.String())
	}

	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+p1, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("determinants = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].(map[string]any)
	inf := data["infeksi"].(map[string]any)
	if inf["status"] != "aktif" || inf["label"] != "Aktif: Diare" ||
		inf["sumber"] != "riwayat diagnosis pasien (tanpa input baru)" {
		t.Fatalf("infeksi = %v", inf)
	}
	imun := data["imunisasi"].(map[string]any)
	// Temuan #3: riwayat vaksinasi KOSONG (tanpa catatan) → status belum_diisi
	// "Belum diisi" — BUKAN "lengkap usia …" (label tanpa tanggal/usia).
	if imun["status"] != "belum_diisi" || imun["label"] != "Belum diisi" ||
		imun["sumber"] != "catatan imunisasi pasien" {
		t.Fatalf("imunisasi = %v, want belum_diisi 'Belum diisi'", imun)
	}
	wash := data["wash"].(map[string]any)
	if wash["status"] != "belum_diisi" || wash["label"] != "Belum diisi" || wash["diisi_pada"] != nil ||
		wash["sumber"] != "Buku KIA 2024 — Kesehatan Lingkungan" {
		t.Fatalf("wash = %v, want belum diisi + sumber KIA", wash)
	}
	sos := data["sos_ek"].(map[string]any)
	if sos["penjamin"] != "APSP-gzb-fdet1" || sos["pendidikan"] != "S1" || sos["pekerjaan"] != "Petani" ||
		sos["sumber"] != "data administrasi pasien (tanpa input baru)" {
		t.Fatalf("sos_ek = %v", sos)
	}

	// WASH diisi (buruk — jamban sembarangan) → strip berubah + diisi_pada.
	gziSeedWash(t, ctx, pool, companyID, p1, map[string]any{"jamban": "sembarangan", "jamban_penampung": nil})
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+p1, token, companyID, merchantID, nil)
	wash = resp["data"].(map[string]any)["wash"].(map[string]any)
	if wash["status"] != "buruk" || !strings.HasPrefix(wash["label"].(string), "Buruk · diisi ") {
		t.Fatalf("wash terisi = %v", wash)
	}
	var recordedAt time.Time
	if err := pool.QueryRow(ctx,
		`SELECT recorded_at FROM clinical.person_environment_context WHERE person_id = $1::uuid`, p1).
		Scan(&recordedAt); err != nil || wash["diisi_pada"] != recordedAt.In(gzJakarta).Format("2006-01-02") {
		t.Fatalf("diisi_pada = %v, want %s (%v)", wash["diisi_pada"], recordedAt.In(gzJakarta).Format("2006-01-02"), err)
	}

	// Temuan #2: admission TERAKHIR person menentukan penjamin sos-ek —
	// admission baru (tanpa diagnosis, payer NULL) lebih baru dari adm1
	// ber-diagnosis A09 → penjamin "umum", infeksi TETAP dari dx adm1.
	if _, err := pool.Exec(ctx, `
		INSERT INTO operations.admission
		  (company_id, merchant_id, visit_no, person_id, admission_type,
		   department_id, status, admission_at, primary_payer_id)
		SELECT company_id, merchant_id, 'fdet1b-001', person_id, 'outpatient',
		       department_id, 'admitted', now(), NULL
		FROM operations.admission WHERE id = $1::uuid`, adm1); err != nil {
		t.Fatalf("seed admission terakhir p1: %v", err)
	}
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+p1, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("determinants p1 ulang = %d: %s", rec.Code, rec.Body.String())
	}
	data = resp["data"].(map[string]any)
	if data["infeksi"].(map[string]any)["status"] != "aktif" {
		t.Fatalf("infeksi p1 = %v, want aktif (ListRecentDiagnosesByPerson tetap)", data["infeksi"])
	}
	sos = data["sos_ek"].(map[string]any)
	if sos["penjamin"] != "umum" {
		t.Fatalf("sos_ek p1 = %v, want penjamin 'umum' (admission terakhir payer NULL)", sos)
	}

	// Temuan #4 (gate profil): person dewasa TANPA episode gizi aktif →
	// domain imunisasi TIDAK muncul di strip.
	pAdult, _ := cfSeedAdmission(t, ctx, pool, router, token, companyID, merchantID, "fdet-adult")
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+pAdult, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("determinants dewasa = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ada := resp["data"].(map[string]any)["imunisasi"]; ada {
		t.Fatalf("dewasa = %v, want tanpa domain imunisasi", resp["data"])
	}

	// Person 2: infeksi RIWAYAT — admission_at d0−200 (dalam 1 tahun) dengan
	// dx B01 → "Riwayat Tifoid ({MMM yyyy})".
	p2, adm2 := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "fdet2")
	if _, err := pool.Exec(ctx, `UPDATE operations.admission SET admission_at = date_trunc('day', now()) - interval '200 days' WHERE id = $1::uuid`, adm2); err != nil {
		t.Fatalf("set admission lama p2: %v", err)
	}
	gziSeedDiagnosis(t, ctx, pool, companyID, merchantID, userID, adm2, gziConceptDx, "B01", "Tifoid")
	riwayatBulan := time.Now().In(gzJakarta).AddDate(0, 0, -200).Format("Jan 2006")
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+p2, token, companyID, merchantID, nil)
	inf = resp["data"].(map[string]any)["infeksi"].(map[string]any)
	if inf["status"] != "riwayat" || inf["label"] != "Riwayat Tifoid ("+riwayatBulan+")" {
		t.Fatalf("infeksi riwayat = %v, want Riwayat Tifoid (%s)", inf, riwayatBulan)
	}

	// Person 3: tanpa diagnosis A/B → "tidak ada diagnosis infeksi tercatat".
	p3, _ := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "fdet3")
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+p3, token, companyID, merchantID, nil)
	inf = resp["data"].(map[string]any)["infeksi"].(map[string]any)
	if inf["status"] != "belum_diisi" || inf["label"] != "tidak ada diagnosis infeksi tercatat" {
		t.Fatalf("infeksi kosong = %v", inf)
	}

	// invalid person_id → 400.
	rec, _ = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id=xyz", token, companyID, merchantID, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("person_id invalid = %d", rec.Code)
	}
}

// TestPersonEnvironmentContext — input WASH sekali isi (spec §6.5):
// 201 valid, 409 duplikat, 400 penampung, 400 field invalid/hilang.
func TestPersonEnvironmentContext(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "fwash")

	valid := map[string]any{
		"sumber_air_minum": "pipa", "jamban": "jamban_sendiri", "jamban_penampung": "tangki_septik",
		"kloset_anti_vektor": true, "olah_air_rebus": true, "olah_air_endap_saring": false,
		"olah_air_wadah_aman": true, "ctps_tempat": true, "ctps_air_mengalir": true, "ctps_sabun": true,
		"sampah_tidak_serakan": true, "sampah_tempat_tertutup": true, "sampah_pilah": false,
		"sampah_tidak_bakar": true, "sampah_tidak_buang_sungai": true,
		"limbah_tidak_genangan": true, "limbah_saluran_kedap": true, "limbah_sumur_resapan": true,
	}

	// 201 valid.
	p1, _ := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "fwash1")
	body := map[string]any{"person_id": p1}
	for k, v := range valid {
		body[k] = v
	}
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/person-environment-context", token, companyID, merchantID, body)
	if rec.Code != http.StatusCreated || resp["data"].(map[string]any)["person_id"] != p1 {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}

	// 409 duplikat (sekali isi — D-G1-03).
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/person-environment-context", token, companyID, merchantID, body)
	if rec.Code != http.StatusConflict || resp["error"] != "kondisi lingkungan sudah tercatat" {
		t.Fatalf("duplikat = %d %v", rec.Code, resp)
	}

	// 400 jamban_sendiri tanpa penampung.
	p2, _ := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "fwash2")
	body2 := map[string]any{"person_id": p2}
	for k, v := range valid {
		body2[k] = v
	}
	body2["jamban_penampung"] = nil
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/person-environment-context", token, companyID, merchantID, body2)
	if rec.Code != http.StatusBadRequest || resp["error"] != "invalid value for field 'jamban_penampung'" {
		t.Fatalf("penampung = %d %v", rec.Code, resp)
	}

	// 400 value di luar CHECK (sumber_air_minum).
	p3, _ := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "fwash3")
	body3 := map[string]any{"person_id": p3}
	for k, v := range valid {
		body3[k] = v
	}
	body3["sumber_air_minum"] = "danau"
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/person-environment-context", token, companyID, merchantID, body3)
	if rec.Code != http.StatusBadRequest || resp["error"] != "invalid value for field 'sumber_air_minum'" {
		t.Fatalf("sumber invalid = %d %v", rec.Code, resp)
	}

	// 400 field boolean hilang.
	p4, _ := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "fwash4")
	body4 := map[string]any{"person_id": p4}
	for k, v := range valid {
		body4[k] = v
	}
	delete(body4, "ctps_sabun")
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/clinical/person-environment-context", token, companyID, merchantID, body4)
	if rec.Code != http.StatusBadRequest || resp["error"] != "invalid value for field 'ctps_sabun'" {
		t.Fatalf("field hilang = %d %v", rec.Code, resp)
	}

	// Tanpa izin → 403.
	noPerm := cfSeedUserWithPerms(t, ctx, pool, router, companyID, merchantID, "fwash-noperm")
	rec, _ = cfDo(t, router, http.MethodPost, "/api/v1/clinical/person-environment-context", noPerm, companyID, merchantID, body)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no perm = %d: %s", rec.Code, rec.Body.String())
	}
}

// TestGiziFollowupImunLabelLengkap — temuan review iterasi-2: balita DENGAN
// riwayat vaksin menampilkan label LITERAL "Lengkap usia N bln" (cabang
// default gizi_followup.go) — cakupan yang hilang saat label kosong direvisi
// ke "Belum diisi". Sekalian cabang tertunda: opv-4 tidak diberikan
// (usia > min 4 ≤ maks 59 → telat, riwayat ada) → "Tertunda usia N bln".
// Ekspektasi usia dari DEFINISI giziMonthsOn: floor(hari/30.4375), hari =
// txDay(localDayStart zona merchant) − birth_date (today−548, gzSeedBalita).
func TestGiziFollowupImunLabelLengkap(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "flbl")

	birth, err := time.Parse("2006-01-02", time.Now().AddDate(0, 0, -548).Format("2006-01-02"))
	if err != nil {
		t.Fatalf("parse birth: %v", err)
	}
	days := int(gzLocalDay().Sub(birth).Hours() / 24)
	usia := int(math.Floor(float64(days) / 30.4375))

	// seedSemuaDosis: satu baris riwayat vaksin per baris jadwal (status
	// "diberikan" tidak mensyaratkan tanggal — given_date = birth). skip*
	// untuk menyelamatkan satu dosis demi cabang tertunda.
	seedSemuaDosis := func(personID, skipAntigen string, skipDosis int) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT antigen_slug, dosis_ke FROM ref.immunization_schedule`)
		if err != nil {
			t.Fatalf("jadwal: %v", err)
		}
		defer rows.Close()
		var rs []struct {
			antigen string
			dosis   int
			given   string
		}
		for rows.Next() {
			var antigen string
			var dosis int32
			if err := rows.Scan(&antigen, &dosis); err != nil {
				t.Fatalf("scan jadwal: %v", err)
			}
			if antigen == skipAntigen && int(dosis) == skipDosis {
				continue
			}
			rs = append(rs, struct {
				antigen string
				dosis   int
				given   string
			}{antigen, int(dosis), birth.Format("2006-01-02")})
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterasi jadwal: %v", err)
		}
		imSeedRiwayat(t, ctx, pool, companyID, merchantID, personID, rs)
	}
	buatEpisode := func(personID, admissionID string) {
		t.Helper()
		rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
			"admission_id": admissionID, "profile": "balita",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("episode = %d: %s", rec.Code, rec.Body.String())
		}
	}

	// P1: SEMUA dosis jadwal diberikan → cabang default "Lengkap usia N bln".
	p1, adm1 := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "flbl1")
	buatEpisode(p1, adm1)
	seedSemuaDosis(p1, "", 0)
	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+p1, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("determinants p1 = %d: %s", rec.Code, rec.Body.String())
	}
	imun := resp["data"].(map[string]any)["imunisasi"].(map[string]any)
	wantLengkap := fmt.Sprintf("Lengkap usia %d bln", usia)
	if imun["status"] != "lengkap" || imun["label"] != wantLengkap {
		t.Fatalf("imunisasi p1 = %v, want lengkap %q", imun, wantLengkap)
	}

	// P2: opv-4 tidak diberikan → telat (riwayat ada) → cabang tertunda
	// "Tertunda usia N bln".
	p2, adm2 := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "flbl2")
	buatEpisode(p2, adm2)
	seedSemuaDosis(p2, "opv", 4)
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+p2, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("determinants p2 = %d: %s", rec.Code, rec.Body.String())
	}
	imun = resp["data"].(map[string]any)["imunisasi"].(map[string]any)
	wantTertunda := fmt.Sprintf("Tertunda usia %d bln", usia)
	if imun["status"] != "tertunda" || imun["label"] != wantTertunda {
		t.Fatalf("imunisasi p2 = %v, want tertunda %q", imun, wantTertunda)
	}
}

// TestGiziFollowupImunLabelNilDOB — temuan review iterasi-3: balita TANPA
// birth_date (NULL) dengan riwayat vaksin ada → cabang guard nil-DOB
// gizi_followup.go:696-697 membalas status "belum_diisi" label "Belum diisi"
// (BUKAN "Lengkap usia <nil> bln"). Ekspektasi dari DEFINISI guard: usia ==
// nil (giziMonthsOn !birth.Valid → nil) mengambil alih SEMUA cabang flag.
func TestGiziFollowupImunLabelNilDOB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := gzNewRouter(t, ctx, pool)
	companyID, merchantID, _, token := gzSeedEnv(t, ctx, pool, router, "flbln")

	// gzSeedBalita wajib DOB → NULL-kan langsung di test (kontrak: UPDATE).
	personID, admissionID := gzSeedBalita(t, ctx, pool, router, token, companyID, merchantID, "flbln1")
	if _, err := pool.Exec(ctx,
		"UPDATE core.person SET birth_date = NULL WHERE id = $1", personID); err != nil {
		t.Fatalf("null birth_date: %v", err)
	}

	// Episode aktif profile balita (sumber imunProfile, pola iterasi-2).
	rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/clinical/nutrition-episode", token, companyID, merchantID, map[string]any{
		"admission_id": admissionID, "profile": "balita",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("episode = %d: %s", rec.Code, rec.Body.String())
	}

	// Riwayat vaksin ada: satu baris per jadwal (given_date bebas —
	// imunisasi seed tidak mensyaratkan tanggal, pola iterasi-2).
	rows, err := pool.Query(ctx, `SELECT antigen_slug, dosis_ke FROM ref.immunization_schedule`)
	if err != nil {
		t.Fatalf("jadwal: %v", err)
	}
	defer rows.Close()
	var rs []struct {
		antigen string
		dosis   int
		given   string
	}
	for rows.Next() {
		var antigen string
		var dosis int32
		if err := rows.Scan(&antigen, &dosis); err != nil {
			t.Fatalf("scan jadwal: %v", err)
		}
		rs = append(rs, struct {
			antigen string
			dosis   int
			given   string
		}{antigen, int(dosis), "2026-01-01"})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterasi jadwal: %v", err)
	}
	imSeedRiwayat(t, ctx, pool, companyID, merchantID, personID, rs)

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/nutrition-determinants?person_id="+personID, token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("determinants = %d: %s", rec.Code, rec.Body.String())
	}
	imun := resp["data"].(map[string]any)["imunisasi"].(map[string]any)
	if imun["status"] != "belum_diisi" || imun["label"] != "Belum diisi" {
		t.Fatalf("imunisasi nil-DOB = %v, want belum_diisi/Belum diisi", imun)
	}
}
