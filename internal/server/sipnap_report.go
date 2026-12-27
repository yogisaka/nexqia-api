// internal/server/sipnap_report.go
// Laporan SIPNAP bulanan (spec 2026-12-27-sipnap-bulanan §T): ringkasan
// per sediaan dari agregat stock_move + status pelaporan periode.
// Read-only; periode = kalender bulan zona merchant.
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermSipnapView guards the SIPNAP monthly report endpoints.
const PermSipnapView = "reporting.sipnap.view"

// sipnapMonthNames renders the period label in Indonesian.
var sipnapMonthNames = [12]string{"Januari", "Februari", "Maret", "April", "Mei", "Juni", "Juli", "Agustus", "September", "Oktober", "November", "Desember"}

// RegisterSipnapReportRoutes wires the SIPNAP report endpoints (server.go).
func RegisterSipnapReportRoutes(rg *gin.RouterGroup) {
	rg.GET("/reports/sipnap/summary", AccessLog("reporting_sipnap", "view", ""), ReportSipnapSummaryHandler)
	rg.GET("/reports/sipnap/special", AccessLog("reporting_sipnap", "view", ""), ReportSipnapSpecialHandler)
	rg.GET("/reports/sipnap/submissions", AccessLog("reporting_sipnap", "view", ""), ListSipnapSubmissionsHandler)
	rg.PUT("/reports/sipnap/submissions", AccessLog("reporting_sipnap", "mark_reported", ""), UpsertSipnapSubmissionHandler)
}

// sipnapSubmissionRow renders one reporting period with its due date and lateness
// (submitted on a merchant-local date after the 10th of the following month).
// sub == nil means no submission row exists for the period yet.
func sipnapSubmissionRow(year, month int, sub *sqlcgen.SipnapListSubmissionsRow, loc *time.Location) gin.H {
	due := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, loc).AddDate(0, 1, 9)
	row := gin.H{
		"year":         year,
		"month":        month,
		"due_date":     repDay(pgtype.Date{Time: due, Valid: true}),
		"status":       nil,
		"note":         nil,
		"submitted_at": nil,
		"submitted_by": nil,
		"late":         false,
	}
	if sub != nil {
		row["status"] = sub.Status
		row["note"] = repText(sub.Note)
		row["submitted_at"] = repTime(sub.SubmittedAt)
		row["submitted_by"] = gin.H{"id": uuidJSON(sub.SubmittedBy), "name": sub.SubmittedByName}
		row["late"] = sub.SubmittedAt.Time.In(loc).Format("2006-01-02") > due.Format("2006-01-02")
	}
	return row
}

// repNameText renders a coalesced text column (empty string = absent) as
// string, or nil.
func repNameText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ReportSipnapSpecialHandler godoc
// @Summary Laporan SIPNAP — khusus Morfin/Petidin per pasien
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Merchant ID"
// @Param year query int true "Tahun"
// @Param month query int true "Bulan (1-12)"
// @Param offset query int false "Offset"
// @Param limit query int false "Limit (maks 100)"
// @Success 200 {object} map[string]any
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /reports/sipnap/special [get]
func ReportSipnapSpecialHandler(c *gin.Context) {
	q, ctx, merchantID, year, month, ok := sipnapGate(c)
	if !ok {
		return
	}
	start, end, due, label, err := sipnapPeriod(ctx, q, merchantID, year, month)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	startTs := start
	endTs := start.AddDate(0, 1, 0)
	offset := 0
	if v, err := strconv.Atoi(c.Query("offset")); err == nil && v > 0 {
		offset = v
	}
	limit := 20
	if v, err := strconv.Atoi(c.Query("limit")); err == nil {
		switch {
		case v <= 0:
			limit = 20
		case v > 100:
			limit = 100
		default:
			limit = v
		}
	}
	rows, err := q.SipnapSpecialRows(ctx, sqlcgen.SipnapSpecialRowsParams{
		MerchantID: merchantID,
		StartTs:    pgtype.Timestamptz{Time: startTs, Valid: true},
		EndTs:      pgtype.Timestamptz{Time: endTs, Valid: true},
		Lim:        int32(limit),
		Off:        int32(offset),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	totalsRow, err := q.SipnapSpecialCount(ctx, sqlcgen.SipnapSpecialCountParams{
		MerchantID: merchantID,
		StartTs:    pgtype.Timestamptz{Time: startTs, Valid: true},
		EndTs:      pgtype.Timestamptz{Time: endTs, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total := int(totalsRow)
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		var remaining any
		if s, ok := r.Remaining.(string); ok {
			remaining = qtyText(s)
		}
		out = append(out, gin.H{
			"prescription_id": uuidJSON(r.PrescriptionID),
			"prescription_no": r.PrescriptionNo,
			"dispensed_at":    repTime(r.DispensedAt),
			"patient": gin.H{
				"name":              r.PatientName,
				"medical_record_no": repText(r.MedicalRecordNo),
				"address":           repText(r.PatientAddress),
			},
			"doctor": gin.H{
				"name":    repNameText(r.DoctorName),
				"address": repNameText(r.DoctorAddress),
			},
			"item": gin.H{
				"id":   uuidJSON(r.ItemID),
				"name": r.ItemName,
				"unit": repText(r.UnitName),
			},
			"qty":       qtyText(r.Qty),
			"remaining": remaining,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"period": gin.H{
			"year": year, "month": month, "label": label,
			"start_date": repDay(pgtype.Date{Time: start, Valid: true}),
			"end_date":   repDay(pgtype.Date{Time: end, Valid: true}),
			"due_date":   repDay(pgtype.Date{Time: due, Valid: true}),
		},
		"rows":  out,
		"total": total,
	}, "meta": gin.H{}})
}

// ListSipnapSubmissionsHandler godoc
// @Summary Laporan SIPNAP — riwayat pelaporan periode (12 bulan terakhir)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Merchant ID"
// @Success 200 {object} map[string]any
// @Failure 403 {object} map[string]string
// @Router /reports/sipnap/submissions [get]
func ListSipnapSubmissionsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermSipnapView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	nowM := time.Now().In(loc)
	toYear, toMonth := nowM.Year(), int(nowM.Month())
	from := time.Date(toYear, time.Month(toMonth), 1, 0, 0, 0, 0, loc).AddDate(0, -11, 0)
	fromYear, fromMonth := from.Year(), int(from.Month())
	subs, err := q.SipnapListSubmissions(ctx, sqlcgen.SipnapListSubmissionsParams{
		MerchantID: merchantID,
		FromYear:   int32(fromYear),
		FromMonth:  int32(fromMonth),
		ToYear:     int32(toYear),
		ToMonth:    int32(toMonth),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	byPeriod := make(map[int]sqlcgen.SipnapListSubmissionsRow, len(subs))
	for _, s := range subs {
		byPeriod[int(s.PeriodYear)*12+int(s.PeriodMonth)] = s
	}
	m, err := q.SipnapMerchantInfo(ctx, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	rows := make([]gin.H, 0, 12)
	for i := 11; i >= 0; i-- {
		t := from.AddDate(0, i, 0)
		y, mo := t.Year(), int(t.Month())
		var sub *sqlcgen.SipnapListSubmissionsRow
		if s, found := byPeriod[y*12+mo]; found {
			sub = &s
		}
		rows = append(rows, sipnapSubmissionRow(y, mo, sub, loc))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"merchant_name": m.Name,
		"rows":          rows,
	}, "meta": gin.H{}})
}

// UpsertSipnapSubmissionHandler godoc
// @Summary Laporan SIPNAP — tandai periode sudah dilaporkan
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Merchant ID"
// @Param body body object true "Periode dan status pelaporan"
// @Success 200 {object} map[string]any
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /reports/sipnap/submissions [put]
func UpsertSipnapSubmissionHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermSipnapView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	var req struct {
		Year   int    `json:"year"`
		Month  int    `json:"month"`
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if req.Year < 2000 || req.Year > 2100 || req.Month < 1 || req.Month > 12 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid period"})
		return
	}
	if req.Status != "periodik" && req.Status != "nihil" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
		return
	}
	if utf8.RuneCountInString(strings.TrimSpace(req.Note)) > 500 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "note too long"})
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	nowM := time.Now().In(loc)
	if req.Year > nowM.Year() || (req.Year == nowM.Year() && req.Month > int(nowM.Month())) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "period in the future"})
		return
	}
	m, err := q.SipnapMerchantInfo(ctx, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	userID := AuthUserID(c)
	if !userID.Valid {
		respondInternalError(c, errors.New("missing actor"))
		return
	}
	var note pgtype.Text
	if trimmed := strings.TrimSpace(req.Note); trimmed != "" {
		note = pgtype.Text{String: trimmed, Valid: true}
	}
	_, err = q.SipnapUpsertSubmission(ctx, sqlcgen.SipnapUpsertSubmissionParams{
		CompanyID:  m.CompanyID,
		MerchantID: merchantID,
		Year:       int32(req.Year),
		Month:      int32(req.Month),
		Status:     req.Status,
		Note:       note,
		UserID:     userID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	subs, err := q.SipnapListSubmissions(ctx, sqlcgen.SipnapListSubmissionsParams{
		MerchantID: merchantID,
		FromYear:   int32(req.Year),
		FromMonth:  int32(req.Month),
		ToYear:     int32(req.Year),
		ToMonth:    int32(req.Month),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if len(subs) == 0 {
		respondInternalError(c, errors.New("submission row missing after upsert"))
		return
	}
	row := sipnapSubmissionRow(req.Year, req.Month, &subs[0], loc)
	c.JSON(http.StatusOK, gin.H{"data": row, "meta": gin.H{}})
}

// sipnapGate runs merchant header + permission + read-only queries + period parsing.
func sipnapGate(c *gin.Context) (q *sqlcgen.Queries, ctx context.Context, merchantID pgtype.UUID, year, month int, ok bool) {
	merchantID, ok = requireMerchantHeader(c)
	if !ok {
		return nil, nil, pgtype.UUID{}, 0, 0, false
	}
	if !RequirePermissionForMerchant(c, PermSipnapView, merchantID) {
		return nil, nil, pgtype.UUID{}, 0, 0, false
	}
	q = sqlcgen.New(TxFromContext(c))
	ctx = c.Request.Context()
	var err error
	year, err = strconv.Atoi(c.Query("year"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid period"})
		return nil, nil, pgtype.UUID{}, 0, 0, false
	}
	month, err = strconv.Atoi(c.Query("month"))
	if err != nil || year < 2000 || year > 2100 || month < 1 || month > 12 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid period"})
		return nil, nil, pgtype.UUID{}, 0, 0, false
	}
	return q, ctx, merchantID, year, month, true
}

// sipnapPeriod computes the inclusive calendar-month bounds and the due date
// (10th of the next month) in the merchant timezone.
func sipnapPeriod(ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, year, month int) (start, end, due time.Time, label string, err error) {
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		return time.Time{}, time.Time{}, time.Time{}, "", err
	}
	start = time.Date(year, time.Month(month), 1, 0, 0, 0, 0, loc)
	end = start.AddDate(0, 1, -1)
	due = start.AddDate(0, 1, 9)
	label = fmt.Sprintf("%s %d", sipnapMonthNames[month-1], year)
	return start, end, due, label, nil
}

// qtyText renders a Postgres numeric text ("67.000", "-2.500") without trailing
// fraction zeros ("67", "-2.5"). Integral values stay untouched ("100").
func qtyText(s string) string {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = strings.TrimRight(s, "0")
		s = strings.TrimSuffix(s, ".")
	}
	return s
}

// ReportSipnapSummaryHandler godoc
// @Summary Laporan SIPNAP — ringkasan per sediaan
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Merchant ID"
// @Param year query int true "Tahun"
// @Param month query int true "Bulan (1-12)"
// @Param offset query int false "Offset"
// @Param limit query int false "Limit (maks 100)"
// @Success 200 {object} map[string]any
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /reports/sipnap/summary [get]
func ReportSipnapSummaryHandler(c *gin.Context) {
	q, ctx, merchantID, year, month, ok := sipnapGate(c)
	if !ok {
		return
	}
	start, end, due, label, err := sipnapPeriod(ctx, q, merchantID, year, month)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	offset := 0
	if v, err := strconv.Atoi(c.Query("offset")); err == nil && v > 0 {
		offset = v
	}
	limit := 20
	if v, err := strconv.Atoi(c.Query("limit")); err == nil {
		switch {
		case v <= 0:
			limit = 20
		case v > 100:
			limit = 100
		default:
			limit = v
		}
	}
	startDate := pgtype.Date{Time: start, Valid: true}
	endDate := pgtype.Date{Time: end, Valid: true}
	rows, err := q.SipnapSummaryRows(ctx, sqlcgen.SipnapSummaryRowsParams{
		MerchantID: merchantID,
		StartDate:  startDate,
		EndDate:    endDate,
		Lim:        int32(limit),
		Off:        int32(offset),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	totalsRow, err := q.SipnapSummaryTotals(ctx, sqlcgen.SipnapSummaryTotalsParams{
		MerchantID: merchantID,
		StartDate:  startDate,
		EndDate:    endDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total := int(totalsRow.TotalItems)
	totals := gin.H{
		"opening":         qtyText(totalsRow.TOpening),
		"in_pbf":          qtyText(totalsRow.TInPbf),
		"in_facility":     qtyText(totalsRow.TInFacility),
		"out_rx":          qtyText(totalsRow.TOutRx),
		"out_facility":    qtyText(totalsRow.TOutFacility),
		"supplier_return": qtyText(totalsRow.TSupplierReturn),
		"destroyed":       qtyText(totalsRow.TDestroyed),
		"adjustment":      qtyText(totalsRow.TAdjustment),
		"closing":         qtyText(totalsRow.TClosing),
	}
	moving, err := q.SipnapMovingItems(ctx, sqlcgen.SipnapMovingItemsParams{
		MerchantID: merchantID,
		StartDate:  startDate,
		EndDate:    endDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	periodStatus := "periodik"
	if moving == 0 {
		periodStatus = "nihil"
	}
	destructions := map[pgtype.UUID][]gin.H{}
	if len(rows) > 0 {
		itemIDs := make([]pgtype.UUID, len(rows))
		for i, r := range rows {
			itemIDs[i] = r.ItemID
		}
		dests, err := q.SipnapSummaryDestructions(ctx, sqlcgen.SipnapSummaryDestructionsParams{
			MerchantID: merchantID,
			ItemIds:    itemIDs,
			StartDate:  startDate,
			EndDate:    endDate,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, d := range dests {
			destructions[d.ItemID] = append(destructions[d.ItemID], gin.H{
				"destruction_no": d.DestructionNo,
				"occurred_on":    repDay(d.OccurredOn),
				"qty":            qtyText(d.Qty),
			})
		}
	}
	m, err := q.SipnapMerchantInfo(ctx, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	facility := gin.H{"name": m.Name, "address": repText(m.Address), "phone": repText(m.Phone)}
	var submission any
	sub, err := q.SipnapGetSubmission(ctx, sqlcgen.SipnapGetSubmissionParams{
		MerchantID: merchantID,
		Year:       int32(year),
		Month:      int32(month),
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// submission tetap nil
	case err != nil:
		respondInternalError(c, err)
		return
	default:
		loc, err := merchantLocation(ctx, q, merchantID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		endOfDue := time.Date(due.Year(), due.Month(), due.Day(), 23, 59, 59, 0, loc)
		late := sub.SubmittedAt.Time.In(loc).After(endOfDue)
		submission = gin.H{
			"status":       sub.Status,
			"note":         repText(sub.Note),
			"submitted_at": repTime(sub.SubmittedAt),
			"submitted_by": gin.H{"id": uuidJSON(sub.SubmittedBy), "name": sub.SubmittedByName},
			"late":         late,
		}
	}
	groups := make([]gin.H, 0)
	for _, r := range rows {
		rowH := gin.H{
			"item_id":         uuidJSON(r.ItemID),
			"name":            r.Name,
			"kfa_code":        repText(r.KfaCode),
			"unit":            repText(r.UnitName),
			"drug_class":      r.DrugClass.String,
			"opening":         qtyText(r.Opening),
			"in_pbf":          qtyText(r.InPbf),
			"in_facility":     qtyText(r.InFacility),
			"out_rx":          qtyText(r.OutRx),
			"out_facility":    qtyText(r.OutFacility),
			"supplier_return": qtyText(r.SupplierReturn),
			"destroyed":       qtyText(r.Destroyed),
			"adjustment":      qtyText(r.Adjustment),
			"closing":         qtyText(r.Closing),
			"moved":           r.Moved,
			"destructions":    destructions[r.ItemID],
		}
		if destructions[r.ItemID] == nil {
			rowH["destructions"] = []gin.H{}
		}
		if len(groups) == 0 || groups[len(groups)-1]["drug_class"] != r.DrugClass.String {
			label := strings.ToUpper(r.DrugClass.String[:1]) + r.DrugClass.String[1:]
			groups = append(groups, gin.H{"drug_class": r.DrugClass.String, "label": label, "rows": []gin.H{rowH}})
			continue
		}
		cur := groups[len(groups)-1]
		cur["rows"] = append(cur["rows"].([]gin.H), rowH)
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"period": gin.H{
			"year": year, "month": month, "label": label,
			"start_date": repDay(startDate), "end_date": repDay(endDate),
			"due_date": repDay(pgtype.Date{Time: due, Valid: true}),
			"status":   periodStatus,
		},
		"facility":   facility,
		"stats":      gin.H{"moving_items": moving, "total_items": total},
		"submission": submission,
		"groups":     groups,
		"totals":     totals,
		"total":      total,
	}, "meta": gin.H{}})
}
