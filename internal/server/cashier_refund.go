// internal/server/cashier_refund.go
// Kredit pasien 3 jalur + pengembalian saldo deposit + antrean pengembalian
// dana non-tunai (plan-06 Task 3, spec 2026-12-23-kasir-rajal-v1 §T.4c/§T.4d).
// Semua handler dalam tx request (RunRequestTx); respons ≥ 400 otomatis
// rollback; nomor rekening pasien tidak masuk log (AC-28).
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterCashierRefundRoutes — antrean pengembalian dana non-tunai
// (plan-06 Task 3).
func RegisterCashierRefundRoutes(rg *gin.RouterGroup) {
	rg.GET("/cashier/refund-requests", ListCashierRefundRequestsHandler)
	rg.POST("/cashier/refund-requests", CreateCashierRefundRequestHandler)
	rg.POST("/cashier/refund-requests/:id/decide", DecideCashierRefundRequestHandler)
}

// ---- request bodies (§T.4c/§T.4d literal) ----

type refundRequestReq struct {
	Source        string  `json:"source"`
	PersonID      string  `json:"person_id"`
	AdmissionID   string  `json:"admission_id"`
	Amount        string  `json:"amount"`
	MethodID      string  `json:"method_id"`
	BankID        string  `json:"bank_id"`
	AccountNumber string  `json:"account_number"`
	AccountName   string  `json:"account_name"`
	ReasonID      string  `json:"reason_id"`
	Note          *string `json:"note"`
	RequestID     string  `json:"request_id"`
}

type creditOpReq struct {
	Amount    string  `json:"amount"`
	ReasonID  string  `json:"reason_id"`
	Note      *string `json:"note"`
	RequestID string  `json:"request_id"`
}

type depositCashRefundReq struct {
	PersonID  string  `json:"person_id"`
	Amount    string  `json:"amount"`
	ReasonID  string  `json:"reason_id"`
	Note      *string `json:"note"`
	RequestID string  `json:"request_id"`
}

type refundDecideReq struct {
	Decision  string  `json:"decision"`
	Reference string  `json:"reference"`
	ReasonID  string  `json:"reason_id"`
	Note      *string `json:"note"`
}

// ---- shared helpers ----

// userQuietHasPerm reports whether the active role holds code at merchantID
// WITHOUT writing a response (visibility decisions after any-of gate).
func userQuietHasPerm(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, code string) bool {
	roleID, err := effectiveRoleID(c, q, AuthUserID(c), merchantID)
	if err != nil || !roleID.Valid {
		return false
	}
	has, err := q.UserHasPermission(c.Request.Context(), sqlcgen.UserHasPermissionParams{
		UserID: AuthUserID(c), MerchantID: merchantID, Code: code, RoleID: roleID,
	})
	return err == nil && has
}

// refundUserJSON renders {id, name} for a user id.
func refundUserJSON(ctx context.Context, q *sqlcgen.Queries, userID pgtype.UUID) gin.H {
	name := ""
	if n, err := q.GetUserDisplayName(ctx, userID); err == nil {
		name = n
	}
	return gin.H{"id": userID.String(), "name": name}
}

// refundPatient loads the patient block for one refund request (dari
// kunjungan; deposit murni tanpa kunjungan → null).
func refundPatient(ctx context.Context, q *sqlcgen.Queries, rr sqlcgen.CashierRefundRequest) gin.H {
	if !rr.AdmissionID.Valid {
		return nil
	}
	admRow, err := q.GetCashierAdmissionContext(ctx, rr.AdmissionID)
	if err != nil {
		return nil
	}
	return gin.H{"full_name": admRow.PatientName, "medical_record_no": textJSON(admRow.PatientMrn)}
}

// refundRequestJSON renders the §T.4(d) RefundRequest shape; mask=true
// disamarkan account_number → "****" (pembuat tanpa izin approve, MINOR-7).
func refundRequestJSON(ctx context.Context, q *sqlcgen.Queries, rr sqlcgen.CashierRefundRequest, patient gin.H, mask bool) gin.H {
	acctNo := rr.AccountNumber
	if mask {
		acctNo = "****"
	}
	var bankJSON any
	if rr.BankID.Valid {
		banks, err := q.ListBanks(ctx, rr.MerchantID)
		if err == nil {
			for _, b := range banks {
				if b.ID == rr.BankID {
					bankJSON = gin.H{"id": b.ID.String(), "name": b.Name}
					break
				}
			}
		}
	}
	var methodJSON any
	if m, err := q.GetPaymentMethod(ctx, sqlcgen.GetPaymentMethodParams{
		ID: rr.MethodID, MerchantID: rr.MerchantID,
	}); err == nil {
		methodJSON = gin.H{"id": m.ID.String(), "name": m.Name, "kind": m.Kind}
	}
	var decidedBy any
	if rr.DecidedBy.Valid {
		decidedBy = refundUserJSON(ctx, q, rr.DecidedBy)
	}
	var decidedAt any
	if rr.DecidedAt.Valid {
		decidedAt = tsJSON(rr.DecidedAt)
	}
	var decision any
	if rr.Decision.Valid {
		decision = rr.Decision.String
	}
	var decisionReason any
	if rr.DecisionReasonID.Valid {
		decisionReason = rr.DecisionReasonID.String()
	}
	var paidRef any
	if rr.PaidReference.Valid {
		paidRef = rr.PaidReference.String
	}
	var paymentID any
	if rr.PaymentID.Valid {
		paymentID = rr.PaymentID.String()
	}
	return gin.H{
		"id":                 rr.ID.String(),
		"person_id":          rr.PersonID.String(),
		"admission_id":       uuidJSON(rr.AdmissionID),
		"source":             rr.Source,
		"amount":             numStr2(rr.Amount),
		"method_id":          rr.MethodID.String(),
		"bank_id":            rr.BankID.String(),
		"account_number":     acctNo,
		"account_name":       rr.AccountName,
		"bank":               bankJSON,
		"method":             methodJSON,
		"reason_id":          rr.ReasonID.String(),
		"note":               textJSON(rr.Note),
		"status":             rr.Status,
		"requested_by":       refundUserJSON(ctx, q, rr.RequestedBy),
		"requested_at":       tsJSON(rr.RequestedAt),
		"decided_by":         decidedBy,
		"decided_at":         decidedAt,
		"decision":           decision,
		"decision_reason_id": decisionReason,
		"paid_reference":     paidRef,
		"payment_id":         paymentID,
		"patient":            patient,
	}
}

// cashierDepositAvailable = saldo deposit − held (pengajuan requested).
func cashierDepositAvailable(ctx context.Context, q *sqlcgen.Queries, merchantID, personID pgtype.UUID) (int64, error) {
	balRow, err := q.SumDepositBalance(ctx, sqlcgen.SumDepositBalanceParams{
		MerchantID: merchantID, PersonID: personID,
	})
	if err != nil {
		return 0, err
	}
	heldRow, err := q.SumDepositHeldByRefund(ctx, sqlcgen.SumDepositHeldByRefundParams{
		MerchantID: merchantID, PersonID: personID,
	})
	if err != nil {
		return 0, err
	}
	bal, err := numericToCents(balRow)
	if err != nil {
		return 0, err
	}
	held, err := numericToCents(heldRow)
	if err != nil {
		return 0, err
	}
	return bal - held, nil
}

// cashierCreditBalance computes the visit's NET balance (due − semua alokasi
// NET, termasuk refund) — balance < 0 berarti pasien lebih bayar (kredit).
func cashierCreditBalance(ctx context.Context, q *sqlcgen.Queries, admissionID pgtype.UUID) (int64, error) {
	due, err := cashierDue(ctx, q, admissionID)
	if err != nil {
		return 0, err
	}
	money, deposit, discount, refund, err := cashierPaidBySource(ctx, q, admissionID)
	if err != nil {
		return 0, err
	}
	return due - (money + deposit + discount + refund), nil
}

// cashierCreditAvailable = kredit mentah − pengajuan kredit requested (held).
func cashierCreditAvailable(ctx context.Context, q *sqlcgen.Queries, merchantID, admissionID, personID pgtype.UUID) (int64, error) {
	balance, err := cashierCreditBalance(ctx, q, admissionID)
	if err != nil {
		return 0, err
	}
	credit := -balance
	if credit < 0 {
		credit = 0
	}
	reqRow, err := q.SumCreditRequested(ctx, sqlcgen.SumCreditRequestedParams{
		MerchantID: merchantID, PersonID: personID,
	})
	if err != nil {
		return 0, err
	}
	pending, err := numericToCents(reqRow)
	if err != nil {
		return 0, err
	}
	return credit - pending, nil
}

// refundReasonActive validates one active master reason of category; writes
// the contract 400 (msg) and ok=false otherwise.
func refundReasonActive(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, reasonID string, category, msg string) (sqlcgen.CashierReason, bool, error) {
	rid, ok := parseUUID(reasonID)
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, msg)
		return sqlcgen.CashierReason{}, false, nil
	}
	reason, err := q.GetReason(c.Request.Context(), sqlcgen.GetReasonParams{ID: rid, MerchantID: merchantID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!reason.IsActive || reason.Category != category)) {
		cashierBadRequest(c, http.StatusBadRequest, msg)
		return sqlcgen.CashierReason{}, false, nil
	}
	if err != nil {
		return sqlcgen.CashierReason{}, false, err
	}
	return reason, true, nil
}

// newCashierUUID generates a server-side uuid v7 (pola NewStockRefID).
func newCashierUUID(ctx context.Context, q *sqlcgen.Queries) (pgtype.UUID, error) {
	return q.NewStockRefID(ctx)
}

// cashierDocNoBK builds the cash-out number BK-YYYYMMDD-%04d (deret terpisah
// dari RT-, lock "bk:" — §T.4c).
func cashierDocNoBK(dayStart time.Time, seq int64) string {
	return fmt.Sprintf("BK-%s-%04d", dayStart.Format("20060102"), seq)
}

// cashierCashMethod picks one active cash payment method of the merchant
// (kas keluar memakai metode tunai merchant).
func cashierCashMethod(ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (sqlcgen.ListPaymentMethodsRow, bool, error) {
	methods, err := q.ListPaymentMethods(ctx, merchantID)
	if err != nil {
		return sqlcgen.ListPaymentMethodsRow{}, false, err
	}
	for _, m := range methods {
		if m.Kind == "cash" && m.IsActive {
			return m, true, nil
		}
	}
	return sqlcgen.ListPaymentMethodsRow{}, false, nil
}

// lockAccountForUpdate resolves + locks the admission's billing account.
func lockAccountForUpdate(ctx context.Context, q *sqlcgen.Queries, admissionID pgtype.UUID) (sqlcgen.OperationsBillingAccount, error) {
	acct, err := q.GetBillingAccountByAdmission(ctx, admissionID)
	if err != nil {
		return sqlcgen.OperationsBillingAccount{}, err
	}
	if _, err := q.GetBillingAccountForUpdate(ctx, acct.ID); err != nil {
		return sqlcgen.OperationsBillingAccount{}, err
	}
	return acct, nil
}

// merchantTxDay resolves the merchant-local transaction day.
func merchantTxDay(ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (*time.Location, time.Time, error) {
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		return nil, time.Time{}, err
	}
	dayStart, err := txDayStart(ctx, q, loc)
	if err != nil {
		return nil, time.Time{}, err
	}
	return loc, dayStart, nil
}

// ---- GET /cashier/refund-requests (§T.4d — visibilitas MINOR-7) ----

// ListCashierRefundRequestsHandler godoc
// @Summary Antrean pengembalian dana (visibilitas per izin)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param status query string false "requested|decided"
// @Param offset query int false "Offset"
// @Param limit query int false "Limit"
// @Success 200 {object} apiResponse
// @Router /cashier/refund-requests [get]
func ListCashierRefundRequestsHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	// any-of: approve → semua + rekening penuh; payment.create → sendiri +
	// disamarkan; tanpa keduanya → 403 teks bawaan gate.
	if !RequireAnyPermissionForMerchant(c, merchantID, PermCashierRefundApprove, PermCashierPaymentCreate) {
		return
	}
	approve := userQuietHasPerm(c, q, merchantID, PermCashierRefundApprove)
	mask := !approve
	var requestedBy pgtype.UUID
	if !approve {
		requestedBy = AuthUserID(c)
	}
	status := c.Query("status")
	switch status {
	case "", "requested", "decided":
	default:
		cashierBadRequest(c, http.StatusBadRequest, "invalid status")
		return
	}
	offset, _ := strconv.ParseInt(c.DefaultQuery("offset", "0"), 10, 64)
	limit, err := strconv.ParseInt(c.DefaultQuery("limit", "20"), 10, 64)
	if err != nil || limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := q.ListRefundRequests(ctx, sqlcgen.ListRefundRequestsParams{
		MerchantID: merchantID, Status: status, RequestedBy: requestedBy,
		Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountRefundRequests(ctx, sqlcgen.CountRefundRequestsParams{
		MerchantID: merchantID, Status: status, RequestedBy: requestedBy,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, refundRequestJSON(ctx, q, refundRowToRequest(r), gin.H{
			"full_name":         r.PatientName,
			"medical_record_no": textJSON(r.PatientMrn),
		}, mask))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"rows": out, "total": total}, "meta": gin.H{}})
}

// refundRowToRequest adapts a ListRefundRequestsRow to the base struct
// (kolom rr.* sama).
func refundRowToRequest(r sqlcgen.ListRefundRequestsRow) sqlcgen.CashierRefundRequest {
	return sqlcgen.CashierRefundRequest{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID,
		PersonID: r.PersonID, AdmissionID: r.AdmissionID, Source: r.Source,
		Amount: r.Amount, MethodID: r.MethodID, BankID: r.BankID,
		AccountNumber: r.AccountNumber, AccountName: r.AccountName,
		ReasonID: r.ReasonID, Note: r.Note, Status: r.Status,
		RequestedBy: r.RequestedBy, RequestedAt: r.RequestedAt,
		DecidedBy: r.DecidedBy, DecidedAt: r.DecidedAt,
		Decision: r.Decision, DecisionReasonID: r.DecisionReasonID,
		PaidReference: r.PaidReference, PaymentID: r.PaymentID,
	}
}

// ---- POST /cashier/refund-requests (pengajuan) ----

// CreateCashierRefundRequestHandler godoc
// @Summary Ajukan pengembalian dana non-tunai (idempoten)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body refundRequestReq true "Refund request"
// @Success 201 {object} apiResponse
// @Router /cashier/refund-requests [post]
func CreateCashierRefundRequestHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermCashierPaymentCreate, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	var req refundRequestReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	// (0) idempotensi kirim.
	reqID, ok := parseUUID(req.RequestID)
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	// (1) replay → 200 pengajuan asli (tanpa tulis).
	if existing, err := q.GetRefundRequestForReplay(ctx, sqlcgen.GetRefundRequestForReplayParams{
		MerchantID: merchantID, RequestID: reqID,
	}); err == nil {
		c.JSON(http.StatusOK, gin.H{"data": refundRequestJSON(ctx, q, existing, refundPatient(ctx, q, existing), false), "meta": gin.H{}})
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	// (2) validasi.
	amount, err := parseCents(req.Amount)
	if err != nil || amount <= 0 {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	personID, ok := parseUUID(req.PersonID)
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	var admissionID pgtype.UUID
	switch req.Source {
	case "credit":
		admID, ok := parseUUID(req.AdmissionID)
		if !ok {
			cashierBadRequest(c, http.StatusBadRequest, "admission required")
			return
		}
		adm, err := q.GetAdmissionByID(ctx, admID)
		if errors.Is(err, pgx.ErrNoRows) || adm.MerchantID != merchantID {
			cashierBadRequest(c, http.StatusNotFound, "admission not found")
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		admissionID = adm.ID
		if _, err := lockAccountForUpdate(ctx, q, adm.ID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				cashierBadRequest(c, http.StatusConflict, "billing account not found")
				return
			}
			respondInternalError(c, err)
			return
		}
		balance, err := cashierCreditBalance(ctx, q, adm.ID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if balance >= 0 {
			cashierBadRequest(c, http.StatusConflict, "no patient credit")
			return
		}
		available, err := cashierCreditAvailable(ctx, q, merchantID, adm.ID, adm.PersonID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if amount > available {
			cashierBadRequest(c, http.StatusConflict, "amount exceeds credit")
			return
		}
	case "deposit":
		if err := q.LockDepositBalance(ctx, personID); err != nil {
			respondInternalError(c, err)
			return
		}
		available, err := cashierDepositAvailable(ctx, q, merchantID, personID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if amount > available {
			cashierBadRequest(c, http.StatusConflict, "insufficient deposit balance")
			return
		}
	default:
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	// metode wajib non-tunai.
	method, err := q.GetPaymentMethod(ctx, sqlcgen.GetPaymentMethodParams{
		ID: pgtypeMustUUID(req.MethodID), MerchantID: merchantID,
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !method.IsActive) {
		cashierBadRequest(c, http.StatusBadRequest, "payment method is not active")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if method.Kind == "cash" {
		cashierBadRequest(c, http.StatusBadRequest, "method must be non-cash")
		return
	}
	// rekening tujuan wajib.
	bankID, ok := parseUUID(req.BankID)
	if !ok || req.AccountNumber == "" || req.AccountName == "" {
		cashierBadRequest(c, http.StatusBadRequest, "bank account required")
		return
	}
	// alasan kategori refund_request aktif.
	reason, ok, err := refundReasonActive(c, q, merchantID, req.ReasonID, "refund_request", "reason is not active")
	if err != nil || !ok {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	_, dayStart, err := merchantTxDay(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	txTime, err := q.TransactionTime(ctx)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	note := pgtype.Text{}
	if req.Note != nil {
		note = pgtype.Text{String: *req.Note, Valid: true}
	}
	rr, err := q.InsertRefundRequest(ctx, sqlcgen.InsertRefundRequestParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		PersonID: personID, AdmissionID: admissionID, Source: req.Source,
		Amount: centsToNumeric(amount), MethodID: method.ID, BankID: bankID,
		AccountNumber: req.AccountNumber, AccountName: req.AccountName,
		ReasonID: reason.ID, Note: note, RequestedBy: AuthUserID(c),
		RequestedAt: txTime, RequestID: reqID,
		TxDay: pgtype.Date{Time: dayStart, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": refundRequestJSON(ctx, q, rr, refundPatient(ctx, q, rr), false), "meta": gin.H{}})
}

// ---- POST /cashier/refund-requests/:id/decide (Keuangan) ----

// DecideCashierRefundRequestHandler godoc
// @Summary Putuskan pengajuan pengembalian (dibayar / ditolak)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Refund request UUID"
// @Param request body refundDecideReq true "Decision"
// @Success 200 {object} apiResponse
// @Router /cashier/refund-requests/{id}/decide [post]
func DecideCashierRefundRequestHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermCashierRefundApprove, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		cashierBadRequest(c, http.StatusBadRequest, "invalid id")
		return
	}
	rr, err := q.GetRefundRequestByID(ctx, sqlcgen.GetRefundRequestByIDParams{ID: id, MerchantID: merchantID})
	if errors.Is(err, pgx.ErrNoRows) {
		cashierBadRequest(c, http.StatusNotFound, "refund request not found")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if rr.Status != "requested" {
		cashierBadRequest(c, http.StatusConflict, "refund request already decided")
		return
	}
	var req refundDecideReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "invalid decision")
		return
	}
	switch req.Decision {
	case "paid":
		if req.Reference == "" {
			cashierBadRequest(c, http.StatusBadRequest, "reference required")
			return
		}
	case "rejected":
		if _, ok, err := refundReasonActive(c, q, merchantID, req.ReasonID, "refund_reject", "reject reason required"); err != nil || !ok {
			if err != nil {
				respondInternalError(c, err)
			}
			return
		}
	default:
		cashierBadRequest(c, http.StatusBadRequest, "invalid decision")
		return
	}
	amount, err := numericToCents(rr.Amount)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	_, dayStart, err := merchantTxDay(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	txDay := pgtype.Date{Time: dayStart, Valid: true}
	txTime, err := q.TransactionTime(ctx)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	var paymentID pgtype.UUID
	if req.Decision == "paid" {
		// bukti pembayaran transfer — request_id server-side (keputusan
		// Keuangan bukan kirim klien; UNIQUE (merchant_id, request_id) tetap).
		serverReqID, err := newCashierUUID(ctx, q)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		var admissionID pgtype.UUID
		if rr.Source == "credit" {
			acct, err := lockAccountForUpdate(ctx, q, rr.AdmissionID)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					cashierBadRequest(c, http.StatusConflict, "billing account not found")
					return
				}
				respondInternalError(c, err)
				return
			}
			admissionID = rr.AdmissionID
			payment, err := q.InsertPayment(ctx, sqlcgen.InsertPaymentParams{
				CompanyID: rr.CompanyID, MerchantID: merchantID,
				AdmissionID: admissionID, PersonID: rr.PersonID,
				TouchesCash: false, DocKind: "transfer", TxDay: txDay,
				TotalReceived: centsToNumeric(amount), TotalTendered: centsToNumeric(amount),
				TotalChange: centsToNumeric(0), TotalAllocated: centsToNumeric(amount),
				DepositAdded: centsToNumeric(0), DepositApplied: centsToNumeric(0),
				DiscountAmount: centsToNumeric(0),
				Note:           pgtype.Text{String: req.Reference, Valid: true},
				RequestID:      serverReqID, RecordedBy: AuthUserID(c),
			})
			if err != nil {
				respondInternalError(c, err)
				return
			}
			paymentID = payment.ID
			if _, err := q.InsertPaymentAllocation(ctx, sqlcgen.InsertPaymentAllocationParams{
				CompanyID: rr.CompanyID, MerchantID: merchantID, PaymentID: payment.ID,
				AdmissionID: rr.AdmissionID, AccountID: acct.ID,
				Source: "refund", Amount: centsToNumeric(-amount),
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		} else {
			if err := q.LockDepositBalance(ctx, rr.PersonID); err != nil {
				respondInternalError(c, err)
				return
			}
			payment, err := q.InsertPayment(ctx, sqlcgen.InsertPaymentParams{
				CompanyID: rr.CompanyID, MerchantID: merchantID, PersonID: rr.PersonID,
				TouchesCash: false, DocKind: "transfer", TxDay: txDay,
				TotalReceived: centsToNumeric(amount), TotalTendered: centsToNumeric(amount),
				TotalChange: centsToNumeric(0), TotalAllocated: centsToNumeric(amount),
				DepositAdded: centsToNumeric(0), DepositApplied: centsToNumeric(0),
				DiscountAmount: centsToNumeric(0),
				Note:           pgtype.Text{String: req.Reference, Valid: true},
				RequestID:      serverReqID, RecordedBy: AuthUserID(c),
			})
			if err != nil {
				respondInternalError(c, err)
				return
			}
			paymentID = payment.ID
			if _, err := q.InsertDepositRefund(ctx, sqlcgen.InsertDepositRefundParams{
				CompanyID: rr.CompanyID, MerchantID: merchantID, PersonID: rr.PersonID,
				PaymentID: payment.ID, RefundRequestID: rr.ID,
				Kind: "withdraw_transfer", Amount: centsToNumeric(-amount), TxDay: txDay,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
	}
	decidedReason := pgtype.UUID{}
	if req.Decision == "rejected" {
		decidedReason = pgtypeMustUUID(req.ReasonID)
	}
	paidRef := pgtype.Text{}
	if req.Decision == "paid" {
		paidRef = pgtype.Text{String: req.Reference, Valid: true}
	}
	if _, err := q.DecideRefundRequest(ctx, sqlcgen.DecideRefundRequestParams{
		ID: id, Status: req.Decision, DecidedBy: AuthUserID(c), DecidedAt: txTime,
		Decision: req.Decision, DecisionReasonID: decidedReason,
		PaidReference: paidRef, PaymentID: paymentID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			cashierBadRequest(c, http.StatusConflict, "refund request already decided")
			return
		}
		respondInternalError(c, err)
		return
	}
	rr2, err := q.GetRefundRequestByID(ctx, sqlcgen.GetRefundRequestByIDParams{ID: id, MerchantID: merchantID})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": refundRequestJSON(ctx, q, rr2, refundPatient(ctx, q, rr2), false), "meta": gin.H{}})
}

// ---- kredit 3 jalur ----

// CreditToDepositHandler godoc
// @Summary Pindahkan lebih bayar (kredit) ke saldo uang muka (AC-10)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Admission UUID"
// @Param request body creditOpReq true "Amount"
// @Success 200 {object} apiResponse
// @Router /cashier/admissions/{id}/credit/to-deposit [post]
func CreditToDepositHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermCashierPaymentCreate, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	var req creditOpReq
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
		if !existing.AdmissionID.Valid {
			cashierBadRequest(c, http.StatusConflict, "admission not found")
			return
		}
		summary, err := cashierSummary(ctx, q, merchantID, AuthUserID(c), existing.AdmissionID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": summary, "meta": gin.H{}})
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	amount, err := parseCents(req.Amount)
	if err != nil || amount <= 0 {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	adm, ok, err := loadPaymentAdmission(c, q, merchantID)
	if err != nil || !ok {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	acct, err := lockAccountForUpdate(ctx, q, adm.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			cashierBadRequest(c, http.StatusConflict, "billing account not found")
			return
		}
		respondInternalError(c, err)
		return
	}
	balance, err := cashierCreditBalance(ctx, q, adm.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if balance >= 0 {
		cashierBadRequest(c, http.StatusConflict, "no patient credit")
		return
	}
	available, err := cashierCreditAvailable(ctx, q, merchantID, adm.ID, adm.PersonID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if amount > available {
		cashierBadRequest(c, http.StatusConflict, "amount exceeds credit")
		return
	}
	_, dayStart, err := merchantTxDay(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	payment, err := q.InsertPayment(ctx, sqlcgen.InsertPaymentParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		AdmissionID: adm.ID, PersonID: adm.PersonID,
		TouchesCash: false, DocKind: "transfer", TxDay: pgtype.Date{Time: dayStart, Valid: true},
		TotalReceived: centsToNumeric(amount), TotalTendered: centsToNumeric(amount),
		TotalChange: centsToNumeric(0), TotalAllocated: centsToNumeric(amount),
		DepositAdded: centsToNumeric(amount), DepositApplied: centsToNumeric(0),
		DiscountAmount: centsToNumeric(0),
		RequestID:      reqID, RecordedBy: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if _, err := q.InsertPaymentAllocation(ctx, sqlcgen.InsertPaymentAllocationParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, PaymentID: payment.ID,
		AdmissionID: adm.ID, AccountID: acct.ID,
		Source: "refund", Amount: centsToNumeric(-amount),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	if _, err := q.InsertDeposit(ctx, sqlcgen.InsertDepositParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, PersonID: adm.PersonID,
		AdmissionID: adm.ID, PaymentID: payment.ID,
		Kind: "credit_transfer", Amount: centsToNumeric(amount),
		TxDay: pgtype.Date{Time: dayStart, Valid: true},
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	summary, err := cashierSummary(ctx, q, merchantID, AuthUserID(c), adm.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": summary, "meta": gin.H{}})
}

// CreditCashRefundHandler godoc
// @Summary Kembalikan lebih bayar secara tunai — Bukti Pengeluaran BK- (AC-11)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Admission UUID"
// @Param request body creditOpReq true "Amount + reason"
// @Success 201 {object} apiResponse
// @Router /cashier/admissions/{id}/credit/cash-refund [post]
func CreditCashRefundHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermCashierPaymentCreate, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	var req creditOpReq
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
	amount, err := parseCents(req.Amount)
	if err != nil || amount <= 0 {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
		return
	}
	adm, ok, err := loadPaymentAdmission(c, q, merchantID)
	if err != nil || !ok {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	sess, sessOK, err := loadOpenSession(c, q, merchantID, AuthUserID(c))
	if err != nil || !sessOK {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	acct, err := lockAccountForUpdate(ctx, q, adm.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			cashierBadRequest(c, http.StatusConflict, "billing account not found")
			return
		}
		respondInternalError(c, err)
		return
	}
	balance, err := cashierCreditBalance(ctx, q, adm.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if balance >= 0 {
		cashierBadRequest(c, http.StatusConflict, "no patient credit")
		return
	}
	available, err := cashierCreditAvailable(ctx, q, merchantID, adm.ID, adm.PersonID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if amount > available {
		cashierBadRequest(c, http.StatusConflict, "amount exceeds credit")
		return
	}
	reason, ok, err := refundReasonActive(c, q, merchantID, req.ReasonID, "refund_request", "reason is not active")
	if err != nil || !ok {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	_, dayStart, err := merchantTxDay(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := lockDailySequence(ctx, q, merchantID, "bk:"+merchantID.String(), dayStart); err != nil {
		respondInternalError(c, err)
		return
	}
	seqRow, err := q.CountPaymentsByDocKindDay(ctx, sqlcgen.CountPaymentsByDocKindDayParams{
		MerchantID: merchantID, DocKind: "cash_out",
		TxDay: pgtype.Date{Time: dayStart, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	docNo := cashierDocNoBK(dayStart, seqRow+1)
	cashMethod, found, err := cashierCashMethod(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !found {
		cashierBadRequest(c, http.StatusConflict, "no cash payment method")
		return
	}
	note := pgtype.Text{}
	if req.Note != nil {
		note = pgtype.Text{String: *req.Note, Valid: true}
	}
	payment, err := q.InsertPayment(ctx, sqlcgen.InsertPaymentParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		AdmissionID: adm.ID, PersonID: adm.PersonID, SessionID: sess.ID,
		TouchesCash: true, DocKind: "cash_out",
		DocNo:         pgtype.Text{String: docNo, Valid: true},
		TxDay:         pgtype.Date{Time: dayStart, Valid: true},
		TotalReceived: centsToNumeric(amount), TotalTendered: centsToNumeric(amount),
		TotalChange: centsToNumeric(0), TotalAllocated: centsToNumeric(amount),
		DepositAdded: centsToNumeric(0), DepositApplied: centsToNumeric(0),
		DiscountAmount: centsToNumeric(0), Note: note,
		RequestID: reqID, RecordedBy: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if _, err := q.InsertPaymentLine(ctx, sqlcgen.InsertPaymentLineParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, PaymentID: payment.ID,
		SessionID: sess.ID, MethodID: cashMethod.ID, Direction: "out",
		Amount: centsToNumeric(-amount), Tendered: centsToNumeric(0),
		ChangeAmount: centsToNumeric(0),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	if _, err := q.InsertPaymentAllocation(ctx, sqlcgen.InsertPaymentAllocationParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, PaymentID: payment.ID,
		AdmissionID: adm.ID, AccountID: acct.ID,
		Source: "refund", Amount: centsToNumeric(-amount), ReasonID: reason.ID,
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

// DepositCashRefundHandler godoc
// @Summary Kembalikan saldo uang muka tunai — Bukti Pengeluaran BK- (AC-30)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body depositCashRefundReq true "Person + amount + reason"
// @Success 201 {object} apiResponse
// @Router /cashier/deposits/cash-refund [post]
func DepositCashRefundHandler(c *gin.Context) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermCashierPaymentCreate, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	var req depositCashRefundReq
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
	amount, err := parseCents(req.Amount)
	if err != nil || amount <= 0 {
		cashierBadRequest(c, http.StatusBadRequest, "invalid_request")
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
	if err := q.LockDepositBalance(ctx, personID); err != nil {
		respondInternalError(c, err)
		return
	}
	sess, sessOK, err := loadOpenSession(c, q, merchantID, AuthUserID(c))
	if err != nil || !sessOK {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	available, err := cashierDepositAvailable(ctx, q, merchantID, personID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if amount > available {
		cashierBadRequest(c, http.StatusConflict, "insufficient deposit balance")
		return
	}
	reason, ok, err := refundReasonActive(c, q, merchantID, req.ReasonID, "refund_request", "reason is not active")
	if err != nil || !ok {
		if err != nil {
			respondInternalError(c, err)
		}
		return
	}
	_, dayStart, err := merchantTxDay(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := lockDailySequence(ctx, q, merchantID, "bk:"+merchantID.String(), dayStart); err != nil {
		respondInternalError(c, err)
		return
	}
	seqRow, err := q.CountPaymentsByDocKindDay(ctx, sqlcgen.CountPaymentsByDocKindDayParams{
		MerchantID: merchantID, DocKind: "cash_out",
		TxDay: pgtype.Date{Time: dayStart, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	docNo := cashierDocNoBK(dayStart, seqRow+1)
	cashMethod, found, err := cashierCashMethod(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !found {
		cashierBadRequest(c, http.StatusConflict, "no cash payment method")
		return
	}
	// note kwitansi = "<nama alasan> — <note body>" (Keperluan Bukti
	// Pengeluaran; transaksi tanpa kunjungan → tanpa alokasi).
	noteStr := reason.Name
	if req.Note != nil && *req.Note != "" {
		noteStr = reason.Name + " — " + *req.Note
	}
	payment, err := q.InsertPayment(ctx, sqlcgen.InsertPaymentParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		PersonID: personID, SessionID: sess.ID,
		TouchesCash: true, DocKind: "cash_out",
		DocNo:         pgtype.Text{String: docNo, Valid: true},
		TxDay:         pgtype.Date{Time: dayStart, Valid: true},
		TotalReceived: centsToNumeric(amount), TotalTendered: centsToNumeric(amount),
		TotalChange: centsToNumeric(0), TotalAllocated: centsToNumeric(amount),
		DepositAdded: centsToNumeric(0), DepositApplied: centsToNumeric(0),
		DiscountAmount: centsToNumeric(0),
		Note:           pgtype.Text{String: noteStr, Valid: true},
		RequestID:      reqID, RecordedBy: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if _, err := q.InsertPaymentLine(ctx, sqlcgen.InsertPaymentLineParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, PaymentID: payment.ID,
		SessionID: sess.ID, MethodID: cashMethod.ID, Direction: "out",
		Amount: centsToNumeric(-amount), Tendered: centsToNumeric(0),
		ChangeAmount: centsToNumeric(0),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	if _, err := q.InsertDeposit(ctx, sqlcgen.InsertDepositParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, PersonID: personID,
		PaymentID: payment.ID, Kind: "withdraw_cash",
		Amount: centsToNumeric(-amount),
		TxDay:  pgtype.Date{Time: dayStart, Valid: true},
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
