// internal/server/inventory_completeness.go
// Master data completeness counters (spec fondasi barang §5.2 — D-BO-16):
// GET /inventory/completeness. Counting lives in the CountCompleteness* sqlc
// queries; this handler only renders them.
package server

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// GetInventoryCompletenessHandler godoc
// @Summary Item master completeness counters
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Router /inventory/completeness [get]
func GetInventoryCompletenessHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	companyID := AuthCompanyID(c)
	ctx := c.Request.Context()
	noCategory, err := q.CountCompletenessNoCategory(ctx, companyID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	noReference, err := q.CountCompletenessNoReference(ctx, companyID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	noLocation, err := q.CountCompletenessNoLocation(ctx, companyID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	noKfa, err := q.CountCompletenessNoKfa(ctx, companyID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	noIngredient, err := q.CountCompletenessNoIngredient(ctx, companyID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"no_category":   noCategory,
		"no_reference":  noReference,
		"no_location":   noLocation,
		"no_kfa":        noKfa,
		"no_ingredient": noIngredient,
	}, "meta": gin.H{}})
}
