// internal/server/gizi_indicator.go
// Gizi-Stunting G3 (spec 2026-12-02 §6): endpoint read-only indikator mutu &
// populasi gizi — population, quality, breakdown (dim=unit), export.csv.
// Kalkulasi di gizi_indicator_calc.go (Task 2), cache in-proc di
// gizi_indicator_cache.go. Breakdown wilayah (dim=region) + regions katalog =
// Task 4 (gizi_indicator_region.go). Dipanggil dari server.go.
package server

import (
	"context"
	"encoding/csv"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermQualityIndicatorView permission indikator mutu gizi (seed migration 000115).
const PermQualityIndicatorView = "quality.indicator.view"

// giziRegionCodeRe kode wilayah ber-titik: kabupaten(.kecamatan)(.desa)(.4 digit).
var giziRegionCodeRe = regexp.MustCompile(`^\d{2}(\.\d{2})?(\.\d{2})?(\.\d{4})?$`)

// RegisterGiziIndicatorRoutes wires the gizi indicator endpoints (spec §6);
// dipanggil dari server.go.
func RegisterGiziIndicatorRoutes(rg *gin.RouterGroup) {
	rg.GET("/quality/gizi/population", GiziPopulationHandler)
	rg.GET("/quality/gizi/quality", GiziQualityHandler)
	rg.GET("/quality/gizi/breakdown", GiziBreakdownHandler)
	rg.GET("/quality/gizi/regions", GiziRegionsHandler)
	rg.GET("/quality/gizi/export.csv", AccessLog("gizi_indicator", "export", "view"), GiziExportCsvHandler)
}

// giziIndicatorEnvelope payload ter-cache + meta count (person/admission) —
// internal, bukan bentuk JSON (JSON tetap {"data","meta"} per handler).
type giziIndicatorEnvelope struct {
	Payload                 any
	PersonCount, AdmCount   int64
	Unmapped                int64  // person tanpa kode wilayah (spec §6 meta)
	TrendCode               string // kode seri tren yang benar-benar dipakai
	RegionCode, Group, Unit string // echo filter untuk meta
}

// parseGiziFilter parse + validasi query filter endpoint indikator (kontrak
// plan Task 3 literal): date_from/date_to wajib YYYY-MM-DD, date_from ≤
// date_to, rentang maks 366 hari; region_code opsional (format); group ∈
// {"",balita,anak,bumil}; unit_id uuid opsional. RangeEndExcl = date_to + 1
// hari zona merchant; WindowStart = date_to − 12 bulan. Error → 400 + false.
func parseGiziFilter(c *gin.Context) (giziIndicatorFilter, bool) {
	var f giziIndicatorFilter
	merchantID := AuthMerchantID(c)
	q := sqlcgen.New(TxFromContext(c))
	loc, err := merchantLocation(c.Request.Context(), q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return f, false
	}
	f.MerchantID = merchantID

	fromDay, err := time.Parse("2006-01-02", c.Query("date_from"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "format tanggal harus YYYY-MM-DD"})
		return f, false
	}
	toDay, err := time.Parse("2006-01-02", c.Query("date_to"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "format tanggal harus YYYY-MM-DD"})
		return f, false
	}
	if fromDay.After(toDay) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "date_range_invalid"})
		return f, false
	}
	if toDay.Sub(fromDay) > 366*24*time.Hour {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rentang_maks_366_hari"})
		return f, false
	}
	f.DateFrom = time.Date(fromDay.Year(), fromDay.Month(), fromDay.Day(), 0, 0, 0, 0, loc)
	f.DateTo = time.Date(toDay.Year(), toDay.Month(), toDay.Day(), 0, 0, 0, 0, loc)
	f.RangeEndExcl = f.DateTo.AddDate(0, 0, 1)
	f.WindowStart = f.DateTo.AddDate(0, -12, 0)

	if rc := c.Query("region_code"); rc != "" {
		if !giziRegionCodeRe.MatchString(rc) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "region_code_invalid"})
			return f, false
		}
		// Resolve kode → validasi keberadaan di katalog wilayah (Task 4,
		// GetGiziRegionConceptByCode); unknown → 400, error DB lain → 500
		// (review iterasi-4 rendah). Simpan KODE wilayah (bukan UUID): filter
		// mencakup turunan (desa di bawah kecamatan/kabupaten — match
		// text-code, review iterasi-2 API #1).
		if _, err := q.GetGiziRegionConceptByCode(c.Request.Context(), rc); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "region_code_unknown"})
				return f, false
			}
			respondInternalError(c, err)
			return f, false
		}
		f.RegionCode = rc
	}
	switch g := c.Query("group"); g {
	case "", "balita", "anak", "bumil":
		f.Group = g
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "group_invalid"})
		return f, false
	}
	// trend_code: seri tren population (review 2026-12-03 A1) — kode di luar
	// set antro diabaikan (fallback stunting balita, bukan error).
	f.TrendCode = giziTrendCodeOf(c.Query("trend_code"))
	if u := c.Query("unit_id"); u != "" {
		id, ok := parseUUID(u)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unit_id_invalid"})
			return f, false
		}
		f.UnitID = id
	}
	return f, true
}

// giziIndicatorCounts meta person_count (person terpantau window) +
// admission_count (admission dalam range).
func giziIndicatorCounts(ctx context.Context, q *sqlcgen.Queries, f giziIndicatorFilter) (pc, ac int64, err error) {
	anthro, err := q.CountGiziLatestAnthropometry(ctx, sqlcgen.CountGiziLatestAnthropometryParams{
		MerchantID:   f.MerchantID,
		WindowStart:  pgtype.Timestamptz{Time: f.WindowStart, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
		UnitID:       f.UnitID,
	})
	if err != nil {
		return 0, 0, err
	}
	adm, err := q.CountGiziAdmissionsRange(ctx, sqlcgen.CountGiziAdmissionsRangeParams{
		MerchantID:   f.MerchantID,
		RangeStart:   pgtype.Timestamptz{Time: f.DateFrom, Valid: true},
		RangeEndExcl: pgtype.Timestamptz{Time: f.RangeEndExcl, Valid: true},
		UnitID:       f.UnitID,
		RegionCode:   pgtype.Text{String: f.RegionCode, Valid: f.RegionCode != ""},
	})
	if err != nil {
		return 0, 0, err
	}
	return anthro.PersonCount, adm.AdmissionCount, nil
}

// giziPreviousFilter rentang sebelumnya sama panjang, berdekatan sebelum
// date_from (spec §6 "previous"); WindowStart ikut bergeser.
func giziPreviousFilter(f giziIndicatorFilter) giziIndicatorFilter {
	days := int(f.DateTo.Sub(f.DateFrom).Hours()/24) + 1
	p := f
	p.DateFrom = f.DateFrom.AddDate(0, 0, -days)
	p.DateTo = f.DateFrom.AddDate(0, 0, -1)
	p.RangeEndExcl = f.DateFrom
	p.WindowStart = p.DateTo.AddDate(0, -12, 0)
	return p
}

// giziApplyPrevious isi previous_value per kode dari payload rentang sebelum.
func giziApplyPrevious(results []IndicatorResult, prev []IndicatorResult) {
	m := make(map[string]IndicatorResult, len(prev))
	for _, r := range prev {
		m[r.Code] = r
	}
	for i := range results {
		if p, ok := m[results[i].Code]; ok {
			results[i].PreviousValue = p.Value
		}
	}
}

// giziIndicatorMeta meta respons (kontrak spec §6): computed_at RFC3339
// waktu merchant; unmapped_region_count diisi Task 4 (query wilayah).
func giziIndicatorMeta(f giziIndicatorFilter, loc *time.Location, env giziIndicatorEnvelope) gin.H {
	group := any(nil)
	if env.Group != "" {
		group = env.Group
	}
	unit := any(nil)
	if env.Unit != "" {
		unit = env.Unit
	}
	region := any(nil)
	if env.RegionCode != "" {
		region = env.RegionCode
	}
	return gin.H{
		"date_from":             f.DateFrom.Format("2006-01-02"),
		"date_to":               f.DateTo.Format("2006-01-02"),
		"region_code":           region,
		"group":                 group,
		"unit_id":               unit,
		"computed_at":           time.Now().In(loc).Format(time.RFC3339),
		"person_count":          env.PersonCount,
		"admission_count":       env.AdmCount,
		"unmapped_region_count": env.Unmapped,
		"trend_code":            env.TrendCode,
	}
}

// GiziPopulationHandler godoc
// @Summary KPI + indikator P1–P10 + komposisi TB/U + tren bulanan populasi gizi
// @Tags gizi-indicator
// @Security BearerAuth
// @Param date_from query string true "Mulai rentang (YYYY-MM-DD, hari merchant)"
// @Param date_to query string true "Akhir rentang inklusif (YYYY-MM-DD, hari merchant)"
// @Param region_code query string false "Kode wilayah ber-titik (mis. 33.22.01)"
// @Param group query string false "balita|anak|bumil"
// @Param unit_id query string false "UUID department/ward"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /quality/gizi/population [get]
func GiziPopulationHandler(c *gin.Context) {
	merchantID := AuthMerchantID(c)
	if !RequirePermissionForMerchant(c, PermQualityIndicatorView, merchantID) {
		return
	}
	f, ok := parseGiziFilter(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	loc, err := merchantLocation(c.Request.Context(), q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	raw, err := q.GiziIndicatorFingerprint(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	fp := giziIndicatorFingerprint("population", f, raw)
	cached, hit := giziIndicatorCacheGet(merchantID, fp)
	env, _ := cached.(giziIndicatorEnvelope)
	if !hit {
		payload, err := computePopulation(c.Request.Context(), q, f)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		prev, err := computePopulation(c.Request.Context(), q, giziPreviousFilter(f))
		if err != nil {
			respondInternalError(c, err)
			return
		}
		giziApplyPrevious(payload.Kpi, prev.Kpi)
		giziApplyPrevious(payload.Indicators, prev.Indicators)
		pc, ac, err := giziIndicatorCounts(c.Request.Context(), q, f)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		env = giziIndicatorEnvelope{
			Payload:     payload,
			PersonCount: pc, AdmCount: ac,
			RegionCode: c.Query("region_code"), Group: c.Query("group"), Unit: c.Query("unit_id"),
		}
		giziIndicatorCachePut(merchantID, fp, env)
	}
	// Meta di luar cache-branch (review 2026-12-03 #4): kode tren aktual +
	// unmapped region. Saat filter wilayah aktif, unmapped = 0 (bucket
	// "belum terpetakan" tidak bermakna pada subset wilayah terfilter);
	// tanpa filter: hitung dari breakdown antro kecamatan, error = keras
	// (konsisten giziIndicatorCounts — review iterasi-2 API #2).
	env.TrendCode = giziTrendCodeOf(f.TrendCode)
	if f.RegionCode == "" {
		regRows, err := computeRegionBreakdown(c.Request.Context(), q, f, giziRegionLevelSegments("kecamatan"), "", "prevalensi_stunting_balita")
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, b := range regRows {
			if b.Code == nil {
				env.Unmapped = int64(b.PersonCount)
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": env.Payload, "meta": giziIndicatorMeta(f, loc, env)})
}

// GiziQualityHandler godoc
// @Summary Indikator mutu M1–M5 + K1 + C1–C2 + komposisi capaian + per unit
// @Tags gizi-indicator
// @Security BearerAuth
// @Param date_from query string true "Mulai rentang (YYYY-MM-DD, hari merchant)"
// @Param date_to query string true "Akhir rentang inklusif (YYYY-MM-DD, hari merchant)"
// @Param region_code query string false "Kode wilayah ber-titik (mis. 33.22.01)"
// @Param group query string false "balita|anak|bumil"
// @Param unit_id query string false "UUID department/ward"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /quality/gizi/quality [get]
func GiziQualityHandler(c *gin.Context) {
	merchantID := AuthMerchantID(c)
	if !RequirePermissionForMerchant(c, PermQualityIndicatorView, merchantID) {
		return
	}
	f, ok := parseGiziFilter(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	loc, err := merchantLocation(c.Request.Context(), q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	raw, err := q.GiziIndicatorFingerprint(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	fp := giziIndicatorFingerprint("quality", f, raw)
	cached, hit := giziIndicatorCacheGet(merchantID, fp)
	env, _ := cached.(giziIndicatorEnvelope)
	if !hit {
		payload, err := computeQuality(c.Request.Context(), c, q, f)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		prev, err := computeQuality(c.Request.Context(), c, q, giziPreviousFilter(f))
		if err != nil {
			respondInternalError(c, err)
			return
		}
		giziApplyPrevious(payload.Kpi, prev.Kpi)
		giziApplyPrevious(payload.Indicators, prev.Indicators)
		pc, ac, err := giziIndicatorCounts(c.Request.Context(), q, f)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		env = giziIndicatorEnvelope{
			Payload:     payload,
			PersonCount: pc, AdmCount: ac,
			RegionCode: c.Query("region_code"), Group: c.Query("group"), Unit: c.Query("unit_id"),
		}
		giziIndicatorCachePut(merchantID, fp, env)
	}
	c.JSON(http.StatusOK, gin.H{"data": env.Payload, "meta": giziIndicatorMeta(f, loc, env)})
}

// GiziBreakdownHandler dipindah ke gizi_indicator_region.go (Task 4:
// dim=region + level + parent_code + nilai per `code`).

// giziFmtCsv desimal titik 2 tempat (kontrak export CSV).
func giziFmtCsv(f float64) string {
	return strconv.FormatFloat(f, 'f', 2, 64)
}

// giziFmtOptCsv float opsional (nil → kosong).
func giziFmtOptCsv(f *float64) string {
	if f == nil {
		return ""
	}
	return giziFmtCsv(*f)
}

// giziExportIndicatorRow satu baris CSV export (kontrak header Task 3).
func giziExportIndicatorRow(view string, f giziIndicatorFilter, env giziIndicatorEnvelope, r IndicatorResult, cat map[string]sqlcgen.QualityIndicator, dimCode, dimLabel string) []string {
	window, band := "", ""
	if c, ok := cat[r.Code]; ok {
		if c.WindowPeriod.Valid {
			window = c.WindowPeriod.String
		}
		if c.BandSource.Valid {
			band = c.BandSource.String
		}
	}
	unit := env.Unit
	row := []string{
		view,
		f.DateFrom.Format("2006-01-02"),
		f.DateTo.Format("2006-01-02"),
		env.RegionCode,
		env.Group,
		unit,
		r.Code,
		r.Label,
		giziFmtCsv(r.Numerator),
		giziFmtCsv(r.Denominator),
		giziFmtOptCsv(r.Value),
		window,
		band,
	}
	if view == "region" || view == "unit" {
		row = append(row, dimCode, dimLabel)
	}
	return row
}

// GiziExportCsvHandler godoc
// @Summary Export CSV indikator (view=population|quality|region|unit; BOM, RFC 4180)
// @Tags gizi-indicator
// @Security BearerAuth
// @Param view query string true "population|quality|region|unit"
// @Param date_from query string true "Mulai rentang (YYYY-MM-DD, hari merchant)"
// @Param date_to query string true "Akhir rentang inklusif (YYYY-MM-DD, hari merchant)"
// @Param region_code query string false "Kode wilayah ber-titik"
// @Param group query string false "balita|anak|bumil"
// @Param unit_id query string false "UUID department/ward"
// @Success 200 {string} string "CSV"
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /quality/gizi/export.csv [get]
func GiziExportCsvHandler(c *gin.Context) {
	merchantID := AuthMerchantID(c)
	if !RequirePermissionForMerchant(c, PermQualityIndicatorView, merchantID) {
		return
	}
	view := c.Query("view")
	switch view {
	case "population", "quality", "region", "unit":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "view_invalid"})
		return
	}
	f, ok := parseGiziFilter(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	loc, err := merchantLocation(c.Request.Context(), q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	cat, _, err := giziIndicatorCatalogMap(c.Request.Context(), q)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	env := giziIndicatorEnvelope{
		RegionCode: c.Query("region_code"), Group: c.Query("group"), Unit: c.Query("unit_id"),
	}
	baseHeader := []string{
		"view", "date_from", "date_to", "region_code", "group", "unit_id",
		"indicator_code", "label", "numerator", "denominator", "value", "window", "band_source",
	}
	dimHeader := []string{"dimension_code", "dimension_label"}

	// Validasi view=region SEBELUM BOM/header ditulis: gin meng-commit 200
	// pada Write pertama — error setelahnya menghasilkan 200 + CSV korup +
	// JSON tempel (review iterasi-4 BERAT).
	if view == "region" {
		switch c.Query("level") {
		case "kabupaten", "kecamatan", "desa", "":
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "level_invalid"})
			return
		}
		if p := c.Query("parent_code"); p != "" && !giziRegionCodeRe.MatchString(p) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "parent_code_invalid"})
			return
		}
		code := c.Query("code")
		if code == "" {
			code = "prevalensi_stunting_balita"
		}
		if giziBreakdownFamilyOf(code) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "indicator_not_supported_for_breakdown"})
			return
		}
	}

	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", "attachment; filename=\"gizi-"+view+"-"+f.DateFrom.Format("2006-01-02")+"_"+f.DateTo.Format("2006-01-02")+"-"+time.Now().In(loc).Format("20060102T1504")+".csv\"")
	if _, err := c.Writer.Write([]byte("\xEF\xBB\xBF")); err != nil {
		respondInternalError(c, err)
		return
	}
	w := csv.NewWriter(c.Writer)
	header := baseHeader
	if view == "region" || view == "unit" {
		header = append(append([]string{}, baseHeader...), dimHeader...)
	}
	if err := w.Write(header); err != nil {
		respondInternalError(c, err)
		return
	}
	writeErr := func(err error) bool {
		if err != nil {
			respondInternalError(c, err)
			return true
		}
		return false
	}
	switch view {
	case "population", "quality":
		payload, err := computeIndicatorPayloadForExport(c, q, f, view)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, r := range payload {
			if writeErr(w.Write(giziExportIndicatorRow(view, f, env, r, cat, "", ""))) {
				return
			}
		}
	case "unit":
		rows, err := computeUnitBreakdown(c.Request.Context(), q, f)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		r := IndicatorResult{Code: "prevalensi_stunting_balita", Unit: "percent"}
		if catR, ok := cat["prevalensi_stunting_balita"]; ok {
			r.Label = catR.Label
		}
		for _, u := range rows {
			r.Numerator, r.Denominator = u.Numerator, u.Denominator
			r.Value = u.Value
			if writeErr(w.Write(giziExportIndicatorRow(view, f, env, r, cat, u.Code, u.Label))) {
				return
			}
		}
	case "region":
		// Breakdown wilayah → CSV (spec §6 D-G3-13). Validasi level/parent/
		// code SUDAH dilakukan sebelum BOM (lihat atas handler) — di sini
		// hanya menulis baris; baris belum terpetakan tetap ada.
		code := c.Query("code")
		if code == "" {
			code = "prevalensi_stunting_balita"
		}
		rows, err := computeRegionBreakdown(c.Request.Context(), q, f, giziRegionLevelSegments(c.Query("level")), c.Query("parent_code"), code)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		r := IndicatorResult{Code: code, Unit: "percent"}
		if catR, ok := cat[code]; ok {
			r.Label = catR.Label
		}
		for _, b := range rows {
			ind, ok := b.Indicators[code]
			if !ok {
				continue
			}
			r.Numerator, r.Denominator, r.Value = ind.Numerator, ind.Denominator, ind.Value
			dimCode := ""
			if b.Code != nil {
				dimCode = *b.Code
			}
			if writeErr(w.Write(giziExportIndicatorRow(view, f, env, r, cat, dimCode, b.Label))) {
				return
			}
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		respondInternalError(c, err)
		return
	}
}

// computeIndicatorPayloadForExport daftar indikator view population/quality
// untuk CSV (hitung ulang, sama sumber dengan handler — spec §6 D-G3-13).
func computeIndicatorPayloadForExport(c *gin.Context, q *sqlcgen.Queries, f giziIndicatorFilter, view string) ([]IndicatorResult, error) {
	if view == "population" {
		p, err := computePopulation(c.Request.Context(), q, f)
		if err != nil {
			return nil, err
		}
		return append(append([]IndicatorResult{}, p.Kpi...), p.Indicators...), nil
	}
	p, err := computeQuality(c.Request.Context(), c, q, f)
	if err != nil {
		return nil, err
	}
	return p.Indicators, nil
}
