// internal/server/gizi_indicator_region.go
// Gizi-Stunting G3 Task 4 (spec 2026-12-02 §6): breakdown wilayah (drill
// kabupaten|kecamatan|desa + baris belum terpetakan), nilai per `code`
// (keluarga band antropometri, pemicu_bumil, admission-based C1/C2 +
// M1/M2/M4), dan katalog regions. Route tetap terdaftar di
// RegisterGiziIndicatorRoutes (gizi_indicator.go).
package server

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// giziBreakdownRow satu baris breakdown (spec §6): code null = belum
// terpetakan; indicators = nilai indikator `code` pada baris itu.
type giziBreakdownRow struct {
	Code          *string                           `json:"code"`
	Label         string                            `json:"label"`
	Level         string                            `json:"level"`
	PersonCount   float64                           `json:"person_count"`
	Indicators    map[string]giziBreakdownIndicator `json:"indicators"`
	ChildrenCount int64                             `json:"children_count"`
}

// giziBreakdownIndicator nilai indikator per baris (den 0 → value null,
// konsisten pct spec §9).
type giziBreakdownIndicator struct {
	Value       *float64 `json:"value"`
	Numerator   float64  `json:"numerator"`
	Denominator float64  `json:"denominator"`
}

// giziRegionLevelSegments level → jumlah segmen kode wilayah
// (kabupaten=2, kecamatan=3, desa=4; default kecamatan).
func giziRegionLevelSegments(level string) int {
	switch level {
	case "kabupaten":
		return 2
	case "desa":
		return 4
	default:
		return 3
	}
}

// giziBreakdownFamilyOf keluarga sumber per kode katalog; "" = tidak
// didukung breakdown (handler → 400 indicator_not_supported_for_breakdown).
func giziBreakdownFamilyOf(code string) string {
	switch code {
	case "prevalensi_stunting_balita", "prevalensi_stunting_berat_balita",
		"prevalensi_wasting_balita", "prevalensi_wasting_berat_balita",
		"prevalensi_underweight_balita", "prevalensi_lila_balita",
		"prevalensi_pendek_anak", "prevalensi_kurus_anak":
		return "anthro"
	case "prevalensi_kek_bumil", "prevalensi_anemia_bumil":
		return "bumil"
	case "cakupan_antropometri", "cakupan_skrining_gizi", "mutu_ketepatan_asesmen":
		return "admission"
	case "mutu_waktu_intervensi":
		return "order"
	case "mutu_kepatuhan_dokumentasi":
		return "episode"
	default:
		return ""
	}
}

// giziBandCounts agregat band antropometri per baris (sama semantik dengan
// kolom CountGiziLatestAnthropometry) — dipakai region & unit.
type giziBandCounts struct {
	DenTbuBalita, DenTbuAnak    int64
	DenBbtbBalita, DenBbuBalita int64
	DenLila, DenImtu            int64
	NumStuntingBalita           int64
	NumStuntingBerat            int64
	NumWasting, NumWastingBerat int64
	NumUnderweight              int64
	NumLila                     int64
	NumPendekAnak, NumKurusAnak int64
}

// giziBandPair pasangan num/den per kode prevalensi antropometri (kontrak
// plan Task 2 — pemetaan sama dengan calcIndicator).
func giziBandPair(b giziBandCounts, code string) (float64, float64) {
	switch code {
	case "prevalensi_stunting_balita":
		return float64(b.NumStuntingBalita), float64(b.DenTbuBalita)
	case "prevalensi_stunting_berat_balita":
		return float64(b.NumStuntingBerat), float64(b.DenTbuBalita)
	case "prevalensi_wasting_balita":
		return float64(b.NumWasting), float64(b.DenBbtbBalita)
	case "prevalensi_wasting_berat_balita":
		return float64(b.NumWastingBerat), float64(b.DenBbtbBalita)
	case "prevalensi_underweight_balita":
		return float64(b.NumUnderweight), float64(b.DenBbuBalita)
	case "prevalensi_lila_balita":
		return float64(b.NumLila), float64(b.DenLila)
	case "prevalensi_pendek_anak":
		return float64(b.NumPendekAnak), float64(b.DenTbuAnak)
	case "prevalensi_kurus_anak":
		return float64(b.NumKurusAnak), float64(b.DenImtu)
	default:
		return 0, 0
	}
}

// giziBreakdownRowOf rangkai baris respons (spec §6) dari agregat satu
// indikator; regionCode "" → JSON code null + label "Belum terpetakan".
func giziBreakdownRowOf(regionCode, label, level string, personCount, children int64, code string, num, den float64) giziBreakdownRow {
	var cp *string
	if regionCode != "" {
		s := regionCode
		cp = &s
	}
	return giziBreakdownRow{
		Code:        cp,
		Label:       label,
		Level:       level,
		PersonCount: float64(personCount),
		Indicators: map[string]giziBreakdownIndicator{
			code: {Value: pct(num, den), Numerator: num, Denominator: den},
		},
		ChildrenCount: children,
	}
}

// giziBreakdownMeta meta respons breakdown (kontrak silent: filter echo +
// computed_at hari merchant + total person).
func giziBreakdownMeta(c *gin.Context, f giziIndicatorFilter, loc *time.Location, level, code string, total float64) gin.H {
	parent := any(nil)
	if p := c.Query("parent_code"); p != "" {
		parent = p
	}
	return gin.H{
		"date_from":    f.DateFrom.Format("2006-01-02"),
		"date_to":      f.DateTo.Format("2006-01-02"),
		"dim":          c.Query("dim"),
		"level":        level,
		"parent_code":  parent,
		"code":         code,
		"computed_at":  time.Now().In(loc).Format(time.RFC3339),
		"person_count": total,
	}
}

// GiziBreakdownHandler godoc
// @Summary Breakdown indikator per dimensi (dim=unit|region)
// @Tags gizi-indicator
// @Security BearerAuth
// @Param dim query string true "unit|region"
// @Param level query string false "kabupaten|kecamatan|desa (region; default kecamatan)"
// @Param parent_code query string false "Kode wilayah parent untuk drill"
// @Param code query string false "Kode indikator (default prevalensi_stunting_balita)"
// @Param date_from query string true "Mulai rentang (YYYY-MM-DD, hari merchant)"
// @Param date_to query string true "Akhir rentang inklusif (YYYY-MM-DD, hari merchant)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /quality/gizi/breakdown [get]
func GiziBreakdownHandler(c *gin.Context) {
	merchantID := AuthMerchantID(c)
	if !RequirePermissionForMerchant(c, PermQualityIndicatorView, merchantID) {
		return
	}
	dim := c.Query("dim")
	if dim != "unit" && dim != "region" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "dim_invalid"})
		return
	}
	f, ok := parseGiziFilter(c)
	if !ok {
		return
	}
	level := c.DefaultQuery("level", "kecamatan")
	if dim == "unit" {
		level = "unit"
	} else {
		switch level {
		case "kabupaten", "kecamatan", "desa":
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "level_invalid"})
			return
		}
	}
	parentCode := ""
	if p := c.Query("parent_code"); p != "" {
		if !giziRegionCodeRe.MatchString(p) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "parent_code_invalid"})
			return
		}
		parentCode = p
	}
	code := c.DefaultQuery("code", "prevalensi_stunting_balita")
	if giziBreakdownFamilyOf(code) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "indicator_not_supported_for_breakdown"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	loc, err := merchantLocation(c.Request.Context(), q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var rows []giziBreakdownRow
	if dim == "region" {
		rows, err = computeRegionBreakdown(c.Request.Context(), q, f,
			giziRegionLevelSegments(level), parentCode, code)
	} else {
		rows, err = computeUnitBreakdownRows(c.Request.Context(), q, f, code)
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total := 0.0
	for _, r := range rows {
		total += r.PersonCount
	}
	if rows == nil {
		rows = []giziBreakdownRow{}
	}
	c.JSON(http.StatusOK, gin.H{"data": rows, "meta": giziBreakdownMeta(c, f, loc, level, code, total)})
}

// giziBreakdownWindowParams parameter window/range umum query breakdown.
type giziBreakdownWindowParams struct {
	MerchantID    pgtype.UUID
	WindowStart   pgtype.Timestamptz
	RangeEndExcl  pgtype.Timestamptz
	RangeStart    pgtype.Timestamptz
	ParentCode    pgtype.Text
	LevelSegments int32
}

func giziBreakdownWindowParamsOf(f giziIndicatorFilter, segments int, parentCode string) giziBreakdownWindowParams {
	return giziBreakdownWindowParams{
		MerchantID:    f.MerchantID,
		WindowStart:   pgtype.Timestamptz{Time: f.WindowStart, Valid: true},
		RangeEndExcl:  pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		RangeStart:    pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
		ParentCode:    pgtype.Text{String: parentCode, Valid: parentCode != ""},
		LevelSegments: int32(segments),
	}
}

// computeRegionBreakdown breakdown wilayah per `code` (spec §6): baris
// belum terpetakan region_code NULL, urut person_count DESC.
func computeRegionBreakdown(ctx context.Context, q *sqlcgen.Queries, f giziIndicatorFilter, segments int, parentCode, code string) ([]giziBreakdownRow, error) {
	p := giziBreakdownWindowParamsOf(f, segments, parentCode)
	out := []giziBreakdownRow{}
	switch giziBreakdownFamilyOf(code) {
	case "anthro":
		rows, err := q.ListGiziRegionBreakdown(ctx, sqlcgen.ListGiziRegionBreakdownParams{
			MerchantID:    p.MerchantID,
			WindowStart:   p.WindowStart,
			RangeEndExcl:  p.RangeEndExcl,
			ParentCode:    p.ParentCode,
			LevelSegments: p.LevelSegments,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			num, den := giziBandPair(giziBandCounts{
				DenTbuBalita: r.DenTbuBalita, DenTbuAnak: r.DenTbuAnak,
				DenBbtbBalita: r.DenBbtbBalita, DenBbuBalita: r.DenBbuBalita,
				DenLila: r.DenLila, DenImtu: r.DenImtu,
				NumStuntingBalita: r.NumStuntingBalita, NumStuntingBerat: r.NumStuntingBerat,
				NumWasting: r.NumWasting, NumWastingBerat: r.NumWastingBerat,
				NumUnderweight: r.NumUnderweight, NumLila: r.NumLila,
				NumPendekAnak: r.NumPendekAnak, NumKurusAnak: r.NumKurusAnak,
			}, code)
			out = append(out, giziBreakdownRowOf(r.RegionCode, r.Label, regionLevelName(segments), r.PersonCount, r.ChildrenCount, code, num, den))
		}
	case "bumil":
		rows, err := q.ListGiziRegionBumilBreakdown(ctx, sqlcgen.ListGiziRegionBumilBreakdownParams{
			MerchantID:    p.MerchantID,
			WindowStart:   p.WindowStart,
			RangeEndExcl:  p.RangeEndExcl,
			ParentCode:    p.ParentCode,
			LevelSegments: p.LevelSegments,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			var num float64
			switch code {
			case "prevalensi_kek_bumil":
				num = float64(r.Kek)
			default: // prevalensi_anemia_bumil
				num = float64(r.Anemia)
			}
			out = append(out, giziBreakdownRowOf(r.RegionCode, r.Label, regionLevelName(segments), r.BumilCount, 0, code, num, float64(r.BumilCount)))
		}
	case "admission":
		rows, err := q.ListGiziRegionAdmissionBreakdown(ctx, sqlcgen.ListGiziRegionAdmissionBreakdownParams{
			MerchantID:    p.MerchantID,
			RangeStart:    p.RangeStart,
			RangeEndExcl:  p.RangeEndExcl,
			ParentCode:    p.ParentCode,
			LevelSegments: p.LevelSegments,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			num, den := giziAdmissionPair(r.WithAnthropometry, r.WithScreening, r.ScreeningWithin24h, r.AdmissionCount, code)
			out = append(out, giziBreakdownRowOf(r.RegionCode, r.Label, regionLevelName(segments), r.AdmissionCount, 0, code, num, den))
		}
	case "order":
		rows, err := q.ListGiziRegionOrderBreakdown(ctx, sqlcgen.ListGiziRegionOrderBreakdownParams{
			MerchantID:    p.MerchantID,
			RangeStart:    p.RangeStart,
			RangeEndExcl:  p.RangeEndExcl,
			ParentCode:    p.ParentCode,
			LevelSegments: p.LevelSegments,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out = append(out, giziBreakdownRowOf(r.RegionCode, r.Label, regionLevelName(segments), r.OrderCount, 0, code, float64(r.OrderWithin48h), float64(r.OrderCount)))
		}
	case "episode":
		rows, err := q.ListGiziRegionEpisodeBreakdown(ctx, sqlcgen.ListGiziRegionEpisodeBreakdownParams{
			MerchantID:    p.MerchantID,
			RangeStart:    p.RangeStart,
			RangeEndExcl:  p.RangeEndExcl,
			ParentCode:    p.ParentCode,
			LevelSegments: p.LevelSegments,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out = append(out, giziBreakdownRowOf(r.RegionCode, r.Label, regionLevelName(segments), r.EpisodeCount, 0, code, float64(r.WithSignedAsuhanGizi), float64(r.EpisodeCount)))
		}
	}
	return out, nil
}

// giziAdmissionPair pasangan num/den indikator admission-based
// (C1/C2 num=admission dengan antropometri/skrining, den=admission; M1
// num=skrining ≤24 jam, den=admission dengan skrining).
func giziAdmissionPair(withAnthro, withScreening, within24h, admissionCount int64, code string) (float64, float64) {
	switch code {
	case "cakupan_antropometri":
		return float64(withAnthro), float64(admissionCount)
	case "cakupan_skrining_gizi":
		return float64(withScreening), float64(admissionCount)
	default: // mutu_ketepatan_asesmen
		return float64(within24h), float64(withScreening)
	}
}

// regionLevelName nama level untuk JSON (spec §6).
func regionLevelName(segments int) string {
	switch segments {
	case 2:
		return "kabupaten"
	case 4:
		return "desa"
	default:
		return "kecamatan"
	}
}

// giziUnitKey UUID department/ward baris unit (department dulu, ward).
func giziUnitKey(departmentID, wardID pgtype.UUID) (string, bool) {
	id := departmentID
	if !id.Valid {
		id = wardID
	}
	if !id.Valid {
		return "", false
	}
	return id.String(), true
}

// computeUnitBreakdownRows breakdown unit per `code` (spec §6 dim=unit:
// department/ward — person, N, %; level "unit", children_count 0).
func computeUnitBreakdownRows(ctx context.Context, q *sqlcgen.Queries, f giziIndicatorFilter, code string) ([]giziBreakdownRow, error) {
	out := []giziBreakdownRow{}
	uncoded := func(r sqlcgen.ListGiziUnitBreakdownRow) (string, string) {
		// kode unit (uuid) + label; unit tanpa department/ward → code kosong.
		code, ok := giziUnitKey(r.DepartmentID, r.WardID)
		if !ok {
			return "", "Belum terpetakan"
		}
		return code, r.UnitName
	}
	switch giziBreakdownFamilyOf(code) {
	case "anthro":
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
		for _, r := range rows {
			ucode, ulabel := uncoded(r)
			num, den := giziBandPair(giziBandCounts{
				DenTbuBalita: r.DenTbuBalita, DenTbuAnak: r.DenTbuAnak,
				DenBbtbBalita: r.DenBbtbBalita, DenBbuBalita: r.DenBbuBalita,
				DenLila: r.DenLila, DenImtu: r.DenImtu,
				NumStuntingBalita: r.NumStuntingBalita, NumStuntingBerat: r.NumStuntingBerat,
				NumWasting: r.NumWasting, NumWastingBerat: r.NumWastingBerat,
				NumUnderweight: r.NumUnderweight, NumLila: r.NumLila,
				NumPendekAnak: r.NumPendekAnak, NumKurusAnak: r.NumKurusAnak,
			}, code)
			out = append(out, giziBreakdownRowOf(ucode, ulabel, "unit", r.PersonCount, 0, code, num, den))
		}
	case "bumil":
		rows, err := q.ListGiziUnitBumilBreakdown(ctx, sqlcgen.ListGiziUnitBumilBreakdownParams{
			MerchantID:   f.MerchantID,
			WindowStart:  pgtype.Timestamptz{Time: f.WindowStart, Valid: true},
			RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
			RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			var num float64
			if code == "prevalensi_kek_bumil" {
				num = float64(r.Kek)
			} else {
				num = float64(r.Anemia)
			}
			ucode, ok := giziUnitKey(r.DepartmentID, r.WardID)
			label := r.UnitName
			if !ok {
				ucode, label = "", "Belum terpetakan"
			}
			out = append(out, giziBreakdownRowOf(ucode, label, "unit", r.BumilCount, 0, code, num, float64(r.BumilCount)))
		}
	case "admission":
		rows, err := q.ListGiziUnitAdmissionBreakdown(ctx, sqlcgen.ListGiziUnitAdmissionBreakdownParams{
			MerchantID:   f.MerchantID,
			RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
			RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
			RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			num, den := giziAdmissionPair(r.WithAnthropometry, r.WithScreening, r.ScreeningWithin24h, r.AdmissionCount, code)
			ucode, ok := giziUnitKey(r.DepartmentID, r.WardID)
			label := r.UnitName
			if !ok {
				ucode, label = "", "Belum terpetakan"
			}
			out = append(out, giziBreakdownRowOf(ucode, label, "unit", r.AdmissionCount, 0, code, num, den))
		}
	case "order":
		rows, err := q.ListGiziUnitOrderBreakdown(ctx, sqlcgen.ListGiziUnitOrderBreakdownParams{
			MerchantID:   f.MerchantID,
			RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
			RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
			RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			ucode, ok := giziUnitKey(r.DepartmentID, r.WardID)
			label := r.UnitName
			if !ok {
				ucode, label = "", "Belum terpetakan"
			}
			out = append(out, giziBreakdownRowOf(ucode, label, "unit", r.OrderCount, 0, code, float64(r.OrderWithin48h), float64(r.OrderCount)))
		}
	case "episode":
		rows, err := q.ListGiziUnitEpisodeBreakdown(ctx, sqlcgen.ListGiziUnitEpisodeBreakdownParams{
			MerchantID:   f.MerchantID,
			RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
			RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
			RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			ucode, ok := giziUnitKey(r.DepartmentID, r.WardID)
			label := r.UnitName
			if !ok {
				ucode, label = "", "Belum terpetakan"
			}
			out = append(out, giziBreakdownRowOf(ucode, label, "unit", r.EpisodeCount, 0, code, float64(r.WithSignedAsuhanGizi), float64(r.EpisodeCount)))
		}
	}
	return out, nil
}

// GiziRegionsHandler godoc
// @Summary Katalog ringkas wilayah (code, label, level)
// @Tags gizi-indicator
// @Security BearerAuth
// @Param level query string false "kabupaten|kecamatan|desa (default kecamatan)"
// @Param parent_code query string false "Kode wilayah parent (LIKE prefix)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /quality/gizi/regions [get]
func GiziRegionsHandler(c *gin.Context) {
	merchantID := AuthMerchantID(c)
	if !RequirePermissionForMerchant(c, PermQualityIndicatorView, merchantID) {
		return
	}
	level := c.DefaultQuery("level", "kecamatan")
	switch level {
	case "kabupaten", "kecamatan", "desa":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "level_invalid"})
		return
	}
	parentCode := ""
	if p := c.Query("parent_code"); p != "" {
		if !giziRegionCodeRe.MatchString(p) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "parent_code_invalid"})
			return
		}
		parentCode = p
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListRegionConcepts(c.Request.Context(), sqlcgen.ListRegionConceptsParams{
		Dots:       int32(giziRegionLevelSegments(level) - 1),
		ParentCode: pgtype.Text{String: parentCode, Valid: parentCode != ""},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, gin.H{"code": r.Code, "label": r.Label, "level": level})
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}
