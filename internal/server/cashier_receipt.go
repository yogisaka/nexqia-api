// internal/server/cashier_receipt.go
// Kwitansi kasir (plan-07 Task 1, spec 2026-12-23-kasir-rajal-v1 §T.4h):
// payload cetak GET /cashier/payments/:id — kop merchant, nomor + tx_day,
// pasien + kunjungan, rincian metode (baris ASLI saja) & tagihan aktif,
// kasir, voided, sisa tagihan, saldo uang muka. Handler dalam tx request
// (RunRequestTx); respons ≥ 400 otomatis rollback.
package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterCashierReceiptRoutes — payload kwitansi (plan-07 Task 1). Izin
// baca = billing.invoice.view ATAU cashier.payment.create (BASIS §T.4b:
// kwitansi dibuka dari halaman bayar yang izin bacanya sama).
func RegisterCashierReceiptRoutes(rg *gin.RouterGroup) {
	rg.GET("/cashier/payments/:id", GetCashierPaymentReceiptHandler)
}

// cashierReceiptBalance recomputes due − paid on the visit's account with the
// same arithmetic as summary.totals.balance (§T.4b — cashierSummary).
func cashierReceiptBalance(ctx context.Context, q *sqlcgen.Queries, admissionID pgtype.UUID) (string, error) {
	due, err := cashierDue(ctx, q, admissionID)
	if err != nil {
		return "", err
	}
	money, deposit, discount, refund, err := cashierPaidBySource(ctx, q, admissionID)
	if err != nil {
		return "", err
	}
	return formatCents(due - (money + deposit + discount + refund)), nil
}

// GetCashierPaymentReceiptHandler godoc
// @Summary Payload kwitansi satu pembayaran (spec §T.4h)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param id path string true "Payment UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /cashier/payments/{id} [get]
func GetCashierPaymentReceiptHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequireAnyPermissionForMerchant(c, merchantID, PermInvoiceView, PermCashierPaymentCreate) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid id")
		return
	}
	p, err := q.GetPaymentForReceipt(ctx, sqlcgen.GetPaymentForReceiptParams{
		ID: id, MerchantID: merchantID,
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && p.MerchantID != merchantID) {
		cashierBadRequest(c, http.StatusNotFound, "payment not found")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// recorded_at ber-offset zona merchant (bukan UTC mentah).
	var recordedAt any
	if p.RecordedAt.Valid {
		recordedAt = p.RecordedAt.Time.In(loc).Format(time.RFC3339)
	}
	txDay := ""
	if p.TxDay.Valid {
		txDay = p.TxDay.Time.Format("2006-01-02")
	}

	// voided = ada baris operations.payment_void (AC-55 — baca SQL, bukan
	// tanda pada baris); no rows → false.
	var voided bool
	if _, verr := q.GetPaymentVoidForReceipt(ctx, p.ID); verr == nil {
		voided = true
	} else if !errors.Is(verr, pgx.ErrNoRows) {
		respondInternalError(c, verr)
		return
	}

	cashierName := ""
	if dn, derr := q.GetUserDisplayName(ctx, p.RecordedBy); derr == nil {
		cashierName = dn
	}

	// lines[] = baris ASLI saja (reversal_of IS NULL — baris cermin
	// pembatalan kwitansi tidak ikut tercetak).
	lines, err := q.ListReceiptLines(ctx, p.ID)
	if err != nil {
		respondInternalError(c, err)
		return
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

	// Bagian kunjungan: charges[], balance_after, admission — null bila
	// payment.admission_id NULL (topup murni / cash_out).
	var charges any
	var balanceAfter any
	var admission any
	if p.AdmissionID.Valid {
		chargeRows, cerr := q.ListReceiptCharges(ctx, p.AdmissionID)
		if cerr != nil {
			respondInternalError(c, cerr)
			return
		}
		chargeJSON := make([]gin.H, 0, len(chargeRows))
		for _, ch := range chargeRows {
			chargeJSON = append(chargeJSON, gin.H{
				"item_name": ch.ItemName,
				"amount":    numStr2(ch.Amount),
			})
		}
		charges = chargeJSON

		bal, berr := cashierReceiptBalance(ctx, q, p.AdmissionID)
		if berr != nil {
			respondInternalError(c, berr)
			return
		}
		balanceAfter = bal

		admRow, aerr := q.GetReceiptAdmission(ctx, p.AdmissionID)
		if aerr != nil {
			respondInternalError(c, aerr)
			return
		}
		visitDate := ""
		if admRow.AdmissionAt.Valid {
			visitDate = admRow.AdmissionAt.Time.In(loc).Format("2006-01-02")
		}
		admission = gin.H{
			"id":         admRow.ID.String(),
			"visit_no":   admRow.VisitNo,
			"visit_date": visitDate,
			"status":     admRow.Status,
			"department": admRow.Department,
		}
	}

	patient, err := q.GetReceiptPatient(ctx, p.PersonID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	merchantRow, err := q.GetReceiptMerchant(ctx, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	depBalance, err := q.SumDepositBalance(ctx, sqlcgen.SumDepositBalanceParams{
		MerchantID: merchantID, PersonID: p.PersonID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// reason_text hanya untuk cash_out (kasus a/b MAYOR-6); selain itu null.
	var reasonText any
	if p.DocKind == "cash_out" {
		rt, rerr := q.GetReceiptReasonText(ctx, p.ID)
		if rerr != nil {
			respondInternalError(c, rerr)
			return
		}
		if s, isStr := rt.(string); isStr {
			reasonText = s
		}
	}

	data := gin.H{
		"id":          p.ID.String(),
		"doc_kind":    p.DocKind,
		"doc_no":      textJSON(p.DocNo),
		"recorded_at": recordedAt,
		"tx_day":      txDay,
		"voided":      voided,
		"merchant": gin.H{
			"name":    merchantRow.Name,
			"address": textJSON(merchantRow.Address),
			"phone":   textJSON(merchantRow.Phone),
		},
		"patient": gin.H{
			"id":                patient.ID.String(),
			"full_name":         patient.FullName,
			"medical_record_no": textJSON(patient.MedicalRecordNo),
		},
		"admission": admission,
		"cashier":   gin.H{"id": p.RecordedBy.String(), "name": cashierName},
		"lines":     lineJSON,
		"charges":   charges,
		"totals": gin.H{
			"total_received":  numStr2(p.TotalReceived),
			"total_tendered":  numStr2(p.TotalTendered),
			"total_change":    numStr2(p.TotalChange),
			"total_allocated": numStr2(p.TotalAllocated),
			"deposit_added":   numStr2(p.DepositAdded),
			"deposit_applied": numStr2(p.DepositApplied),
			"discount_amount": numStr2(p.DiscountAmount),
		},
		"reason_text":           reasonText,
		"balance_after":         balanceAfter,
		"deposit_balance_after": numStr2(depBalance),
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}
