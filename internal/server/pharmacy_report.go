// internal/server/pharmacy_report.go
// Farmasi Rajal v1 (spec 2026-12-22-farmasi-rajal-rebaseline §R2.9): laporan
// indikator mutu intervensi farmasi dari prescription_event (jumlah, jenis,
// waktu tunggu, tingkat eskalasi tangga penyelesaian).
package server

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterPharmacyReportRoutes wires the report endpoints (server.go).
func RegisterPharmacyReportRoutes(rg *gin.RouterGroup) {
	rg.GET("/pharmacy/interventions", ListPharmacyInterventionsHandler)
}

// interventionKinds = event yang dihitung intervensi farmasi (tangga
// penyelesaian R2-3a + eskalasi manual apoteker PJ).
var interventionKinds = map[string]bool{
	"revision_requested": true, "phone_cosign": true,
	"takeover": true, "hold": true, "escalated": true,
}

// interventionLevel maps one intervention kind onto the tingkat tangga
// penyelesaian (0 = di luar tangga, mis. eskalasi manual).
var interventionLevel = map[string]int{
	"revision_requested": 1, "phone_cosign": 2, "takeover": 3, "hold": 4,
}

// ListPharmacyInterventionsHandler godoc
// @Summary Laporan intervensi farmasi (total, jenis, waktu tunggu, eskalasi)
// @Tags pharmacy
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param from query string false "YYYY-MM-DD (zona merchant, inklusif)"
// @Param to query string false "YYYY-MM-DD (zona merchant, inklusif)"
// @Success 200 {object} apiResponse
// @Router /pharmacy/interventions [get]
func ListPharmacyInterventionsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	// Rentang tanggal dinormalisasi ke zona merchant (Global #4): from =
	// awal hari, to = akhir hari (eksklusif +24 jam).
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var dateFrom, dateTo pgtype.Timestamptz
	parseDay := func(raw string) (time.Time, bool) {
		day, err := time.ParseInLocation("2006-01-02", raw, loc)
		if err != nil {
			return time.Time{}, false
		}
		return day, true
	}
	if raw := c.Query("from"); raw != "" {
		day, okD := parseDay(raw)
		if !okD {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid date, expected YYYY-MM-DD"})
			return
		}
		dateFrom = pgtype.Timestamptz{Time: day, Valid: true}
	}
	if raw := c.Query("to"); raw != "" {
		day, okD := parseDay(raw)
		if !okD {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid date, expected YYYY-MM-DD"})
			return
		}
		dateTo = pgtype.Timestamptz{Time: day.Add(24 * time.Hour), Valid: true}
	}

	events, err := q.ListInterventionEvents(ctx, sqlcgen.ListInterventionEventsParams{
		MerchantID: merchantID,
		DateFrom:   dateFrom,
		DateTo:     dateTo,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}

	byKind := map[string]int{}
	// Escalation levels per resep: tingkat tertinggi tangga yang dicapai;
	// 0 = resep berintervensi tanpa event tangga (mis. hanya eskalasi manual).
	levelByRx := map[string]int{}
	firstIntervention := map[string]time.Time{}
	total := 0
	for _, ev := range events {
		if !interventionKinds[ev.Kind] {
			continue
		}
		total++
		byKind[ev.Kind]++
		rxKey := ev.PrescriptionID.String()
		if lv, ok := interventionLevel[ev.Kind]; ok && lv > levelByRx[rxKey] {
			levelByRx[rxKey] = lv
		}
		if _, seen := firstIntervention[rxKey]; !seen {
			firstIntervention[rxKey] = ev.CreatedAt.Time
		}
	}

	escalationLevels := map[string]int{"0": 0, "1": 0, "2": 0, "3": 0, "4": 0}
	var waited float64
	waitedRx := 0
	for rxKey, first := range firstIntervention {
		escalationLevels[intKey(levelByRx[rxKey])]++
		// Waktu tunggu = jeda resep diterima → intervensi pertama.
		rxID, okID := parseUUID(rxKey)
		if !okID {
			continue
		}
		rx, err := q.GetPrescriptionByID(ctx, rxID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		waited += first.Sub(rx.CreatedAt.Time).Minutes()
		waitedRx++
	}
	avgWait := 0.0
	if waitedRx > 0 {
		avgWait = waited / float64(waitedRx)
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"total":             total,
		"by_kind":           byKind,
		"avg_wait_minutes":  int(avgWait),
		"escalation_levels": escalationLevels,
	}})
}

// intKey renders an escalation level as a JSON map key.
func intKey(level int) string {
	switch level {
	case 1:
		return "1"
	case 2:
		return "2"
	case 3:
		return "3"
	case 4:
		return "4"
	default:
		return "0"
	}
}
