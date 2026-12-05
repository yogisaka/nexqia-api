// internal/server/inventory_item_duplicates.go
// Duplicate name candidates via pg_trgm (spec fondasi barang §5.2 — D-BO-17):
// GET /inventory/duplicates?q= (min 3 characters, similarity >= 0.45, top 10).
package server

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// ListInventoryItemDuplicatesHandler godoc
// @Summary List items with names similar to q (duplicate candidates)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param q query string true "Name fragment (min 3 characters)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /inventory/duplicates [get]
func ListInventoryItemDuplicatesHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	query := c.Query("q")
	if len([]rune(query)) < 3 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListInventoryItemDuplicates(c.Request.Context(), sqlcgen.ListInventoryItemDuplicatesParams{
		CompanyID: AuthCompanyID(c), Q: query,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		data = append(data, gin.H{
			"id":         row.ID.String(),
			"code":       row.Code,
			"name":       row.Name,
			"item_kind":  row.ItemKind,
			"similarity": float64(row.Similarity),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}
