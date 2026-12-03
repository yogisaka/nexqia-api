// internal/server/gizi_indicator_calc.go
// Gizi-Stunting G3 (spec 2026-12-02 §5.3/§5.5/§6.1): agregat indikator mutu &
// populasi gizi dihitung on-the-fly via sqlc (quality_indicator.sql) — TANPA
// tabel read-model. K1 kontinuitas memakai resolver G1 yang sama
// (gizi_followup.go — JANGAN duplikasi logika). Cache in-proc 60s di
// gizi_indicator_cache.go. Handler/route di gizi_indicator.go (Task 3).
package server

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// giziIndicatorFilter filter endpoint indikator: rentang tanggal hari merchant
// (parse + validasi di gizi_indicator.go, Task 3) + opsional wilayah/kelompok/
// unit. RangeEndExcl = date_to + 1 hari zona merchant; WindowStart = 12 bulan
// rolling sebelum range end.
type giziIndicatorFilter struct {
	MerchantID       pgtype.UUID
	DateFrom, DateTo time.Time
	RangeEndExcl     time.Time
	WindowStart      time.Time
	RegionCode       string // kode wilayah filter ("" = semua); INCLUDES turunannya
	// (desa di bawah kecamatan/kabupaten — match text-code, review 2026-12-03)

	UnitID    pgtype.UUID // tidak Valid = tanpa filter unit
	Group     string      // "", balita, anak, bumil
	TrendCode string      // kode seri tren population ("" → stunting balita)
}

// IndicatorResult satu baris indikator (kontrak plan Task 2; JSON snake_case).
// Value = null (pointer nil) saat denominator 0 — "belum ada data", bukan 0%
// (spec §9: den 0 → null; review 2026-12-03 temuan #2).
type IndicatorResult struct {
	Code          string   `json:"code"`
	Label         string   `json:"label"`
	Value         *float64 `json:"value"`
	Numerator     float64  `json:"numerator"`
	Denominator   float64  `json:"denominator"`
	PreviousValue *float64 `json:"previous_value"`
	Unit          string   `json:"unit"`
	Target        *float64 `json:"target"`
	Direction     string   `json:"direction"`
}

// giziCompositionPart komposisi TB/U balita (spec §6) + capaian M5.
type giziCompositionPart struct {
	Code  string  `json:"code"`
	Label string  `json:"label"`
	Count float64 `json:"count"`
	Value float64 `json:"value"`
}

type giziComposition struct {
	Total float64               `json:"total"`
	Parts []giziCompositionPart `json:"parts"`
}

type giziTrendPoint struct {
	Month string   `json:"month"`
	Value *float64 `json:"value"`
}

// giziM5Composition hasil M5: person ≥2 pengukuran → membaik/stabil/memburuk.
type giziM5Composition struct {
	Membaik  int64 `json:"membaik"`
	Stabil   int64 `json:"stabil"`
	Memburuk int64 `json:"memburuk"`
	Total    int64 `json:"total"`
}

// giziPopulationPayload bentuk respons GET /quality/gizi/population (spec §6).
type giziPopulationPayload struct {
	Kpi          []IndicatorResult `json:"kpi"`
	Indicators   []IndicatorResult `json:"indicators"`
	Composition  giziComposition   `json:"composition"`
	Trend        []giziTrendPoint  `json:"trend"`
	TrendCakupan []giziTrendPoint  `json:"trend_cakupan,omitempty"`
}

// giziQualityPayload bentuk respons GET /quality/gizi/quality (spec §6).
// Trend = sparkline bulanan kartu KPI mutu per kode (asesmen/intervensi/
// asupan/dokumentasi, kontrak 2026-12-03) — []titik per bulan beraktivitas;
// value null saat den bulan itu 0 (spec §9).
type giziQualityPayload struct {
	Kpi         []IndicatorResult           `json:"kpi"`
	Indicators  []IndicatorResult           `json:"indicators"`
	Composition giziComposition             `json:"composition"`
	M5          giziM5Composition           `json:"m5_composition"`
	Units       []giziUnitBreakdown         `json:"units"`
	Trend       map[string][]giziTrendPoint `json:"trend,omitempty"`
}

// giziUnitBreakdown baris breakdown per unit (department/ward).
type giziUnitBreakdown struct {
	Code        string   `json:"code"`
	Label       string   `json:"label"`
	PersonCount float64  `json:"person_count"`
	Numerator   float64  `json:"numerator"`
	Denominator float64  `json:"denominator"`
	Value       *float64 `json:"value"`
}

// pct nilai persen num/den ×100, 1 desimal; den 0 → nil (bukan 0 — spec §9
// "M3 denominator 0 → nilai null").
func pct(num, den float64) *float64 {
	if den == 0 {
		return nil
	}
	v := math.Round(num/den*1000) / 10
	return &v
}

// pctv sama dengan pct tapi kembalikan float64 (0 bila den 0) untuk komposisi.
func pctv(num, den float64) float64 {
	if den == 0 {
		return 0
	}
	return math.Round(num/den*1000) / 10
}

// calcIndicator pasangan num/den kolom agregat antropometri per kode seed
// (kontrak: pemetaan P1–P8 + komposisi; num & den difilter kelompok umur yang
// SAMA). Kode di luar antropometri → 0,0 (bumil via calcBumilIndicator).
func calcIndicator(row sqlcgen.CountGiziLatestAnthropometryRow, code string) (num, den float64) {
	switch code {
	case "prevalensi_stunting_balita":
		return float64(row.NumStuntingBalita), float64(row.DenTbuBalita)
	case "prevalensi_stunting_berat_balita":
		return float64(row.NumStuntingBerat), float64(row.DenTbuBalita)
	case "prevalensi_wasting_balita":
		return float64(row.NumWasting), float64(row.DenBbtbBalita)
	case "prevalensi_wasting_berat_balita":
		return float64(row.NumWastingBerat), float64(row.DenBbtbBalita)
	case "prevalensi_underweight_balita":
		return float64(row.NumUnderweight), float64(row.DenBbuBalita)
	case "prevalensi_lila_balita":
		return float64(row.NumLila), float64(row.DenLila)
	case "prevalensi_pendek_anak":
		return float64(row.NumPendekAnak), float64(row.DenTbuAnak)
	case "prevalensi_kurus_anak":
		return float64(row.NumKurusAnak), float64(row.DenImtu)
	default:
		return 0, 0
	}
}

// calcBumilIndicator pasangan num/den skrining pemicu_bumil (P9/P10).
func calcBumilIndicator(row sqlcgen.CountGiziLatestBumilRow, code string) (num, den float64) {
	switch code {
	case "prevalensi_kek_bumil":
		return float64(row.Kek), float64(row.BumilCount)
	case "prevalensi_anemia_bumil":
		return float64(row.Anemia), float64(row.BumilCount)
	default:
		return 0, 0
	}
}

// calcIndicatorSupports true bila kode termasuk set antropometri (P1–P8) —
// pembeda "kode bukan populasi" dari "populasi ber-denominator 0".
func calcIndicatorSupports(code string) bool {
	switch code {
	case "prevalensi_stunting_balita",
		"prevalensi_stunting_berat_balita",
		"prevalensi_wasting_balita",
		"prevalensi_wasting_berat_balita",
		"prevalensi_underweight_balita",
		"prevalensi_lila_balita",
		"prevalensi_pendek_anak",
		"prevalensi_kurus_anak":
		return true
	}
	return false
}

// calcBumilIndicatorSupports true bila kode termasuk set skrining bumil (P9/P10).
func calcBumilIndicatorSupports(code string) bool {
	switch code {
	case "prevalensi_kek_bumil", "prevalensi_anemia_bumil":
		return true
	}
	return false
}

// giziTrendCodeOf kode seri tren yang dipakai: param trend_code bila kode
// antropometri (tren bulanan hanya tersedia untuk set antro), selain itu
// default stunting balita.
func giziTrendCodeOf(code string) string {
	if calcIndicatorSupports(code) {
		return code
	}
	return "prevalensi_stunting_balita"
}

// giziTbuComposition komposisi TB/U balita (normal/stunting/sangat pendek ÷
// den_tbu_balita — kontrak plan Task 2).
func giziTbuComposition(row sqlcgen.CountGiziLatestAnthropometryRow) giziComposition {
	total := float64(row.DenTbuBalita)
	return giziComposition{
		Total: total,
		Parts: []giziCompositionPart{
			{Code: "normal", Label: "Normal", Count: float64(row.NumTbuNormal), Value: pctv(float64(row.NumTbuNormal), total)},
			{Code: "stunting", Label: "Stunting", Count: float64(row.NumStuntingBalita - row.NumStuntingBerat), Value: pctv(float64(row.NumStuntingBalita-row.NumStuntingBerat), total)},
			{Code: "sangat_pendek", Label: "Sangat pendek", Count: float64(row.NumStuntingBerat), Value: pctv(float64(row.NumStuntingBerat), total)},
		},
	}
}

// giziIndicatorCatalogMap katalog aktif ber-key code (label/unit/target/
// direction dari quality.indicator — seed 000115).
func giziIndicatorCatalogMap(ctx context.Context, q *sqlcgen.Queries) (map[string]sqlcgen.QualityIndicator, []string, error) {
	rows, err := q.ListActiveQualityIndicators(ctx)
	if err != nil {
		return nil, nil, err
	}
	m := make(map[string]sqlcgen.QualityIndicator, len(rows))
	order := make([]string, 0, len(rows))
	for _, r := range rows {
		m[r.Code] = r
		order = append(order, r.Code)
	}
	return m, order, nil
}

// giziIndicatorResult rangkai IndicatorResult dari katalog + pasangan num/den.
func giziIndicatorResult(cat sqlcgen.QualityIndicator, code string, num, den float64) IndicatorResult {
	res := IndicatorResult{
		Code:        code,
		Label:       cat.Label,
		Numerator:   num,
		Denominator: den,
		Unit:        cat.Unit,
		Direction:   cat.Direction,
	}
	if tv, ok := giziNumVal(cat.Target); ok {
		res.Target = &tv
	}
	res.Value = pct(num, den) // den 0 → nil (JSON null)
	return res
}

// giziIndicatorDomainMatch filter kelompok (group="" atau cocok domain).
func giziIndicatorDomainMatch(domain, group string) bool {
	return group == "" || group == domain
}

// computePopulation payload populasi (P1–P10 + komposisi TB/U + tren bulanan,
// spec §6). previous_value diisi handler (rentang bergeser) — Task 3.
func computePopulation(ctx context.Context, q *sqlcgen.Queries, f giziIndicatorFilter) (*giziPopulationPayload, error) {
	anthro, err := q.CountGiziLatestAnthropometry(ctx, sqlcgen.CountGiziLatestAnthropometryParams{
		MerchantID:   f.MerchantID,
		WindowStart:  pgtype.Timestamptz{Time: f.WindowStart, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		UnitID:       f.UnitID,
	})
	if err != nil {
		return nil, err
	}
	bumil, err := q.CountGiziLatestBumil(ctx, sqlcgen.CountGiziLatestBumilParams{
		MerchantID:   f.MerchantID,
		WindowStart:  pgtype.Timestamptz{Time: f.WindowStart, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		UnitID:       f.UnitID,
	})
	if err != nil {
		return nil, err
	}
	cat, order, err := giziIndicatorCatalogMap(ctx, q)
	if err != nil {
		return nil, err
	}

	indicators := make([]IndicatorResult, 0, len(order))
	for _, code := range order {
		r, ok := cat[code]
		if !ok || !giziIndicatorDomainMatch(r.Domain, f.Group) {
			continue
		}
		// Guard = "kode bukan populasi", BUKAN "denominator 0": baris kinerja
		// ber-den 0 tetap dirender 0,0% (mockup M:252-340 — 5 baris selalu ada;
		// bug live 2026-12-03: baris hilang saat kelompok belum berdata).
		var num, den float64
		switch {
		case calcIndicatorSupports(code):
			num, den = calcIndicator(anthro, code)
		case calcBumilIndicatorSupports(code):
			num, den = calcBumilIndicator(bumil, code)
		default:
			continue // bukan indikator populasi antropometri/bumil
		}
		indicators = append(indicators, giziIndicatorResult(r, code, num, den))
	}

	// KPI kartu: stunting & wasting balita (cakupan skrining di payload
	// quality — C1/C2; review 2026-12-03: komentar lama menyebut 3 kartu).
	kpi := make([]IndicatorResult, 0, 2)
	for _, code := range []string{"prevalensi_stunting_balita", "prevalensi_wasting_balita"} {
		r, ok := cat[code]
		if !ok {
			continue
		}
		num, den := calcIndicator(anthro, code)
		kpi = append(kpi, giziIndicatorResult(r, code, num, den))
	}

	trendRows, err := q.ListGiziTrendMonthly(ctx, sqlcgen.ListGiziTrendMonthlyParams{
		MerchantID:   f.MerchantID,
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		UnitID:       f.UnitID,
	})
	if err != nil {
		return nil, err
	}
	trendCode := giziTrendCodeOf(f.TrendCode)
	trend := make([]giziTrendPoint, 0, len(trendRows))
	for _, t := range trendRows {
		// Nilai tren mengikuti trend_code (bukan selalu stunting) — kolom
		// num/den lengkap tersedia di ListGiziTrendMonthly (review 2026-12-03 A1).
		var num, den float64
		switch trendCode {
		case "prevalensi_stunting_berat_balita":
			num, den = float64(t.NumStuntingBerat), float64(t.DenTbuBalita)
		case "prevalensi_wasting_balita":
			num, den = float64(t.NumWasting), float64(t.DenBbtbBalita)
		case "prevalensi_wasting_berat_balita":
			num, den = float64(t.NumWastingBerat), float64(t.DenBbtbBalita)
		case "prevalensi_underweight_balita":
			num, den = float64(t.NumUnderweight), float64(t.DenBbuBalita)
		case "prevalensi_lila_balita":
			num, den = float64(t.NumLila), float64(t.DenLila)
		case "prevalensi_pendek_anak":
			num, den = float64(t.NumPendekAnak), float64(t.DenTbuAnak)
		case "prevalensi_kurus_anak":
			num, den = float64(t.NumKurusAnak), float64(t.DenImtu)
		default:
			num, den = float64(t.NumStuntingBalita), float64(t.DenTbuBalita)
		}
		trend = append(trend, giziTrendPoint{
			Month: t.Period,
			Value: pct(num, den), // den 0 → null (spec §9)
		})
	}

	// Tren cakupan skrining (sparkline kartu C2 populasi, kontrak 2026-12-03):
	// bucket bulan admission beraktivitas; predikat = SALIN PERSIS
	// CountGiziAdmissionsRange (query ListGiziSkriningTrend); den 0 → null
	// (spec §9 — pct).
	skriningRows, err := q.ListGiziSkriningTrend(ctx, sqlcgen.ListGiziSkriningTrendParams{
		MerchantID:   f.MerchantID,
		RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		UnitID:       f.UnitID,
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
	})
	if err != nil {
		return nil, err
	}
	trendCakupan := make([]giziTrendPoint, 0, len(skriningRows))
	for _, r := range skriningRows {
		trendCakupan = append(trendCakupan, giziTrendPoint{
			Month: r.Period,
			Value: pct(float64(r.Num), float64(r.Den)),
		})
	}

	return &giziPopulationPayload{
		Kpi:          kpi,
		Indicators:   indicators,
		Composition:  giziTbuComposition(anthro),
		Trend:        trend,
		TrendCakupan: trendCakupan,
	}, nil
}

// computeQuality payload mutu (M1–M5 + K1 + C1–C2 + komposisi capaian mutu +
// breakdown unit, spec §6). Butuh gin context untuk resolver G1 (K1) —
// signature meluas dari kontrak (ctx,q,f): resolver G1 existing memakai
// *gin.Context; tidak boleh menyalin logikanya.
func computeQuality(ctx context.Context, c *gin.Context, q *sqlcgen.Queries, f giziIndicatorFilter) (*giziQualityPayload, error) {
	adm, err := q.CountGiziAdmissionsRange(ctx, sqlcgen.CountGiziAdmissionsRangeParams{
		MerchantID:   f.MerchantID,
		RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		UnitID:       f.UnitID,
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
	})
	if err != nil {
		return nil, err
	}
	orders, err := q.CountGiziOrdersRange(ctx, sqlcgen.CountGiziOrdersRangeParams{
		MerchantID:   f.MerchantID,
		RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		UnitID:       f.UnitID,
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
	})
	if err != nil {
		return nil, err
	}
	asupan, err := q.CountGiziAsupanTarget(ctx, sqlcgen.CountGiziAsupanTargetParams{
		MerchantID:   f.MerchantID,
		RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		UnitID:       f.UnitID,
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
	})
	if err != nil {
		return nil, err
	}
	doc, err := q.CountGiziEpisodeDocumentation(ctx, sqlcgen.CountGiziEpisodeDocumentationParams{
		MerchantID:   f.MerchantID,
		RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		UnitID:       f.UnitID,
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
	})
	if err != nil {
		return nil, err
	}
	pairs, err := q.ListGiziPairMeasurements(ctx, sqlcgen.ListGiziPairMeasurementsParams{
		MerchantID:   f.MerchantID,
		WindowStart:  pgtype.Timestamptz{Time: f.WindowStart, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
	})
	if err != nil {
		return nil, err
	}
	units, err := computeUnitBreakdown(ctx, q, f)
	if err != nil {
		return nil, err
	}
	k1Num, k1Den, err := computeKontinuitas(ctx, c, q, f)
	if err != nil {
		return nil, err
	}

	m5 := computeGiziM5(pairs)

	mutuTrend, err := computeMutuTrend(ctx, q, f)
	if err != nil {
		return nil, err
	}
	// Kunci kontinuitas (kontrak 2026-12-03): K1 dihitung resolver Go
	// (gizi_followup.go), bukan SQL — bucket due-month salin predikat
	// computeKontinuitas PERSIS (lihat computeKontinuitasTrend).
	kontTrend, err := computeKontinuitasTrend(ctx, c, q, f)
	if err != nil {
		return nil, err
	}
	if len(kontTrend) > 0 {
		if mutuTrend == nil {
			mutuTrend = make(map[string][]giziTrendPoint, 1)
		}
		mutuTrend["kontinuitas"] = kontTrend
	}

	cat, _, err := giziIndicatorCatalogMap(ctx, q)
	if err != nil {
		return nil, err
	}
	mk := func(code string, num, den float64) IndicatorResult {
		r, ok := cat[code]
		if !ok {
			r = sqlcgen.QualityIndicator{Code: code, Unit: "percent", Direction: "higher_better"}
		}
		return giziIndicatorResult(r, code, num, den)
	}

	m1 := mk("mutu_ketepatan_asesmen", float64(adm.ScreeningWithin24h), float64(adm.WithScreening))
	m2 := mk("mutu_waktu_intervensi", float64(orders.OrderWithin48h), float64(orders.OrderCount))
	m3 := mk("mutu_perubahan_asupan", float64(asupan.OrderMeetingTarget), float64(asupan.OrderWithSnapshot))
	m4 := mk("mutu_kepatuhan_dokumentasi", float64(doc.WithSignedAsuhanGizi), float64(doc.EpisodeCount))
	c1 := mk("cakupan_antropometri", float64(adm.WithAnthropometry), float64(adm.AdmissionCount))
	c2 := mk("cakupan_skrining_gizi", float64(adm.WithScreening), float64(adm.AdmissionCount))
	k1 := mk("kontinuitas_followup_gizi", k1Num, k1Den)
	m5res := mk("mutu_perkembangan_status", float64(m5.Membaik), float64(m5.Total))

	// Komposisi capaian mutu = rata-rata capaian M1–M4 (spec §6).
	avg := 0.0
	n := 0.0
	for _, m := range []IndicatorResult{m1, m2, m3, m4} {
		if m.Denominator > 0 && m.Value != nil {
			avg += *m.Value
			n++
		}
	}
	if n > 0 {
		avg = math.Round(avg/n*10) / 10
	}
	composition := giziComposition{
		Total: n,
		Parts: []giziCompositionPart{
			{Code: "rata_rata_mutu", Label: "Rata-rata capaian M1–M4", Count: n, Value: avg},
		},
	}

	indicators := []IndicatorResult{m1, m2, m3, m4, m5res, k1, c1, c2}
	return &giziQualityPayload{
		Kpi:         []IndicatorResult{m1, m2, m4},
		Indicators:  indicators,
		Composition: composition,
		M5:          m5,
		Units:       units,
		Trend:       mutuTrend,
	}, nil
}

// computeMutuTrend sparkline bulanan M1–M4 payload quality (kontrak
// 2026-12-03): map kode → titik {month, value} HANYA untuk bulan yang punya
// aktivitas (den>0 di ≥1 indikator dalam bulan itu); value null saat den
// bulan itu 0 untuk kode tsb (spec §9 — null, bukan 0%).
func computeMutuTrend(ctx context.Context, q *sqlcgen.Queries, f giziIndicatorFilter) (map[string][]giziTrendPoint, error) {
	rows, err := q.ListGiziMutuTrend(ctx, sqlcgen.ListGiziMutuTrendParams{
		MerchantID:   f.MerchantID,
		RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		UnitID:       f.UnitID,
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
	})
	if err != nil {
		return nil, err
	}
	type nd struct{ num, den float64 }
	vals := make(map[string]map[string]nd, 4)
	months := make(map[string]bool, len(rows))
	for _, r := range rows {
		m, ok := vals[r.Code]
		if !ok {
			m = make(map[string]nd, len(rows))
			vals[r.Code] = m
		}
		m[r.Period] = nd{float64(r.Num), float64(r.Den)}
		if r.Den > 0 {
			months[r.Period] = true
		}
	}
	if len(months) == 0 {
		return nil, nil
	}
	ordered := make([]string, 0, len(months))
	for m := range months {
		ordered = append(ordered, m)
	}
	sort.Strings(ordered)
	out := make(map[string][]giziTrendPoint, 4)
	for _, code := range []string{"asesmen", "intervensi", "asupan", "dokumentasi"} {
		series := make([]giziTrendPoint, 0, len(ordered))
		for _, m := range ordered {
			v := vals[code][m]
			series = append(series, giziTrendPoint{Month: m, Value: pct(v.num, v.den)})
		}
		out[code] = series
	}
	return out, nil
}

// computeKontinuitasTrend sparkline bulanan K1 (kontrak 2026-12-03): bucket
// = bulan JATUH TEMPO siklus (anchor waktu yang dipakai computeKontinuitas);
// predikat num/den SALIN PERSIS computeKontinuitas (den = siklus jatuh tempo
// dalam range; num = kunjungan_terakhir ≤ hari jatuh tempo). K1 dihitung
// resolver Go (giziFollowupComputedAll — cache) sehingga tren ini dihitung di
// Go, bukan CTE SQL; value null saat den bulan itu 0 (spec §9).
func computeKontinuitasTrend(ctx context.Context, c *gin.Context, q *sqlcgen.Queries, f giziIndicatorFilter) ([]giziTrendPoint, error) {
	loc, txDay, err := giziFollowupDayStarts(ctx, q, f.MerchantID)
	if err != nil {
		return nil, err
	}
	computed, err := giziFollowupComputedAll(ctx, c, q, loc, txDay, f.MerchantID)
	if err != nil {
		return nil, err
	}
	type nd struct{ num, den float64 }
	buckets := make(map[string]nd, 4)
	for _, cm := range computed {
		if cm.due == nil {
			continue
		}
		dueDay := cm.due.In(loc)
		if dueDay.Before(f.DateFrom) || !dueDay.Before(f.RangeEndExcl) {
			continue
		}
		m := dueDay.Format("2006-01")
		b := buckets[m]
		b.den++
		kt, _ := cm.item["kunjungan_terakhir"].(string)
		if kt != "" {
			kd, perr := time.ParseInLocation("2006-01-02", kt, loc)
			if perr == nil && !kd.After(time.Date(dueDay.Year(), dueDay.Month(), dueDay.Day(), 0, 0, 0, 0, loc)) {
				b.num++
			}
		}
		buckets[m] = b
	}
	if len(buckets) == 0 {
		return nil, nil
	}
	months := make([]string, 0, len(buckets))
	for m := range buckets {
		months = append(months, m)
	}
	sort.Strings(months)
	series := make([]giziTrendPoint, 0, len(months))
	for _, m := range months {
		v := buckets[m]
		series = append(series, giziTrendPoint{Month: m, Value: pct(v.num, v.den)})
	}
	return series, nil
}

// computeUnitBreakdown breakdown per unit (department/ward, spec §6 dim=unit).
func computeUnitBreakdown(ctx context.Context, q *sqlcgen.Queries, f giziIndicatorFilter) ([]giziUnitBreakdown, error) {
	rows, err := q.ListGiziUnitBreakdown(ctx, sqlcgen.ListGiziUnitBreakdownParams{
		MerchantID:   f.MerchantID,
		WindowStart:  pgtype.Timestamptz{Time: f.WindowStart, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		UnitID:       f.UnitID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]giziUnitBreakdown, 0, len(rows))
	for _, r := range rows {
		code := r.DepartmentID
		if !code.Valid {
			code = r.WardID
		}
		label := "Belum terpetakan"
		ub := giziUnitBreakdown{Label: label}
		if code.Valid {
			if s, ok := uuidJSON(code).(string); ok {
				ub.Code = s
				ub.Label = r.UnitName
			}
		}
		ub.PersonCount = float64(r.PersonCount)
		ub.Numerator = float64(r.NumStuntingBalita)
		ub.Denominator = float64(r.DenTbuBalita)
		ub.Value = pct(float64(r.NumStuntingBalita), float64(r.DenTbuBalita))
		out = append(out, ub)
	}
	return out, nil
}

// computeKontinuitas K1 via resolver G1 existing (giziFollowupComputedAll —
// cache + resolve jatuh tempo 3 anchor, JANGAN salin logika): den = siklus
// jatuh tempo dalam range; num = kunjungan_terakhir ≤ jatuh tempo (spec §6.1).
func computeKontinuitas(ctx context.Context, c *gin.Context, q *sqlcgen.Queries, f giziIndicatorFilter) (num, den float64, err error) {
	loc, txDay, err := giziFollowupDayStarts(ctx, q, f.MerchantID)
	if err != nil {
		return 0, 0, err
	}
	computed, err := giziFollowupComputedAll(ctx, c, q, loc, txDay, f.MerchantID)
	if err != nil {
		return 0, 0, err
	}
	for _, cm := range computed {
		if cm.due == nil {
			continue
		}
		dueDay := cm.due.In(loc)
		if dueDay.Before(f.DateFrom) || !dueDay.Before(f.RangeEndExcl) {
			continue
		}
		den++
		kt, _ := cm.item["kunjungan_terakhir"].(string)
		if kt == "" {
			continue
		}
		kd, perr := time.ParseInLocation("2006-01-02", kt, loc)
		if perr != nil {
			continue
		}
		if !kd.After(time.Date(dueDay.Year(), dueDay.Month(), dueDay.Day(), 0, 0, 0, 0, loc)) {
			num++
		}
	}
	return num, den, nil
}

// giziRiskRank urutan band risk: rendah(0) < sedang(1) < tinggi(2); kosong/
// tak dikenal → -1 (dianggap stabil terhadap pasangan lain).
func giziRiskRank(r any) int {
	switch r {
	case "rendah":
		return 0
	case "sedang":
		return 1
	case "tinggi":
		return 2
	default:
		return -1
	}
}

// classifyGiziM5 perbandingan band risk terakhir vs sebelumnya: turun = membaik,
// naik = memburuk, sama/kosong = stabil (spec §6.1 M5).
func classifyGiziM5(prev, cur any) string {
	pr, cr := giziRiskRank(prev), giziRiskRank(cur)
	switch {
	case pr < 0 || cr < 0 || pr == cr:
		return "stabil"
	case cr < pr:
		return "membaik"
	default:
		return "memburuk"
	}
}

// computeGiziM5 agregasi pasangan: rows terurut person, measured_at DESC →
// baris pertama per person = pengukuran terakhir, kedua = sebelumnya.
// Risk efektif per baris = TB/U, fallback BB/TB bila TB/U kosong.
func computeGiziM5(rows []sqlcgen.ListGiziPairMeasurementsRow) giziM5Composition {
	out := giziM5Composition{}
	var curPerson pgtype.UUID
	var haveCur bool
	var lastRisk any
	for _, r := range rows {
		risk := r.TbuRisk
		if risk == nil {
			risk = r.BbtbRisk
		}
		samePerson := haveCur && r.PersonID == curPerson
		if !haveCur || !samePerson {
			curPerson, haveCur, lastRisk = r.PersonID, true, risk
			continue
		}
		// baris ini = pengukuran sebelumnya untuk person yang sama
		switch classifyGiziM5(risk, lastRisk) {
		case "membaik":
			out.Membaik++
		case "memburuk":
			out.Memburuk++
		default:
			out.Stabil++
		}
		haveCur, lastRisk = false, nil
	}
	out.Total = out.Membaik + out.Stabil + out.Memburuk
	return out
}
