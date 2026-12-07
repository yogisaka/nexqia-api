// internal/server/stock_outage.go
// Kekosongan stok + ack suhu lemari (plan 2026-12-05-gudang-p3-api-alur-baru
// Task 4, spec 2026-12-05-gudang-menu-review-design §4.2 D9, §5.4, migrasi
// 000123): mencatat kekosongan dari request bahan tindakan, list kekosongan
// (envelope paginasi), dan ack insert-only excursion suhu (idempoten —
// fridge_temp_log_ack tanpa UPDATE/DELETE). Registrasi route dipanggil dari
// server.go oleh Task 6.
package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterStockOutageRoutes wires the shortage/ack endpoints under the
// authenticated tenant group (server.go, Task 6).
func RegisterStockOutageRoutes(rg *gin.RouterGroup) {
	rg.POST("/merchants/:id/material-requests/:requestId/shortage",
		AccessLog("material_request", "shortage", "requestId"), CreateStockOutageHandler)
	rg.GET("/merchants/:id/stock/outages",
		AccessLog("stock_outage", "view", ""), ListStockOutagesHandler)
	rg.POST("/merchants/:id/fridge-temp-logs/:logId/ack", AckFridgeTempLogHandler)
}

// stockOutageJSON renders one list row (snake_case per konvensi repo).
func stockOutageJSON(r sqlcgen.ListStockOutagesRow) gin.H {
	return gin.H{
		"id":            r.ID.String(),
		"item_id":       r.ItemID.String(),
		"item_code":     r.ItemCode,
		"item_name":     r.ItemName,
		"location_id":   r.LocationID.String(),
		"requested_qty": numericExact(r.RequestedQty),
		"available_qty": numericExact(r.AvailableQty),
		"status":        r.Status,
		"reason":        r.Reason,
		"created_at":    tsOrNil(r.CreatedAt),
	}
}

// loadStockOutageRequest fetches a live material request of THIS merchant;
// cross-merchant reads are hidden by RLS → 404 NOT_FOUND (kontrak Task 4;
// error code persis kontrak, bukan "not_found" pola lama).
func loadStockOutageRequest(c *gin.Context, q *sqlcgen.Queries, rawID string, merchantID pgtype.UUID) (sqlcgen.InventoryMaterialRequest, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	r, err := q.GetMaterialRequest(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && r.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "NOT_FOUND"})
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	return r, true
}

// CreateStockOutageHandler godoc
// @Summary Record a stock shortage seen while preparing a material request
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param requestId path string true "Material request UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests/{requestId}/shortage [post]
func CreateStockOutageHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermInventoryStockPrepare, merchantID) {
		return
	}
	var req struct {
		ItemID       string `json:"item_id" binding:"required"`
		RequestedQty string `json:"requested_qty" binding:"required"`
		AvailableQty string `json:"available_qty" binding:"required"`
		Reason       string `json:"reason"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	// Validasi per field (D9): semua pelanggaran dikumpulkan dalam satu map.
	fields := map[string]string{}
	if req.Reason == "" {
		fields["reason"] = "Alasan wajib diisi"
	}
	requestedQty, errRQ := parseNumeric(req.RequestedQty)
	if errRQ != nil {
		fields["requested_qty"] = "Jumlah diminta harus lebih dari 0"
	} else if milli, errM := numericToMilli(requestedQty); errM != nil || milli <= 0 {
		fields["requested_qty"] = "Jumlah diminta harus lebih dari 0"
	}
	availableQty, errAQ := parseNumeric(req.AvailableQty)
	if errAQ != nil {
		fields["available_qty"] = "Jumlah tersedia tidak boleh negatif"
	} else if milli, errM := numericToMilli(availableQty); errM != nil || milli < 0 {
		fields["available_qty"] = "Jumlah tersedia tidak boleh negatif"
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
	r, okLoad := loadStockOutageRequest(c, q, c.Param("requestId"), merchantID)
	if !okLoad {
		return
	}
	outageID, err := q.InsertStockOutage(ctx, sqlcgen.InsertStockOutageParams{
		CompanyID:    r.CompanyID,
		MerchantID:   r.MerchantID,
		ItemID:       itemID,
		LocationID:   r.OriginLocationID,
		RequestedQty: requestedQty,
		AvailableQty: availableQty,
		RefID:        pgtype.UUID{Valid: true, Bytes: r.ID.Bytes},
		Reason:       req.Reason,
		CreatedBy:    AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"id": outageID.String()}, "meta": gin.H{}})
}

// ListStockOutagesHandler godoc
// @Summary List stock outages of a merchant (paginated envelope)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param status query string false "Filter by status (open|resolved)"
// @Param limit query int false "Page size (default 20, max 200)"
// @Param offset query int false "Page offset (default 0)"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock/outages [get]
func ListStockOutagesHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	limit, offset := paginationParamsDefault(c, 20)
	q := sqlcgen.New(TxFromContext(c))
	status := optTextValue(c.Query("status"))
	rows, err := q.ListStockOutages(c.Request.Context(), sqlcgen.ListStockOutagesParams{
		MerchantID: merchantID, Status: status, Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountStockOutages(c.Request.Context(), sqlcgen.CountStockOutagesParams{
		MerchantID: merchantID, Status: status,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, stockOutageJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// AckFridgeTempLogHandler godoc
// @Summary Acknowledge a fridge temperature excursion (insert-only, idempotent)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param logId path string true "Fridge temp log UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/fridge-temp-logs/{logId}/ack [post]
func AckFridgeTempLogHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermColdChainLog, merchantID) {
		return
	}
	var req struct {
		Note *string `json:"note"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	logID, okLog := parseUUID(c.Param("logId"))
	if !okLog {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	log, err := q.GetFridgeTempLogByID(c.Request.Context(), logID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && log.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Idempoten: ack sudah ada → 200 tanpa insert baru (kontrak Task 4).
	if _, err := q.GetFridgeTempLogAck(c.Request.Context(), logID); err == nil {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"acknowledged": true}, "meta": gin.H{}})
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	if err := q.InsertFridgeTempLogAck(c.Request.Context(), sqlcgen.InsertFridgeTempLogAckParams{
		LogID: logID, HandledBy: AuthUserID(c), Note: nargText(req.Note),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"acknowledged": true}, "meta": gin.H{}})
}
