// internal/server/cashier_session.go
// Kasir Rajal v1 (spec 2026-12-23-kasir-rajal-v1 §T.4e/§T.5): siklus sesi kas
// (buka/tutup), setoran, kas masuk, koreksi pergerakan ber-alasan, X-report.
// Semua handler dalam tx request (RunRequestTx); respons >= 400 otomatis
// rollback. Z-report = respons close (X-report hanya shift berjalan).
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

// RegisterCashierSessionRoutes — siklus shift + setoran + kas masuk + koreksi
// pergerakan + X-report (plan-05; preseden register: billing_account.go).
func RegisterCashierSessionRoutes(rg *gin.RouterGroup) {
	rg.POST("/cashier/sessions", CreateCashierSessionHandler)
	rg.GET("/cashier/sessions/me", GetMyOpenSessionHandler)
	rg.GET("/cashier/sessions/mine", ListMySessionsHandler)
	rg.GET("/cashier/sessions", ListActiveSessionsHandler)
	rg.GET("/cashier/sessions/:id", GetCashSessionDetailHandler)
	rg.POST("/cashier/sessions/:id/setoran", CreateSetoranHandler)
	rg.POST("/cashier/sessions/:id/cash-in", CreateCashInHandler)
	rg.GET("/cashier/sessions/:id/movements", ListCashMovementsHandler)
	rg.POST("/cashier/sessions/:id/movements/:mid/void", VoidCashMovementHandler)
	rg.GET("/cashier/sessions/:id/x-report", GetXReportHandler)
	rg.POST("/cashier/sessions/:id/close", CloseCashSessionHandler)
	rg.POST("/cashier/sessions/:id/verify", VerifyCashSessionHandler)
	rg.POST("/cashier/sessions/:id/force-close", ForceCloseCashSessionHandler)
}

// ---- request bodies (§T.4e literal) ----

type openSessionReq struct {
	OpeningFloat string `json:"opening_float"`
}

type setoranReq struct {
	Amount      string  `json:"amount"`
	Destination string  `json:"destination"`
	BankID      string  `json:"bank_id"`
	Reference   *string `json:"reference"`
	Note        *string `json:"note"`
	ApprovedBy  string  `json:"approved_by"`
	RequestID   string  `json:"request_id"`
}

type cashInReq struct {
	Amount     string  `json:"amount"`
	Reference  *string `json:"reference"`
	Note       *string `json:"note"`
	ApprovedBy string  `json:"approved_by"`
	RequestID  string  `json:"request_id"`
}

type voidMovementReq struct {
	ReasonID  string  `json:"reason_id"`
	Note      *string `json:"note"`
	RequestID string  `json:"request_id"`
}

type closeSessionReq struct {
	CountedCash      string `json:"counted_cash"`
	VarianceReasonID string `json:"variance_reason_id"`
}

// ---- shared helpers ----

// sessManageGate requires cashier.session.manage at the header merchant.
func sessManageGate(c *gin.Context) (pgtype.UUID, bool) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return pgtype.UUID{}, false
	}
	if !RequirePermissionForMerchant(c, PermCashierSessionManage, merchantID) {
		return pgtype.UUID{}, false
	}
	return merchantID, true
}

// sessReadGate allows manage OR verify at the header merchant.
func sessReadGate(c *gin.Context) (pgtype.UUID, bool) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return pgtype.UUID{}, false
	}
	if !RequireAnyPermissionForMerchant(c, merchantID, PermCashierSessionManage, PermCashierSessionVerify) {
		return pgtype.UUID{}, false
	}
	return merchantID, true
}

// loadCashSession resolves a path session id with the merchant-scoped 404
// (applied on EVERY :id endpoint); forUpdate takes the row lock.
func loadCashSession(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, forUpdate bool) (sqlcgen.CashierCashSession, bool) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		cashierBadRequest(c, http.StatusNotFound, "cash session not found")
		return sqlcgen.CashierCashSession{}, false
	}
	var (
		sess sqlcgen.CashierCashSession
		err  error
	)
	if forUpdate {
		sess, err = q.GetCashSessionForUpdate(c.Request.Context(), sqlcgen.GetCashSessionForUpdateParams{
			ID: id, MerchantID: merchantID,
		})
	} else {
		sess, err = q.GetCashSessionByID(c.Request.Context(), sqlcgen.GetCashSessionByIDParams{
			ID: id, MerchantID: merchantID,
		})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		cashierBadRequest(c, http.StatusNotFound, "cash session not found")
		return sqlcgen.CashierCashSession{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.CashierCashSession{}, false
	}
	return sess, true
}

// shiftCashTotals reads the three NET sums feeding shiftExpectedCash.
func shiftCashTotals(ctx context.Context, q *sqlcgen.Queries, merchantID, sessionID pgtype.UUID) (cashLine, cashIn, setoran int64, err error) {
	row, err := q.SumCashLineNetBySession(ctx, sqlcgen.SumCashLineNetBySessionParams{
		MerchantID: merchantID, SessionID: sessionID,
	})
	if err != nil {
		return 0, 0, 0, err
	}
	if cashLine, err = numericToCents(row); err != nil {
		return 0, 0, 0, err
	}
	inRow, err := q.SumCashInNetBySession(ctx, sessionID)
	if err != nil {
		return 0, 0, 0, err
	}
	if cashIn, err = numericToCents(inRow); err != nil {
		return 0, 0, 0, err
	}
	stRow, err := q.SumSetoranNetBySession(ctx, sessionID)
	if err != nil {
		return 0, 0, 0, err
	}
	if setoran, err = numericToCents(stRow); err != nil {
		return 0, 0, 0, err
	}
	return cashLine, cashIn, setoran, nil
}

// xReportData is one computed cash report (X-report dan summary respons).
type xReportData struct {
	Opening  int64
	CashIn   int64
	CashOut  int64
	Setoran  int64
	Expected int64
	ByMethod []gin.H
	Payments int64
	Voids    int64
	Refunds  int64
}

// computeXReport builds the §T.4e report numbers for one session. cash_out =
// Σ |amount| baris payment_line kas NEGATIF (uang keluar laci — pembayaran
// out / cermin keluar); refill_total = cash_in NET (baris cermin menegasikan
// otomatis).
func computeXReport(ctx context.Context, q *sqlcgen.Queries, merchantID, sessionID pgtype.UUID, openingCents int64) (xReportData, error) {
	out := xReportData{Opening: openingCents}
	cashLine, cashIn, setoran, err := shiftCashTotals(ctx, q, merchantID, sessionID)
	if err != nil {
		return out, err
	}
	out.CashIn = cashIn
	out.Setoran = setoran
	out.Expected = shiftExpectedCash(openingCents, cashLine, cashIn, setoran)
	rows, err := q.CashXReportByMethod(ctx, sqlcgen.CashXReportByMethodParams{
		MerchantID: merchantID, SessionID: sessionID,
	})
	if err != nil {
		return out, err
	}
	out.ByMethod = make([]gin.H, 0, len(rows))
	var outSum int64
	for _, r := range rows {
		inC, err := numericToCents(r.CashIn)
		if err != nil {
			return out, err
		}
		outC, err := numericToCents(r.CashOut)
		if err != nil {
			return out, err
		}
		outSum += outC
		out.ByMethod = append(out.ByMethod, gin.H{
			"method": r.Method, "kind": r.Kind,
			"cash_in": formatCents(inC), "cash_out": formatCents(outC),
			"count": r.Cnt,
		})
	}
	out.CashOut = outSum
	pays, err := q.CountPaymentsBySession(ctx, sqlcgen.CountPaymentsBySessionParams{
		MerchantID: merchantID, SessionID: sessionID,
	})
	if err != nil {
		return out, err
	}
	out.Payments = pays
	voids, err := q.CountVoidsBySession(ctx, sqlcgen.CountVoidsBySessionParams{
		MerchantID: merchantID, SessionID: sessionID,
	})
	if err != nil {
		return out, err
	}
	out.Voids = voids
	refunds, err := q.CountRefundsBySession(ctx, sqlcgen.CountRefundsBySessionParams{
		MerchantID: merchantID, SessionID: sessionID,
	})
	if err != nil {
		return out, err
	}
	out.Refunds = refunds
	return out, nil
}

// xReportJSON renders xReportData as the §T.4e summary object.
func xReportJSON(d xReportData) gin.H {
	return gin.H{
		"opening_float": formatCents(d.Opening),
		"cash_in":       formatCents(d.CashIn),
		"cash_out":      formatCents(d.CashOut),
		"refill_total":  formatCents(d.CashIn),
		"setoran_total": formatCents(d.Setoran),
		"expected_cash": formatCents(d.Expected),
		"by_method":     d.ByMethod,
		"counts": gin.H{
			"payments": d.Payments, "voids": d.Voids, "refunds": d.Refunds,
		},
	}
}

// sessTS renders a timestamptz as RFC3339 in the merchant zone.
func sessTS(t pgtype.Timestamptz, loc *time.Location) any {
	if !t.Valid {
		return nil
	}
	return t.Time.In(loc).Format(time.RFC3339)
}

// userName resolves a display name ("" on lookup failure — name is cosmetic).
func userName(ctx context.Context, q *sqlcgen.Queries, id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	name, err := q.GetUserDisplayName(ctx, id)
	if err != nil {
		return ""
	}
	return name
}

// sessionJSON renders one CashSession (§T.4e snake_case). summary = ringkasan
// kas seperti X-report TANPA mencatat event; null saat blind/pending
// verification. expected_cash/variance null saat disembunyikan (blind).
func sessionJSON(ctx context.Context, q *sqlcgen.Queries, loc *time.Location, sess sqlcgen.CashierCashSession) (gin.H, error) {
	opening, err := numericToCents(sess.OpeningFloat)
	if err != nil {
		return nil, err
	}
	var expectedAny, varianceAny any
	if sess.Blind {
		// disembunyikan: tetap null.
	} else if sess.Status == "open" {
		cl, ci, st, err := shiftCashTotals(ctx, q, sess.MerchantID, sess.ID)
		if err != nil {
			return nil, err
		}
		expectedAny = formatCents(shiftExpectedCash(opening, cl, ci, st))
	} else {
		if sess.ExpectedCash.Valid {
			c, err := numericToCents(sess.ExpectedCash)
			if err != nil {
				return nil, err
			}
			expectedAny = formatCents(c)
		}
		if sess.Variance.Valid {
			c, err := numericToCents(sess.Variance)
			if err != nil {
				return nil, err
			}
			varianceAny = formatCents(c)
		}
	}
	var summaryAny any
	if sess.Status != "pending_verification" {
		rep, err := computeXReport(ctx, q, sess.MerchantID, sess.ID, opening)
		if err != nil {
			return nil, err
		}
		summaryAny = xReportJSON(rep)
	}
	var verifiedBy any
	if sess.VerifiedBy.Valid {
		verifiedBy = gin.H{"id": sess.VerifiedBy.String(), "name": userName(ctx, q, sess.VerifiedBy)}
	}
	var closeSubmitted, verifiedAt, closedAt any
	if sess.CloseSubmittedAt.Valid {
		closeSubmitted = sessTS(sess.CloseSubmittedAt, loc)
	}
	if sess.VerifiedAt.Valid {
		verifiedAt = sessTS(sess.VerifiedAt, loc)
	}
	if sess.ClosedAt.Valid {
		closedAt = sessTS(sess.ClosedAt, loc)
	}
	var countedAny any
	if sess.CountedCash.Valid {
		c, err := numericToCents(sess.CountedCash)
		if err != nil {
			return nil, err
		}
		countedAny = formatCents(c)
	}
	return gin.H{
		"id":                 sess.ID.String(),
		"user":               gin.H{"id": sess.UserID.String(), "name": userName(ctx, q, sess.UserID)},
		"status":             sess.Status,
		"opening_float":      formatCents(opening),
		"opened_at":          sessTS(sess.OpenedAt, loc),
		"blind":              sess.Blind,
		"close_submitted_at": closeSubmitted,
		"counted_cash":       countedAny,
		"expected_cash":      expectedAny,
		"variance":           varianceAny,
		"variance_reason_id": uuidJSON(sess.VarianceReasonID),
		"verified_by":        verifiedBy,
		"verified_at":        verifiedAt,
		"force_closed":       sess.ForceClosed,
		"closed_at":          closedAt,
		"summary":            summaryAny,
	}, nil
}

// mirrorIndex maps movement id → its mirror row (reversal_of points at it).
func mirrorIndex(rows []sqlcgen.CashierCashMovement) map[string]sqlcgen.CashierCashMovement {
	out := map[string]sqlcgen.CashierCashMovement{}
	for _, m := range rows {
		if m.ReversalOf.Valid {
			out[m.ReversalOf.String()] = m
		}
	}
	return out
}

// movementJSON renders one cash_movement (§T.4e). voided = ada baris cermin
// yang menunjuk baris ini; void_reason/voided_by dari cerminnya.
func movementJSON(ctx context.Context, q *sqlcgen.Queries, m sqlcgen.CashierCashMovement, mirrors map[string]sqlcgen.CashierCashMovement) (gin.H, error) {
	cents, err := numericToCents(m.Amount)
	if err != nil {
		return nil, err
	}
	var bank any
	if m.BankID.Valid {
		b, err := q.GetBank(ctx, sqlcgen.GetBankParams{ID: m.BankID, MerchantID: m.MerchantID})
		if err == nil {
			bank = gin.H{"id": b.ID.String(), "name": b.Name}
		}
	}
	mirror, voided := mirrors[m.ID.String()]
	var voidReason, voidedBy any
	if voided {
		if mirror.ReasonID.Valid {
			if r, err := q.GetReason(ctx, sqlcgen.GetReasonParams{ID: mirror.ReasonID, MerchantID: m.MerchantID}); err == nil {
				voidReason = gin.H{"id": r.ID.String(), "name": r.Name}
			}
		}
		voidedBy = gin.H{"id": mirror.RecordedBy.String(), "name": userName(ctx, q, mirror.RecordedBy)}
	}
	return gin.H{
		"id":          m.ID.String(),
		"kind":        m.Kind,
		"amount":      formatCents(cents),
		"destination": m.Destination,
		"bank":        bank,
		"reference":   textJSON(m.Reference),
		"note":        textJSON(m.Note),
		"approved_by": gin.H{"id": m.ApprovedBy.String(), "name": userName(ctx, q, m.ApprovedBy)},
		"recorded_at": tsJSON(m.RecordedAt),
		"voided":      voided,
		"void_reason": voidReason,
		"voided_by":   voidedBy,
	}, nil
}

// eventsJSON renders session events (§T.4e detail) ordered occurred_at ASC.
func eventsJSON(ctx context.Context, q *sqlcgen.Queries, loc *time.Location, merchantID, sessionID pgtype.UUID) ([]gin.H, error) {
	rows, err := q.ListSessionEvents(ctx, sqlcgen.ListSessionEventsParams{
		SessionID: sessionID, MerchantID: merchantID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]gin.H, 0, len(rows))
	for _, e := range rows {
		var amount any
		if e.Amount.Valid {
			c, err := numericToCents(e.Amount)
			if err != nil {
				return nil, err
			}
			amount = formatCents(c)
		}
		var reason any
		if e.ReasonID.Valid {
			if r, err := q.GetReason(ctx, sqlcgen.GetReasonParams{ID: e.ReasonID, MerchantID: merchantID}); err == nil {
				reason = gin.H{"id": r.ID.String(), "name": r.Name}
			}
		}
		out = append(out, gin.H{
			"id":          e.ID.String(),
			"kind":        e.Kind,
			"amount":      amount,
			"actor":       gin.H{"id": e.ActorID.String(), "name": userName(ctx, q, e.ActorID)},
			"reason":      reason,
			"note":        textJSON(e.Note),
			"occurred_at": sessTS(e.OccurredAt, loc),
		})
	}
	return out, nil
}

// movementsJSON renders all movements of a session ordered recorded_at ASC.
func movementsJSON(ctx context.Context, q *sqlcgen.Queries, merchantID, sessionID pgtype.UUID) ([]gin.H, error) {
	rows, err := q.ListMovementsBySession(ctx, sqlcgen.ListMovementsBySessionParams{
		SessionID: sessionID, MerchantID: merchantID,
	})
	if err != nil {
		return nil, err
	}
	mirrors := mirrorIndex(rows)
	out := make([]gin.H, 0, len(rows))
	for _, m := range rows {
		j, err := movementJSON(ctx, q, m, mirrors)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, nil
}

// insertSessionEvent writes one session event row.
func insertSessionEvent(ctx context.Context, q *sqlcgen.Queries, sess sqlcgen.CashierCashSession, kind string, amountCents int64, hasAmount bool, actorID, reasonID pgtype.UUID, note string, ts pgtype.Timestamptz, day pgtype.Date) error {
	var amt pgtype.Numeric
	if hasAmount {
		amt = centsToNumeric(amountCents)
	}
	_, err := q.InsertSessionEvent(ctx, sqlcgen.InsertSessionEventParams{
		CompanyID: sess.CompanyID, MerchantID: sess.MerchantID, SessionID: sess.ID,
		Kind: kind, Amount: amt, ActorID: actorID, ReasonID: reasonID,
		Note: optText(note), OccurredAt: ts, TxDay: day,
	})
	return err
}

// transactionTime reads now() of the current request transaction.
func transactionTime(ctx context.Context, q *sqlcgen.Queries) (pgtype.Timestamptz, error) {
	return q.TransactionTime(ctx)
}

// ---- handlers ----

// CreateCashierSessionHandler godoc
// @Summary Buka sesi kas (shift) — satu sesi open per kasir per merchant
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body openSessionReq true "Opening float"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/sessions [post]
func CreateCashierSessionHandler(c *gin.Context) {
	merchantID, ok := sessManageGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	// 409 sebelum validasi nominal (urutan kontrak). Konflik = peminta punya
	// sesi status <> 'closed' di merchant ini — bukan hanya 'open': sesi
	// pending_verification milik sendiri tidak terlihat GetOpenSessionByUser
	// (/me) namun tetap memblokir uq_cash_session_active (INSERT → 500
	// generik sebelum fix). Lintas kasir tetap boleh (desain multi-kasir).
	actives, err := q.ListActiveSessions(ctx, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, s := range actives {
		if s.UserID == AuthUserID(c) {
			cashierBadRequest(c, http.StatusConflict, "open cash session exists")
			return
		}
	}
	var req openSessionReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "opening float must be >= 0")
		return
	}
	opening, err := parseCents(req.OpeningFloat)
	if err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "opening float must be >= 0")
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ts, err := transactionTime(ctx, q)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	day := localDayStart(ts.Time, loc)
	sess, err := q.InsertCashSession(ctx, sqlcgen.InsertCashSessionParams{
		CompanyID:    AuthCompanyID(c),
		MerchantID:   merchantID,
		UserID:       AuthUserID(c),
		OpeningFloat: centsToNumeric(opening),
		OpenedAt:     ts,
		OpenedDay:    pgtype.Date{Time: day, Valid: true},
		CreatedBy:    AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := insertSessionEvent(ctx, q, sess, "opened", 0, false, AuthUserID(c), pgtype.UUID{}, "", ts, pgtype.Date{Time: day, Valid: true}); err != nil {
		respondInternalError(c, err)
		return
	}
	data, err := sessionJSON(ctx, q, loc, sess)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": data, "meta": gin.H{}})
}

// GetMyOpenSessionHandler godoc
// @Summary Sesi berjalan milik peminta — open atau pending verifikasi (data null bila tidak ada)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Router /cashier/sessions/me [get]
func GetMyOpenSessionHandler(c *gin.Context) {
	merchantID, ok := sessReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	// Sesi pending_verification milik sendiri ikut dikembalikan (known issue
	// 27 Des 2026): tanpa itu ShiftTab menampilkan form buka → 409 menggantung.
	// Guard pembayaran tetap GetOpenSessionByUser (open murni).
	sess, err := q.GetActiveSessionByUser(ctx, sqlcgen.GetActiveSessionByUserParams{
		MerchantID: merchantID, UserID: AuthUserID(c),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusOK, gin.H{"data": nil, "meta": gin.H{}})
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
	data, err := sessionJSON(ctx, q, loc, sess)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// ListMySessionsHandler godoc
// @Summary Riwayat sesi milik peminta (open + pending + 10 closed terakhir)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Router /cashier/sessions/mine [get]
func ListMySessionsHandler(c *gin.Context) {
	merchantID, ok := sessReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	rows, err := q.ListSessionsByUser(ctx, sqlcgen.ListSessionsByUserParams{
		MerchantID: merchantID, UserID: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	closed := 0
	for _, sess := range rows {
		// query urut opened_at DESC; semua open/pending + maks 10 closed
		// terakhir (potong di handler, nama query tetap).
		if sess.Status == "closed" {
			if closed >= 10 {
				continue
			}
			closed++
		}
		j, err := sessionJSON(ctx, q, loc, sess)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		out = append(out, j)
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{}})
}

// ListActiveSessionsHandler godoc
// @Summary Daftar sesi berjalan merchant (status=active)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /cashier/sessions [get]
func ListActiveSessionsHandler(c *gin.Context) {
	merchantID, ok := sessReadGate(c)
	if !ok {
		return
	}
	if c.Query("status") != "active" {
		cashierBadRequest(c, http.StatusBadRequest, "invalid status")
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	rows, err := q.ListActiveSessions(ctx, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, sess := range rows {
		j, err := sessionJSON(ctx, q, loc, sess)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		out = append(out, j)
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{}})
}

// GetCashSessionDetailHandler godoc
// @Summary Detail satu sesi + events + movements
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /cashier/sessions/{id} [get]
func GetCashSessionDetailHandler(c *gin.Context) {
	merchantID, ok := sessReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	sess, ok := loadCashSession(c, q, merchantID, false)
	if !ok {
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data, err := sessionJSON(ctx, q, loc, sess)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if data["events"], err = eventsJSON(ctx, q, loc, merchantID, sess.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	if data["movements"], err = movementsJSON(ctx, q, merchantID, sess.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// movementWriteGate validates the shared movement body guards (urutan kontrak
// c): amount > 0, destination/bank, approver ada dan verifier. Menulis respons
// kontrak dan ok=false bila gagal.
func movementWriteGate(c *gin.Context, q *sqlcgen.Queries, amountCents int64, amountOK bool, destination, bankID, approvedBy string) (dest string, approver pgtype.UUID, ok bool) {
	if !amountOK || amountCents <= 0 {
		cashierBadRequest(c, http.StatusBadRequest, "amount must be greater than zero")
		return "", pgtype.UUID{}, false
	}
	if destination == "bank" && bankID == "" {
		cashierBadRequest(c, http.StatusBadRequest, "bank is required")
		return "", pgtype.UUID{}, false
	}
	if destination != "vault" && destination != "bank" {
		cashierBadRequest(c, http.StatusBadRequest, "invalid destination")
		return "", pgtype.UUID{}, false
	}
	if approvedBy == "" {
		cashierBadRequest(c, http.StatusBadRequest, "approver is required")
		return "", pgtype.UUID{}, false
	}
	approver, okID := parseUUID(approvedBy)
	if !okID {
		cashierBadRequest(c, http.StatusBadRequest, "approver is required")
		return "", pgtype.UUID{}, false
	}
	isVerifier, err := q.ApproverIsVerifier(c.Request.Context(), approver)
	if err != nil {
		respondInternalError(c, err)
		return "", pgtype.UUID{}, false
	}
	if !isVerifier {
		cashierBadRequest(c, http.StatusBadRequest, "approver is not a verifier")
		return "", pgtype.UUID{}, false
	}
	return destination, approver, true
}

// expectedCashNow computes the current expected cash of a locked session.
func expectedCashNow(ctx context.Context, q *sqlcgen.Queries, sess sqlcgen.CashierCashSession) (int64, error) {
	opening, err := numericToCents(sess.OpeningFloat)
	if err != nil {
		return 0, err
	}
	cl, ci, st, err := shiftCashTotals(ctx, q, sess.MerchantID, sess.ID)
	if err != nil {
		return 0, err
	}
	return shiftExpectedCash(opening, cl, ci, st), nil
}

// insertCashMovement writes one movement row plus its session event.
func insertCashMovement(ctx context.Context, q *sqlcgen.Queries, sess sqlcgen.CashierCashSession, kind string, amountCents int64, destination string, bankID, reasonID, reversalOf pgtype.UUID, reference, note string, approvedBy, requestID, actorID pgtype.UUID, ts pgtype.Timestamptz, day pgtype.Date) (sqlcgen.CashierCashMovement, error) {
	m, err := q.InsertCashMovement(ctx, sqlcgen.InsertCashMovementParams{
		CompanyID: sess.CompanyID, MerchantID: sess.MerchantID, SessionID: sess.ID,
		Kind: kind, Amount: centsToNumeric(amountCents), Destination: destination,
		BankID: bankID, Reference: optText(reference), Note: optText(note),
		ApprovedBy: approvedBy, ReasonID: reasonID, ReversalOf: reversalOf,
		RequestID: requestID, RecordedBy: actorID, RecordedAt: ts,
		TxDay: day,
	})
	if err != nil {
		return m, err
	}
	return m, insertSessionEvent(ctx, q, sess, kind, amountCents, true, actorID, reasonID, note, ts, day)
}

// movementResponse renders one movement as {"data":{"movement":…}}.
func movementResponse(c *gin.Context, q *sqlcgen.Queries, status int, m sqlcgen.CashierCashMovement) {
	j, err := movementJSON(c.Request.Context(), q, m, mirrorIndex(nil))
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(status, gin.H{"data": gin.H{"movement": j}, "meta": gin.H{}})
}

// CreateSetoranHandler godoc
// @Summary Setoran laci → brankas/bank (idempoten request_id)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Param request body setoranReq true "Setoran"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/sessions/{id}/setoran [post]
func CreateSetoranHandler(c *gin.Context) {
	merchantID, ok := sessManageGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	var req setoranReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	// (a) idempotensi.
	reqID, okID := parseUUID(req.RequestID)
	if !okID {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	if existing, err := q.GetCashMovementForReplay(ctx, sqlcgen.GetCashMovementForReplayParams{
		MerchantID: merchantID, RequestID: reqID,
	}); err == nil {
		movementResponse(c, q, http.StatusOK, existing)
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	// (b) kunci sesi.
	sess, ok := loadCashSession(c, q, merchantID, true)
	if !ok {
		return
	}
	if sess.Status != "open" {
		cashierBadRequest(c, http.StatusConflict, "session not open")
		return
	}
	if sess.UserID != AuthUserID(c) {
		cashierBadRequest(c, http.StatusConflict, "session not owned")
		return
	}
	// (c) nominal/destination/approver.
	amount, err := parseCents(req.Amount)
	if err != nil {
		amount = 0
	}
	dest, approver, ok := movementWriteGate(c, q, amount, err == nil, req.Destination, req.BankID, req.ApprovedBy)
	if !ok {
		return
	}
	if req.BankID != "" && dest == "bank" {
		if bankID, okB := parseUUID(req.BankID); !okB {
			cashierBadRequest(c, http.StatusBadRequest, "bank is required")
			return
		} else if _, err := q.GetBank(ctx, sqlcgen.GetBankParams{ID: bankID, MerchantID: merchantID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				cashierBadRequest(c, http.StatusBadRequest, "bank is required")
				return
			}
			respondInternalError(c, err)
			return
		}
	}
	// (d) guard expected cash saat ini.
	expected, err := expectedCashNow(ctx, q, sess)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if amount > expected {
		cashierBadRequest(c, http.StatusConflict, "setoran exceeds expected cash")
		return
	}
	// (e) insert + event.
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ts, err := transactionTime(ctx, q)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	day := pgtype.Date{Time: localDayStart(ts.Time, loc), Valid: true}
	ref := ""
	if req.Reference != nil {
		ref = *req.Reference
	}
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	m, err := insertCashMovement(ctx, q, sess, "setoran", amount, dest, pgtype.UUID{}, pgtype.UUID{}, pgtype.UUID{}, ref, note, approver, reqID, AuthUserID(c), ts, day)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	movementResponse(c, q, http.StatusCreated, m)
}

// CreateCashInHandler godoc
// @Summary Kas masuk brankas → laci (idempoten request_id)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Param request body cashInReq true "Kas masuk"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/sessions/{id}/cash-in [post]
func CreateCashInHandler(c *gin.Context) {
	merchantID, ok := sessManageGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	var req cashInReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	reqID, okID := parseUUID(req.RequestID)
	if !okID {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	if existing, err := q.GetCashMovementForReplay(ctx, sqlcgen.GetCashMovementForReplayParams{
		MerchantID: merchantID, RequestID: reqID,
	}); err == nil {
		movementResponse(c, q, http.StatusOK, existing)
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	sess, ok := loadCashSession(c, q, merchantID, true)
	if !ok {
		return
	}
	if sess.Status != "open" {
		cashierBadRequest(c, http.StatusConflict, "session not open")
		return
	}
	if sess.UserID != AuthUserID(c) {
		cashierBadRequest(c, http.StatusConflict, "session not owned")
		return
	}
	amount, err := parseCents(req.Amount)
	if err != nil {
		amount = 0
	}
	// tanpa destination/bank: destination selalu vault.
	_, approver, ok := movementWriteGate(c, q, amount, err == nil, "vault", "", req.ApprovedBy)
	if !ok {
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ts, err := transactionTime(ctx, q)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	day := pgtype.Date{Time: localDayStart(ts.Time, loc), Valid: true}
	ref := ""
	if req.Reference != nil {
		ref = *req.Reference
	}
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	m, err := insertCashMovement(ctx, q, sess, "cash_in", amount, "vault", pgtype.UUID{}, pgtype.UUID{}, pgtype.UUID{}, ref, note, approver, reqID, AuthUserID(c), ts, day)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	movementResponse(c, q, http.StatusCreated, m)
}

// VoidCashMovementHandler godoc
// @summary Koreksi pergerakan kas dengan baris cermin ber-alasan
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Param mid path string true "Movement UUID"
// @Param request body voidMovementReq true "Void"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/sessions/{id}/movements/{mid}/void [post]
func VoidCashMovementHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermCashierSessionVerify, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	var req voidMovementReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	reqID, okID := parseUUID(req.RequestID)
	if !okID {
		cashierBadRequest(c, http.StatusBadRequest, "invalid request id")
		return
	}
	if existing, err := q.GetCashMovementForReplay(ctx, sqlcgen.GetCashMovementForReplayParams{
		MerchantID: merchantID, RequestID: reqID,
	}); err == nil {
		movementResponse(c, q, http.StatusOK, existing)
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	movID, okM := parseUUID(c.Param("mid"))
	if !okM {
		cashierBadRequest(c, http.StatusNotFound, "cash movement not found")
		return
	}
	m, err := q.GetCashMovementByID(ctx, sqlcgen.GetCashMovementByIDParams{
		ID: movID, MerchantID: merchantID,
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && m.SessionID.String() != c.Param("id")) {
		cashierBadRequest(c, http.StatusNotFound, "cash movement not found")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// kunci sesi induk (404 cash session not found untuk :id lintas merchant).
	sess, ok := loadCashSession(c, q, merchantID, true)
	if !ok {
		return
	}
	if m.SessionID != sess.ID {
		cashierBadRequest(c, http.StatusNotFound, "cash movement not found")
		return
	}
	if sess.Status != "open" {
		cashierBadRequest(c, http.StatusConflict, "session not open")
		return
	}
	if sess.UserID == AuthUserID(c) {
		cashierBadRequest(c, http.StatusConflict, "cannot correct own session")
		return
	}
	if m.ReversalOf.Valid {
		// baris cermin tidak boleh di-void lagi.
		cashierBadRequest(c, http.StatusConflict, "movement already voided")
		return
	}
	rows, err := q.ListMovementsBySession(ctx, sqlcgen.ListMovementsBySessionParams{
		SessionID: m.SessionID, MerchantID: merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if _, was := mirrorIndex(rows)[m.ID.String()]; was {
		cashierBadRequest(c, http.StatusConflict, "movement already voided")
		return
	}
	if req.ReasonID == "" {
		cashierBadRequest(c, http.StatusBadRequest, "void reason required")
		return
	}
	reasonID, okR := parseUUID(req.ReasonID)
	if !okR {
		cashierBadRequest(c, http.StatusBadRequest, "void reason required")
		return
	}
	reason, err := q.GetReason(ctx, sqlcgen.GetReasonParams{ID: reasonID, MerchantID: merchantID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!reason.IsActive || reason.Category != "movement_void")) {
		cashierBadRequest(c, http.StatusBadRequest, "reason is not active")
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	amount, err := numericToCents(m.Amount)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ts, err := transactionTime(ctx, q)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	day := pgtype.Date{Time: localDayStart(ts.Time, loc), Valid: true}
	mirrorCents := -amount
	if mirrorCents > 0 {
		mirrorCents = -mirrorCents
	}
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	// cermin: kind/destination/approved_by/bank_id/reference/note disalin,
	// amount dinegasikan, reversal_of = movement asli, recorded_by = actor.
	mirror, err := q.InsertCashMovement(ctx, sqlcgen.InsertCashMovementParams{
		CompanyID: sess.CompanyID, MerchantID: merchantID, SessionID: m.SessionID,
		Kind: m.Kind, Amount: centsToNumeric(mirrorCents), Destination: m.Destination,
		BankID: m.BankID, Reference: m.Reference, Note: m.Note,
		ApprovedBy: m.ApprovedBy, ReasonID: reasonID, ReversalOf: m.ID,
		RequestID: reqID, RecordedBy: AuthUserID(c), RecordedAt: ts, TxDay: day,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := insertSessionEvent(ctx, q, sess, "movement_voided", mirrorCents, true, AuthUserID(c), reasonID, note, ts, day); err != nil {
		respondInternalError(c, err)
		return
	}
	movementResponse(c, q, http.StatusOK, mirror)
}

// ListCashMovementsHandler godoc
// @Summary Daftar pergerakan kas satu sesi (urut waktu)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /cashier/sessions/{id}/movements [get]
func ListCashMovementsHandler(c *gin.Context) {
	merchantID, ok := sessReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	sess, ok := loadCashSession(c, q, merchantID, false)
	if !ok {
		return
	}
	out, err := movementsJSON(c.Request.Context(), q, merchantID, sess.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{}})
}

// GetXReportHandler godoc
// @Summary X-report shift berjalan (mencatat event x_report)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/sessions/{id}/x-report [get]
func GetXReportHandler(c *gin.Context) {
	merchantID, ok := sessReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	sess, ok := loadCashSession(c, q, merchantID, false)
	if !ok {
		return
	}
	if sess.Status != "open" {
		cashierBadRequest(c, http.StatusConflict, "session not open")
		return
	}
	opening, err := numericToCents(sess.OpeningFloat)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	rep, err := computeXReport(ctx, q, merchantID, sess.ID, opening)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ts, err := transactionTime(ctx, q)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	day := pgtype.Date{Time: localDayStart(ts.Time, loc), Valid: true}
	if err := insertSessionEvent(ctx, q, sess, "x_report", 0, false, AuthUserID(c), pgtype.UUID{}, "", ts, day); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": xReportJSON(rep), "meta": gin.H{}})
}

// CloseCashSessionHandler godoc
// @Summary Tutup sesi kas (self / supervisor blind / threshold)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Param request body closeSessionReq true "Hitung fisik"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/sessions/{id}/close [post]
func CloseCashSessionHandler(c *gin.Context) {
	merchantID, ok := sessManageGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	sess, ok := loadCashSession(c, q, merchantID, true)
	if !ok {
		return
	}
	if sess.Status != "open" {
		cashierBadRequest(c, http.StatusConflict, "session not open")
		return
	}
	if sess.UserID != AuthUserID(c) {
		cashierBadRequest(c, http.StatusConflict, "session not owned")
		return
	}
	var req closeSessionReq
	if err := c.ShouldBindJSON(&req); err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "variance reason required")
		return
	}
	counted, err := parseCents(req.CountedCash)
	if err != nil {
		cashierBadRequest(c, http.StatusBadRequest, "invalid counted cash")
		return
	}
	expected, err := expectedCashNow(ctx, q, sess)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	variance := shiftVariance(counted, expected)
	var reasonID pgtype.UUID
	if variance != 0 && req.VarianceReasonID == "" {
		cashierBadRequest(c, http.StatusBadRequest, "variance reason required")
		return
	}
	if req.VarianceReasonID != "" {
		rid, okR := parseUUID(req.VarianceReasonID)
		if !okR {
			cashierBadRequest(c, http.StatusBadRequest, "reason is not active")
			return
		}
		reason, err := q.GetReason(ctx, sqlcgen.GetReasonParams{ID: rid, MerchantID: merchantID})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!reason.IsActive || reason.Category != "shift_variance")) {
			cashierBadRequest(c, http.StatusBadRequest, "reason is not active")
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		reasonID = rid
	}
	setting, err := q.GetCashierSetting(ctx, sqlcgen.GetCashierSettingParams{
		MerchantID: merchantID, CompanyID: sess.CompanyID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	threshold, err := numericToCents(setting.CloseThresholdAmount)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	status, blind := shiftCloseDecision(setting.CloseMode, variance, threshold)
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ts, err := transactionTime(ctx, q)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	day := localDayStart(ts.Time, loc)
	var statusRow sqlcgen.CashierCashSession
	if status == "closed" {
		statusRow, err = q.UpdateCashSessionClose(ctx, sqlcgen.UpdateCashSessionCloseParams{
			Status: "closed", Blind: false,
			CountedCash: centsToNumeric(counted), ExpectedCash: centsToNumeric(expected),
			VarianceReasonID: reasonID, ForceClosed: false,
			ClosedAt: ts, ClosedDay: pgtype.Date{Time: day, Valid: true},
			UpdatedBy: AuthUserID(c), ID: sess.ID, MerchantID: merchantID,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if err := insertSessionEvent(ctx, q, sess, "close_accepted", 0, false, AuthUserID(c), reasonID, "", ts, pgtype.Date{Time: day, Valid: true}); err != nil {
			respondInternalError(c, err)
			return
		}
	} else {
		statusRow, err = q.UpdateCashSessionClose(ctx, sqlcgen.UpdateCashSessionCloseParams{
			Status: "pending_verification", Blind: blind,
			CloseSubmittedAt: ts,
			CountedCash:      centsToNumeric(counted), ExpectedCash: centsToNumeric(expected),
			VarianceReasonID: reasonID, ForceClosed: false,
			UpdatedBy: AuthUserID(c), ID: sess.ID, MerchantID: merchantID,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if err := insertSessionEvent(ctx, q, sess, "close_submitted", 0, false, AuthUserID(c), reasonID, "", ts, pgtype.Date{Time: day, Valid: true}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	data, err := sessionJSON(ctx, q, loc, statusRow)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}
