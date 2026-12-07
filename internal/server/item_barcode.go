// internal/server/item_barcode.go
// Master barcode item gudang (plan 2026-12-05-gudang-p3-api-alur-baru
// Task 6, spec 2026-12-05-gudang-menu-review-design §5.4, migrasi 000125):
// list/create/delete barcode sisi gudang. Endpoint merchant-level
// (RequirePermissionForMerchant dgn merchant_id dari path) walau tabel
// ber-RLS company-level — barcode global (merchant_id NULL) ikut tampil.
package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermBarcodeManage — "Mengelola barcode item gudang" (migrasi 000123,
// id …0028).
const PermBarcodeManage = "inventory.barcode.manage"

// RegisterItemBarcodeRoutes wires the item barcode CRUD endpoints under the
// authenticated tenant group (server.go).
func RegisterItemBarcodeRoutes(rg *gin.RouterGroup) {
	rg.GET("/merchants/:id/item-barcodes",
		AccessLog("item_barcode", "view", ""), ListItemBarcodesHandler)
	rg.POST("/merchants/:id/item-barcodes",
		AccessLog("item_barcode", "create", ""), CreateItemBarcodeHandler)
	rg.DELETE("/merchants/:id/item-barcodes/:barcodeId",
		AccessLog("item_barcode", "delete", "barcodeId"), DeleteItemBarcodeHandler)
}

// itemBarcodeJSON renders one list row (snake_case per konvensi repo).
func itemBarcodeJSON(r sqlcgen.ListMerchantItemBarcodesRow) gin.H {
	return gin.H{
		"id":          r.ID.String(),
		"item_id":     r.ItemID.String(),
		"barcode":     r.Barcode,
		"kind":        r.Kind,
		"merchant_id": uuidOrNil(r.MerchantID),
		"active":      r.Active,
		"created_at":  tsOrNil(r.CreatedAt),
		"item_code":   r.ItemCode,
		"item_name":   r.ItemName,
	}
}

// CreateItemBarcodeHandler godoc
// @Summary Register an item barcode (warehouse master)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/item-barcodes [post]
func CreateItemBarcodeHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermBarcodeManage, merchantID) {
		return
	}
	var req struct {
		ItemID  string `json:"item_id" binding:"required"`
		Barcode string `json:"barcode" binding:"required"`
		Kind    string `json:"kind" binding:"required"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	// Validasi per field (D9): semua pelanggaran dikumpulkan dalam satu map.
	fields := map[string]string{}
	if req.Barcode == "" {
		fields["barcode"] = "Barcode wajib diisi"
	}
	if req.Kind != "gs1" && req.Kind != "internal" {
		fields["kind"] = "Jenis barcode harus gs1 atau internal"
	}
	itemID, okItem := parseUUID(req.ItemID)
	if !okItem {
		fields["item_id"] = "Tidak valid"
	}
	if len(fields) > 0 {
		respondFieldErrors(c, "validation_failed", fields)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	if _, err := q.GetInventoryItemByID(ctx, itemID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			respondFieldErrors(c, "validation_failed", map[string]string{"item_id": "Tidak valid"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// Dup-check (plan Task 3: merchant_id IS NOT DISTINCT FROM $x) — duplikat
	// (merchant_id, barcode) → 409 DUPLICATE_BARCODE.
	dup, err := q.ExistsItemBarcodeDuplicate(ctx, sqlcgen.ExistsItemBarcodeDuplicateParams{
		Barcode: req.Barcode, MerchantID: merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if dup {
		c.JSON(http.StatusConflict, gin.H{"error": "DUPLICATE_BARCODE"})
		return
	}
	id, err := q.InsertItemBarcode(ctx, sqlcgen.InsertItemBarcodeParams{
		ItemID:     itemID,
		MerchantID: merchantID,
		Barcode:    req.Barcode,
		Kind:       req.Kind,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"id": id.String()}, "meta": gin.H{}})
}

// ListItemBarcodesHandler godoc
// @Summary List item barcodes of a merchant (paginated envelope, includes global company barcodes)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param q query string false "Search barcode"
// @Param limit query int false "Page size (default 20, max 200)"
// @Param offset query int false "Page offset (default 0)"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/item-barcodes [get]
func ListItemBarcodesHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermBarcodeManage, merchantID) {
		return
	}
	limit, offset := paginationParamsDefault(c, 20)
	q := sqlcgen.New(TxFromContext(c))
	search := optTextValue(c.Query("q"))
	rows, err := q.ListMerchantItemBarcodes(c.Request.Context(), sqlcgen.ListMerchantItemBarcodesParams{
		MerchantID: merchantID, Q: search, Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountMerchantItemBarcodes(c.Request.Context(), sqlcgen.CountMerchantItemBarcodesParams{
		MerchantID: merchantID, Q: search,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, itemBarcodeJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// DeleteItemBarcodeHandler godoc
// @Summary Soft-delete an item barcode (active=false)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param barcodeId path string true "Item barcode UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/item-barcodes/{barcodeId} [delete]
func DeleteItemBarcodeHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermBarcodeManage, merchantID) {
		return
	}
	barcodeID, okID := parseUUID(c.Param("barcodeId"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	n, err := q.SoftDeleteItemBarcode(c.Request.Context(), sqlcgen.SoftDeleteItemBarcodeParams{
		ID: barcodeID, MerchantID: merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if n == 0 {
		// RLS menyembunyikan lintas company; merchant lain eksplisit 404.
		b, errGet := q.GetItemBarcodeByID(c.Request.Context(), barcodeID)
		if errors.Is(errGet, pgx.ErrNoRows) || (errGet == nil && b.MerchantID != merchantID) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		if errGet != nil {
			respondInternalError(c, errGet)
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": barcodeID.String(), "active": false}, "meta": gin.H{}})
}
