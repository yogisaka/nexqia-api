package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// categoryJSON renders one category row in the list shape (snake_case).
func categoryJSON(row sqlcgen.ListInventoryCategoriesRow) gin.H {
	return gin.H{
		"id":                row.ID.String(),
		"parent_id":         uuidOrNil(row.ParentID),
		"name":              row.Name,
		"description":       textOrNil(row.Description),
		"item_count_direct": row.ItemCountDirect,
		"item_count_total":  row.ItemCountTotal,
		"row_version":       row.RowVersion,
	}
}

// guardCategoryParent validates the requested parent for create/update:
// the parent must exist, be live (RLS scopes it to the same company) and
// not create a cycle (self-parent or a descendant of the category).
// Returns the parent UUID (zero UUID when no parent requested).
func guardCategoryParent(c *gin.Context, q *sqlcgen.Queries, self *pgtype.UUID, rawParent string) (pgtype.UUID, bool) {
	if rawParent == "" {
		return pgtype.UUID{}, true
	}
	parentID, ok := parseUUID(rawParent)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return pgtype.UUID{}, false
	}
	if self != nil && parentID == *self {
		c.JSON(http.StatusBadRequest, gin.H{"error": "category_cycle"})
		return pgtype.UUID{}, false
	}
	parent, err := q.GetInventoryCategoryByID(c.Request.Context(), parentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "parent_not_found"})
			return pgtype.UUID{}, false
		}
		respondInternalError(c, err)
		return pgtype.UUID{}, false
	}
	// Conformance fix (plan 2026-12-05-barang-obat-fondasi-a Task 3 baris 155):
	// the lookup is RLS-scoped only, and the integration/runtime pool role is
	// the table owner (RLS bypassed) — enforce the same-company rule here so a
	// cross-company parent answers 404 parent_not_found instead of reaching
	// the trg_category_parent_check trigger (23514 → 500).
	if parent.CompanyID != AuthCompanyID(c) {
		c.JSON(http.StatusNotFound, gin.H{"error": "parent_not_found"})
		return pgtype.UUID{}, false
	}
	if self != nil {
		descendants, err := q.ListCategoryDescendants(c.Request.Context(), *self)
		if err != nil {
			respondInternalError(c, err)
			return pgtype.UUID{}, false
		}
		for _, id := range descendants {
			if id == parentID {
				c.JSON(http.StatusBadRequest, gin.H{"error": "category_cycle"})
				return pgtype.UUID{}, false
			}
		}
	}
	return parentID, true
}

type listInventoryCategoriesParams struct {
	Q        string `form:"q"`
	ParentID string `form:"parent_id"`
}

// ListInventoryCategoriesHandler godoc
// @Summary List inventory categories with item counts
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param q query string false "Filter by name"
// @Param parent_id query string false "Filter by parent UUID"
// @Success 200 {object} apiResponse
// @Router /inventory/categories [get]
func ListInventoryCategoriesHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	var req listInventoryCategoriesParams
	if err := c.ShouldBindQuery(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	limit, offset := paginationParams(c)
	var qFilter pgtype.Text
	if req.Q != "" {
		qFilter = pgtype.Text{String: req.Q, Valid: true}
	}
	var parentFilter pgtype.UUID
	if req.ParentID != "" {
		id, ok := parseUUID(req.ParentID)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
			return
		}
		parentFilter = id
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListInventoryCategories(c.Request.Context(), sqlcgen.ListInventoryCategoriesParams{
		CompanyID: AuthCompanyID(c), Q: qFilter, ParentID: parentFilter,
		RowLimit: limit, RowOffset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountInventoryCategories(c.Request.Context(), sqlcgen.CountInventoryCategoriesParams{
		CompanyID: AuthCompanyID(c), Q: qFilter, ParentID: parentFilter,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		data = append(data, categoryJSON(row))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

type createInventoryCategoryRequest struct {
	ParentID    *string `json:"parent_id"`
	Name        string  `json:"name" binding:"required"`
	Description *string `json:"description"`
}

// CreateInventoryCategoryHandler godoc
// @Summary Create an inventory category
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body createInventoryCategoryRequest true "Category data"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /inventory/categories [post]
func CreateInventoryCategoryHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	var req createInventoryCategoryRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 120 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	parentID, ok := guardCategoryParent(c, q, nil, textPtrValue(req.ParentID))
	if !ok {
		return
	}
	row, err := q.CreateInventoryCategory(c.Request.Context(), sqlcgen.CreateInventoryCategoryParams{
		CompanyID: AuthCompanyID(c), ParentID: parentID, Name: name,
		Description: textPtrOrNil(req.Description), CreatedBy: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"id":          row.ID.String(),
		"parent_id":   uuidOrNil(row.ParentID),
		"name":        row.Name,
		"description": textOrNil(row.Description),
		"row_version": row.RowVersion,
	}, "meta": gin.H{}})
}

type updateInventoryCategoryRequest struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	ParentID    *string `json:"parent_id"`
	RowVersion  int64   `json:"row_version"`
}

// UpdateInventoryCategoryHandler godoc
// @Summary Update an inventory category (optimistic locking on row_version)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Category UUID"
// @Param request body updateInventoryCategoryRequest true "Category fields"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inventory/categories/{id} [patch]
func UpdateInventoryCategoryHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	var req updateInventoryCategoryRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if req.RowVersion <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "row_version is required"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	row, err := q.GetInventoryCategoryByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "category not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if req.RowVersion != int64(row.RowVersion) {
		c.JSON(http.StatusConflict, gin.H{"error": "stale_version", "message": "category changed, reload"})
		return
	}
	var nameArg pgtype.Text
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || len(name) > 120 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
			return
		}
		nameArg = pgtype.Text{String: name, Valid: true}
	}
	parentID, ok := guardCategoryParent(c, q, &row.ID, textPtrValue(req.ParentID))
	if !ok {
		return
	}
	updated, err := q.UpdateInventoryCategory(c.Request.Context(), sqlcgen.UpdateInventoryCategoryParams{
		Name:               nameArg,
		Description:        textPtrNarg(req.Description),
		ParentID:           parentID,
		UpdatedBy:          AuthUserID(c),
		CategoryID:         row.ID,
		ExpectedRowVersion: row.RowVersion,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "stale_version", "message": "category changed, reload"})
			return
		}
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"id":          updated.ID.String(),
		"parent_id":   uuidOrNil(updated.ParentID),
		"name":        updated.Name,
		"description": textOrNil(updated.Description),
		"row_version": updated.RowVersion,
	}, "meta": gin.H{}})
}

// DeleteInventoryCategoryHandler godoc
// @Summary Soft-delete an inventory category (blocked when in use)
// @Tags inventory
// @Security BearerAuth
// @Param id path string true "Category UUID"
// @Success 204
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inventory/categories/{id} [delete]
func DeleteInventoryCategoryHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if _, err := q.GetInventoryCategoryByID(c.Request.Context(), id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "category not found"})
			return
		}
		respondInternalError(c, err)
		return
	}
	items, err := q.CountItemsInCategory(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	children, err := q.CountActiveCategoryChildren(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if items > 0 || children > 0 {
		c.JSON(http.StatusConflict, gin.H{
			"error":   "category_in_use",
			"message": "Kategori masih dipakai " + strconv.FormatInt(items, 10) + " item / punya " + strconv.FormatInt(children, 10) + " subkategori",
		})
		return
	}
	n, err := q.SoftDeleteInventoryCategory(c.Request.Context(), sqlcgen.SoftDeleteInventoryCategoryParams{
		CategoryID: id, DeletedBy: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "category not found"})
		return
	}
	c.Status(http.StatusNoContent)
}

// textPtrValue dereferences an optional string pointer ("" when nil).
func textPtrValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// textPtrOrNil converts an optional string pointer into pgtype.Text.
func textPtrOrNil(s *string) pgtype.Text {
	if s == nil || *s == "" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}

// textPtrNarg converts an optional string pointer into a narg pgtype.Text
// (invalid = leave the column unchanged).
func textPtrNarg(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}
