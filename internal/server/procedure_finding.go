// internal/server/procedure_finding.go
// CPPT Tab Tindakan — finding endpoints (plan
// 2026-12-03-cppt-tindakan-consent-api Task 3, spec §5.3 no.9): instance rows
// of clinical.procedure_finding (is_template false, docs/10 §3 verbatim
// columns + soft delete).
package server

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// procedureFindingJSON renders one finding row (snake_case, spec §6).
func procedureFindingJSON(f sqlcgen.ClinicalProcedureFinding) gin.H {
	return gin.H{
		"id":         uuidJSON(f.ID),
		"note":       textJSON(f.FindingText),
		"created_at": tsJSON(f.CreatedAt),
	}
}

// ListProcedureFindingsHandler godoc
// @Summary List findings of one procedure (order created_at)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /procedures/{id}/findings [get]
func ListProcedureFindingsHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	p, okP := loadProcedure(c, q, id, false)
	if !okP {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalProcedureView, p.MerchantID) {
		return
	}
	rows, err := q.ListProcedureFindings(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, f := range rows {
		items = append(items, procedureFindingJSON(f))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"items": items}, "meta": gin.H{}})
}

// AddProcedureFindingHandler godoc
// @Summary Add a finding to a procedure (is_template false instance)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /procedures/{id}/findings [post]
func AddProcedureFindingHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req struct {
		Note string `json:"note"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	if strings.TrimSpace(req.Note) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "note_required", "message": "note wajib"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	p, okP := loadProcedure(c, q, id, false)
	if !okP {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalProcedurePerform, p.MerchantID) {
		return
	}
	f, err := q.CreateProcedureFinding(c.Request.Context(), sqlcgen.CreateProcedureFindingParams{
		CompanyID:        AuthCompanyID(c),
		MerchantID:       p.MerchantID,
		ProcedureTakenID: p.ID,
		FindingText:      pgtype.Text{String: req.Note, Valid: true},
		CreatedBy:        AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": procedureFindingJSON(f), "meta": gin.H{}})
}
