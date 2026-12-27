// internal/server/cashier_account.go
// Kasir Rajal v1 — daftar tagihan kasir (plan-04 Task 1, spec
// 2026-12-23-kasir-rajal-v1 §T.4f/§T.5): GET /cashier/accounts dengan filter
// status/tanggal, pencarian nomor dokumen RT-/BK-, cacah per status dan
// paginasi. Handler dalam tx request (RunRequestTx); respons ≥ 400 rollback.
package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// cashierAccountStatuses is the English bucket set of §T.5.
var cashierAccountStatuses = map[string]bool{
	"unpaid": true, "partial": true, "paid": true, "overpaid": true,
}

// cashierAccountListJSON renders one ListCashierAccountsRow as the snake_case
// row of §T.4f (visit_at RFC3339 ber-offset zona merchant).
func cashierAccountListJSON(r sqlcgen.ListCashierAccountsRow, loc *time.Location) gin.H {
	mrn := any(nil)
	if r.MedicalRecordNo.Valid {
		mrn = r.MedicalRecordNo.String
	}
	receiptPaymentID := any(nil)
	if r.ReceiptPaymentID.Valid {
		receiptPaymentID = r.ReceiptPaymentID.String()
	}
	return gin.H{
		"admission_id":     r.AdmissionID.String(),
		"visit_no":         r.VisitNo,
		"visit_date":       r.VisitDate.Time.Format("2006-01-02"),
		"visit_at":         r.VisitAt.Time.In(loc).Format("2006-01-02T15:04:05-07:00"),
		"admission_status": r.AdmissionStatus,
		"patient": gin.H{
			"full_name":         r.FullName,
			"medical_record_no": mrn,
		},
		"patient_total":      numStr2(r.PatientTotal),
		"balance":            numStr2(r.Balance),
		"status":             r.PayStatus,
		"receipt_payment_id": receiptPaymentID,
	}
}

// ListCashierAccountsHandler godoc
// @Summary Daftar tagihan kasir merchant (filter status/tanggal, cari, cacah)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param status query string false "all|unpaid|partial|paid|overpaid (default all)"
// @Param from query string false "YYYY-MM-DD (inclusive)"
// @Param to query string false "YYYY-MM-DD (inclusive)"
// @Param q query string false "nama / RM / visit_no / nomor dokumen RT-/BK-"
// @Param offset query int false "default 0"
// @Param limit query int false "default 20, maks 100"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /cashier/accounts [get]
func ListCashierAccountsHandler(c *gin.Context) {
	// Validasi di LUAR tx (di sini middleware RunRequestTx sudah buka tx,
	// tapi tidak ada write — respons 4xx hanya rollback aman).
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequireAnyPermissionForMerchant(c, merchantID, PermInvoiceView, PermCashierPaymentCreate) {
		return
	}

	status := strings.TrimSpace(c.Query("status"))
	if status == "" {
		status = "all"
	}
	if status != "all" && !cashierAccountStatuses[status] {
		cashierBadRequest(c, http.StatusBadRequest, "invalid status")
		return
	}
	var dateFrom, dateTo pgtype.Date
	if raw := c.Query("from"); raw != "" {
		t, ok := parseAPIDate(raw)
		if !ok {
			cashierBadRequest(c, http.StatusBadRequest, "invalid date format")
			return
		}
		dateFrom = pgtype.Date{Time: t, Valid: true}
	}
	if raw := c.Query("to"); raw != "" {
		t, ok := parseAPIDate(raw)
		if !ok {
			cashierBadRequest(c, http.StatusBadRequest, "invalid date format")
			return
		}
		dateTo = pgtype.Date{Time: t, Valid: true}
	}
	if dateFrom.Valid && dateTo.Valid && dateFrom.Time.After(dateTo.Time) {
		cashierBadRequest(c, http.StatusBadRequest, "invalid date range")
		return
	}
	search := strings.TrimSpace(c.Query("q"))
	if runes := []rune(search); len(runes) > 64 {
		search = string(runes[:64])
	}
	offset := 0
	if v, err := strconv.Atoi(c.Query("offset")); err == nil && v > 0 {
		offset = v
	}
	limit := 20
	if v, err := strconv.Atoi(c.Query("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > 100 {
		limit = 100
	}

	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	listParams := sqlcgen.ListCashierAccountsParams{
		MerchantID: merchantID, Tz: loc.String(),
		Status:   pgtype.Text{String: status, Valid: status != "all"},
		DateFrom: dateFrom, DateTo: dateTo,
		Search:   pgtype.Text{String: search, Valid: search != ""},
		RowLimit: int32(limit), RowOffset: int32(offset),
	}
	rows, err := q.ListCashierAccounts(ctx, listParams)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	countRows, err := q.CountCashierAccounts(ctx, sqlcgen.CountCashierAccountsParams{
		MerchantID: merchantID, Tz: loc.String(),
		DateFrom: dateFrom, DateTo: dateTo,
		Search: pgtype.Text{String: search, Valid: search != ""},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Bucket kosong = 0 (kontrak cacah); total = Σ bucket.
	counts := gin.H{"all": 0, "unpaid": 0, "partial": 0, "paid": 0, "overpaid": 0}
	var total int
	for _, cr := range countRows {
		counts[cr.PayStatus] = int(cr.Total)
		total += int(cr.Total)
	}
	counts["all"] = total

	rowsJSON := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		rowsJSON = append(rowsJSON, cashierAccountListJSON(r, loc))
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"rows":       rowsJSON,
		"total":      total,
		"counts":     counts,
		"updated_at": time.Now().In(loc).Format(time.RFC3339),
	}})
}
