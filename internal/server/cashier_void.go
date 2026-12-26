// internal/server/cashier_void.go
// Pembatalan kwitansi kasir (plan-06 Task 1, spec 2026-12-23-kasir-rajal-v1
// §T.2/§T.4c/§T.5): baris cermin mirror penuh — payment_line,
// payment_allocation, deposit dinegasikan dengan reversal_of; header
// operations.payment TIDAK diubah (append-only, voided = ada payment_void).
// Handler dalam tx request (RunRequestTx); respons ≥ 400 otomatis rollback.
package server

import (
	"context"
	"errors"
	"math/big"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// cashierVoidReq is the void request body (§T.4c).
type cashierVoidReq struct {
	ReasonID string  `json:"reason_id"`
	Note     *string `json:"note"`
}

// negNumeric negates an exact numeric (mirror rows copy + negate).
func negNumeric(n pgtype.Numeric) pgtype.Numeric {
	if !n.Valid || n.Int == nil {
		return n
	}
	return pgtype.Numeric{Int: new(big.Int).Neg(n.Int), Exp: n.Exp, Valid: true}
}

// VoidPaymentHandler godoc
// @Summary Batalkan kwitansi kasir (baris cermin mirror penuh)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Payment UUID"
// @Param request body cashierVoidReq true "Void reason"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/payments/{id}/void [post]
func VoidPaymentHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	// (1) id + tenant.
	payID, ok := parseUUID(c.Param("id"))
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid id")
		return
	}
	payment, err := q.GetPaymentByIDForMerchant(ctx, sqlcgen.GetPaymentByIDForMerchantParams{
		ID: payID, MerchantID: merchantID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		cashierBadRequest(c, http.StatusNotFound, "payment not found")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// (2) izin (403 teks bawaan gate).
	if !RequirePermissionForMerchant(c, PermCashierPaymentCreate, merchantID) {
		return
	}
	// (3) sudah dibatalkan.
	if _, err := q.GetPaymentVoidByPayment(ctx, payID); err == nil {
		cashierBadRequest(c, http.StatusConflict, "payment already voided")
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	// (4) hanya kwitansi.
	if payment.DocKind != "receipt" {
		cashierBadRequest(c, http.StatusConflict, "document cannot be voided")
		return
	}
	// (5) muat baris ledger.
	lines, err := q.ListPaymentLinesByPayment(ctx, payID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	allocs, err := q.ListPaymentAllocationsByPayment(ctx, payID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	deps, err := q.ListDepositsByPayment(ctx, payID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	hasCash := false
	for _, l := range lines {
		if l.MethodKind == "cash" {
			hasCash = true
		}
	}
	// sesi pembatal wajib HANYA bila ada baris tunai.
	var sess sqlcgen.CashierCashSession
	if hasCash {
		s, ok, err := loadOpenSession(c, q, merchantID, AuthUserID(c))
		if err != nil || !ok {
			if err != nil {
				respondInternalError(c, err)
			}
			return
		}
		sess = s
	}
	// (6) guard saldo uang muka (R2.8): batal topup tidak boleh membuat
	// saldo tersedia negatif (held ikut dihitung).
	var sumTopup int64
	for _, d := range deps {
		if d.Kind == "topup" {
			cents, err := numericToCents(d.Amount)
			if err != nil {
				respondInternalError(c, err)
				return
			}
			sumTopup += cents
		}
	}
	if sumTopup > 0 {
		balRow, err := q.SumDepositBalance(ctx, sqlcgen.SumDepositBalanceParams{
			MerchantID: merchantID, PersonID: payment.PersonID,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		heldRow, err := q.SumDepositHeldByRefund(ctx, sqlcgen.SumDepositHeldByRefundParams{
			MerchantID: merchantID, PersonID: payment.PersonID,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		bal, err := numericToCents(balRow)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		held, err := numericToCents(heldRow)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if bal-held < sumTopup {
			cashierBadRequest(c, http.StatusConflict, "insufficient deposit balance")
			return
		}
	}
	// (7) pengajuan pengembalian uang muka masih requested.
	if _, err := q.GetPendingDepositRefundByPerson(ctx, sqlcgen.GetPendingDepositRefundByPersonParams{
		MerchantID: merchantID, PersonID: payment.PersonID,
	}); err == nil {
		cashierBadRequest(c, http.StatusConflict, "refund request pending")
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	// (8) guard kredit (fail-closed, MINOR-6): kredit yang akan dibalik
	// tidak boleh melebihi kredit terbuka pasien saat ini.
	var acct sqlcgen.OperationsBillingAccount
	if payment.AdmissionID.Valid {
		if err := voidCreditGuard(ctx, q, payment, allocs); err != nil {
			if errors.Is(err, errCashierCreditSettled) {
				cashierBadRequest(c, http.StatusConflict, "credit already settled")
				return
			}
			respondInternalError(c, err)
			return
		}
		// (9) kunci akun.
		a, err := q.GetBillingAccountByAdmission(ctx, payment.AdmissionID)
		if errors.Is(err, pgx.ErrNoRows) {
			cashierBadRequest(c, http.StatusConflict, "billing account not found")
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		acct = a
		if _, err := q.GetBillingAccountForUpdate(ctx, acct.ID); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	// (10) alasan wajib + kategori receipt_void + aktif.
	var req cashierVoidReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "reason is required")
		return
	}
	rid, ok := parseUUID(req.ReasonID)
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "reason is required")
		return
	}
	reason, err := q.GetReason(ctx, sqlcgen.GetReasonParams{ID: rid, MerchantID: merchantID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!reason.IsActive || reason.Category != "receipt_void")) {
		cashierBadRequest(c, http.StatusBadRequest, "reason is not active")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// hari transaksi (zona waktu merchant).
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
	txDay := pgtype.Date{Time: dayStart, Valid: true}

	// (11) tulis baris cermin (KONVENSI SATU — salin + negasikan).
	voidSession := pgtype.UUID{}
	if hasCash {
		voidSession = sess.ID
	}
	note := pgtype.Text{}
	if req.Note != nil {
		note = pgtype.Text{String: *req.Note, Valid: true}
	}
	for _, l := range lines {
		lineSession := pgtype.UUID{}
		if l.MethodKind == "cash" {
			lineSession = sess.ID // sesi PEMBATAL (MINOR-3)
		}
		if _, err := q.InsertPaymentLineReversal(ctx, sqlcgen.InsertPaymentLineReversalParams{
			CompanyID:    payment.CompanyID,
			MerchantID:   merchantID,
			PaymentID:    payID,
			SessionID:    lineSession,
			MethodID:     l.MethodID,
			Direction:    l.Direction,
			Amount:       negNumeric(l.Amount),
			Tendered:     negNumeric(l.Tendered),
			ChangeAmount: negNumeric(l.ChangeAmount),
			Reference:    l.Reference,
			ReversalOf:   l.ID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	for _, a := range allocs {
		if _, err := q.InsertPaymentAllocationReversal(ctx, sqlcgen.InsertPaymentAllocationReversalParams{
			CompanyID:     payment.CompanyID,
			MerchantID:    merchantID,
			PaymentID:     payID,
			AdmissionID:   a.AdmissionID,
			AccountID:     a.AccountID,
			Source:        a.Source,
			Amount:        negNumeric(a.Amount),
			DiscountType:  a.DiscountType,
			DiscountValue: a.DiscountValue,
			ReasonID:      a.ReasonID,
			ReversalOf:    a.ID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	for _, d := range deps {
		if _, err := q.InsertDepositReversal(ctx, sqlcgen.InsertDepositReversalParams{
			CompanyID:   payment.CompanyID,
			MerchantID:  merchantID,
			PersonID:    d.PersonID,
			AdmissionID: d.AdmissionID,
			PaymentID:   d.PaymentID,
			Kind:        d.Kind,
			Amount:      negNumeric(d.Amount),
			TxDay:       txDay,
			ReversalOf:  d.ID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if _, err := q.InsertPaymentVoid(ctx, sqlcgen.InsertPaymentVoidParams{
		CompanyID:  payment.CompanyID,
		MerchantID: merchantID,
		PaymentID:  payID,
		ReasonID:   rid,
		Note:       note,
		SessionID:  voidSession,
		VoidedBy:   AuthUserID(c),
		TxDay:      txDay,
	}); err != nil {
		respondInternalError(c, err)
		return
	}

	// (12) recompute akun + 200 {payment, summary}.
	doc, err := cashierPaymentDocJSON(ctx, q, payment)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := gin.H{"payment": doc}
	if payment.AdmissionID.Valid {
		if _, err := recomputeAccount(c, q, acct); err != nil {
			if errors.Is(err, errAlreadyResponded) {
				return
			}
			if errors.Is(err, errPriceMissing) {
				cashierBadRequest(c, http.StatusConflict, "price_missing")
				return
			}
			respondInternalError(c, err)
			return
		}
		summary, err := cashierSummary(ctx, q, merchantID, AuthUserID(c), payment.AdmissionID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data["summary"] = summary
	} else {
		data["summary"] = nil // kwitansi topup murni (MINOR-4)
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// voidCreditGuard implements the §T.4c credit guard (MINOR-6, fail-closed):
// reversing this receipt's money/deposit allocations must not leave credit
// that was already settled. kredit_yang_akan_dibalik = max(0, Σ alokasi
// kwitansi ini NET (money+deposit) − due akun sekarang); due sekarang =
// Σ charge aktif NET + adjustment dikurangi HANYA alokasi ber-source
// pembayaran berlaku (money/deposit/discount) milik payment LAIN — alokasi
// refund to-deposit milik kwitansi lain BUKAN pembayaran tagihan. Saldo
// kredit pasien sekarang dihitung dari balance NET SEMUA alokasi.
func voidCreditGuard(ctx context.Context, q *sqlcgen.Queries, payment sqlcgen.OperationsPayment, allocs []sqlcgen.OperationsPaymentAllocation) error {
	thisMD, thisAll := int64(0), int64(0)
	thisBySource := map[string]int64{}
	for _, a := range allocs {
		cents, err := numericToCents(a.Amount)
		if err != nil {
			return err
		}
		thisAll += cents
		thisBySource[a.Source] += cents
		if a.Source == "money" || a.Source == "deposit" {
			thisMD += cents
		}
	}
	dueAfter, err := cashierDue(ctx, q, payment.AdmissionID)
	if err != nil {
		return err
	}
	rows, err := q.SumPaymentAllocationsBySource(ctx, payment.AdmissionID)
	if err != nil {
		return err
	}
	othersValid, othersAll := int64(0), int64(0)
	for _, r := range rows {
		cents, err := numericToCents(r.Total)
		if err != nil {
			return err
		}
		othersAll += cents
		switch r.Source {
		case "money", "deposit", "discount":
			othersValid += cents - thisBySource[r.Source]
		}
	}
	othersAll -= thisAll // kwitansi ini dikeluarkan dari "orang lain"
	dueNow := dueAfter - othersValid
	creditReversed := thisMD - dueNow
	if creditReversed <= 0 {
		return nil // guard tidak berlaku
	}
	balance := dueAfter - othersAll - thisAll
	creditNow := -balance
	if creditNow < 0 {
		creditNow = 0
	}
	if creditNow < creditReversed {
		return errCashierCreditSettled
	}
	return nil
}

// errCashierCreditSettled — kredit sudah diselesaikan (handler → 409).
var errCashierCreditSettled = errors.New("credit already settled")
