// internal/server/consignment_settlement.go
// Setoran konsinyasi (plan 2026-12-05-gudang-p3-api-alur-baru Task 5, spec
// 2026-12-05-gudang-menu-review-design §4.2, §5.4; migrasi 000124): dokumen
// settlement header + line dalam SATU tx ambient (RunRequestTx di
// TenantMiddleware) — stok TIDAK bergerak. settlement_no harian per merchant
// `ST-YYYYMMDD-0001` pola nextProcurementNo + lockDailySequence "st:".
// Registrasi route dipanggil dari server.go oleh Task 6.
package server

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermConsignmentSettle — izin SEMUA endpoint setoran konsinyasi
// (termasuk GET), migration 000123 (UUID …0004-0000000000027).
const PermConsignmentSettle = "inventory.consignment.settle"

// RegisterConsignmentSettlementRoutes wires the consignment settlement
// endpoints under the authenticated tenant group (server.go, Task 6).
func RegisterConsignmentSettlementRoutes(rg *gin.RouterGroup) {
	rg.POST("/merchants/:id/consignment-settlements",
		AccessLog("consignment_settlement", "create", ""), CreateConsignmentSettlementHandler)
	rg.GET("/merchants/:id/consignment-settlements",
		AccessLog("consignment_settlement", "view", ""), ListConsignmentSettlementsHandler)
	rg.GET("/merchants/:id/consignment-settlements/:setId",
		AccessLog("consignment_settlement", "view", "setId"), GetConsignmentSettlementHandler)
	rg.PATCH("/merchants/:id/consignment-settlements/:setId",
		AccessLog("consignment_settlement", "update", "setId"), PatchConsignmentSettlementHandler)
	rg.POST("/merchants/:id/consignment-settlements/:setId/submit",
		AccessLog("consignment_settlement", "submit", "setId"), SubmitConsignmentSettlementHandler)
	rg.POST("/merchants/:id/consignment-settlements/:setId/paid",
		AccessLog("consignment_settlement", "paid", "setId"), PayConsignmentSettlementHandler)
	rg.POST("/merchants/:id/consignment-settlements/:setId/void",
		AccessLog("consignment_settlement", "void", "setId"), VoidConsignmentSettlementHandler)
	rg.DELETE("/merchants/:id/consignment-settlements/:setId",
		AccessLog("consignment_settlement", "delete", "setId"), DeleteConsignmentSettlementHandler)
}

// §5.4 request/response shapes.

type consignmentSettlementLineRequest struct {
	ItemID    string  `json:"item_id"`
	LotID     string  `json:"lot_id"`
	Qty       string  `json:"qty"`
	UnitPrice *string `json:"unit_price"`
}

type consignmentSettlementRequest struct {
	SupplierID  string                             `json:"supplier_id"`
	PeriodStart string                             `json:"period_start"`
	PeriodEnd   string                             `json:"period_end"`
	Line        []consignmentSettlementLineRequest `json:"line"`
	Note        string                             `json:"note"`
}

// parsedConsignmentLine is one validated line ready to insert.
type parsedConsignmentLine struct {
	ItemID    pgtype.UUID
	LotID     pgtype.UUID
	Qty       pgtype.Numeric
	UnitPrice pgtype.Numeric
}

// parseConsignmentSettlementRequest validates the shared POST/PATCH body per
// D9: semua pelanggaran dikumpulkan dalam satu map `fields` (400 sekali).
func parseConsignmentSettlementRequest(c *gin.Context, req consignmentSettlementRequest) ([]parsedConsignmentLine, pgtype.Date, pgtype.Date, bool) {
	fields := map[string]string{}
	var periodStart, periodEnd pgtype.Date
	ps, errPS := time.Parse("2006-01-02", req.PeriodStart)
	if errPS != nil {
		fields["period_start"] = "Tanggal tidak valid"
	} else {
		periodStart = pgtype.Date{Time: ps, Valid: true}
	}
	pe, errPE := time.Parse("2006-01-02", req.PeriodEnd)
	if errPE != nil {
		fields["period_end"] = "Tanggal tidak valid"
	} else {
		periodEnd = pgtype.Date{Time: pe, Valid: true}
	}
	if errPS == nil && errPE == nil && pe.Before(ps) {
		fields["period_end"] = "Tanggal akhir tidak boleh sebelum tanggal mulai"
	}
	if len(req.Line) == 0 {
		fields["lines"] = "Minimal satu baris wajib diisi"
	}
	lines := make([]parsedConsignmentLine, 0, len(req.Line))
	for i, lr := range req.Line {
		line := parsedConsignmentLine{UnitPrice: numericFromMilli(0)}
		if itemID, ok := parseUUID(lr.ItemID); ok {
			line.ItemID = itemID
		} else {
			fields[fmt.Sprintf("lines.%d.item_id", i)] = "Tidak valid"
		}
		if lr.LotID != "" {
			if lotID, ok := parseUUID(lr.LotID); ok {
				line.LotID = pgtype.UUID{Valid: true, Bytes: lotID.Bytes}
			} else {
				fields[fmt.Sprintf("lines.%d.lot_id", i)] = "Tidak valid"
			}
		}
		if qty, errQ := parseNumeric(lr.Qty); errQ != nil || !qty.Valid || qty.Int == nil || qty.Int.Sign() <= 0 {
			fields[fmt.Sprintf("lines.%d.qty", i)] = "Jumlah harus lebih dari 0"
		} else {
			line.Qty = qty
		}
		if lr.UnitPrice != nil && *lr.UnitPrice != "" {
			if price, errP := parseNumeric(*lr.UnitPrice); errP != nil || !price.Valid ||
				(price.Int != nil && price.Int.Sign() < 0) {
				fields[fmt.Sprintf("lines.%d.unit_price", i)] = "Harga satuan tidak boleh negatif"
			} else {
				line.UnitPrice = price
			}
		}
		lines = append(lines, line)
	}
	if len(fields) > 0 {
		respondFieldErrors(c, "validation_failed", fields)
		return nil, pgtype.Date{}, pgtype.Date{}, false
	}
	return lines, periodStart, periodEnd, true
}

// checkSettlementSupplier menegakkan "supplier milik merchant (else 404)".
func checkSettlementSupplier(c *gin.Context, q *sqlcgen.Queries, rawSupplierID string, merchantID pgtype.UUID) (pgtype.UUID, bool) {
	supplierID, ok := parseUUID(rawSupplierID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "NOT_FOUND"})
		return pgtype.UUID{}, false
	}
	supplier, err := q.GetSupplierByID(c.Request.Context(), supplierID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!supplier.MerchantID.Valid || supplier.MerchantID != merchantID)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "NOT_FOUND"})
		return pgtype.UUID{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return pgtype.UUID{}, false
	}
	return supplierID, true
}

// checkSettlementPeriodClash → 409 DUPLICATE_PERIOD bila ada settlement aktif
// lain dengan supplier+periode yang sama (exclude id baris sendiri).
func checkSettlementPeriodClash(c *gin.Context, q *sqlcgen.Queries, merchantID, supplierID pgtype.UUID, periodStart, periodEnd pgtype.Date, excludeID pgtype.UUID) bool {
	n, err := q.CountSettlementPeriodClash(c.Request.Context(), sqlcgen.CountSettlementPeriodClashParams{
		MerchantID: merchantID, SupplierID: supplierID,
		PeriodStart: periodStart, PeriodEnd: periodEnd, ExcludeID: excludeID,
	})
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	if n > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "DUPLICATE_PERIOD"})
		return false
	}
	return true
}

// loadConsignmentSettlement mengambil header milik merchant ini; lintas
// merchant / tak ada → 404 NOT_FOUND.
func loadConsignmentSettlement(c *gin.Context, q *sqlcgen.Queries, rawID string, merchantID pgtype.UUID) (sqlcgen.InventoryConsignmentSettlement, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.InventoryConsignmentSettlement{}, false
	}
	row, err := q.GetConsignmentSettlement(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "NOT_FOUND"})
		return sqlcgen.InventoryConsignmentSettlement{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryConsignmentSettlement{}, false
	}
	return row, true
}

func insertConsignmentLines(c *gin.Context, q *sqlcgen.Queries, companyID, merchantID, settlementID pgtype.UUID, lines []parsedConsignmentLine) bool {
	for _, l := range lines {
		if err := q.InsertConsignmentSettlementLine(c.Request.Context(), sqlcgen.InsertConsignmentSettlementLineParams{
			CompanyID: companyID, MerchantID: merchantID, SettlementID: settlementID,
			ItemID: l.ItemID, LotID: l.LotID, Qty: l.Qty, UnitPrice: l.UnitPrice,
		}); err != nil {
			respondInternalError(c, err)
			return false
		}
	}
	return true
}

// CreateConsignmentSettlementHandler godoc
// @Summary Create a consignment settlement draft (header + lines, one tx)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements [post]
func CreateConsignmentSettlementHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermConsignmentSettle, merchantID) {
		return
	}
	var req consignmentSettlementRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	lines, periodStart, periodEnd, okParse := parseConsignmentSettlementRequest(c, req)
	if !okParse {
		return
	}
	supplierID, okSupplier := checkSettlementSupplier(c, q, req.SupplierID, merchantID)
	if !okSupplier {
		return
	}
	if !checkSettlementPeriodClash(c, q, merchantID, supplierID, periodStart, periodEnd, pgtype.UUID{}) {
		return
	}
	settlementNo, _, err := nextProcurementNo(c.Request.Context(), q, merchantID, "ST-", "st:",
		func(ds time.Time) (int64, error) {
			return q.CountSettlementsSince(c.Request.Context(), sqlcgen.CountSettlementsSinceParams{
				MerchantID: merchantID, CreatedAt: pgtype.Timestamptz{Time: ds, Valid: true},
			})
		})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	header, err := q.InsertConsignmentSettlement(c.Request.Context(), sqlcgen.InsertConsignmentSettlementParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, SupplierID: supplierID,
		SettlementNo: settlementNo, PeriodStart: periodStart, PeriodEnd: periodEnd,
		Note: pgText(req.Note), CreatedBy: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !insertConsignmentLines(c, q, header.CompanyID, header.MerchantID, header.ID, lines) {
		return
	}
	if err := q.RefreshConsignmentSettlementTotals(c.Request.Context(), header.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"id": header.ID.String(), "settlement_no": header.SettlementNo,
	}, "meta": gin.H{}})
}

// PatchConsignmentSettlementHandler godoc
// @Summary Replace a draft consignment settlement (full-replace header+lines)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param setId path string true "Settlement UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements/{setId} [patch]
func PatchConsignmentSettlementHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermConsignmentSettle, merchantID) {
		return
	}
	var req consignmentSettlementRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	header, okLoad := loadConsignmentSettlement(c, q, c.Param("setId"), merchantID)
	if !okLoad {
		return
	}
	if header.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "INVALID_STATE"})
		return
	}
	lines, periodStart, periodEnd, okParse := parseConsignmentSettlementRequest(c, req)
	if !okParse {
		return
	}
	supplierID, okSupplier := checkSettlementSupplier(c, q, req.SupplierID, merchantID)
	if !okSupplier {
		return
	}
	if !checkSettlementPeriodClash(c, q, merchantID, supplierID, periodStart, periodEnd, header.ID) {
		return
	}
	if _, err := q.UpdateConsignmentSettlementDraft(c.Request.Context(), sqlcgen.UpdateConsignmentSettlementDraftParams{
		ID: header.ID, SupplierID: supplierID,
		PeriodStart: periodStart, PeriodEnd: periodEnd, Note: pgText(req.Note),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	if err := q.DeleteConsignmentSettlementLines(c.Request.Context(), header.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	if !insertConsignmentLines(c, q, header.CompanyID, header.MerchantID, header.ID, lines) {
		return
	}
	if err := q.RefreshConsignmentSettlementTotals(c.Request.Context(), header.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	saved, err := q.GetConsignmentSettlement(c.Request.Context(), header.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"id": saved.ID.String(), "settlement_no": saved.SettlementNo,
		"total_qty": numericExact(saved.TotalQty), "total_amount": numericExact(saved.TotalAmount),
	}, "meta": gin.H{}})
}

// ListConsignmentSettlementsHandler godoc
// @Summary List consignment settlements of a merchant (paginated envelope)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param status query string false "Filter by status (draft|submitted|paid|void)"
// @Param limit query int false "Page size (default 20, max 200)"
// @Param offset query int false "Page offset (default 0)"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements [get]
func ListConsignmentSettlementsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermConsignmentSettle, merchantID) {
		return
	}
	limit, offset := paginationParamsDefault(c, 20)
	q := sqlcgen.New(TxFromContext(c))
	status := optTextValue(c.Query("status"))
	rows, err := q.ListConsignmentSettlements(c.Request.Context(), sqlcgen.ListConsignmentSettlementsParams{
		MerchantID: merchantID, Status: status, Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountConsignmentSettlements(c.Request.Context(), sqlcgen.CountConsignmentSettlementsParams{
		MerchantID: merchantID, Status: status,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, consignmentSettlementListJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// consignmentSettlementListJSON renders one LIST row — kunci persis kontrak
// Task 5 (kunci baris DIPIN, 19a #9): FE tabel P6b T4 membaca kunci ini.
func consignmentSettlementListJSON(r sqlcgen.ListConsignmentSettlementsRow) gin.H {
	return gin.H{
		"id":            r.ID.String(),
		"settlement_no": r.SettlementNo,
		"supplier_id":   r.SupplierID.String(),
		"supplier_name": r.SupplierName,
		"period_start":  dateOrNil(r.PeriodStart),
		"period_end":    dateOrNil(r.PeriodEnd),
		"total_qty":     numericExact(r.TotalQty),
		"total_amount":  numericExact(r.TotalAmount),
		"status":        r.Status,
		"submitted_at":  tsOrNil(r.SubmittedAt),
		"paid_at":       tsOrNil(r.PaidAt),
		"created_at":    tsOrNil(r.CreatedAt),
	}
}

// GetConsignmentSettlementHandler godoc
// @Summary Get one consignment settlement with its lines
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param setId path string true "Settlement UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements/{setId} [get]
func GetConsignmentSettlementHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermConsignmentSettle, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	header, okLoad := loadConsignmentSettlement(c, q, c.Param("setId"), merchantID)
	if !okLoad {
		return
	}
	lineRows, err := q.ListConsignmentSettlementLines(c.Request.Context(), header.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	createdByName, err := q.GetConsignmentSettlementCreatedByName(c.Request.Context(), header.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	lines := make([]gin.H, 0, len(lineRows))
	for _, l := range lineRows {
		lines = append(lines, gin.H{
			"item_id":    l.ItemID.String(),
			"item_code":  l.ItemCode,
			"item_name":  l.ItemName,
			"unit_code":  l.UnitCode,
			"lot_id":     uuidOrNil(l.LotID),
			"batch_no":   textOrNil(l.BatchNo),
			"qty":        numericExact(l.Qty),
			"unit_price": numericExact(l.UnitPrice),
			"amount":     numericExact(l.Amount),
		})
	}
	data := gin.H{
		"id":              header.ID.String(),
		"settlement_no":   header.SettlementNo,
		"supplier_id":     header.SupplierID.String(),
		"supplier_name":   createdByName.SupplierName,
		"period_start":    dateOrNil(header.PeriodStart),
		"period_end":      dateOrNil(header.PeriodEnd),
		"total_qty":       numericExact(header.TotalQty),
		"total_amount":    numericExact(header.TotalAmount),
		"status":          header.Status,
		"submitted_at":    tsOrNil(header.SubmittedAt),
		"paid_at":         tsOrNil(header.PaidAt),
		"created_at":      tsOrNil(header.CreatedAt),
		"note":            textOrNil(header.Note),
		"void_reason":     textOrNil(header.VoidReason),
		"created_by_name": createdByName.CreatedByName,
		"lines":           lines,
	}
	// created_by_license (plan-02 Task 8, spec R-05): SIPA AKTIF milik
	// created_by sebagai string|null — bentuk issued_by_license Task 1
	// (material_request.go), BUKAN objek receiver_license GR.
	if header.CreatedBy.Valid {
		if sipa, errS := q.GetActiveSipaByUser(c.Request.Context(), header.CreatedBy); errS == nil {
			data["created_by_license"] = sipa.LicenseNumber
		} else if !errors.Is(errS, pgx.ErrNoRows) {
			respondInternalError(c, errS)
			return
		} else {
			data["created_by_license"] = nil
		}
	} else {
		data["created_by_license"] = nil
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// consignmentStatusUpdate applies one state transition after validating it.
func consignmentStatusUpdate(c *gin.Context, q *sqlcgen.Queries, header sqlcgen.InventoryConsignmentSettlement, allowedFrom []string, to string, submittedAt, paidAt pgtype.Timestamptz, voidReason pgtype.Text) bool {
	for _, from := range allowedFrom {
		if header.Status == from {
			row, err := q.UpdateConsignmentSettlementStatus(c.Request.Context(), sqlcgen.UpdateConsignmentSettlementStatusParams{
				ID: header.ID, Status: to,
				SubmittedAt: submittedAt, PaidAt: paidAt, VoidReason: voidReason,
			})
			if err != nil {
				respondInternalError(c, err)
				return false
			}
			c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": row.ID.String(), "status": row.Status}, "meta": gin.H{}})
			return true
		}
	}
	c.JSON(http.StatusConflict, gin.H{"error": "INVALID_STATE"})
	return false
}

// loadConsignmentForMutation parses :setId and loads the settlement owned by
// the path merchant (shared by submit/paid/void/delete).
func loadConsignmentForMutation(c *gin.Context) (q *sqlcgen.Queries, header sqlcgen.InventoryConsignmentSettlement, ok bool) {
	merchantID, okID := parseUUID(c.Param("id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return nil, sqlcgen.InventoryConsignmentSettlement{}, false
	}
	if !RequirePermissionForMerchant(c, PermConsignmentSettle, merchantID) {
		return nil, sqlcgen.InventoryConsignmentSettlement{}, false
	}
	q = sqlcgen.New(TxFromContext(c))
	header, ok = loadConsignmentSettlement(c, q, c.Param("setId"), merchantID)
	return q, header, ok
}

// SubmitConsignmentSettlementHandler godoc
// @Summary Submit a draft consignment settlement (draft → submitted)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param setId path string true "Settlement UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements/{setId}/submit [post]
func SubmitConsignmentSettlementHandler(c *gin.Context) {
	q, header, ok := loadConsignmentForMutation(c)
	if !ok {
		return
	}
	consignmentStatusUpdate(c, q, header, []string{"draft"}, "submitted",
		pgtype.Timestamptz{Time: time.Now(), Valid: true}, header.PaidAt, header.VoidReason)
}

// PayConsignmentSettlementHandler godoc
// @Summary Mark a submitted settlement paid (submitted → paid)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param setId path string true "Settlement UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements/{setId}/paid [post]
func PayConsignmentSettlementHandler(c *gin.Context) {
	q, header, ok := loadConsignmentForMutation(c)
	if !ok {
		return
	}
	var req struct {
		PaidAt string `json:"paid_at"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	paidDay, errP := time.Parse("2006-01-02", req.PaidAt)
	if errP != nil {
		respondFieldErrors(c, "validation_failed", map[string]string{"paid_at": "Tanggal tidak valid"})
		return
	}
	consignmentStatusUpdate(c, q, header, []string{"submitted"}, "paid",
		header.SubmittedAt, pgtype.Timestamptz{Time: paidDay, Valid: true}, header.VoidReason)
}

// VoidConsignmentSettlementHandler godoc
// @Summary Void a draft or submitted settlement (void_reason wajib)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param setId path string true "Settlement UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements/{setId}/void [post]
func VoidConsignmentSettlementHandler(c *gin.Context) {
	q, header, ok := loadConsignmentForMutation(c)
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	if req.Reason == "" {
		respondFieldErrors(c, "validation_failed", map[string]string{"reason": "Alasan wajib diisi"})
		return
	}
	consignmentStatusUpdate(c, q, header, []string{"draft", "submitted"}, "void",
		header.SubmittedAt, header.PaidAt, pgtype.Text{String: req.Reason, Valid: true})
}

// DeleteConsignmentSettlementHandler godoc
// @Summary Delete a draft settlement (only draft; voided rows stay as trail)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param setId path string true "Settlement UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements/{setId} [delete]
func DeleteConsignmentSettlementHandler(c *gin.Context) {
	q, header, ok := loadConsignmentForMutation(c)
	if !ok {
		return
	}
	if header.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "INVALID_STATE"})
		return
	}
	if err := q.DeleteConsignmentSettlement(c.Request.Context(), header.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": header.ID.String()}, "meta": gin.H{}})
}
