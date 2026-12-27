// internal/server/cashier_report.go
// Laporan kasir (plan-08, spec 2026-12-23-kasir-rajal-v1 §T.4g/§T.5): kas
// harian per metode + 4 angka statistik, daftar sesi kas, rekap per kasir,
// dan buku transaksi. Read-only; rentang tanggal = kolom DATE INKLUSIF di
// zona merchant (tanpa konversi timestamptz, tanpa +24 jam).
package server

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterCashierReportRoutes wires the report endpoints (cashier_routes.go).
func RegisterCashierReportRoutes(rg *gin.RouterGroup) {
	rg.GET("/reports/cash/daily", ReportCashDailyHandler)
	rg.GET("/reports/cash/sessions", ReportCashSessionsHandler)
	rg.GET("/reports/cash/per-user", ReportCashPerUserHandler)
	rg.GET("/reports/cash/transactions", ReportCashTransactionsHandler)
}

// parseCashReportRange parses the REQUIRED ?from=&to= query dates in the
// merchant timezone (YYYY-MM-DD) into inclusive pgtype.Date bounds. Empty or
// malformed input -> 400 "invalid date format"; from > to -> 400
// "invalid date range". ok=false means a response was already written.
func parseCashReportRange(c *gin.Context, ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (dateFrom, dateTo pgtype.Date, ok bool) {
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return pgtype.Date{}, pgtype.Date{}, false
	}
	fromRaw, toRaw := c.Query("from"), c.Query("to")
	if fromRaw == "" || toRaw == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid date format"})
		return pgtype.Date{}, pgtype.Date{}, false
	}
	parseDay := func(raw string) (time.Time, bool) {
		day, err := time.ParseInLocation("2006-01-02", raw, loc)
		if err != nil {
			return time.Time{}, false
		}
		return day, true
	}
	from, okF := parseDay(fromRaw)
	to, okT := parseDay(toRaw)
	if !okF || !okT {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid date format"})
		return pgtype.Date{}, pgtype.Date{}, false
	}
	if from.After(to) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid date range"})
		return pgtype.Date{}, pgtype.Date{}, false
	}
	return pgtype.Date{Time: from, Valid: true}, pgtype.Date{Time: to, Valid: true}, true
}

// repRangeGate runs the common pre-query steps (merchant header, permission,
// read-only queries, date range) shared by all four handlers.
func repRangeGate(c *gin.Context) (q *sqlcgen.Queries, ctx context.Context, merchantID pgtype.UUID, dateFrom, dateTo pgtype.Date, ok bool) {
	merchantID, ok = requireMerchantHeader(c)
	if !ok {
		return nil, nil, pgtype.UUID{}, pgtype.Date{}, pgtype.Date{}, false
	}
	if !RequirePermissionForMerchant(c, PermReportingCashView, merchantID) {
		return nil, nil, pgtype.UUID{}, pgtype.Date{}, pgtype.Date{}, false
	}
	q = sqlcgen.New(TxFromContext(c))
	ctx = c.Request.Context()
	dateFrom, dateTo, ok = parseCashReportRange(c, ctx, q, merchantID)
	if !ok {
		return nil, nil, pgtype.UUID{}, pgtype.Date{}, pgtype.Date{}, false
	}
	return q, ctx, merchantID, dateFrom, dateTo, true
}

// repMoney renders an optional numeric as a 2-decimal string, or nil.
func repMoney(n pgtype.Numeric) any {
	if !n.Valid {
		return nil
	}
	return numStr2(n)
}

// repText renders an optional text column as string, or nil.
func repText(t pgtype.Text) any {
	if !t.Valid {
		return nil
	}
	return t.String
}

// repTime renders an optional timestamptz as RFC3339, or nil.
func repTime(t pgtype.Timestamptz) any {
	if !t.Valid {
		return nil
	}
	return t.Time.Format(time.RFC3339)
}

// repDay renders a date as YYYY-MM-DD.
func repDay(d pgtype.Date) string {
	return d.Time.Format("2006-01-02")
}

// ReportCashDailyHandler godoc
// @Summary Laporan kas harian per metode + ringkasan kas laci
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param from query string true "YYYY-MM-DD (zona merchant, inklusif)"
// @Param to query string true "YYYY-MM-DD (zona merchant, inklusif)"
// @Param offset query integer false "Default 0"
// @Param limit query integer false "Default 20, maks 100"
// @Success 200 {object} apiResponse
// @Router /reports/cash/daily [get]
func ReportCashDailyHandler(c *gin.Context) {
	q, ctx, merchantID, dateFrom, dateTo, ok := repRangeGate(c)
	if !ok {
		return
	}
	limit, offset := repPageParams(c)
	rows, err := q.ReportCashDaily(ctx, sqlcgen.ReportCashDailyParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo,
		Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountReportCashDaily(ctx, sqlcgen.CountReportCashDailyParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	sum, err := q.ReportCashSummary(ctx, sqlcgen.ReportCashSummaryParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	cash, err := q.ReportCashSummaryCash(ctx, sqlcgen.ReportCashSummaryCashParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	opening, err := numericToCents(cash.OpeningFloatTotal)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	tunai, err := numericToCents(cash.TunaiNet)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	cashIn, err := numericToCents(cash.CashInNet)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	setoran, err := numericToCents(cash.SetoranNet)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	cashOnHand := opening + tunai + cashIn - setoran

	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, gin.H{
			"method_id":   r.MethodID.String(),
			"method_name": r.MethodName,
			"cash_in":     numStr2(r.CashIn),
			"cash_out":    numStr2(r.CashOut),
			"tx_count":    r.TxCount,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"rows":  out,
		"total": total,
		"summary": gin.H{
			"total_received": numStr2(sum.TotalReceived),
			"cash_on_hand":   formatCents(cashOnHand),
			"tx_count":       sum.TxCount,
			"void_count":     sum.VoidCount,
		},
	}, "meta": gin.H{}})
}

// ReportCashSessionsHandler godoc
// @Summary Daftar sesi kas dalam rentang
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param from query string true "YYYY-MM-DD (zona merchant, inklusif)"
// @Param to query string true "YYYY-MM-DD (zona merchant, inklusif)"
// @Param user_id query string false "Filter kasir (UUID)"
// @Param offset query integer false "Default 0"
// @Param limit query integer false "Default 20, maks 100"
// @Success 200 {object} apiResponse
// @Router /reports/cash/sessions [get]
func ReportCashSessionsHandler(c *gin.Context) {
	q, ctx, merchantID, dateFrom, dateTo, ok := repRangeGate(c)
	if !ok {
		return
	}
	var userID pgtype.UUID
	if raw := c.Query("user_id"); raw != "" {
		if userID, ok = parseUUID(raw); !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user id"})
			return
		}
	}
	limit, offset := repPageParams(c)
	rows, err := q.ReportCashSessions(ctx, sqlcgen.ReportCashSessionsParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo, UserID: userID,
		Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountReportCashSessions(ctx, sqlcgen.CountReportCashSessionsParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo, UserID: userID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, gin.H{
			"id":            r.ID.String(),
			"user_id":       r.UserID.String(),
			"user_name":     r.UserName,
			"opened_at":     repTime(r.OpenedAt),
			"closed_at":     repTime(r.ClosedAt),
			"opening_float": numStr2(r.OpeningFloat),
			"expected_cash": repMoney(r.ExpectedCash),
			"counted_cash":  repMoney(r.CountedCash),
			"variance":      repMoney(r.Variance),
			"status":        r.Status,
			"setoran":       numStr2(r.Setoran),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"rows": out, "total": total}})
}

// ReportCashPerUserHandler godoc
// @Summary Rekap transaksi per kasir dalam rentang
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param from query string true "YYYY-MM-DD (zona merchant, inklusif)"
// @Param to query string true "YYYY-MM-DD (zona merchant, inklusif)"
// @Param user_id query string false "Filter kasir (UUID)"
// @Param offset query integer false "Default 0"
// @Param limit query integer false "Default 20, maks 100"
// @Success 200 {object} apiResponse
// @Router /reports/cash/per-user [get]
func ReportCashPerUserHandler(c *gin.Context) {
	q, ctx, merchantID, dateFrom, dateTo, ok := repRangeGate(c)
	if !ok {
		return
	}
	var userID pgtype.UUID
	if raw := c.Query("user_id"); raw != "" {
		if userID, ok = parseUUID(raw); !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user id"})
			return
		}
	}
	limit, offset := repPageParams(c)
	rows, err := q.ReportCashPerUser(ctx, sqlcgen.ReportCashPerUserParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo, UserID: userID,
		Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountReportCashPerUser(ctx, sqlcgen.CountReportCashPerUserParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo, UserID: userID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	voids, err := q.CountPaymentVoidsPerUser(ctx, sqlcgen.CountPaymentVoidsPerUserParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	voidByUser := make(map[string]int64, len(voids))
	for _, v := range voids {
		voidByUser[v.VoidedBy.String()] = v.VoidCount
	}
	cashOuts, err := q.SumCashOutPerUser(ctx, sqlcgen.SumCashOutPerUserParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	refundByUser := make(map[string]pgtype.Numeric, len(cashOuts))
	for _, r := range cashOuts {
		refundByUser[r.RecordedBy.String()] = r.RefundTotal
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		refund := refundByUser[r.UserID.String()]
		out = append(out, gin.H{
			"user_id":        r.UserID.String(),
			"user_name":      r.UserName,
			"tx_count":       r.TxCount,
			"cash_total":     numStr2(r.CashTotal),
			"non_cash_total": numStr2(r.NonCashTotal),
			"void_count":     voidByUser[r.UserID.String()],
			"refund_total":   numStr2(refund),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"rows": out, "total": total}})
}

// reportTxKinds = nilai ?kind= yang sah: 7 kind ledger + agregat "voids".
var reportTxKinds = map[string]bool{
	"receipt": true, "receipt_void": true, "cash_out": true,
	"setoran": true, "setoran_void": true, "cash_in": true, "cash_in_void": true,
	"voids": true,
}

// repPageParams parses ?offset= (default 0, negatif -> 0) and ?limit=
// (default 20, <=0 -> 20, >100 -> 100).
func repPageParams(c *gin.Context) (limit, offset int32) {
	offset = 0
	if v, err := strconv.Atoi(c.Query("offset")); err == nil && v > 0 {
		offset = int32(v)
	}
	limit = 20
	if v, err := strconv.Atoi(c.Query("limit")); err == nil {
		switch {
		case v <= 0:
			limit = 20
		case v > 100:
			limit = 100
		default:
			limit = int32(v)
		}
	}
	return limit, offset
}

// ReportCashTransactionsHandler godoc
// @Summary Buku transaksi kasir (ledger UNION ALL)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param from query string true "YYYY-MM-DD (zona merchant, inklusif)"
// @Param to query string true "YYYY-MM-DD (zona merchant, inklusif)"
// @Param kind query string false "receipt|receipt_void|cash_out|setoran|setoran_void|cash_in|cash_in_void|voids"
// @Param method_id query string false "Filter metode (UUID)"
// @Param user_id query string false "Filter kasir (UUID)"
// @Param offset query integer false "Default 0"
// @Param limit query integer false "Default 20, maks 100"
// @Success 200 {object} apiResponse
// @Router /reports/cash/transactions [get]
func ReportCashTransactionsHandler(c *gin.Context) {
	q, ctx, merchantID, dateFrom, dateTo, ok := repRangeGate(c)
	if !ok {
		return
	}
	kind := c.Query("kind")
	if kind != "" && !reportTxKinds[kind] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid kind"})
		return
	}
	var methodID pgtype.UUID
	if raw := c.Query("method_id"); raw != "" {
		if methodID, ok = parseUUID(raw); !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid method id"})
			return
		}
	}
	var cashierID pgtype.UUID
	if raw := c.Query("user_id"); raw != "" {
		if cashierID, ok = parseUUID(raw); !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user id"})
			return
		}
	}
	limit, offset := repPageParams(c)
	rows, err := q.ReportCashTransactions(ctx, sqlcgen.ReportCashTransactionsParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo,
		Kind:      pgtype.Text{String: kind, Valid: kind != ""},
		MethodID:  methodID,
		CashierID: cashierID,
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountCashTransactions(ctx, sqlcgen.CountCashTransactionsParams{
		MerchantID: merchantID, DateFrom: dateFrom, DateTo: dateTo,
		Kind:      pgtype.Text{String: kind, Valid: kind != ""},
		MethodID:  methodID,
		CashierID: cashierID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		var method any
		if r.MethodID.Valid {
			method = gin.H{"id": r.MethodID.String(), "name": r.MethodName, "kind": r.MethodKind}
		}
		var patient any
		if r.PatientName.Valid || r.PatientMrn.Valid {
			patient = gin.H{"full_name": r.PatientName.String, "medical_record_no": r.PatientMrn.String}
		}
		var visitNo any
		if r.VisitNo.Valid {
			visitNo = r.VisitNo.String
		}
		var reference any
		if r.Reference.Valid {
			reference = r.Reference.String
		}
		out = append(out, gin.H{
			"id":          r.ID.String(),
			"tx_day":      repDay(r.TxDay),
			"recorded_at": repTime(r.RecordedAt),
			"kind":        r.Kind,
			"doc_no":      repText(r.DocNo),
			"direction":   r.Direction,
			"amount":      numStr2(r.Amount),
			"method":      method,
			"cashier":     gin.H{"id": r.CashierID.String(), "name": r.CashierName},
			"patient":     patient,
			"visit_no":    visitNo,
			"reference":   reference,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"rows": out, "total": total}})
}
