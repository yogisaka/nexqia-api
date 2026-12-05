package server

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// ListInventoryManufacturersHandler godoc
// @Summary List inventory manufacturers (max 50, name filter)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param q query string false "Filter by name"
// @Success 200 {object} apiResponse
// @Router /inventory/manufacturers [get]
func ListInventoryManufacturersHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	var qFilter pgtype.Text
	if v := c.Query("q"); v != "" {
		qFilter = pgtype.Text{String: v, Valid: true}
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListInventoryManufacturers(c.Request.Context(), sqlcgen.ListInventoryManufacturersParams{
		CompanyID: AuthCompanyID(c), Q: qFilter,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		data = append(data, gin.H{"id": row.ID.String(), "name": row.Name})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

type createInventoryManufacturerRequest struct {
	Name string `json:"name" binding:"required"`
}

// CreateInventoryManufacturerHandler godoc
// @Summary Create an inventory manufacturer (inline create)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body createInventoryManufacturerRequest true "Manufacturer data"
// @Success 201 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inventory/manufacturers [post]
func CreateInventoryManufacturerHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	var req createInventoryManufacturerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	row, err := q.CreateInventoryManufacturer(c.Request.Context(), sqlcgen.CreateInventoryManufacturerParams{
		CompanyID: AuthCompanyID(c), Name: name, CreatedBy: AuthUserID(c),
	})
	if err != nil {
		if respondItemError(c, err, "manufacturer_exists") {
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": "conflict"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"id":          row.ID.String(),
		"name":        row.Name,
		"row_version": row.RowVersion,
	}, "meta": gin.H{}})
}
