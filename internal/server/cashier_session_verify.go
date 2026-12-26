// internal/server/cashier_session_verify.go
// Kasir Rajal v1 (plan-05 Task 2, spec 2026-12-23-kasir-rajal-v1 §T.5):
// verifikasi tutup shift (terima/tolak) + tutup paksa oleh verifier.
// Semua handler dalam tx request; respons >= 400 otomatis rollback.
package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// verifySessionReq — body POST /cashier/sessions/:id/verify.
type verifySessionReq struct {
	Decision string  `json:"decision"`
	ReasonID string  `json:"reason_id"`
	Note     *string `json:"note"`
}

// forceCloseSessionReq — body POST /cashier/sessions/:id/force-close.
type forceCloseSessionReq struct {
	ReasonID string  `json:"reason_id"`
	Note     *string `json:"note"`
}

// sessVerifyGate requires cashier.session.verify at the header merchant.
func sessVerifyGate(c *gin.Context) (pgtype.UUID, bool) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return pgtype.UUID{}, false
	}
	if !RequirePermissionForMerchant(c, PermCashierSessionVerify, merchantID) {
		return pgtype.UUID{}, false
	}
	return merchantID, true
}

// verifyReason validates a reject/force-close reason of `category`; menulis
// respons kontrak dan ok=false bila gagal.
func verifyReason(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, rawID, missingMsg, category string) (pgtype.UUID, bool) {
	if rawID == "" {
		cashierBadRequest(c, http.StatusBadRequest, missingMsg)
		return pgtype.UUID{}, false
	}
	reasonID, okID := parseUUID(rawID)
	if !okID {
		cashierBadRequest(c, http.StatusBadRequest, missingMsg)
		return pgtype.UUID{}, false
	}
	reason, err := q.GetReason(c.Request.Context(), sqlcgen.GetReasonParams{ID: reasonID, MerchantID: merchantID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!reason.IsActive || reason.Category != category)) {
		cashierBadRequest(c, http.StatusBadRequest, "reason is not active")
		return pgtype.UUID{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return pgtype.UUID{}, false
	}
	return reasonID, true
}

// VerifyCashSessionHandler godoc
// @Summary Verifikasi tutup shift — terima (closed) / tolak (reopen open)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Param request body verifySessionReq true "Keputusan verifikasi"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/sessions/{id}/verify [post]
func VerifyCashSessionHandler(c *gin.Context) {
	merchantID, ok := sessVerifyGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	sess, ok := loadCashSession(c, q, merchantID, true)
	if !ok {
		return
	}
	if sess.UserID == AuthUserID(c) {
		cashierBadRequest(c, http.StatusConflict, "cannot verify own session")
		return
	}
	if sess.Status != "pending_verification" {
		cashierBadRequest(c, http.StatusConflict, "session not pending verification")
		return
	}
	var req verifySessionReq
	// body boleh kosong untuk accept; decision aneh ditolak di switch.
	_ = c.ShouldBindJSON(&req)
	actor := AuthUserID(c)
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	switch req.Decision {
	case "accept":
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
		// counted/expected/variance SUDAH terisi saat submit — dipertahankan.
		row, err := q.UpdateCashSessionClose(ctx, sqlcgen.UpdateCashSessionCloseParams{
			Status: "closed", Blind: false,
			CountedCash: sess.CountedCash, ExpectedCash: sess.ExpectedCash,
			VarianceReasonID: sess.VarianceReasonID, ForceClosed: false,
			VerifiedBy: actor, VerifiedAt: ts,
			ClosedAt: ts, ClosedDay: day,
			UpdatedBy: actor, ID: sess.ID, MerchantID: merchantID,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if err := insertSessionEvent(ctx, q, sess, "close_accepted", 0, false, actor, pgtype.UUID{}, "", ts, day); err != nil {
			respondInternalError(c, err)
			return
		}
		data, err := sessionJSON(ctx, q, loc, row)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
	case "reject":
		reasonID, okR := verifyReason(c, q, merchantID, req.ReasonID, "reject reason required", "shift_verify_reject")
		if !okR {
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
		// hitungan ulang: semua angka tutup dikosongkan (reopen).
		row, err := q.UpdateCashSessionReopen(ctx, sqlcgen.UpdateCashSessionReopenParams{
			UpdatedBy: actor, ID: sess.ID, MerchantID: merchantID,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if err := insertSessionEvent(ctx, q, sess, "close_rejected", 0, false, actor, reasonID, note, ts, day); err != nil {
			respondInternalError(c, err)
			return
		}
		data, err := sessionJSON(ctx, q, loc, row)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
	default:
		cashierBadRequest(c, http.StatusBadRequest, "invalid decision")
	}
}

// ForceCloseCashSessionHandler godoc
// @Summary Tutup paksa shift verifier (tanpa hitungan kasir)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Session UUID"
// @Param request body forceCloseSessionReq true "Alasan tutup paksa"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/sessions/{id}/force-close [post]
func ForceCloseCashSessionHandler(c *gin.Context) {
	merchantID, ok := sessVerifyGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	sess, ok := loadCashSession(c, q, merchantID, true)
	if !ok {
		return
	}
	if sess.UserID == AuthUserID(c) {
		cashierBadRequest(c, http.StatusConflict, "cannot force close own session")
		return
	}
	if sess.Status == "closed" {
		cashierBadRequest(c, http.StatusConflict, "session already closed")
		return
	}
	var req forceCloseSessionReq
	_ = c.ShouldBindJSON(&req)
	reasonID, okR := verifyReason(c, q, merchantID, req.ReasonID, "force close reason required", "shift_force_close")
	if !okR {
		return
	}
	expected, err := expectedCashNow(ctx, q, sess)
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
	// counted_cash TETAP NULL: sesi ditutup tanpa hitungan kasir (M:824).
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	row, err := q.UpdateCashSessionClose(ctx, sqlcgen.UpdateCashSessionCloseParams{
		Status: "closed", Blind: false,
		CountedCash: pgtype.Numeric{}, ExpectedCash: centsToNumeric(expected),
		ForceClosed: true,
		ClosedAt:    ts, ClosedDay: day,
		UpdatedBy: AuthUserID(c), ID: sess.ID, MerchantID: merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := insertSessionEvent(ctx, q, sess, "force_closed", 0, false, AuthUserID(c), reasonID, note, ts, day); err != nil {
		respondInternalError(c, err)
		return
	}
	data, err := sessionJSON(ctx, q, loc, row)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}
