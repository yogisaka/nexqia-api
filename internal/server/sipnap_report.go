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
