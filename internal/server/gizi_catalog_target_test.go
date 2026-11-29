//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// Gizi G2 target kebutuhan tests (plan 2026-11-28 Task 4, spec §5.6).
// Fixture inserts requirement/increment subset via SQL langsung; mpasi_target
// dan ref.akg_group sudah di-seed migration 000112. Expectations computed
// from contract literals, not handler output.

// seedTargetFixture seeds requirement rows for p_19_29 / anak_1_3 / bayi_6_11
// (subset energi/protein/besi/seng) + hamil_t2 increments (energi 300, besi 9)
// and returns a viewer token with clinical.record.view.
func seedTargetFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, label string) (companyID, merchantID, token string) {
	t.Helper()
	compID, merchID, _, _ := noSeedEnv(t, ctx, pool, router, label)
	companyID, merchantID = compID, merchID
	token = cfSeedUserWithPerms(t, ctx, pool, router, compID, merchID, label+".viewer", server.PermClinicalRecordView)

	// Base requirements (CHECK value > 0; PK group_key+nutrient_code).
	reqs := []struct{ group, code, val string }{
		{"p_19_29", "energi", "2250.000"},
		{"p_19_29", "protein", "58.000"},
		{"p_19_29", "besi", "18.000"},
		{"p_19_29", "seng", "6.000"},
		{"anak_1_3", "energi", "1350.000"},
		{"anak_1_3", "protein", "21.000"},
		{"anak_1_3", "besi", "7.000"},
		{"anak_1_3", "seng", "4.000"},
		{"bayi_6_11", "energi", "550.000"},
		{"bayi_6_11", "protein", "15.000"},
		{"bayi_6_11", "besi", "9.000"},
		{"bayi_6_11", "seng", "3.000"},
	}
	for _, r := range reqs {
		if _, err := pool.Exec(ctx, `INSERT INTO ref.nutrient_requirement
			(group_key, nutrient_code, value) VALUES ($1, $2, $3)
			ON CONFLICT (group_key, nutrient_code) DO NOTHING`, r.group, r.code, r.val); err != nil {
			t.Fatalf("seed requirement %s/%s: %v", r.group, r.code, err)
		}
	}
	// Increments hamil_t2 (kontrak: energi base 2250 + 300 = 2550).
	incs := []struct{ code, val string }{
		{"energi", "300.000"},
		{"besi", "9.000"},
	}
	for _, inc := range incs {
		if _, err := pool.Exec(ctx, `INSERT INTO ref.nutrient_requirement_increment
			(condition_key, nutrient_code, value) VALUES ('hamil_t2', $1, $2)
			ON CONFLICT (condition_key, nutrient_code) DO NOTHING`, inc.code, inc.val); err != nil {
			t.Fatalf("seed increment %s: %v", inc.code, err)
		}
	}
	return companyID, merchantID, token
}

// TestFoodRequirementsBalitaMpasi — balita 12 bl gender u: group anak_1_3
// (AKG 12–47 bl gender u) + mpasi band 12_23 (550 kcal, MMF 5, MDD 5).
func TestFoodRequirementsBalitaMpasi(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedTargetFixture(t, ctx, pool, router, "balita12")

	rec, resp := cfDo(t, router, http.MethodGet,
		"/api/v1/clinical/food-requirements?profile=balita&age_months=12&gender=u", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("food-requirements = %d: %s", rec.Code, rec.Body.String())
	}
	group := resp["group"].(map[string]any)
	if group["group_key"] != "anak_1_3" {
		t.Fatalf("group = %v, want anak_1_3", group)
	}
	if resp["condition"] != "" {
		t.Fatalf("condition = %v, want empty", resp["condition"])
	}
	mpasi := resp["mpasi"].(map[string]any)
	if mpasi["band"] != "12_23" || mpasi["energy_kcal"].(float64) != 550 ||
		mpasi["mmf_min"].(float64) != 5 || mpasi["mdd_min"].(float64) != 5 {
		t.Fatalf("mpasi = %v, want band 12_23 550/5/5", mpasi)
	}
	// Energi tanpa increment: base = total, increment 0.
	for _, tv := range resp["targets"].([]any) {
		tg := tv.(map[string]any)
		if tg["nutrient_code"] != "energi" {
			continue
		}
		if tg["base"].(float64) != 1350 || tg["increment"].(float64) != 0 || tg["total"].(float64) != 1350 {
			t.Fatalf("energi target = %v, want base 1350 inc 0 total 1350", tg)
		}
	}
}

// TestFoodRequirementsBumilIncrement — bumil 228 bl (19 th) gender f +
// hamil_t2: group p_19_29, energi base 2250 + increment 300 = total 2550
// (review focus #3); protein tanpa increment → total = base.
func TestFoodRequirementsBumilIncrement(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedTargetFixture(t, ctx, pool, router, "bumil228")

	rec, resp := cfDo(t, router, http.MethodGet,
		"/api/v1/clinical/food-requirements?profile=bumil&age_months=228&gender=f&condition=hamil_t2",
		token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("food-requirements = %d: %s", rec.Code, rec.Body.String())
	}
	group := resp["group"].(map[string]any)
	if group["group_key"] != "p_19_29" {
		t.Fatalf("group = %v, want p_19_29", group)
	}
	if resp["condition"] != "hamil_t2" || resp["mpasi"] != nil {
		t.Fatalf("condition/mpasi = %v / %v", resp["condition"], resp["mpasi"])
	}
	for _, tv := range resp["targets"].([]any) {
		tg := tv.(map[string]any)
		switch tg["nutrient_code"] {
		case "energi":
			if tg["base"].(float64) != 2250 || tg["increment"].(float64) != 300 || tg["total"].(float64) != 2550 {
				t.Fatalf("energi = %v, want 2250/300/2550", tg)
			}
		case "protein":
			if tg["base"].(float64) != 58 || tg["increment"].(float64) != 0 || tg["total"].(float64) != 58 {
				t.Fatalf("protein = %v, want 58/0/58", tg)
			}
		case "besi":
			if tg["total"].(float64) != 27 { // 18 + 9
				t.Fatalf("besi = %v, want total 27", tg)
			}
		}
	}
}

// TestFoodRequirementsUnder6Months400 — balita 5 bl → 400 flat pesan kontrak
// (spec §5 #20 footnote: ASI eksklusif).
func TestFoodRequirementsUnder6Months400(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedTargetFixture(t, ctx, pool, router, "under6")

	rec, resp := cfDo(t, router, http.MethodGet,
		"/api/v1/clinical/food-requirements?profile=balita&age_months=5&gender=u", token, companyID, merchantID, nil)
	if rec.Code != http.StatusBadRequest ||
		resp["error"] != "Formulasi untuk usia di bawah 6 bulan tidak didukung — ASI eksklusif" {
		t.Fatalf("under 6 = %d %v, want 400 flat", rec.Code, resp)
	}
}

// TestMpasiTargetList — 3 band urut age_min_months, nilai seed migration
// 000112 verbatim.
func TestMpasiTargetList(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	companyID, merchantID, token := seedTargetFixture(t, ctx, pool, router, "mpasilist")

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/clinical/mpasi-target", token, companyID, merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("mpasi-target = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].([]any)
	if len(data) != 3 {
		t.Fatalf("bands = %d, want 3", len(data))
	}
	wantBands := []string{"6_8", "9_11", "12_23"}
	for i, bv := range data {
		b := bv.(map[string]any)
		if b["band"] != wantBands[i] {
			t.Fatalf("band[%d] = %v, want %s", i, b["band"], wantBands[i])
		}
	}
	first := data[0].(map[string]any)
	if first["age_min_months"].(float64) != 6 || first["age_max_months"].(float64) != 8 ||
		first["energy_kcal"].(float64) != 200 || first["mmf_min"].(float64) != 3 ||
		first["mdd_min"].(float64) != 5 ||
		first["attribution"] != "Buku KIA 2024 — target MPASI 6–8 bl" {
		t.Fatalf("band 6_8 = %v", first)
	}
}
