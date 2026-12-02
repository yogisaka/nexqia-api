// internal/server/gizi_indicator_calc_test.go
// Unit test kalkulasi indikator G3 (non-integration, tanpa DB):
//   - pct: den 0 → nil, pembulatan 1 desimal
//   - calcIndicator/calcBumilIndicator: 18 kode seed → pasangan num_/den_
//     kolom benar (kontrak plan Task 2; pemetaan P1–P10 + default 0 utk
//     kode cakupan/mutu/kontinuitas yang dihitung dari query lain)
//   - M5: urutan risk rendah<sedang<tinggi → membaik/stabil/memburuk
//     (contoh spec §8.3: nilai 50,0% = 1 dari 2)
package server

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// testUUID = uuidMustParse konvensi repo (person.go:110; panics on typo).
func testUUID(s string) pgtype.UUID {
	return uuidMustParse(s)
}

func TestGiziIndicatorCalc_PctNilOnZeroDen(t *testing.T) {
	if got := pct(1, 0); got != nil {
		t.Fatalf("pct(1,0) = %v, ingin nil (den 0 → nilai null, spec §9)", *got)
	}
	if got := pct(1, 2); got == nil || *got != 50.0 {
		t.Fatalf("pct(1,2) = %v, ingin 50.0 (1/2 — contoh spec §8.3)", got)
	}
	if got := pct(1, 3); got == nil || *got != 33.3 {
		t.Fatalf("pct(1,3) = %v, ingin 33.3 (1 desimal)", got)
	}
}

func TestGiziIndicatorCalc_Pairs(t *testing.T) {
	// Hitungan contoh: setiap kolom beda nilai supaya salah pasangan kolom
	// langsung ketahuan (bandingkan definisi SQL CountGiziLatestAnthropometry).
	anthro := sqlcgen.CountGiziLatestAnthropometryRow{
		PersonCount:       200,
		DenTbuBalita:      100,
		DenTbuAnak:        80,
		DenBbtbBalita:     90,
		DenBbuBalita:      70,
		DenLila:           60,
		DenImtu:           50,
		NumStuntingBalita: 10,
		NumStuntingBerat:  4,
		NumWasting:        6,
		NumWastingBerat:   2,
		NumUnderweight:    8,
		NumLila:           5,
		NumPendekAnak:     9,
		NumKurusAnak:      3,
		NumTbuNormal:      70,
	}
	bumil := sqlcgen.CountGiziLatestBumilRow{BumilCount: 40, Kek: 6, Anemia: 7}

	cases := []struct {
		code    string
		numWant float64
		denWant float64
	}{
		// P1/P2 = num_stunting_balita / num_stunting_berat ÷ den_tbu_balita
		{"prevalensi_stunting_balita", 10, 100},
		{"prevalensi_stunting_berat_balita", 4, 100},
		// P3/P4 = num_wasting / num_wasting_berat ÷ den_bbtb_balita
		{"prevalensi_wasting_balita", 6, 90},
		{"prevalensi_wasting_berat_balita", 2, 90},
		// P5 = num_underweight ÷ den_bbu_balita
		{"prevalensi_underweight_balita", 8, 70},
		// P6 = num_lila ÷ den_lila (183–1795 hari, band 000105:245)
		{"prevalensi_lila_balita", 5, 60},
		// P7 = num_pendek_anak ÷ den_tbu_anak
		{"prevalensi_pendek_anak", 9, 80},
		// P8 = num_kurus_anak ÷ den_imtu
		{"prevalensi_kurus_anak", 3, 50},
		// P9/P10 = kek / anemia ÷ bumil_count
		{"prevalensi_kek_bumil", 6, 40},
		{"prevalensi_anemia_bumil", 7, 40},
	}
	for _, tc := range cases {
		var num, den float64
		if n, d := calcIndicator(anthro, tc.code); n != 0 || d != 0 {
			num, den = n, d
		} else {
			num, den = calcBumilIndicator(bumil, tc.code)
		}
		if num != tc.numWant || den != tc.denWant {
			t.Errorf("%s = %v/%v, ingin %v/%v", tc.code, num, den, tc.numWant, tc.denWant)
		}
	}

	// Kode non-prevalensi (cakupan/mutu/kontinuitas) TIDAK berasal dari baris
	// antropometri/bumil → calcIndicator 0,0 (dihitung dari query range lain).
	for _, code := range []string{
		"cakupan_antropometri", "cakupan_skrining_gizi",
		"mutu_ketepatan_asesmen", "mutu_waktu_intervensi",
		"mutu_perubahan_asupan", "mutu_kepatuhan_dokumentasi",
		"mutu_perkembangan_status", "kontinuitas_followup_gizi",
	} {
		if n, d := calcIndicator(anthro, code); n != 0 || d != 0 {
			t.Errorf("%s = %v/%v, ingin 0/0 dari calcIndicator", code, n, d)
		}
	}

	// Komposisi TB/U balita: normal/stunting/sangat_pendek ÷ den_tbu_balita.
	comp := giziTbuComposition(anthro)
	if comp.Total != 100 {
		t.Errorf("composition.total = %v, ingin 100", comp.Total)
	}
	wantParts := []giziCompositionPart{
		{Code: "normal", Label: "Normal", Count: 70, Value: 70},
		{Code: "stunting", Label: "Stunting", Count: 6, Value: 6}, // 10 − 4
		{Code: "sangat_pendek", Label: "Sangat pendek", Count: 4, Value: 4},
	}
	if len(comp.Parts) != len(wantParts) {
		t.Fatalf("composition.parts len = %d, ingin %d", len(comp.Parts), len(wantParts))
	}
	for i, w := range wantParts {
		g := comp.Parts[i]
		if g.Code != w.Code || g.Count != w.Count || g.Value != w.Value {
			t.Errorf("parts[%d] = %+v, ingin %+v", i, g, w)
		}
	}
}

func TestGiziIndicatorCalc_M5Composition(t *testing.T) {
	// Contoh spec §8.3 (+ kasus band kosong): urutan risk rendah<sedang<tinggi.
	personA := testUUID("00000000-0000-0000-0000-00000000000a")
	personB := testUUID("00000000-0000-0000-0000-00000000000b")
	personC := testUUID("00000000-0000-0000-0000-00000000000c")
	personD := testUUID("00000000-0000-0000-0000-00000000000d")
	mk := func(p pgtype.UUID, tbu, bbtb any) sqlcgen.ListGiziPairMeasurementsRow {
		return sqlcgen.ListGiziPairMeasurementsRow{PersonID: p, TbuRisk: tbu, BbtbRisk: bbtb}
	}
	// Urutan = hasil query: person_id ASC, measured_at DESC (terakhir dulu).
	rows := []sqlcgen.ListGiziPairMeasurementsRow{
		mk(personA, "tinggi", nil), // A terakhir: tinggi
		mk(personA, "sedang", nil), // A sebelumnya: sedang → membaik
		mk(personB, "sedang", nil),
		mk(personB, "sedang", nil), // B: sama → stabil
		mk(personC, "rendah", nil),
		mk(personC, "sedang", nil), // C: naik → memburuk
		mk(personD, nil, "tinggi"),
		mk(personD, nil, nil), // D: band kosong → stabil
	}
	if got := classifyGiziM5("sedang", "tinggi"); got != "memburuk" {
		t.Errorf("classify(sedang→tinggi) = %q, ingin memburuk", got)
	}
	if got := classifyGiziM5("tinggi", "rendah"); got != "membaik" {
		t.Errorf("classify(tinggi→rendah) = %q, ingin membaik", got)
	}
	m5 := computeGiziM5(rows)
	if m5.Membaik != 1 || m5.Stabil != 2 || m5.Memburuk != 1 || m5.Total != 4 {
		t.Fatalf("M5 = membaik %d stabil %d memburuk %d total %d, ingin 1/2/1/4",
			m5.Membaik, m5.Stabil, m5.Memburuk, m5.Total)
	}
}
