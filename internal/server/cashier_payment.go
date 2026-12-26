// internal/server/cashier_payment.go
// Kasir Rajal v1 (spec 2026-12-23-kasir-rajal-v1 §T.4b/§T.5): ringkasan
// kunjungan, terima pembayaran (idempotensi + kunci akun), topup uang muka,
// nomor dokumen harian RT-…. Semua handler dalam tx request (RunRequestTx);
// respons ≥ 400 otomatis rollback.
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterCashierPaymentRoutes — pembayaran, ringkasan, pembatalan, kredit
// (plan-03 & plan-06). Plan-03 mengisi ringkasan + bayar + topup.
func RegisterCashierPaymentRoutes(rg *gin.RouterGroup) {
	rg.GET("/cashier/admissions/:id", GetCashierAdmissionSummaryHandler)
	rg.POST("/cashier/admissions/:id/payments", CreateCashierAdmissionPaymentHandler)
	rg.POST("/cashier/deposits/topup", CreateCashierDepositTopupHandler)
	rg.GET("/cashier/accounts", AccessLog("cashier", "accounts", ""), ListCashierAccountsHandler)
	rg.POST("/cashier/payments/:id/void", VoidPaymentHandler) // plan-06: izin cashier.payment.create (gate di handler)
	// plan-06 Task 3: kredit pasien 3 jalur (handler di cashier_refund.go).
	rg.POST("/cashier/admissions/:id/credit/to-deposit", CreditToDepositHandler)
	rg.POST("/cashier/admissions/:id/credit/cash-refund", CreditCashRefundHandler)
	rg.POST("/cashier/deposits/cash-refund", DepositCashRefundHandler)
}

// ---- fungsi murni ada di cashier_balance.go (cashierPayStatus,
// allocateCashierPayment, cashierDiscountCents) ----

// cashierDocNo builds the receipt number RT-YYYYMMDD-%04d (pola
// nextPrescriptionNo; nomor dialokasikan dalam tx yang sama → rollback tidak
// menghabiskan nomor — AC-18).
func cashierDocNo(dayStart time.Time, seq int64) string {
	return fmt.Sprintf("RT-%s-%04d", dayStart.Format("20060102"), seq)
}

// ---- request bodies (§T.4b literal) ----

type cashierPaymentLineReq struct {
	MethodID  string  `json:"method_id"`
	Amount    string  `json:"amount"`
	Tendered  *string `json:"tendered"`
	Reference *string `json:"reference"`
}

type cashierDiscountReq struct {
	Type     string  `json:"type"`
	Value    string  `json:"value"`
	ReasonID string  `json:"reason_id"`
	Note     *string `json:"note"`
}

type cashierPaymentReq struct {
	Lines        []cashierPaymentLineReq `json:"lines"`
	DepositApply string                  `json:"deposit_apply"`
	DepositAdd   string                  `json:"deposit_add"`
	Discount     *cashierDiscountReq     `json:"discount"`
	RequestID    string                  `json:"request_id"`
}

type cashierTopupReq struct {
	PersonID  string                  `json:"person_id"`
	Lines     []cashierPaymentLineReq `json:"lines"`
	Note      *string                 `json:"note"`
	RequestID string                  `json:"request_id"`
}

// parsedLine is one validated payment line.
type parsedLine struct {
	Method  sqlcgen.CashierPaymentMethod
	Amount  int64
	Tender  int64
	Change  int64
	Ref     pgtype.Text
	IsCash  bool
	Session pgtype.UUID // filled for cash lines when a session is loaded
}

// cashierBadRequest writes a contract 4xx body {"error": ...}.
func cashierBadRequest(c *gin.Context, code int, msg string) {
	c.JSON(code, gin.H{"error": msg})
}

// parseCashierLines validates line amounts/tendered/reference and loads each
// method. Returns ok=false when a contract response was written.
func parseCashierLines(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, lines []cashierPaymentLineReq) ([]parsedLine, int64, bool, error) {
	ctx := c.Request.Context()
	parsed := make([]parsedLine, 0, len(lines))
	var total int64
	for _, l := range lines {
		amount, err := parseCents(l.Amount)
		if err != nil || amount <= 0 {
			cashierBadRequest(c, http.StatusBadRequest, "amount must be greater than zero")
			return nil, 0, false, nil
		}
		method, err := q.GetPaymentMethod(ctx, sqlcgen.GetPaymentMethodParams{
			ID: pgtypeMustUUID(l.MethodID), MerchantID: merchantID,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) || !method.IsActive {
				cashierBadRequest(c, http.StatusBadRequest, "payment method is not active")
				return nil, 0, false, nil
			}
			return nil, 0, false, err
		}
		if !method.IsActive {
			cashierBadRequest(c, http.StatusBadRequest, "payment method is not active")
			return nil, 0, false, nil
		}
		isCash := method.Kind == "cash"
		row := parsedLine{Method: method, Amount: amount, IsCash: isCash}
		if !isCash {
			if l.Reference == nil || *l.Reference == "" {
				cashierBadRequest(c, http.StatusBadRequest, "reference required for non-cash method")
				return nil, 0, false, nil
			}
			row.Ref = pgtype.Text{String: *l.Reference, Valid: true}
			row.Tender = amount // kontrak tulis: non-tunai tendered = amount
		} else {
			if l.Tendered != nil && *l.Tendered != "" {
				tender, err := parseCents(*l.Tendered)
				if err != nil {
					cashierBadRequest(c, http.StatusBadRequest, "tendered less than amount")
					return nil, 0, false, nil
				}
				if tender < amount {
					cashierBadRequest(c, http.StatusBadRequest, "tendered less than amount")
					return nil, 0, false, nil
				}
				row.Tender = tender
			} else {
				row.Tender = amount
			}
			row.Change = row.Tender - amount
		}
		total += amount
		parsed = append(parsed, row)
	}
	return parsed, total, true, nil
}

// loadOpenSession returns the requesting user's open cash session; writes 409
// and ok=false when none.
func loadOpenSession(c *gin.Context, q *sqlcgen.Queries, merchantID, userID pgtype.UUID) (sqlcgen.CashierCashSession, bool, error) {
	sess, err := q.GetOpenSessionByUser(c.Request.Context(), sqlcgen.GetOpenSessionByUserParams{
		MerchantID: merchantID, UserID: userID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		cashierBadRequest(c, http.StatusConflict, "no open cash session")
		return sqlcgen.CashierCashSession{}, false, nil
	}
	if err != nil {
		return sqlcgen.CashierCashSession{}, false, err
	}
	return sess, true, nil
}

// cashierDue computes due = patient_total + Σ to_patient adjustments (§T.5).
func cashierDue(ctx context.Context, q *sqlcgen.Queries, admissionID pgtype.UUID) (int64, error) {
	totals, err := q.SumAdmissionSplitTotals(ctx, admissionID)
	if err != nil {
		return 0, err
	}
	patientCents, err := numericToCents(totals.PatientTotal)
	if err != nil {
		return 0, err
	}
	adjRows, err := q.ListReceivableAdjustmentsForAdmission(ctx, admissionID)
	if err != nil {
		return 0, err
	}
	for _, a := range adjRows {
		cents, err := numericToCents(a.Amount)
		if err != nil {
			return 0, err
		}
		patientCents += cents
	}
	return patientCents, nil
}

// cashierPaidBySource sums the NET payment_allocation rows of the visit per
// source (termasuk baris cermin). refund ikut dihitung (negatif) — saldo
// kredit NET memasukkan alokasi refund (to-deposit), plan-06.md:45.
func cashierPaidBySource(ctx context.Context, q *sqlcgen.Queries, admissionID pgtype.UUID) (money, deposit, discount, refund int64, err error) {
	rows, err := q.SumPaymentAllocationsBySource(ctx, admissionID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	for _, r := range rows {
		cents, err := numericToCents(r.Total)
		if err != nil {
			return 0, 0, 0, 0, err
		}
		switch r.Source {
		case "money":
			money += cents
		case "deposit":
			deposit += cents
		case "discount":
			discount += cents
		case "refund":
			refund += cents
		}
	}
	return money, deposit, discount, refund, nil
}

// cashierPaymentDocJSON renders one payment with its lines (bentuk payments[]
// §T.4b; dipakai riwayat + dokumen 201/replay).
func cashierPaymentDocJSON(ctx context.Context, q *sqlcgen.Queries, p sqlcgen.OperationsPayment) (gin.H, error) {
	lines, err := q.ListPaymentLinesByPayment(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	voided, err := q.PaymentVoidExists(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	name := ""
	if dn, err := q.GetUserDisplayName(ctx, p.RecordedBy); err == nil {
		name = dn
	}
	lineJSON := make([]gin.H, 0, len(lines))
	for _, l := range lines {
		lineJSON = append(lineJSON, gin.H{
			"method":        l.MethodName,
			"kind":          l.MethodKind,
			"amount":        numStr2(l.Amount),
			"tendered":      numStr2(l.Tendered),
			"change_amount": numStr2(l.ChangeAmount),
			"reference":     textJSON(l.Reference),
		})
	}
	return gin.H{
		"id":              p.ID.String(),
		"doc_kind":        p.DocKind,
		"doc_no":          textJSON(p.DocNo),
		"recorded_at":     tsJSON(p.RecordedAt),
		"total_received":  numStr2(p.TotalReceived),
		"total_change":    numStr2(p.TotalChange),
		"total_allocated": numStr2(p.TotalAllocated),
		"deposit_added":   numStr2(p.DepositAdded),
		"deposit_applied": numStr2(p.DepositApplied),
		"discount_amount": numStr2(p.DiscountAmount),
		"voided":          voided,
		"cashier":         gin.H{"id": p.RecordedBy.String(), "name": name},
		"lines":           lineJSON,
	}, nil
}

// cashierSummary builds the §T.4b summary object for one admission,
// recomputed from the stored rows (dipanggil ulang SETELAH insert → deposit
// naik, sisa turun).
func cashierSummary(ctx context.Context, q *sqlcgen.Queries, merchantID, userID, admissionID pgtype.UUID) (gin.H, error) {
	admRow, err := q.GetCashierAdmissionContext(ctx, admissionID)
	if err != nil {
		return nil, err
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}

	due, err := cashierDue(ctx, q, admissionID)
	if err != nil {
		return nil, err
	}
	paidMoney, paidDeposit, paidDiscount, paidRefund, err := cashierPaidBySource(ctx, q, admissionID)
	if err != nil {
		return nil, err
	}
	paid := paidMoney + paidDeposit + paidDiscount + paidRefund
	balance := due - paid

	// charges (termasuk voided + alasan voidnya — kolom operations.charge).
	chargeRows, err := q.GetChargeWithVoid(ctx, admissionID)
	if err != nil {
		return nil, err
	}
	charges := make([]gin.H, 0, len(chargeRows))
	for _, ch := range chargeRows {
		charges = append(charges, gin.H{
			"id":          ch.ID.String(),
			"item_name":   ch.ItemName,
			"quantity":    numStr3(ch.Quantity),
			"unit_amount": numStr2(ch.UnitAmount),
			"amount":      numStr2(ch.ChargeAmount),
			"status":      ch.Status,
			"source":      ch.Source,
			"void_reason": textJSON(ch.VoidReason),
		})
	}

	adjRows, err := q.ListReceivableAdjustmentsForAdmission(ctx, admissionID)
	if err != nil {
		return nil, err
	}
	adjustments := make([]gin.H, 0, len(adjRows))
	for _, a := range adjRows {
		cents, err := numericToCents(a.Amount)
		if err != nil {
			return nil, err
		}
		adjustments = append(adjustments, gin.H{"id": a.ID.String(), "amount": formatCents(cents), "note": a.Note})
	}

	// deposit.
	depBalanceRow, err := q.SumDepositBalance(ctx, sqlcgen.SumDepositBalanceParams{
		MerchantID: merchantID, PersonID: admRow.PersonID,
	})
	if err != nil {
		return nil, err
	}
	depHeldRow, err := q.SumDepositHeldByRefund(ctx, sqlcgen.SumDepositHeldByRefundParams{
		MerchantID: merchantID, PersonID: admRow.PersonID,
	})
	if err != nil {
		return nil, err
	}
	depBalance, err := numericToCents(depBalanceRow)
	if err != nil {
		return nil, err
	}
	depHeld, err := numericToCents(depHeldRow)
	if err != nil {
		return nil, err
	}

	// riwayat pembayaran.
	payRows, err := q.ListPaymentsByAdmission(ctx, admissionID)
	if err != nil {
		return nil, err
	}
	payments := make([]gin.H, 0, len(payRows))
	for _, p := range payRows {
		doc, err := cashierPaymentDocJSON(ctx, q, p)
		if err != nil {
			return nil, err
		}
		payments = append(payments, doc)
	}

	// sesi kasir peminta.
	var sessionJSON gin.H
	sess, sessErr := q.GetOpenSessionByUser(ctx, sqlcgen.GetOpenSessionByUserParams{
		MerchantID: merchantID, UserID: userID,
	})
	switch {
	case errors.Is(sessErr, pgx.ErrNoRows):
		sessionJSON = gin.H{"open": false, "id": nil, "status": nil, "opened_at": nil, "opening_float": nil}
	case sessErr != nil:
		return nil, sessErr
	default:
		of, err := numericToCents(sess.OpeningFloat)
		if err != nil {
			return nil, err
		}
		sessionJSON = gin.H{
			"open":          true,
			"id":            sess.ID.String(),
			"status":        sess.Status,
			"opened_at":     tsJSON(sess.OpenedAt),
			"opening_float": formatCents(of),
		}
	}

	// kredit (bermakna hanya saat overpaid).
	credit := int64(0)
	if balance < 0 {
		credit = -balance
	}
	creditReqRow, err := q.SumCreditRequested(ctx, sqlcgen.SumCreditRequestedParams{
		MerchantID: merchantID, PersonID: admRow.PersonID,
	})
	if err != nil {
		return nil, err
	}
	creditPending, err := numericToCents(creditReqRow)
	if err != nil {
		return nil, err
	}

	// akun (null bila belum ada).
	var accountJSON any
	acct, acctErr := q.GetBillingAccountByAdmission(ctx, admissionID)
	switch {
	case errors.Is(acctErr, pgx.ErrNoRows):
	case acctErr != nil:
		return nil, acctErr
	default:
		accountJSON = gin.H{"id": acct.ID.String(), "status": acct.Status}
	}

	visitDate := ""
	if admRow.AdmissionAt.Valid {
		visitDate = admRow.AdmissionAt.Time.In(loc).Format("2006-01-02")
	}

	return gin.H{
		"admission": gin.H{
			"id":         admRow.ID.String(),
			"visit_no":   admRow.VisitNo,
			"visit_date": visitDate,
			"status":     admRow.Status,
			"department": admRow.DepartmentName,
			"patient": gin.H{
				"id":                admRow.PersonID.String(),
				"full_name":         admRow.PatientName,
				"medical_record_no": textJSON(admRow.PatientMrn),
			},
		},
		"account":     accountJSON,
		"charges":     charges,
		"adjustments": adjustments,
		"totals": gin.H{
			"patient_total": formatCents(due - adjSum(adjRows)),
			"adjustments":   formatCents(adjSum(adjRows)),
			"due":           formatCents(due),
			"paid_money":    formatCents(paidMoney),
			"paid_deposit":  formatCents(paidDeposit),
			"discount":      formatCents(paidDiscount),
			"balance":       formatCents(balance),
		},
		"status": cashierPayStatus(due, paid),
		"deposit": gin.H{
			"balance":   formatCents(depBalance),
			"held":      formatCents(depHeld),
			"available": formatCents(depBalance - depHeld),
		},
		"payments": payments,
		"credit": gin.H{
			"balance":        formatCents(credit),
			"pending_refund": formatCents(creditPending),
			"available":      formatCents(credit - creditPending),
		},
		"session": sessionJSON,
	}, nil
}

// adjSum totals the to_patient adjustments already loaded.
func adjSum(rows []sqlcgen.ListReceivableAdjustmentsForAdmissionRow) int64 {
	var sum int64
	for _, a := range rows {
		if c, err := numericToCents(a.Amount); err == nil {
			sum += c
		}
	}
	return sum
}

// GetCashierAdmissionSummaryHandler godoc
// @Summary Ringkasan kasir satu kunjungan (spec §T.4b)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param id path string true "Admission UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /cashier/admissions/{id} [get]
func GetCashierAdmissionSummaryHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequireAnyPermissionForMerchant(c, merchantID, PermInvoiceView, PermCashierPaymentCreate) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	admID, ok := parseUUID(c.Param("id"))
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid id")
		return
	}
	adm, err := q.GetAdmissionByID(c.Request.Context(), admID)
	if errors.Is(err, pgx.ErrNoRows) || adm.MerchantID != merchantID {
		cashierBadRequest(c, http.StatusNotFound, "admission not found")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	summary, err := cashierSummary(c.Request.Context(), q, merchantID, AuthUserID(c), adm.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": summary, "meta": gin.H{}})
}

// loadPaymentAdmission resolves the path admission with tenant checks; writes
// the contract 404 and ok=false otherwise.
func loadPaymentAdmission(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (sqlcgen.OperationsAdmission, bool, error) {
	admID, ok := parseUUID(c.Param("id"))
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid id")
		return sqlcgen.OperationsAdmission{}, false, nil
	}
	adm, err := q.GetAdmissionByID(c.Request.Context(), admID)
	if errors.Is(err, pgx.ErrNoRows) {
		cashierBadRequest(c, http.StatusNotFound, "admission not found")
		return sqlcgen.OperationsAdmission{}, false, nil
	}
	if err != nil {
		return sqlcgen.OperationsAdmission{}, false, err
	}
	if adm.MerchantID != merchantID {
		cashierBadRequest(c, http.StatusNotFound, "admission not found")
		return sqlcgen.OperationsAdmission{}, false, nil
	}
	return adm, true, nil
}

// CreateCashierAdmissionPaymentHandler godoc
// @Summary Terima pembayaran kunjungan (idempoten, kunci akun)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Admission UUID"
// @Param request body cashierPaymentReq true "Payment"
// @Success 201 {object} apiResponse
// @Router /cashier/admissions/{id}/payments [post]
func CreateCashierAdmissionPaymentHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermCashierPaymentCreate, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	var req cashierPaymentReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	// (0) idempotensi kirim — PALING AWAL setelah izin (AC-48).
	reqID, ok := parseUUID(req.RequestID)
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	// (1) request_id pernah diterima → 200 ulang dokumen asli.
	if existing, err := q.GetPaymentForReplay(ctx, sqlcgen.GetPaymentForReplayParams{
		MerchantID: merchantID, RequestID: reqID,
	}); err == nil {
		doc, err := cashierPaymentDocJSON(ctx, q, existing)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data := gin.H{"payment": doc}
		if existing.AdmissionID.Valid {
			summary, err := cashierSummary(ctx, q, merchantID, AuthUserID(c), existing.AdmissionID)
			if err != nil {
				respondInternalError(c, err)
				return
			}
			data["summary"] = summary
		}
		c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}

	// (2) kunjungan → akun.
	adm, ok, err := loadPaymentAdmission(c, q, merchantID)
	if err != nil || !ok {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	acct, err := q.GetBillingAccountByAdmission(ctx, adm.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		cashierBadRequest(c, http.StatusConflict, "billing account not found")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// uang masuk & validasi baris (urutan cek §T.4b).
	depositApply, depositAdd := int64(0), int64(0)
	if req.DepositApply != "" {
		if v, err := parseCents(req.DepositApply); err == nil && v > 0 {
			depositApply = v
		} else if err != nil {
			cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
			return
		}
	}
	if req.DepositAdd != "" {
		if v, err := parseCents(req.DepositAdd); err == nil && v > 0 {
			depositAdd = v
		} else if err != nil {
			cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
			return
		}
	}
	lines, in, ok, err := parseCashierLines(c, q, merchantID, req.Lines)
	if err != nil || !ok {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}

	// menyentuh kas → sesi open milik kasir wajib (sesi pending_verification
	// tidak cocok — query hanya status='open').
	touchesCash := depositAdd > 0
	for _, l := range lines {
		if l.IsCash {
			touchesCash = true
		}
	}
	var sess sqlcgen.CashierCashSession
	if touchesCash {
		s, ok, err := loadOpenSession(c, q, merchantID, AuthUserID(c))
		if err != nil || !ok {
			if err != nil {
				respondInternalError(c, err)
			}
			return
		}
		sess = s
		for i := range lines {
			if lines[i].IsCash {
				lines[i].Session = sess.ID
			}
		}
	}

	// 400 nothing to record — tanpa baris dan deposit_apply ≤ 0.
	if len(lines) == 0 && depositApply <= 0 {
		cashierBadRequest(c, http.StatusBadRequest, "nothing to record")
		return
	}

	// diskon: izin → alasan wajib → alasan aktif (lebih dari sisa dicek
	// SETELAH due dihitung).
	var discountReason pgtype.UUID
	discountCents := int64(0)
	if req.Discount != nil {
		val, err := parseCents(req.Discount.Value)
		if err != nil {
			cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
			return
		}
		if val > 0 {
			if !RequirePermissionForMerchant(c, PermCashierDiscountManage, merchantID) {
				return // 403 teks bawaan gate
			}
			rid, ok := parseUUID(req.Discount.ReasonID)
			if !ok {
				cashierBadRequest(c, http.StatusBadRequest, "discount reason required")
				return
			}
			reason, err := q.GetReason(ctx, sqlcgen.GetReasonParams{ID: rid, MerchantID: merchantID})
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && !reason.IsActive) {
				cashierBadRequest(c, http.StatusBadRequest, "reason is not active")
				return
			}
			if err != nil {
				respondInternalError(c, err)
				return
			}
			discountReason = rid
		}
	}

	// (5) kunci akun SEBELUM menghitung due (AC-49).
	if _, err := q.GetBillingAccountForUpdate(ctx, acct.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	due, err := cashierDue(ctx, q, adm.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	paidMoney, paidDepositBefore, _, paidRefundBefore, err := cashierPaidBySource(ctx, q, adm.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	sisa := due - (paidMoney + paidDepositBefore + paidRefundBefore)

	if req.Discount != nil {
		val, _ := parseCents(req.Discount.Value)
		discountCents = cashierDiscountCents(req.Discount.Type, sisa, val)
		if discountCents > sisa {
			cashierBadRequest(c, http.StatusBadRequest, "discount exceeds remaining balance")
			return
		}
	}

	// saldo deposit: kunci advisory dulu, lalu hitung TERSEDIA (§T.5 —
	// held = pengajuan pengembalian requested mengunci saldo).
	if depositApply > 0 {
		if err := q.LockDepositBalance(ctx, adm.PersonID); err != nil {
			respondInternalError(c, err)
			return
		}
		available, err := cashierDepositAvailable(ctx, q, merchantID, adm.PersonID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if depositApply > available {
			cashierBadRequest(c, http.StatusConflict, "insufficient deposit balance")
			return
		}
	}

	// pecahan alokasi (fungsi murni) + guard saldo pasien.
	specs, err := allocateCashierPayment(in, depositApply, depositAdd, discountCents, sisa)
	switch {
	case errors.Is(err, errAllocationExceedsPayment):
		cashierBadRequest(c, http.StatusConflict, "allocation exceeds payment amount")
		return
	case errors.Is(err, errCashierUnallocated):
		cashierBadRequest(c, http.StatusBadRequest, "unallocated amount")
		return
	case err != nil:
		respondInternalError(c, err)
		return
	}
	sumAlloc := in - depositAdd + depositApply + discountCents
	if sumAlloc > sisa {
		cashierBadRequest(c, http.StatusConflict, "allocation exceeds patient balance")
		return
	}

	// (10) nomor harian RT-… (AC-18).
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dayStart, err := txDayStart(ctx, q, loc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := lockDailySequence(ctx, q, merchantID, "rt:"+merchantID.String(), dayStart); err != nil {
		respondInternalError(c, err)
		return
	}
	seqRow, err := q.CountPaymentsByDocKindDay(ctx, sqlcgen.CountPaymentsByDocKindDayParams{
		MerchantID: merchantID, DocKind: "receipt",
		TxDay: pgtype.Date{Time: dayStart, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	docNo := cashierDocNo(dayStart, seqRow+1)

	// (11) header operations.payment.
	var totalTender, totalChange int64
	for _, l := range lines {
		totalTender += l.Tender
		totalChange += l.Change
	}
	var sessionID pgtype.UUID
	if touchesCash {
		sessionID = sess.ID
	}
	note := pgtype.Text{}
	if req.Discount != nil && req.Discount.Note != nil {
		note = pgtype.Text{String: *req.Discount.Note, Valid: true}
	}
	payment, err := q.InsertPayment(ctx, sqlcgen.InsertPaymentParams{
		CompanyID:      AuthCompanyID(c),
		MerchantID:     merchantID,
		AdmissionID:    adm.ID,
		PersonID:       adm.PersonID,
		SessionID:      sessionID,
		TouchesCash:    touchesCash,
		DocKind:        "receipt",
		DocNo:          pgtype.Text{String: docNo, Valid: true},
		TxDay:          pgtype.Date{Time: dayStart, Valid: true},
		TotalReceived:  centsToNumeric(in),
		TotalTendered:  centsToNumeric(totalTender),
		TotalChange:    centsToNumeric(totalChange),
		TotalAllocated: centsToNumeric(sumAlloc),
		DepositAdded:   centsToNumeric(depositAdd),
		DepositApplied: centsToNumeric(depositApply),
		DiscountAmount: centsToNumeric(discountCents),
		Note:           note,
		RequestID:      reqID,
		RecordedBy:     AuthUserID(c),
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_payment_request" {
			// dua POST request_id sama bersamaan → yang kalah replay 200.
			if again, ferr := q.GetPaymentForReplay(ctx, sqlcgen.GetPaymentForReplayParams{
				MerchantID: merchantID, RequestID: reqID,
			}); ferr == nil {
				doc, derr := cashierPaymentDocJSON(ctx, q, again)
				if derr != nil {
					respondInternalError(c, derr)
					return
				}
				c.JSON(http.StatusOK, gin.H{"data": gin.H{"payment": doc}, "meta": gin.H{}})
				return
			}
		}
		respondInternalError(c, err)
		return
	}

	// (8) baris metode.
	for _, l := range lines {
		if _, err := q.InsertPaymentLine(ctx, sqlcgen.InsertPaymentLineParams{
			CompanyID:    AuthCompanyID(c),
			MerchantID:   merchantID,
			PaymentID:    payment.ID,
			SessionID:    l.Session,
			MethodID:     l.Method.ID,
			Direction:    "in",
			Amount:       centsToNumeric(l.Amount),
			Tendered:     centsToNumeric(l.Tender),
			ChangeAmount: centsToNumeric(l.Change),
			Reference:    l.Ref,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}

	// (7) alokasi per suku.
	for _, s := range specs {
		params := sqlcgen.InsertPaymentAllocationParams{
			CompanyID:   AuthCompanyID(c),
			MerchantID:  merchantID,
			PaymentID:   payment.ID,
			AdmissionID: adm.ID,
			AccountID:   acct.ID,
			Source:      s.Source,
			Amount:      centsToNumeric(s.Amount),
		}
		if s.Source == "discount" {
			params.DiscountType = pgtype.Text{String: req.Discount.Type, Valid: true}
			v, _ := parseCents(req.Discount.Value)
			params.DiscountValue = centsToNumeric(v)
			params.ReasonID = discountReason
		}
		if _, err := q.InsertPaymentAllocation(ctx, params); err != nil {
			respondInternalError(c, err)
			return
		}
	}

	// (9) uang muka.
	txDay := pgtype.Date{Time: dayStart, Valid: true}
	if depositApply > 0 {
		if _, err := q.InsertDeposit(ctx, sqlcgen.InsertDepositParams{
			CompanyID:   AuthCompanyID(c),
			MerchantID:  merchantID,
			PersonID:    adm.PersonID,
			AdmissionID: adm.ID,
			PaymentID:   payment.ID,
			Kind:        "apply",
			Amount:      centsToNumeric(-depositApply),
			TxDay:       txDay,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if depositAdd > 0 {
		if _, err := q.InsertDeposit(ctx, sqlcgen.InsertDepositParams{
			CompanyID:  AuthCompanyID(c),
			MerchantID: merchantID,
			PersonID:   adm.PersonID,
			PaymentID:  payment.ID,
			Kind:       "topup",
			Amount:     centsToNumeric(depositAdd),
			TxDay:      txDay,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}

	// (12) 201 dokumen + ringkasan SETELAH insert.
	doc, err := cashierPaymentDocJSON(ctx, q, payment)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	summary, err := cashierSummary(ctx, q, merchantID, AuthUserID(c), adm.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"payment": doc, "summary": summary}, "meta": gin.H{}})
}

// CreateCashierDepositTopupHandler godoc
// @Summary Topup uang muka pasien tanpa kunjungan (kwitansi RT tanpa alokasi)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body cashierTopupReq true "Topup"
// @Success 201 {object} apiResponse
// @Router /cashier/deposits/topup [post]
func CreateCashierDepositTopupHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermCashierPaymentCreate, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	var req cashierTopupReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	reqID, ok := parseUUID(req.RequestID)
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	if existing, err := q.GetPaymentForReplay(ctx, sqlcgen.GetPaymentForReplayParams{
		MerchantID: merchantID, RequestID: reqID,
	}); err == nil {
		doc, err := cashierPaymentDocJSON(ctx, q, existing)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"payment": doc}, "meta": gin.H{}})
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}

	personID, ok := parseUUID(req.PersonID)
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	if _, err := q.GetMerchantPerson(ctx, sqlcgen.GetMerchantPersonParams{
		ID: personID, CompanyID: AuthCompanyID(c),
	}); errors.Is(err, pgx.ErrNoRows) {
		cashierBadRequest(c, http.StatusNotFound, "person not found")
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}

	lines, in, ok, err := parseCashierLines(c, q, merchantID, req.Lines)
	if err != nil || !ok {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	if in <= 0 {
		cashierBadRequest(c, http.StatusBadRequest, "nothing to record")
		return
	}

	touchesCash := false
	for _, l := range lines {
		if l.IsCash {
			touchesCash = true
		}
	}
	var sess sqlcgen.CashierCashSession
	if touchesCash {
		s, ok, err := loadOpenSession(c, q, merchantID, AuthUserID(c))
		if err != nil || !ok {
			if err != nil {
				respondInternalError(c, err)
			}
			return
		}
		sess = s
		for i := range lines {
			if lines[i].IsCash {
				lines[i].Session = sess.ID
			}
		}
	}

	// saldo deposit topup: kunci advisory (§T.5 — satu mutasi per pasien).
	if err := q.LockDepositBalance(ctx, personID); err != nil {
		respondInternalError(c, err)
		return
	}

	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dayStart, err := txDayStart(ctx, q, loc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := lockDailySequence(ctx, q, merchantID, "rt:"+merchantID.String(), dayStart); err != nil {
		respondInternalError(c, err)
		return
	}
	seqRow, err := q.CountPaymentsByDocKindDay(ctx, sqlcgen.CountPaymentsByDocKindDayParams{
		MerchantID: merchantID, DocKind: "receipt",
		TxDay: pgtype.Date{Time: dayStart, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	docNo := cashierDocNo(dayStart, seqRow+1)

	var totalTender, totalChange int64
	for _, l := range lines {
		totalTender += l.Tender
		totalChange += l.Change
	}
	var sessionID pgtype.UUID
	if touchesCash {
		sessionID = sess.ID
	}
	note := pgtype.Text{}
	if req.Note != nil {
		note = pgtype.Text{String: *req.Note, Valid: true}
	}
	payment, err := q.InsertPayment(ctx, sqlcgen.InsertPaymentParams{
		CompanyID:      AuthCompanyID(c),
		MerchantID:     merchantID,
		PersonID:       personID,
		SessionID:      sessionID,
		TouchesCash:    touchesCash,
		DocKind:        "receipt",
		DocNo:          pgtype.Text{String: docNo, Valid: true},
		TxDay:          pgtype.Date{Time: dayStart, Valid: true},
		TotalReceived:  centsToNumeric(in),
		TotalTendered:  centsToNumeric(totalTender),
		TotalChange:    centsToNumeric(totalChange),
		TotalAllocated: centsToNumeric(0),
		DepositAdded:   centsToNumeric(in), // seluruh kwitansi topup = uang muka masuk
		DepositApplied: centsToNumeric(0),  // kolom tanpa DEFAULT — wajib eksplisit
		DiscountAmount: centsToNumeric(0),
		RequestID:      reqID,
		RecordedBy:     AuthUserID(c),
		Note:           note,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, l := range lines {
		if _, err := q.InsertPaymentLine(ctx, sqlcgen.InsertPaymentLineParams{
			CompanyID:    AuthCompanyID(c),
			MerchantID:   merchantID,
			PaymentID:    payment.ID,
			SessionID:    l.Session,
			MethodID:     l.Method.ID,
			Direction:    "in",
			Amount:       centsToNumeric(l.Amount),
			Tendered:     centsToNumeric(l.Tender),
			ChangeAmount: centsToNumeric(l.Change),
			Reference:    l.Ref,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if _, err := q.InsertDeposit(ctx, sqlcgen.InsertDepositParams{
		CompanyID:  AuthCompanyID(c),
		MerchantID: merchantID,
		PersonID:   personID,
		PaymentID:  payment.ID,
		Kind:       "topup",
		Amount:     centsToNumeric(in),
		TxDay:      pgtype.Date{Time: dayStart, Valid: true},
	}); err != nil {
		respondInternalError(c, err)
		return
	}

	doc, err := cashierPaymentDocJSON(ctx, q, payment)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"payment": doc}, "meta": gin.H{}})
}
