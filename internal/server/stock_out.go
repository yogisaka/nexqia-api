// internal/server/stock_out.go
// Stock outbound value flows (plan 2026-10-20-inventory-17b-p2 Task 2, spec
// 2026-10-20-inventory-17b-procurement-special-cases §5, migration 000081):
// supplier returns (HPP dihitung mundur), destructions (berita acara
// narkotika) and inter-merchant transfers (HPP pengirim, dalam perjalanan).
// All balance mutations go through applyStockMove; daily numbers use
// lockDailySequence on the txDayStart business day.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermStockReturn guards supplier returns (inventory.stock.return,
// migration 000081 — HPP reversal and potential credit notes).
const PermStockReturn = "inventory.stock.return"

// PermStockDestroy guards destructions (inventory.stock.destroy,
// migration 000081 — narcotics four-eyes companion permission).
const PermStockDestroy = "inventory.stock.destroy"

// RegisterStockOutRoutes registers the outbound endpoints under the
// authenticated router group (wired in server.go right after
// RegisterProcurementRoutes).
func RegisterStockOutRoutes(rg *gin.RouterGroup) {
	rg.POST("/merchants/:id/supplier-returns", CreateSupplierReturnHandler)
	rg.GET("/merchants/:id/supplier-returns", ListSupplierReturnsHandler)
	rg.GET("/supplier-returns/:id", GetSupplierReturnHandler)
	rg.PATCH("/supplier-returns/:id", UpdateSupplierReturnHandler)
	rg.POST("/supplier-returns/:id/post", PostSupplierReturnHandler)
	rg.POST("/supplier-returns/:id/void", VoidSupplierReturnHandler)

	rg.POST("/merchants/:id/destructions", CreateDestructionHandler)
	rg.GET("/merchants/:id/destructions", ListDestructionsHandler)
	rg.GET("/destructions/:id", GetDestructionHandler)
	rg.PATCH("/destructions/:id", UpdateDestructionHandler)
	rg.POST("/destructions/:id/post", PostDestructionHandler)
	rg.POST("/destructions/:id/void", VoidDestructionHandler)

	rg.POST("/merchants/:id/inter-merchant-transfers", CreateInterMerchantTransferHandler)
	rg.GET("/merchants/:id/inter-merchant-transfers", ListInterMerchantTransfersHandler)
	rg.GET("/inter-merchant-transfers/:id", GetInterMerchantTransferHandler)
	rg.POST("/inter-merchant-transfers/:id/send", SendInterMerchantTransferHandler)
	rg.PATCH("/inter-merchant-transfers/:id/shipping",
		AccessLog("inter_merchant_transfer", "shipping-update", ":id"), UpdateInterMerchantTransferShippingHandler)
	rg.POST("/inter-merchant-transfers/:id/receive", ReceiveInterMerchantTransferHandler)
	rg.POST("/inter-merchant-transfers/:id/cancel", CancelInterMerchantTransferHandler)
	rg.DELETE("/inter-merchant-transfers/:id",
		AccessLog("inter_merchant_transfer", "delete", ":id"), DeleteInterMerchantTransferHandler)
	rg.DELETE("/destructions/:id",
		AccessLog("destruction", "delete", ":id"), DeleteDestructionHandler)

	// §5.2 #3 lot recall report — company-level (no merchant in the path).
	rg.GET("/lots/:id/recall-report", RecallReportHandler)
}

// nextOutboundNo derives the next daily document number (pola
// nextProcurementNo): lock the advisory lock for seqScope and lockKey on the
// tzMerchant-local business day, then count rows created since that day
// start. prefix carries the trailing dash; seqScope stays dash-free.
func nextOutboundNo(ctx context.Context, q *sqlcgen.Queries, tzMerchant, lockKey pgtype.UUID, prefix, seqScope string, countFn func(time.Time) (int64, error)) (string, error) {
	loc, err := merchantLocation(ctx, q, tzMerchant)
	if err != nil {
		return "", err
	}
	dayStart, err := txDayStart(ctx, q, loc)
	if err != nil {
		return "", err
	}
	if err := lockDailySequence(ctx, q, lockKey, seqScope, dayStart); err != nil {
		return "", err
	}
	n, err := countFn(dayStart)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%s-%04d", prefix, dayStart.Format("20060102"), n+1), nil
}

// outboundLine is one parsed draft line, shared by the three document kinds
// (status doubles as destruction from_status).
type outboundLine struct {
	ItemID   pgtype.UUID
	LotID    pgtype.UUID
	Source   string
	Status   string
	BaseQty  pgtype.Numeric
	UnitCost pgtype.Numeric
	// Serial numbers (spec 17b §6.2 #2): required for track_serial items on
	// outbound documents.
	SerialIDs []string
}

// validateOutboundLot loads the lot and pins it to the item (400 otherwise).
func validateOutboundLot(c *gin.Context, q *sqlcgen.Queries, itemID, lotID pgtype.UUID) (sqlcgen.InventoryLot, bool) {
	lot, err := q.GetLotByID(c.Request.Context(), lotID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && lot.ItemID != itemID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid lot_id"})
		return sqlcgen.InventoryLot{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryLot{}, false
	}
	return lot, true
}

// loadPostedMoves reads the positive stock moves a posted document wrote, in
// write order — the reversal source for void (the sqlc queries predate this
// read-back need). moveType filters to the document's own move type.
type postedMoveRow struct {
	ID         pgtype.UUID
	LocationID pgtype.UUID
	ItemID     pgtype.UUID
	LotID      pgtype.UUID
	Source     string
	Status     string
	Quantity   pgtype.Numeric
	UnitCost   pgtype.Numeric
}

func loadPostedMoves(c *gin.Context, moveType string, refID pgtype.UUID) ([]postedMoveRow, bool) {
	rows, err := TxFromContext(c).Query(c.Request.Context(), `
		SELECT id, location_id, item_id, lot_id, source, status, quantity, unit_cost
		FROM inventory.stock_move
		WHERE ref_type = $1 AND ref_id = $2 AND move_type = $3
		ORDER BY created_at, id`, moveType, refID, moveType)
	if err != nil {
		respondInternalError(c, err)
		return nil, false
	}
	defer rows.Close()
	out := []postedMoveRow{}
	for rows.Next() {
		var m postedMoveRow
		if err := rows.Scan(&m.ID, &m.LocationID, &m.ItemID, &m.LotID,
			&m.Source, &m.Status, &m.Quantity, &m.UnitCost); err != nil {
			respondInternalError(c, err)
			return nil, false
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		respondInternalError(c, err)
		return nil, false
	}
	return out, true
}

// §5.2 #1 supplier returns.

func supplierReturnLineJSON(l sqlcgen.ListSupplierReturnLinesRow) gin.H {
	return gin.H{
		"id":        l.ID.String(),
		"item_id":   l.ItemID.String(),
		"lot_id":    l.LotID.String(),
		"source":    l.Source,
		"base_qty":  numericExact(l.BaseQty),
		"unit_cost": numericExact(l.UnitCost),
		// Kolom cetak Surat Jalan Retur (R-04a, plan-02 Task 7).
		"item_name":   l.ItemName,
		"batch_no":    l.BatchNo,
		"expiry_date": dateOrNil(l.ExpiryDate),
		"unit_name":   textOrNil(l.UnitName),
		"drug_class":  textOrNil(l.DrugClass),
	}
}

func supplierReturnJSON(r sqlcgen.InventorySupplierReturn, lines []sqlcgen.ListSupplierReturnLinesRow) gin.H {
	out := gin.H{
		"id":               r.ID.String(),
		"merchant_id":      r.MerchantID.String(),
		"supplier_id":      r.SupplierID.String(),
		"return_no":        r.ReturnNo,
		"status":           r.Status,
		"reason":           r.Reason,
		"note":             textOrNil(r.Note),
		"ref_invoice_no":   textOrNil(r.RefInvoiceNo),
		"ref_invoice_date": dateOrNil(r.RefInvoiceDate),
		"posted_at":        tsOrNil(r.PostedAt),
		"posted_by":        uuidOrNil(r.PostedBy),
		"void_reason":      textOrNil(r.VoidReason),
		"created_at":       tsOrNil(r.CreatedAt),
		"row_version":      r.RowVersion,
	}
	if lines != nil {
		rendered := make([]gin.H, 0, len(lines))
		for _, l := range lines {
			rendered = append(rendered, supplierReturnLineJSON(l))
		}
		out["lines"] = rendered
	}
	return out
}

type supplierReturnLineRequest struct {
	ItemID   string  `json:"item_id" binding:"required"`
	LotID    string  `json:"lot_id" binding:"required"`
	Source   string  `json:"source" binding:"required"`
	BaseQty  string  `json:"base_qty" binding:"required"`
	UnitCost *string `json:"unit_cost"`
	// Serial numbers (spec 17b §6.2 #2): required for track_serial items.
	SerialIDs []string `json:"serial_ids"`
}

type supplierReturnRequest struct {
	SupplierID string `json:"supplier_id" binding:"required"`
	Reason     string `json:"reason" binding:"required"`
	Note       string `json:"note"`
	// R-04a: acuan faktur asal (opsional, draft saja). "" = NULL.
	RefInvoiceNo   *string                     `json:"ref_invoice_no"`
	RefInvoiceDate *string                     `json:"ref_invoice_date"`
	Lines          []supplierReturnLineRequest `json:"lines" binding:"required,min=1,dive"`
	RowVersion     int64                       `json:"row_version"`
}

// parseRefInvoice validates the optional ref_invoice_* draft fields
// (spec R-04a): "" = NULL, ref_invoice_no maks 60 karakter, ref_invoice_date
// harus YYYY-MM-DD. ok=false when the response is already written.
func parseRefInvoice(c *gin.Context, reqNo, reqDate *string) (pgtype.Text, pgtype.Date, bool) {
	var no pgtype.Text
	var date pgtype.Date
	if reqNo != nil {
		trimmed := strings.TrimSpace(*reqNo)
		if trimmed == "" {
			no = pgtype.Text{}
		} else {
			if len(trimmed) > 60 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "ref_invoice_no maksimal 60 karakter"})
				return no, date, false
			}
			no = pgtype.Text{String: trimmed, Valid: true}
		}
	}
	if reqDate != nil {
		trimmed := strings.TrimSpace(*reqDate)
		if trimmed == "" {
			date = pgtype.Date{}
		} else {
			t, err := time.Parse("2006-01-02", trimmed)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "ref_invoice_date harus YYYY-MM-DD"})
				return no, date, false
			}
			date = pgtype.Date{Time: t, Valid: true}
		}
	}
	return no, date, true
}

// appendSupplierReturnCompliance overlays the Surat Jalan Retur print keys
// (spec R-04a, plan-02 Task 7, pola appendDestructionCompliance):
// supplier_name + supplier_address (join supplier) and created_by_name (nama
// lengkap) + created_by_license (SIPA aktif petugas pembuat, string|null —
// bentuk sama dengan issued_by_license, GetActiveSipaByUser). Writes the
// response on failure.
func appendSupplierReturnCompliance(c *gin.Context, q *sqlcgen.Queries, r sqlcgen.InventorySupplierReturn, out gin.H) bool {
	ctx := c.Request.Context()
	det, err := q.GetSupplierReturnDetail(ctx, r.ID)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	out["supplier_name"] = det.SupplierName
	out["supplier_address"] = textOrNil(det.SupplierAddress)
	// SIPA AKTIF petugas pembuat (null bila tidak ada — pola
	// issued_by_license material_request.go).
	if r.CreatedBy.Valid {
		out["created_by_name"] = det.CreatedByName
		if sipa, errS := q.GetActiveSipaByUser(ctx, r.CreatedBy); errS == nil {
			out["created_by_license"] = sipa.LicenseNumber
		} else if !errors.Is(errS, pgx.ErrNoRows) {
			respondInternalError(c, errS)
			return false
		} else {
			out["created_by_license"] = nil
		}
	} else {
		out["created_by_name"] = nil
		out["created_by_license"] = nil
	}
	return true
}

// parseSupplierReturnLines validates the draft lines and prefills each
// unit_cost from the lot's last receipt move when not supplied (spec §5.2 #1;
// editable — an explicit unit_cost wins). ok=false when the response is
// already written.
func parseSupplierReturnLines(c *gin.Context, q *sqlcgen.Queries, reqLines []supplierReturnLineRequest) ([]outboundLine, bool) {
	lines := make([]outboundLine, 0, len(reqLines))
	for _, lr := range reqLines {
		itemID, ok1 := parseUUID(lr.ItemID)
		lotID, ok2 := parseUUID(lr.LotID)
		if !ok1 || !ok2 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid line reference"})
			return nil, false
		}
		if lr.Source != "purchase" && lr.Source != "consignment" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source"})
			return nil, false
		}
		if _, okL := validateOutboundLot(c, q, itemID, lotID); !okL {
			return nil, false
		}
		baseQty, err := numericOrZero(lr.BaseQty)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid base_qty"})
			return nil, false
		}
		if milli, errM := numericToMilli(baseQty); errM != nil || milli <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid base_qty"})
			return nil, false
		}
		var unitCost pgtype.Numeric
		if lr.UnitCost != nil && strings.TrimSpace(*lr.UnitCost) != "" {
			var errN error
			if unitCost, errN = numericOrZero(*lr.UnitCost); errN != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid unit_cost"})
				return nil, false
			}
		} else {
			last, errC := q.LastReceiptUnitCost(c.Request.Context(), lotID)
			if errors.Is(errC, pgx.ErrNoRows) {
				unitCost = pgtype.Numeric{Int: big.NewInt(0), Valid: true}
			} else if errC != nil {
				respondInternalError(c, errC)
				return nil, false
			} else {
				unitCost = last
			}
		}
		lines = append(lines, outboundLine{
			ItemID: itemID, LotID: lotID, Source: lr.Source,
			BaseQty: baseQty, UnitCost: unitCost, SerialIDs: lr.SerialIDs,
		})
	}
	return lines, true
}

// insertSupplierReturnLines replaces the draft's lines (delete + insert).
func insertSupplierReturnLines(c *gin.Context, q *sqlcgen.Queries, r sqlcgen.InventorySupplierReturn, lines []outboundLine) bool {
	if err := q.DeleteSupplierReturnLines(c.Request.Context(), r.ID); err != nil {
		respondInternalError(c, err)
		return false
	}
	for _, l := range lines {
		if _, err := q.InsertSupplierReturnLine(c.Request.Context(), sqlcgen.InsertSupplierReturnLineParams{
			CompanyID: r.CompanyID, MerchantID: r.MerchantID, ReturnID: r.ID,
			ItemID: l.ItemID, LotID: l.LotID, Source: l.Source,
			BaseQty: l.BaseQty, UnitCost: l.UnitCost, CreatedBy: AuthUserID(c),
		}); err != nil {
			respondInternalError(c, err)
			return false
		}
	}
	return true
}

// loadSupplierReturn fetches a live return and checks PermStockReturn at its
// merchant. Writes 400/403/404 and returns false on failure.
func loadSupplierReturn(c *gin.Context, q *sqlcgen.Queries, rawID string) (sqlcgen.InventorySupplierReturn, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.InventorySupplierReturn{}, false
	}
	r, err := q.GetSupplierReturnByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "supplier return not found"})
		return sqlcgen.InventorySupplierReturn{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventorySupplierReturn{}, false
	}
	if !RequirePermissionForMerchant(c, PermStockReturn, r.MerchantID) {
		return sqlcgen.InventorySupplierReturn{}, false
	}
	return r, true
}

// CreateSupplierReturnHandler godoc
// @Summary Create a supplier-return draft (unit_cost prefilled from the lot's last receipt)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body supplierReturnRequest true "Return draft"
// @Success 201 {object} apiResponse
// @Router /merchants/{id}/supplier-returns [post]
func CreateSupplierReturnHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockReturn, merchantID) {
		return
	}
	var req supplierReturnRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	supplierID, okS := parseUUID(req.SupplierID)
	if !okS {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid supplier_id"})
		return
	}
	if _, err := q.GetSupplierByID(c.Request.Context(), supplierID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid supplier_id"})
		} else {
			respondInternalError(c, err)
		}
		return
	}
	lines, okP := parseSupplierReturnLines(c, q, req.Lines)
	if !okP {
		return
	}
	// R-04a: validasi acuan faktur sebelum tulis apa pun (constraint global 2).
	refNo, refDate, okRef := parseRefInvoice(c, req.RefInvoiceNo, req.RefInvoiceDate)
	if !okRef {
		return
	}
	returnNo, errN := nextOutboundNo(c.Request.Context(), q, merchantID, merchantID, "SRET-", "sret:",
		func(day time.Time) (int64, error) {
			return q.CountSupplierReturnsSince(c.Request.Context(), sqlcgen.CountSupplierReturnsSinceParams{
				MerchantID: merchantID, CreatedAt: pgtype.Timestamptz{Time: day, Valid: true},
			})
		})
	if errN != nil {
		respondInternalError(c, errN)
		return
	}
	r, err := q.InsertSupplierReturn(c.Request.Context(), sqlcgen.InsertSupplierReturnParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		SupplierID: supplierID, ReturnNo: returnNo,
		Reason: req.Reason, Note: pgText(req.Note), CreatedBy: AuthUserID(c),
		RefInvoiceNo: refNo, RefInvoiceDate: refDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !insertSupplierReturnLines(c, q, r, lines) {
		return
	}
	// Serial enforcement (spec 17b §6.2 #2): track_serial items on the
	// return flip their serials to returned with the document as ref; the
	// document has no single location, so each serial's registered location
	// is enforced.
	if !enforceOutboundSerials(c, q, r.MerchantID, pgtype.UUID{}, lines, "returned", stockRef{RefType: "supplier_return", RefID: r.ID}) {
		return
	}
	saved, err := q.ListSupplierReturnLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	body := gin.H{"data": supplierReturnJSON(r, saved), "meta": gin.H{}}
	if !appendSupplierReturnCompliance(c, q, r, body["data"].(gin.H)) {
		return
	}
	c.JSON(http.StatusCreated, body)
}

// ListSupplierReturnsHandler godoc
// @Summary List a merchant's supplier returns
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/supplier-returns [get]
func ListSupplierReturnsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockReturn, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Dual-shape (plan 2026-12-05-gudang-p1a-api-list-stok Task 4): no
	// limit/offset → the legacy response, unchanged.
	if c.Query("limit") == "" && c.Query("offset") == "" {
		rows, err := q.ListSupplierReturns(c.Request.Context(), merchantID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data := make([]gin.H, 0, len(rows))
		for _, r := range rows {
			data = append(data, supplierReturnJSON(r, nil))
		}
		c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
		return
	}
	filters := sqlcgen.CountSupplierReturnsParams{MerchantID: merchantID}
	filters.Status = nargQueryText(c, "status")
	filters.Q = nargQueryText(c, "q")
	filters.Source = nargQueryText(c, "source")
	limit, offset := paginationParamsDefault(c, 20)
	rows, err := q.ListSupplierReturnsPaged(c.Request.Context(), sqlcgen.ListSupplierReturnsPagedParams{
		MerchantID: filters.MerchantID,
		Status:     filters.Status,
		Q:          filters.Q,
		Source:     filters.Source,
		Limit:      pgtype.Int4{Int32: limit, Valid: true},
		Offset:     pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountSupplierReturns(c.Request.Context(), filters)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, supplierReturnListRowJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// supplierReturnListRowJSON renders the paged list row (mockup V10 kolom
// Baris/Nilai: line_count + total_value agregat per retur).
func supplierReturnListRowJSON(r sqlcgen.ListSupplierReturnsPagedRow) gin.H {
	out := gin.H{
		"id":            r.ID.String(),
		"merchant_id":   r.MerchantID.String(),
		"supplier_id":   r.SupplierID.String(),
		"return_no":     r.ReturnNo,
		"status":        r.Status,
		"reason":        r.Reason,
		"note":          textOrNil(r.Note),
		"posted_at":     tsOrNil(r.PostedAt),
		"posted_by":     uuidOrNil(r.PostedBy),
		"void_reason":   textOrNil(r.VoidReason),
		"created_at":    tsOrNil(r.CreatedAt),
		"row_version":   r.RowVersion,
		"supplier_name": r.SupplierName,
		"line_count":    r.LineCount,
		"total_value":   numericExact(r.TotalValue),
	}
	return out
}

// GetSupplierReturnHandler godoc
// @Summary Fetch one supplier return with its lines
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Return UUID"
// @Success 200 {object} apiResponse
// @Router /supplier-returns/{id} [get]
func GetSupplierReturnHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadSupplierReturn(c, q, c.Param("id"))
	if !ok {
		return
	}
	lines, err := q.ListSupplierReturnLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := gin.H{"data": supplierReturnJSON(r, lines), "meta": gin.H{}}
	if !appendSupplierReturnCompliance(c, q, r, out["data"].(gin.H)) {
		return
	}
	c.JSON(http.StatusOK, out)
}

// UpdateSupplierReturnHandler godoc
// @Summary Replace a draft supplier return (header + full line replace)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Return UUID"
// @Param request body supplierReturnRequest true "Return draft"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /supplier-returns/{id} [patch]
func UpdateSupplierReturnHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadSupplierReturn(c, q, c.Param("id"))
	if !ok {
		return
	}
	if r.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "return is not editable"})
		return
	}
	// Merge Patch (RFC 7396, plan P3b kontrak (d)): decode the body twice —
	// into the full draft request and the raw key set — so omitted keys keep
	// the stored value and JSON null clears the field. note + ref_invoice_*
	// (R-04a) are clearable; null on any other registered field → 400
	// fields.<f>.
	raw, errR := c.GetRawData()
	if errR != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errR.Error()})
		return
	}
	var req supplierReturnRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawFields); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// R-04a (plan-02 Task 7): acuan faktur asal boleh dikosongkan — null ATAU
	// "" = NULL; omit → pertahankan (Merge Patch, pola note).
	clearable := map[string]bool{"note": true, "ref_invoice_no": true, "ref_invoice_date": true}
	badFields := map[string]string{}
	for k, v := range rawFields {
		if string(v) == "null" && !clearable[k] {
			badFields[k] = "Tidak dapat dikosongkan"
		}
	}
	if len(badFields) > 0 {
		respondFieldErrors(c, "validation_failed", badFields)
		return
	}
	if len(req.Lines) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	noteSet := false
	noteVal := pgText(req.Note)
	if rawNote, okN := rawFields["note"]; okN {
		noteSet = true
		if string(rawNote) == "null" {
			noteVal = pgtype.Text{}
		}
	}
	if req.RowVersion <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "row_version is required"})
		return
	}
	if req.RowVersion != int64(r.RowVersion) {
		c.JSON(http.StatusConflict, gin.H{"error": "return changed, reload"})
		return
	}
	supplierID, okS := parseUUID(req.SupplierID)
	if !okS {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid supplier_id"})
		return
	}
	if _, err := q.GetSupplierByID(c.Request.Context(), supplierID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid supplier_id"})
		} else {
			respondInternalError(c, err)
		}
		return
	}
	lines, okP := parseSupplierReturnLines(c, q, req.Lines)
	if !okP {
		return
	}
	// R-04a: acuan faktur — omit → pertahankan; null ATAU "" → NULL; nilai
	// divalidasi (tanggal YYYY-MM-DD, no maks 60) SEBELUM tulis apa pun.
	refNo, refNoSet := pgtype.Text{}, false
	refDate, refDateSet := pgtype.Date{}, false
	if _, present := rawFields["ref_invoice_no"]; present {
		vNo, _, okV := parseRefInvoice(c, req.RefInvoiceNo, nil)
		if !okV {
			return
		}
		refNo, refNoSet = vNo, true
	}
	if _, present := rawFields["ref_invoice_date"]; present {
		_, vDate, okV := parseRefInvoice(c, nil, req.RefInvoiceDate)
		if !okV {
			return
		}
		refDate, refDateSet = vDate, true
	}
	updated, err := q.UpdateSupplierReturnDraft(c.Request.Context(), sqlcgen.UpdateSupplierReturnDraftParams{
		SupplierID: supplierID, Reason: req.Reason, Note: noteVal, NoteSet: noteSet,
		RefInvoiceNo: refNo, RefNoSet: refNoSet,
		RefInvoiceDate: refDate, RefDateSet: refDateSet,
		UpdatedBy: AuthUserID(c), ReturnID: r.ID, ExpectedRowVersion: r.RowVersion,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "return changed, reload"})
			return
		}
		respondInternalError(c, err)
		return
	}
	if !insertSupplierReturnLines(c, q, updated, lines) {
		return
	}
	saved, err := q.ListSupplierReturnLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	body := gin.H{"data": supplierReturnJSON(updated, saved), "meta": gin.H{}}
	if !appendSupplierReturnCompliance(c, q, updated, body["data"].(gin.H)) {
		return
	}
	c.JSON(http.StatusOK, body)
}

// allocation is one locked draw from a balance row.
type allocation struct {
	LocationID pgtype.UUID
	SupplierID pgtype.UUID
	Milli      int64
}

// lockReturnAllocation locks every available balance row of lot+source and
// splits baseQty across them oldest-receipt-first (spec §5.2 #1). 409
// insufficient stock when the total falls short; ok=false then. Consignment
// draws keep the balance's supplier dimension (amendment 2026-10-21).
func lockReturnAllocation(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, l outboundLine) ([]allocation, bool) {
	rows, err := q.LockAvailableByLot(c.Request.Context(), sqlcgen.LockAvailableByLotParams{
		MerchantID: merchantID, LotID: l.LotID, Source: l.Source,
	})
	if err != nil {
		respondInternalError(c, err)
		return nil, false
	}
	needMilli, errN := numericToMilli(l.BaseQty)
	if errN != nil {
		respondInternalError(c, errN)
		return nil, false
	}
	var total int64
	allocs := make([]allocation, 0, len(rows))
	for _, row := range rows {
		m, errM := numericToMilli(row.Quantity)
		if errM != nil {
			respondInternalError(c, errM)
			return nil, false
		}
		var supplierID pgtype.UUID
		if l.Source == "consignment" {
			supplierID, err = balanceSupplierByID(c.Request.Context(), TxFromContext(c), merchantID, row.ID)
			if err != nil {
				respondInternalError(c, err)
				return nil, false
			}
		}
		allocs = append(allocs, allocation{LocationID: row.LocationID, SupplierID: supplierID, Milli: m})
		total += m
	}
	if total < needMilli {
		c.JSON(http.StatusConflict, gin.H{"error": "insufficient stock"})
		return nil, false
	}
	return allocs, true
}

// PostSupplierReturnHandler godoc
// @Summary Post a draft supplier return (supplier_return moves + HPP reversal)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Return UUID"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /supplier-returns/{id}/post [post]
func PostSupplierReturnHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadSupplierReturn(c, q, c.Param("id"))
	if !ok {
		return
	}
	if r.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "return is not draft"})
		return
	}
	lines, err := q.ListSupplierReturnLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Guard every line first: allocate across the locked available balances.
	type returnPlan struct {
		Line      sqlcgen.ListSupplierReturnLinesRow
		Allocs    []allocation
		NeedMilli int64
	}
	plans := make([]returnPlan, 0, len(lines))
	for _, l := range lines {
		allocs, okA := lockReturnAllocation(c, q, r.MerchantID, outboundLine{
			LotID: l.LotID, Source: l.Source, BaseQty: l.BaseQty,
		})
		if !okA {
			return
		}
		milli, _ := numericToMilli(l.BaseQty)
		plans = append(plans, returnPlan{Line: l, Allocs: allocs, NeedMilli: milli})
	}
	// Moves follow the merchant's business day (txDayStart), not UTC now.
	loc, err := merchantLocation(c.Request.Context(), q, r.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moveDate, err := txDayStart(c.Request.Context(), q, loc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, p := range plans {
		// HPP reversal is once per line with the line total (not per move).
		if p.Line.Source == "purchase" {
			if _, err := q.ReverseReceiptMovingAverage(c.Request.Context(), sqlcgen.ReverseReceiptMovingAverageParams{
				CompanyID: r.CompanyID, MerchantID: r.MerchantID, ItemID: p.Line.ItemID,
				UnitCost: p.Line.UnitCost, BaseQty: p.Line.BaseQty,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		remaining := p.NeedMilli
		for _, a := range p.Allocs {
			if remaining == 0 {
				break
			}
			take := a.Milli
			if take > remaining {
				take = remaining
			}
			remaining -= take
			// Saldo 0 ikut ter-lock (LockAvailableByLot tanpa filter qty) —
			// move 0-unit melanggar CHECK (quantity <> 0). Lewati (bug E2E
			// dev 2026-12-10: retur lot dengan saldo kosong tersebar → 500).
			if take == 0 {
				continue
			}
			if _, err := applyStockMove(c.Request.Context(), q, r.MerchantID, r.CompanyID, AuthUserID(c), stockMoveInput{
				Key:      stockKey{LocationID: a.LocationID, LotID: p.Line.LotID, Source: p.Line.Source, Status: "available", SupplierID: a.SupplierID},
				ItemID:   p.Line.ItemID,
				Qty:      numericFromMilli(-take),
				UnitCost: p.Line.UnitCost,
				MoveType: "supplier_return",
				RefType:  "supplier_return",
				RefID:    r.ID,
				Reason:   r.Reason,
				MoveDate: moveDate,
			}); err != nil {
				if !respondStockError(c, err) {
					respondInternalError(c, err)
				}
				return
			}
		}
	}
	posted, err := q.MarkSupplierReturnPosted(c.Request.Context(), sqlcgen.MarkSupplierReturnPostedParams{
		PostedBy: AuthUserID(c), ReturnID: r.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "return is not draft"})
			return
		}
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListSupplierReturnLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	body := gin.H{"data": supplierReturnJSON(posted, saved), "meta": gin.H{}}
	if !appendSupplierReturnCompliance(c, q, posted, body["data"].(gin.H)) {
		return
	}
	c.JSON(http.StatusOK, body)
}

type voidOutboundRequest struct {
	Reason string `json:"reason"`
}

// VoidSupplierReturnHandler godoc
// @Summary Void a posted supplier return (reversal moves + HPP re-applied)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Return UUID"
// @Param request body voidOutboundRequest true "Void reason"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /supplier-returns/{id}/void [post]
func VoidSupplierReturnHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadSupplierReturn(c, q, c.Param("id"))
	if !ok {
		return
	}
	if r.Status != "posted" {
		c.JSON(http.StatusConflict, gin.H{"error": "return is not posted"})
		return
	}
	var req voidOutboundRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "void reason required"})
		return
	}
	moves, okM := loadPostedMoves(c, "supplier_return", r.ID)
	if !okM {
		return
	}
	// Every allocated portion must still be on hand (pola void GR); a
	// consignment return locks the balance with its supplier dimension
	// (amendment 2026-10-21).
	for _, m := range moves {
		var supplierID pgtype.UUID
		if m.Source == "consignment" {
			sup, errS := balanceSupplierAtSlot(c.Request.Context(), TxFromContext(c),
				r.MerchantID, m.LocationID, m.LotID, m.Source, "available")
			if errors.Is(errS, errConsignmentSupplierAmbiguous) {
				c.JSON(http.StatusConflict, gin.H{"error": "consignment supplier ambiguous"})
				return
			}
			if errS != nil {
				respondInternalError(c, errS)
				return
			}
			supplierID = sup
		}
		row, err := q.LockStockBalance(c.Request.Context(), sqlcgen.LockStockBalanceParams{
			MerchantID: r.MerchantID, LocationID: m.LocationID,
			LotID: m.LotID, Source: m.Source, Status: "available",
			SupplierID: supplierID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "returned stock was already used"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		balMilli, errB := numericToMilli(row.Quantity)
		moveMilli, errM := numericToMilli(m.Quantity)
		if errB != nil || errM != nil {
			respondInternalError(c, errors.New("balance quantity outside numeric(14,3) scale"))
			return
		}
		if balMilli < moveMilli {
			c.JSON(http.StatusConflict, gin.H{"error": "returned stock was already used"})
			return
		}
	}
	// Re-apply the HPP the posting reversed, once per line.
	lines, err := q.ListSupplierReturnLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, l := range lines {
		if l.Source != "purchase" {
			continue
		}
		if _, err := q.ApplyReceiptMovingAverage(c.Request.Context(), sqlcgen.ApplyReceiptMovingAverageParams{
			CompanyID: r.CompanyID, MerchantID: r.MerchantID, ItemID: l.ItemID,
			UnitCost: l.UnitCost, BaseQty: l.BaseQty,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	// Reversal moves follow the merchant's business day (txDayStart).
	retLoc, err := merchantLocation(c.Request.Context(), q, r.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moveDate, err := txDayStart(c.Request.Context(), q, retLoc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, m := range moves {
		var supplierID pgtype.UUID
		if m.Source == "consignment" {
			sup, errS := balanceSupplierAtSlot(c.Request.Context(), TxFromContext(c),
				r.MerchantID, m.LocationID, m.LotID, m.Source, "available")
			if errors.Is(errS, errConsignmentSupplierAmbiguous) {
				c.JSON(http.StatusConflict, gin.H{"error": "consignment supplier ambiguous"})
				return
			}
			if errS != nil {
				respondInternalError(c, errS)
				return
			}
			supplierID = sup
		}
		if _, err := applyStockMove(c.Request.Context(), q, r.MerchantID, r.CompanyID, AuthUserID(c), stockMoveInput{
			Key:        stockKey{LocationID: m.LocationID, LotID: m.LotID, Source: m.Source, Status: "available", SupplierID: supplierID},
			ItemID:     m.ItemID,
			Qty:        negateNumeric(m.Quantity), // the posted move was negative
			UnitCost:   m.UnitCost,
			MoveType:   "reversal",
			RefType:    "supplier_return",
			RefID:      r.ID,
			ReversalOf: m.ID,
			Reason:     req.Reason,
			MoveDate:   moveDate,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	voided, err := q.MarkSupplierReturnVoid(c.Request.Context(), sqlcgen.MarkSupplierReturnVoidParams{
		VoidReason: req.Reason, UpdatedBy: AuthUserID(c), ReturnID: r.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "return is not posted"})
			return
		}
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListSupplierReturnLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	body := gin.H{"data": supplierReturnJSON(voided, saved), "meta": gin.H{}}
	if !appendSupplierReturnCompliance(c, q, voided, body["data"].(gin.H)) {
		return
	}
	c.JSON(http.StatusOK, body)
}

// §5.2 #2 destructions.

func destructionLineJSON(l sqlcgen.InventoryDestructionLine) gin.H {
	return gin.H{
		"id":          l.ID.String(),
		"item_id":     l.ItemID.String(),
		"lot_id":      l.LotID.String(),
		"source":      l.Source,
		"from_status": l.FromStatus,
		"base_qty":    numericExact(l.BaseQty),
	}
}

// destructionWitness is one saksi of the berita acara. Legacy rows/payloads
// store plain name strings (P3b T5 kontrak (b)); new payloads carry the full
// object {name, role, institution, license_no}.
type destructionWitness struct {
	Name        string `json:"name"`
	Role        string `json:"role"`
	Institution string `json:"institution"`
	LicenseNo   string `json:"license_no"`
}

// UnmarshalJSON accepts BOTH shapes: a bare "Nama" string (legacy) and the
// object form. The response always renders objects.
func (w *destructionWitness) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var name string
		if err := json.Unmarshal(b, &name); err != nil {
			return err
		}
		w.Name = name
		return nil
	}
	type alias destructionWitness
	return json.Unmarshal(b, (*alias)(w))
}

// destructionWitnesses decodes the stored jsonb witness array (legacy string
// entries become objects with only the name).
func destructionWitnesses(raw []byte) []destructionWitness {
	out := []destructionWitness{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func destructionJSON(d sqlcgen.InventoryDestruction, lines []sqlcgen.InventoryDestructionLine) gin.H {
	out := gin.H{
		"id":             d.ID.String(),
		"merchant_id":    d.MerchantID.String(),
		"location_id":    d.LocationID.String(),
		"occurred_on":    dateText(d.OccurredOn),
		"destruction_no": d.DestructionNo,
		"method":         d.Method,
		"witnesses":      destructionWitnesses(d.Witnesses),
		"status":         d.Status,
		"note":           textOrNil(d.Note),
		"posted_at":      tsOrNil(d.PostedAt),
		"posted_by":      uuidOrNil(d.PostedBy),
		"void_reason":    textOrNil(d.VoidReason),
		"created_at":     tsOrNil(d.CreatedAt),
		"row_version":    d.RowVersion,
	}
	if lines != nil {
		rendered := make([]gin.H, 0, len(lines))
		for _, l := range lines {
			rendered = append(rendered, destructionLineJSON(l))
		}
		out["lines"] = rendered
	}
	return out
}

// destructionListRowJSON renders a paged list row (mockup V11
// 2026-12-05-gudang-menu-review-shot-v12b :7690): kolom Item · Lot = baris
// pertama (nama + bets + ED), Qty = base_qty baris pertama + satuan dasar,
// line_count agregat. Kolom dasar = destructionJSON minus lines.
func destructionListRowJSON(r sqlcgen.ListDestructionsPagedRow, today time.Time) gin.H {
	out := gin.H{
		"id":             r.ID.String(),
		"merchant_id":    r.MerchantID.String(),
		"location_id":    r.LocationID.String(),
		"occurred_on":    dateText(r.OccurredOn),
		"destruction_no": r.DestructionNo,
		"method":         r.Method,
		"witnesses":      destructionWitnesses(r.Witnesses),
		"status":         r.Status,
		"note":           textOrNil(r.Note),
		"posted_at":      tsOrNil(r.PostedAt),
		"posted_by":      uuidOrNil(r.PostedBy),
		"void_reason":    textOrNil(r.VoidReason),
		"created_at":     tsOrNil(r.CreatedAt),
		"row_version":    r.RowVersion,
		"line_count":     r.LineCount,
		// Baris pertama (LATERAL ORDER created_at) — kosong bila tanpa baris.
		"first_item_name":   r.FirstItemName,
		"first_batch_no":    r.FirstBatchNo,
		"first_expiry_date": dateOrNil(r.FirstExpiryDate),
		"first_base_qty":    numericOrNil(r.FirstBaseQty),
		"first_unit_code":   textOrNil(r.FirstUnitCode),
	}
	// first_exp_days = expiry_date − hari transaksi merchant (pola exp_days
	// saldo, 19a #9) — dipakai chip ED kritikal ≤ 30 hari di daftar.
	if r.FirstExpiryDate.Valid {
		ty, tm, td := today.Date()
		dy, dm, dd := r.FirstExpiryDate.Time.In(today.Location()).Date()
		t0 := time.Date(ty, tm, td, 0, 0, 0, 0, today.Location())
		d0 := time.Date(dy, dm, dd, 0, 0, 0, 0, today.Location())
		out["first_exp_days"] = int(d0.Sub(t0).Hours() / 24)
	}
	return out
}

type destructionLineRequest struct {
	ItemID     string `json:"item_id" binding:"required"`
	LotID      string `json:"lot_id" binding:"required"`
	Source     string `json:"source" binding:"required"`
	FromStatus string `json:"from_status" binding:"required"`
	BaseQty    string `json:"base_qty" binding:"required"`
	// Serial numbers (spec 17b §6.2 #2): required for track_serial items.
	SerialIDs []string `json:"serial_ids"`
}

type destructionRequest struct {
	LocationID string                   `json:"location_id" binding:"required"`
	OccurredOn string                   `json:"occurred_on" binding:"required"`
	Method     string                   `json:"method" binding:"required"`
	Witnesses  []destructionWitness     `json:"witnesses"`
	Note       string                   `json:"note"`
	Lines      []destructionLineRequest `json:"lines" binding:"required,min=1,dive"`
	RowVersion int64                    `json:"row_version"`
}

// parseDestructionLines validates the draft lines (source and from_status
// follow the migration CHECKs, 000081). ok=false when the response is
// already written.
func parseDestructionLines(c *gin.Context, q *sqlcgen.Queries, reqLines []destructionLineRequest) ([]outboundLine, bool) {
	lines := make([]outboundLine, 0, len(reqLines))
	for _, lr := range reqLines {
		itemID, ok1 := parseUUID(lr.ItemID)
		lotID, ok2 := parseUUID(lr.LotID)
		if !ok1 || !ok2 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid line reference"})
			return nil, false
		}
		switch lr.Source {
		case "purchase", "program", "grant", "consignment":
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source"})
			return nil, false
		}
		switch lr.FromStatus {
		case "available", "quarantine", "damaged":
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from_status"})
			return nil, false
		}
		if _, okL := validateOutboundLot(c, q, itemID, lotID); !okL {
			return nil, false
		}
		baseQty, err := numericOrZero(lr.BaseQty)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid base_qty"})
			return nil, false
		}
		if milli, errM := numericToMilli(baseQty); errM != nil || milli <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid base_qty"})
			return nil, false
		}
		lines = append(lines, outboundLine{
			ItemID: itemID, LotID: lotID, Source: lr.Source,
			Status: lr.FromStatus, BaseQty: baseQty, SerialIDs: lr.SerialIDs,
		})
	}
	return lines, true
}

// insertDestructionLines replaces the draft's lines (delete + insert).
func insertDestructionLines(c *gin.Context, q *sqlcgen.Queries, d sqlcgen.InventoryDestruction, lines []outboundLine) bool {
	if err := q.DeleteDestructionLines(c.Request.Context(), d.ID); err != nil {
		respondInternalError(c, err)
		return false
	}
	for _, l := range lines {
		if _, err := q.InsertDestructionLine(c.Request.Context(), sqlcgen.InsertDestructionLineParams{
			CompanyID: d.CompanyID, MerchantID: d.MerchantID, DestructionID: d.ID,
			ItemID: l.ItemID, LotID: l.LotID, Source: l.Source,
			FromStatus: l.Status, BaseQty: l.BaseQty, CreatedBy: AuthUserID(c),
		}); err != nil {
			respondInternalError(c, err)
			return false
		}
	}
	return true
}

// destructionBodyWitnesses renders the request's witness list for storage —
// always the object form (P3b T5 kontrak (b)).
func destructionBodyWitnesses(witnesses []destructionWitness) []byte {
	if witnesses == nil {
		witnesses = []destructionWitness{}
	}
	raw, err := json.Marshal(witnesses)
	if err != nil {
		return []byte("[]")
	}
	return raw
}

// loadDestruction fetches a live destruction and checks PermStockDestroy at
// its merchant. Writes 400/403/404 and returns false on failure.
func loadDestruction(c *gin.Context, q *sqlcgen.Queries, rawID string) (sqlcgen.InventoryDestruction, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.InventoryDestruction{}, false
	}
	d, err := q.GetDestructionByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "destruction not found"})
		return sqlcgen.InventoryDestruction{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryDestruction{}, false
	}
	if !RequirePermissionForMerchant(c, PermStockDestroy, d.MerchantID) {
		return sqlcgen.InventoryDestruction{}, false
	}
	return d, true
}

// CreateDestructionHandler godoc
// @Summary Create a destruction draft (berita acara fields included)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body destructionRequest true "Destruction draft"
// @Success 201 {object} apiResponse
// @Router /merchants/{id}/destructions [post]
func CreateDestructionHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockDestroy, merchantID) {
		return
	}
	var req destructionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	locationID, okL := parseUUID(req.LocationID)
	if !okL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid location_id"})
		return
	}
	occurredOn, okD := parseDateStr(req.OccurredOn)
	if !okD {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid occurred_on"})
		return
	}
	lines, okP := parseDestructionLines(c, q, req.Lines)
	if !okP {
		return
	}
	if !validateDestructionWitnesses(c, q, req.Lines, req.Witnesses) {
		return
	}
	destructionNo, errN := nextOutboundNo(c.Request.Context(), q, merchantID, merchantID, "DSTR-", "dstr:",
		func(day time.Time) (int64, error) {
			return q.CountDestructionsSince(c.Request.Context(), sqlcgen.CountDestructionsSinceParams{
				MerchantID: merchantID, CreatedAt: pgtype.Timestamptz{Time: day, Valid: true},
			})
		})
	if errN != nil {
		respondInternalError(c, errN)
		return
	}
	d, err := q.InsertDestruction(c.Request.Context(), sqlcgen.InsertDestructionParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		LocationID: locationID, OccurredOn: occurredOn,
		DestructionNo: destructionNo, Method: req.Method,
		Witnesses: destructionBodyWitnesses(req.Witnesses),
		Note:      pgText(req.Note), CreatedBy: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !insertDestructionLines(c, q, d, lines) {
		return
	}
	// Serial enforcement (spec 17b §6.2 #2): track_serial items on the
	// destruction flip their serials to destroyed with the document as ref.
	if !enforceOutboundSerials(c, q, d.MerchantID, d.LocationID, lines, "destroyed", stockRef{RefType: "destruction", RefID: d.ID}) {
		return
	}
	saved, err := q.ListDestructionLines(c.Request.Context(), d.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": destructionJSON(d, saved), "meta": gin.H{}})
}

// ListDestructionsHandler godoc
// @Summary List a merchant's destructions
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/destructions [get]
func ListDestructionsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockDestroy, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Dual-shape (plan 2026-12-05-gudang-p1a-api-list-stok Task 4): no
	// limit/offset → the legacy response, unchanged.
	if c.Query("limit") == "" && c.Query("offset") == "" {
		rows, err := q.ListDestructions(c.Request.Context(), merchantID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data := make([]gin.H, 0, len(rows))
		for _, d := range rows {
			row := destructionJSON(d, nil)
			if !appendDestructionCompliance(c, q, d.ID, d.PostedBy, row) {
				return
			}
			data = append(data, row)
		}
		c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
		return
	}
	filters := sqlcgen.CountDestructionsParams{MerchantID: merchantID}
	filters.Status = nargQueryText(c, "status")
	filters.Q = nargQueryText(c, "q")
	filters.Source = nargQueryText(c, "source")
	limit, offset := paginationParamsDefault(c, 20)
	rows, err := q.ListDestructionsPaged(c.Request.Context(), sqlcgen.ListDestructionsPagedParams{
		MerchantID: filters.MerchantID,
		Status:     filters.Status,
		Q:          filters.Q,
		Source:     filters.Source,
		Limit:      pgtype.Int4{Int32: limit, Valid: true},
		Offset:     pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountDestructions(c.Request.Context(), filters)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Hari transaksi merchant untuk first_exp_days (pola stockOnHandBucketDates).
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	today, errDay := txDayStart(c.Request.Context(), q, loc)
	if errDay != nil {
		respondInternalError(c, errDay)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, d := range rows {
		row := destructionListRowJSON(d, today)
		if !appendDestructionCompliance(c, q, d.ID, d.PostedBy, row) {
			return
		}
		data = append(data, row)
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// appendDestructionCompliance overlays the P3b T5 document-print keys onto a
// rendered destruction map (kontrak (c)): root location_name,
// created_by_name, posted_by_name, executor_license (SIPA aktif posted_by,
// pola GetActiveSipaByUser) and the per-line item_code/item_name/unit_code/
// batch_no/expiry_date/unit_cost. Writes the response and returns false on
// failure. (id + postedBy dipisah agar bisa dipakai row paged yang bukan
// struct InventoryDestruction.)
func appendDestructionCompliance(c *gin.Context, q *sqlcgen.Queries, id pgtype.UUID, postedBy pgtype.UUID, out gin.H) bool {
	ctx := c.Request.Context()
	det, err := q.GetDestructionCompliance(ctx, id)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	out["location_name"] = det.LocationName
	out["created_by_name"] = det.CreatedByName
	out["posted_by_name"] = det.PostedByName
	// executor_license = SIPA AKTIF milik posted_by (null bila tidak ada /
	// belum diposting).
	if postedBy.Valid {
		if sipa, errS := q.GetActiveSipaByUser(ctx, postedBy); errS == nil {
			vu := any(nil)
			if sipa.ValidUntil.Valid {
				vu = dateText(sipa.ValidUntil)
			}
			out["executor_license"] = gin.H{
				"kind": "sipa", "license_number": sipa.LicenseNumber, "valid_until": vu,
			}
		} else if !errors.Is(errS, pgx.ErrNoRows) {
			respondInternalError(c, errS)
			return false
		} else {
			out["executor_license"] = nil
		}
	} else {
		out["executor_license"] = nil
	}
	comp, err := q.ListDestructionComplianceLines(ctx, id)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	byID := make(map[string]sqlcgen.ListDestructionComplianceLinesRow, len(comp))
	for _, cl := range comp {
		byID[cl.ID.String()] = cl
	}
	rendered, _ := out["lines"].([]gin.H)
	for i, line := range rendered {
		cl, okC := byID[line["id"].(string)]
		if !okC {
			continue
		}
		rendered[i]["item_code"] = cl.ItemCode
		rendered[i]["item_name"] = cl.ItemName
		rendered[i]["unit_code"] = cl.UnitCode
		rendered[i]["batch_no"] = cl.BatchNo
		rendered[i]["expiry_date"] = dateOrNil(cl.ExpiryDate)
		rendered[i]["unit_cost"] = numericOrNil(cl.UnitCost)
	}
	return true
}

// GetDestructionHandler godoc
// @Summary Fetch one destruction with its lines
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Destruction UUID"
// @Success 200 {object} apiResponse
// @Router /destructions/{id} [get]
func GetDestructionHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	d, ok := loadDestruction(c, q, c.Param("id"))
	if !ok {
		return
	}
	lines, err := q.ListDestructionLines(c.Request.Context(), d.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := gin.H{"data": destructionJSON(d, lines), "meta": gin.H{}}
	if !appendDestructionCompliance(c, q, d.ID, d.PostedBy, out["data"].(gin.H)) {
		return
	}
	c.JSON(http.StatusOK, out)
}

// UpdateDestructionHandler godoc
// @Summary Replace a draft destruction (header + full line replace)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Destruction UUID"
// @Param request body destructionRequest true "Destruction draft"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /destructions/{id} [patch]
func UpdateDestructionHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	d, ok := loadDestruction(c, q, c.Param("id"))
	if !ok {
		return
	}
	if d.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "destruction is not editable"})
		return
	}
	// Merge Patch (RFC 7396, plan P3b kontrak (d)): decode the body twice —
	// into the full draft request and the raw key set — so omitted keys keep
	// the stored value and JSON null clears the field. Only note is clearable;
	// null on any other registered field → 400 fields.<f>.
	raw, errR := c.GetRawData()
	if errR != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errR.Error()})
		return
	}
	var req destructionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawFields); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	clearable := map[string]bool{"note": true}
	badFields := map[string]string{}
	for k, v := range rawFields {
		if string(v) == "null" && !clearable[k] {
			badFields[k] = "Tidak dapat dikosongkan"
		}
	}
	if len(badFields) > 0 {
		respondFieldErrors(c, "validation_failed", badFields)
		return
	}
	if len(req.Lines) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if req.RowVersion <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "row_version is required"})
		return
	}
	if req.RowVersion != int64(d.RowVersion) {
		c.JSON(http.StatusConflict, gin.H{"error": "destruction changed, reload"})
		return
	}
	locationID, okL := parseUUID(req.LocationID)
	if !okL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid location_id"})
		return
	}
	occurredOn, okD := parseDateStr(req.OccurredOn)
	if !okD {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid occurred_on"})
		return
	}
	lines, okP := parseDestructionLines(c, q, req.Lines)
	if !okP {
		return
	}
	if !validateDestructionWitnesses(c, q, req.Lines, req.Witnesses) {
		return
	}
	noteSet := false
	noteVal := pgText(req.Note)
	if rawNote, okN := rawFields["note"]; okN {
		noteSet = true
		if string(rawNote) == "null" {
			noteVal = pgtype.Text{}
		}
	}
	updated, err := q.UpdateDestructionDraft(c.Request.Context(), sqlcgen.UpdateDestructionDraftParams{
		LocationID: locationID, OccurredOn: occurredOn, Method: req.Method,
		Witnesses: destructionBodyWitnesses(req.Witnesses), Note: noteVal, NoteSet: noteSet,
		UpdatedBy: AuthUserID(c), DestructionID: d.ID, ExpectedRowVersion: d.RowVersion,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "destruction changed, reload"})
			return
		}
		respondInternalError(c, err)
		return
	}
	if !insertDestructionLines(c, q, updated, lines) {
		return
	}
	saved, err := q.ListDestructionLines(c.Request.Context(), d.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": destructionJSON(updated, saved), "meta": gin.H{}})
}

// validateDestructionWitnesses enforces the P3b T5 field rules (kontrak (b)):
// every witness needs a name; when any line's item is a controlled drug
// (narkotika/psikotropika/prekursor) every witness also needs an institution.
// ok=false when the response is already written.
func validateDestructionWitnesses(c *gin.Context, q *sqlcgen.Queries, reqLines []destructionLineRequest, witnesses []destructionWitness) bool {
	controlled := false
	for _, lr := range reqLines {
		itemID, _ := parseUUID(lr.ItemID)
		item, err := q.GetInventoryItemByID(c.Request.Context(), itemID)
		if err != nil {
			respondInternalError(c, err)
			return false
		}
		switch item.DrugClass.String {
		case "narkotika", "psikotropika", "prekursor":
			controlled = true
		}
	}
	fields := map[string]string{}
	for i, w := range witnesses {
		if strings.TrimSpace(w.Name) == "" {
			fields[fmt.Sprintf("witnesses.%d.name", i)] = "Nama saksi wajib diisi"
		}
		if controlled && strings.TrimSpace(w.Institution) == "" {
			fields[fmt.Sprintf("witnesses.%d.institution", i)] = "Instansi saksi wajib diisi untuk narkotika, psikotropika, dan prekursor"
		}
	}
	if len(fields) > 0 {
		respondFieldErrors(c, "validation_failed", fields)
		return false
	}
	return true
}

// destructionReportRequired reports whether the narcotics four-eyes guard
// fails: controlled drug classes need ≥2 witnesses and a method (spec §5.2 #2).
func destructionReportRequired(drugClass pgtype.Text, witnesses []destructionWitness, method string) bool {
	switch drugClass.String {
	case "narkotika", "psikotropika", "prekursor":
	default:
		return false
	}
	count := 0
	for _, w := range witnesses {
		if strings.TrimSpace(w.Name) != "" {
			count++
		}
	}
	return count < 2 || strings.TrimSpace(method) == ""
}

// PostDestructionHandler godoc
// @Summary Post a draft destruction (destruction moves; narcotics report guard)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Destruction UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /destructions/{id}/post [post]
func PostDestructionHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	d, ok := loadDestruction(c, q, c.Param("id"))
	if !ok {
		return
	}
	if d.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "destruction is not draft"})
		return
	}
	lines, err := q.ListDestructionLines(c.Request.Context(), d.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Guard every line BEFORE the first write: balance availability and the
	// narcotics four-eyes report (spec §5.2 #2).
	type destructionPlan struct {
		Line       sqlcgen.InventoryDestructionLine
		Item       sqlcgen.InventoryItem
		UnitCost   pgtype.Numeric
		BalID      pgtype.UUID
		SupplierID pgtype.UUID
		NeedMilli  int64
	}
	plans := make([]destructionPlan, 0, len(lines))
	for _, l := range lines {
		row, err := q.LockStockBalance(c.Request.Context(), sqlcgen.LockStockBalanceParams{
			MerchantID: d.MerchantID, LocationID: d.LocationID,
			LotID: l.LotID, Source: l.Source, Status: l.FromStatus,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "insufficient stock"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		// Consignment destruction keys the locked balance's supplier
		// (amendment 2026-10-21).
		var supplierID pgtype.UUID
		if l.Source == "consignment" {
			supplierID, err = balanceSupplierByID(c.Request.Context(), TxFromContext(c), d.MerchantID, row.ID)
			if err != nil {
				respondInternalError(c, err)
				return
			}
		}
		balMilli, errB := numericToMilli(row.Quantity)
		needMilli, errN := numericToMilli(l.BaseQty)
		if errB != nil || errN != nil {
			respondInternalError(c, errors.New("balance quantity outside numeric(14,3) scale"))
			return
		}
		if balMilli < needMilli {
			c.JSON(http.StatusConflict, gin.H{"error": "insufficient stock"})
			return
		}
		item, err := q.GetInventoryItemByID(c.Request.Context(), l.ItemID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		var unitCost pgtype.Numeric
		if l.Source == "purchase" || l.Source == "consignment" {
			avg, errA := q.GetItemAvgCost(c.Request.Context(), sqlcgen.GetItemAvgCostParams{
				MerchantID: d.MerchantID, ItemID: l.ItemID,
			})
			if errA != nil {
				respondInternalError(c, errA)
				return
			}
			unitCost = avg
		} else {
			unitCost = pgtype.Numeric{Int: big.NewInt(0), Valid: true}
		}
		if destructionReportRequired(item.DrugClass, destructionWitnesses(d.Witnesses), d.Method) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "destruction report required"})
			return
		}
		plans = append(plans, destructionPlan{
			Line: l, Item: item, UnitCost: unitCost, BalID: row.ID,
			SupplierID: supplierID, NeedMilli: needMilli,
		})
	}
	// Moves follow the merchant's business day (txDayStart), not UTC now.
	dLoc, err := merchantLocation(c.Request.Context(), q, d.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moveDate, err := txDayStart(c.Request.Context(), q, dLoc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, p := range plans {
		if _, err := applyStockMove(c.Request.Context(), q, d.MerchantID, d.CompanyID, AuthUserID(c), stockMoveInput{
			Key:      stockKey{LocationID: d.LocationID, LotID: p.Line.LotID, Source: p.Line.Source, Status: p.Line.FromStatus, SupplierID: p.SupplierID},
			ItemID:   p.Line.ItemID,
			Qty:      numericFromMilli(-p.NeedMilli),
			UnitCost: p.UnitCost,
			MoveType: "destruction",
			RefType:  "destruction",
			RefID:    d.ID,
			Reason:   d.Method,
			MoveDate: moveDate,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	posted, err := q.MarkDestructionPosted(c.Request.Context(), sqlcgen.MarkDestructionPostedParams{
		PostedBy: AuthUserID(c), DestructionID: d.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "destruction is not draft"})
			return
		}
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListDestructionLines(c.Request.Context(), d.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": destructionJSON(posted, saved), "meta": gin.H{}})
}

// VoidDestructionHandler godoc
// @Summary Void a posted destruction (positive reversal moves, HPP untouched)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Destruction UUID"
// @Param request body voidOutboundRequest true "Void reason"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /destructions/{id}/void [post]
func VoidDestructionHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	d, ok := loadDestruction(c, q, c.Param("id"))
	if !ok {
		return
	}
	if d.Status != "posted" {
		c.JSON(http.StatusConflict, gin.H{"error": "destruction is not posted"})
		return
	}
	var req voidOutboundRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "void reason required"})
		return
	}
	moves, okM := loadPostedMoves(c, "destruction", d.ID)
	if !okM {
		return
	}
	// Reversal moves follow the merchant's business day (txDayStart).
	desLoc, err := merchantLocation(c.Request.Context(), q, d.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moveDate, err := txDayStart(c.Request.Context(), q, desLoc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, m := range moves {
		var supplierID pgtype.UUID
		if m.Source == "consignment" {
			sup, errS := balanceSupplierAtSlot(c.Request.Context(), TxFromContext(c),
				d.MerchantID, m.LocationID, m.LotID, m.Source, m.Status)
			if errors.Is(errS, errConsignmentSupplierAmbiguous) {
				c.JSON(http.StatusConflict, gin.H{"error": "consignment supplier ambiguous"})
				return
			}
			if errS != nil {
				respondInternalError(c, errS)
				return
			}
			supplierID = sup
		}
		if _, err := applyStockMove(c.Request.Context(), q, d.MerchantID, d.CompanyID, AuthUserID(c), stockMoveInput{
			Key:        stockKey{LocationID: m.LocationID, LotID: m.LotID, Source: m.Source, Status: m.Status, SupplierID: supplierID},
			ItemID:     m.ItemID,
			Qty:        negateNumeric(m.Quantity), // the posted move was negative
			UnitCost:   m.UnitCost,
			MoveType:   "reversal",
			RefType:    "destruction",
			RefID:      d.ID,
			ReversalOf: m.ID,
			Reason:     req.Reason,
			MoveDate:   moveDate,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	voided, err := q.MarkDestructionVoid(c.Request.Context(), sqlcgen.MarkDestructionVoidParams{
		VoidReason: req.Reason, UpdatedBy: AuthUserID(c), DestructionID: d.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "destruction is not posted"})
			return
		}
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListDestructionLines(c.Request.Context(), d.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": destructionJSON(voided, saved), "meta": gin.H{}})
}

// §5.2 #4 inter-merchant transfers.

func interMerchantTransferLineJSON(l sqlcgen.InventoryInterMerchantTransferLine, enr *imtEnrichment) gin.H {
	out := gin.H{
		"id":        l.ID.String(),
		"item_id":   l.ItemID.String(),
		"lot_id":    l.LotID.String(),
		"source":    l.Source,
		"status":    l.Status,
		"base_qty":  numericExact(l.BaseQty),
		"unit_cost": numericExact(l.UnitCost),
		"serial_ids": json.RawMessage([]byte(func() string {
			if len(l.SerialNos) == 0 {
				return "[]"
			}
			return string(l.SerialNos)
		}())),
	}
	if enr != nil {
		if d, ok := enr.lineDetails[l.ID.String()]; ok {
			out["item_name"] = d.ItemName
			out["batch_no"] = d.BatchNo
			out["expiry_date"] = dateOrNil(d.ExpiryDate)
			out["unit_name"] = textOrNil(d.UnitName)
			out["drug_class"] = textOrNil(d.DrugClass)
			out["storage_temp"] = d.StorageTemp
		}
	}
	return out
}

// imtEnrichment — data turunan DETAIL IMT (spec §T D-F): nama/lisensi
// pengirim, jumlah lampiran, cold-chain dan detail per baris. Legacy list IMT
// memakai enrichment yang sama (additive) tanpa detail baris.
type imtEnrichment struct {
	sentByName      any
	sentByLicense   any
	attachmentCount int64
	hasColdChain    bool
	lineDetails     map[string]sqlcgen.ListInterMerchantTransferLineDetailsRow
}

// loadIMTEnrichment queries the derived detail data of one transfer (N+1 pada
// list disengaja — pola compliance GR). wantLineDetails=false melewatkan query
// detail baris (legacy list tanpa lines[]).
func loadIMTEnrichment(ctx context.Context, q *sqlcgen.Queries, t sqlcgen.InventoryInterMerchantTransfer, wantLineDetails bool) (*imtEnrichment, error) {
	enr := &imtEnrichment{sentByName: nil, sentByLicense: nil}
	if t.SentBy.Valid {
		name, err := q.GetUserFullName(ctx, t.SentBy)
		if err != nil {
			return nil, err
		}
		enr.sentByName = name
		sipa, err := q.GetActiveSipaByUser(ctx, t.SentBy)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			enr.sentByLicense = sipa.LicenseNumber
		}
	}
	count, err := q.CountInterMerchantTransferAttachments(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	enr.attachmentCount = count
	cold, err := q.InterMerchantTransferHasColdChain(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	enr.hasColdChain = cold
	if wantLineDetails {
		rows, err := q.ListInterMerchantTransferLineDetails(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		enr.lineDetails = make(map[string]sqlcgen.ListInterMerchantTransferLineDetailsRow, len(rows))
		for _, d := range rows {
			enr.lineDetails[d.ID.String()] = d
		}
	}
	return enr, nil
}

// numericTempRounded renders a numeric(4,1) temperature as JSON number|null.
func numericTempRounded(n pgtype.Numeric) any {
	if !n.Valid {
		return nil
	}
	f, err := n.Float64Value()
	if err != nil {
		return nil
	}
	return f.Float64
}

func interMerchantTransferJSON(t sqlcgen.InventoryInterMerchantTransfer, lines []sqlcgen.InventoryInterMerchantTransferLine, enr *imtEnrichment, handover gin.H) gin.H {
	out := gin.H{
		"id":               t.ID.String(),
		"company_id":       t.CompanyID.String(),
		"from_merchant_id": t.FromMerchantID.String(),
		"to_merchant_id":   t.ToMerchantID.String(),
		"from_location_id": t.FromLocationID.String(),
		"to_location_id":   t.ToLocationID.String(),
		"imt_no":           t.ImtNo,
		"status":           t.Status,
		"note":             textOrNil(t.Note),
		"sent_at":          tsOrNil(t.SentAt),
		"sent_by":          uuidOrNil(t.SentBy),
		"received_at":      tsOrNil(t.ReceivedAt),
		"received_by":      uuidOrNil(t.ReceivedBy),
		"received_on":      dateOrNil(t.ReceivedOn),
		"created_at":       tsOrNil(t.CreatedAt),
		"row_version":      t.RowVersion,
		// Kolom pengiriman (000134, spec §T D-F) — string|null / number|null.
		"carrier_name":    textOrNil(t.CarrierName),
		"carrier_ref":     textOrNil(t.CarrierRef),
		"dispatch_temp_c": numericTempRounded(t.DispatchTempC),
		"receive_temp_c":  numericTempRounded(t.ReceiveTempC),
		"from_address":    textOrNil(t.FromAddress),
		"from_phone":      textOrNil(t.FromPhone),
		"to_address":      textOrNil(t.ToAddress),
		"to_phone":        textOrNil(t.ToPhone),
		// Bukti serah terima (R-02): objek|null — null sebelum diterima.
		"handover": handover,
	}
	if enr != nil {
		out["sent_by_name"] = enr.sentByName
		out["sent_by_license"] = enr.sentByLicense
		out["attachment_count"] = enr.attachmentCount
		out["has_cold_chain"] = enr.hasColdChain
	}
	if lines != nil {
		rendered := make([]gin.H, 0, len(lines))
		for _, l := range lines {
			rendered = append(rendered, interMerchantTransferLineJSON(l, enr))
		}
		out["lines"] = rendered
	}
	return out
}

type interMerchantTransferLineRequest struct {
	ItemID  string `json:"item_id" binding:"required"`
	LotID   string `json:"lot_id" binding:"required"`
	Source  string `json:"source" binding:"required"`
	Status  string `json:"status" binding:"required"`
	BaseQty string `json:"base_qty" binding:"required"`
	// Serial numbers (spec 17b §6.2 #2): required for track_serial items;
	// they move at send time and the receipt leaves them untouched.
	SerialIDs []string `json:"serial_ids"`
}

// errInvalidParam — kode kontrak R-06 (suhu bukan angka / di luar rentang)
// dipetakan handler ke 400 {"error":"INVALID_PARAM"}.
var errInvalidParam = errors.New("INVALID_PARAM")

// parseTempC (spec §T D-E): raw kosong/null → nil (tidak diisi); bukan angka
// JSON — termasuk JSON string seperti "panas" — → errInvalidParam (R-06).
// Rentang −50…50 dicek pemanggil SETELAH parse sukses (CHECK kolom 000134).
func parseTempC(raw json.RawMessage) (*float64, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil, nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, errInvalidParam
	}
	v, err := strconv.ParseFloat(n.String(), 64)
	if err != nil {
		return nil, errInvalidParam
	}
	return &v, nil
}

// resolveDispatchTempC parses the body dispatch_temp_c and enforces the
// cold-chain + range rules (400 INVALID_PARAM when violated, response written).
func resolveDispatchTempC(c *gin.Context, raw json.RawMessage, hasColdChain bool) (*float64, bool) {
	v, err := parseTempC(raw)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return nil, false
	}
	if v == nil {
		return nil, true
	}
	if !hasColdChain || *v < -50 || *v > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return nil, false
	}
	return v, true
}

// numericFromTempC packs a one-decimal temperature into numeric(4,1).
func numericFromTempC(v float64) pgtype.Numeric {
	return pgtype.Numeric{Int: big.NewInt(int64(math.Round(v * 10))), Valid: true, Exp: -1}
}

// imtAddressOrMerchantText: field body kosong (nil atau blank) → salin dari
// master merchant (alamat/telepon 000134 §R R-00a).
func imtAddressOrMerchantText(v *string, merchant pgtype.Text) pgtype.Text {
	if v != nil && strings.TrimSpace(*v) != "" {
		return pgText(*v)
	}
	return merchant
}

// imtShipmentFields — field pengiriman opsional (spec §T D-E E1/E2): nil =
// pertahankan nilai lama (send/PATCH), terisi = timpa. DispatchTempC mentah —
// diurai parseTempC. Constraint panjang: carrier_name 200, carrier_ref 120
// (resi/awb — lebih ketat dari E1 200), alamat 200, telepon 40.
type imtShipmentFields struct {
	CarrierName   *string         `json:"carrier_name" binding:"omitempty,max=200"`
	CarrierRef    *string         `json:"carrier_ref" binding:"omitempty,max=120"`
	DispatchTempC json.RawMessage `json:"dispatch_temp_c"`
	FromAddress   *string         `json:"from_address" binding:"omitempty,max=200"`
	FromPhone     *string         `json:"from_phone" binding:"omitempty,max=40"`
	ToAddress     *string         `json:"to_address" binding:"omitempty,max=200"`
	ToPhone       *string         `json:"to_phone" binding:"omitempty,max=40"`
}

type interMerchantTransferRequest struct {
	ToMerchantID   string `json:"to_merchant_id" binding:"required"`
	FromLocationID string `json:"from_location_id" binding:"required"`
	// Opsional (000133): penerima menentukan lokasi masuk saat Terima.
	ToLocationID string                             `json:"to_location_id"`
	Note         string                             `json:"note"`
	Lines        []interMerchantTransferLineRequest `json:"lines" binding:"required,min=1,dive"`
	// Field pengiriman opsional (000134, spec §T D-E E1).
	imtShipmentFields
}

// parseIMTLines validates the send lines (source/status follow the migration
// CHECKs, 000081). ok=false when the response is already written.
func parseIMTLines(c *gin.Context, q *sqlcgen.Queries, reqLines []interMerchantTransferLineRequest) ([]outboundLine, bool) {
	lines := make([]outboundLine, 0, len(reqLines))
	for _, lr := range reqLines {
		itemID, ok1 := parseUUID(lr.ItemID)
		lotID, ok2 := parseUUID(lr.LotID)
		if !ok1 || !ok2 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid line reference"})
			return nil, false
		}
		switch lr.Source {
		case "purchase", "program", "grant", "consignment":
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source"})
			return nil, false
		}
		switch lr.Status {
		case "available", "quarantine", "damaged":
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
			return nil, false
		}
		if _, okL := validateOutboundLot(c, q, itemID, lotID); !okL {
			return nil, false
		}
		baseQty, err := numericOrZero(lr.BaseQty)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid base_qty"})
			return nil, false
		}
		if milli, errM := numericToMilli(baseQty); errM != nil || milli <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid base_qty"})
			return nil, false
		}
		lines = append(lines, outboundLine{
			ItemID: itemID, LotID: lotID, Source: lr.Source,
			Status: lr.Status, BaseQty: baseQty, SerialIDs: lr.SerialIDs,
		})
	}
	return lines, true
}

// loadInterMerchantTransfer fetches a live transfer document (company-level
// RLS). The permission check stays with the caller — senders and receivers
// exercise PermStockManage at their own merchant. Writes 400/404 and returns
// false on failure.
func loadInterMerchantTransfer(c *gin.Context, q *sqlcgen.Queries, rawID string) (sqlcgen.InventoryInterMerchantTransfer, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.InventoryInterMerchantTransfer{}, false
	}
	t, err := q.GetInterMerchantTransferByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "inter-merchant transfer not found"})
		return sqlcgen.InventoryInterMerchantTransfer{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryInterMerchantTransfer{}, false
	}
	return t, true
}

// loadIMTHandoverProof — bukti serah terima IMT (spec R-02, field "handover"):
// pgx.ErrNoRows → null (pola loadInterMerchantTransfer). Signature dirender
// sebagai jsonb mentah.
func loadIMTHandoverProof(c *gin.Context, q *sqlcgen.Queries, transferID pgtype.UUID) (gin.H, bool) {
	p, err := q.GetHandoverProofByOwner(c.Request.Context(), sqlcgen.GetHandoverProofByOwnerParams{
		OwnerType: "inter_merchant_transfer", OwnerID: transferID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, true
	}
	if err != nil {
		respondInternalError(c, err)
		return nil, false
	}
	return gin.H{
		"doc_no":        p.DocNo,
		"receiver_name": p.ReceiverName,
		"signed_at":     tsOrNil(p.SignedAt),
		"signature":     json.RawMessage(p.Signature),
	}, true
}

// CreateInterMerchantTransferHandler godoc
// @Summary Create a draft inter-merchant transfer (no stock movement yet)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Sender merchant UUID"
// @Param request body interMerchantTransferRequest true "Transfer shipment"
// @Success 201 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/inter-merchant-transfers [post]
func CreateInterMerchantTransferHandler(c *gin.Context) {
	fromMerchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, fromMerchantID) {
		return
	}
	var req interMerchantTransferRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	toMerchantID, okT := parseUUID(req.ToMerchantID)
	if !okT || toMerchantID == fromMerchantID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to_merchant_id"})
		return
	}
	// The target merchant must belong to the sender's company (IMT is an
	// intra-company document; company-wide numbering and HPP assume it).
	toMerchant, err := q.GetMerchantByID(c.Request.Context(), toMerchantID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && toMerchant.CompanyID != AuthCompanyID(c)) {
		c.JSON(http.StatusForbidden, gin.H{"error": "target merchant outside your company"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Master merchant asal (000134 R-00a): sumber default alamat/telepon
	// from_ saat body create tidak membawanya.
	fromMerchant, err := q.GetMerchantByID(c.Request.Context(), fromMerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	fromLocationID, okFL := parseUUID(req.FromLocationID)
	if !okFL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid location_id"})
		return
	}
	fromLoc, err := q.GetLocationByID(c.Request.Context(), fromLocationID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && fromLoc.MerchantID != fromMerchantID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from_location_id"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// to_location_id opsional (000133): penerima menentukan lokasi masuk saat
	// Terima; bila pengirim mengirim, validasi milik merchant tujuan.
	var toLocationID pgtype.UUID
	if req.ToLocationID != "" {
		tl, okTL := parseUUID(req.ToLocationID)
		if !okTL {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to_location_id"})
			return
		}
		toLoc, err := q.GetLocationByID(c.Request.Context(), tl)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && toLoc.MerchantID != toMerchantID) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to_location_id"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		toLocationID = tl
	}
	lines, okP := parseIMTLines(c, q, req.Lines)
	if !okP {
		return
	}
	// Draf (review-ready gudang 2026-12-08): saldo belum dikunci dan stok
	// belum bergerak saat create. Nomor seri item track_serial divalidasi
	// bentuknya, disimpan di baris draf, lalu dipindahkan saat kirim
	// (SendInterMerchantTransferHandler).
	serialNos := make([][]string, len(lines))
	// Cache per item_id — jangan query ganda (kontrak Task 3 (2)(i)); cold
	// chain = ada baris item dengan storage_temp <> 'room'.
	itemCache := make(map[string]sqlcgen.InventoryItem, len(lines))
	for i, l := range lines {
		item, err := q.GetInventoryItemByID(c.Request.Context(), l.ItemID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		itemCache[l.ItemID.String()] = item
		if !item.TrackSerial {
			continue
		}
		if len(l.SerialIDs) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "serial required"})
			return
		}
		sns, okS := cleanSerialNos(c, l.SerialIDs)
		if !okS {
			return
		}
		serialNos[i] = sns
	}
	// dispatch_temp_c hanya sah bila ada baris cold-chain (spec §T D-E E1):
	// baris masih di body — cek dari cache item di atas.
	hasColdChain := false
	for _, item := range itemCache {
		if item.StorageTemp != "room" {
			hasColdChain = true
			break
		}
	}
	var dispatchTemp *float64
	if len(req.DispatchTempC) > 0 {
		v, okT := resolveDispatchTempC(c, req.DispatchTempC, hasColdChain)
		if !okT {
			return
		}
		dispatchTemp = v
	}
	// Daily number per company (spec §9.7): lock the company-scoped
	// "imt:" sequence on the sender's business day.
	imtNo, errN := nextOutboundNo(c.Request.Context(), q, fromMerchantID, AuthCompanyID(c), "IMT-", "imt:",
		func(day time.Time) (int64, error) {
			return q.CountInterMerchantTransfersSince(c.Request.Context(), sqlcgen.CountInterMerchantTransfersSinceParams{
				CompanyID: AuthCompanyID(c), CreatedAt: pgtype.Timestamptz{Time: day, Valid: true},
			})
		})
	if errN != nil {
		respondInternalError(c, errN)
		return
	}
	insertParams := sqlcgen.InsertInterMerchantTransferParams{
		CompanyID: AuthCompanyID(c), FromMerchantID: fromMerchantID, ToMerchantID: toMerchantID,
		FromLocationID: fromLocationID, ToLocationID: toLocationID,
		ImtNo: imtNo, Note: pgText(req.Note),
		CarrierName: nargText(req.CarrierName), CarrierRef: nargText(req.CarrierRef),
		// Alamat kosong → salin dari merchant asal (R-00a) / tujuan.
		FromAddress: imtAddressOrMerchantText(req.FromAddress, fromMerchant.Address),
		FromPhone:   imtAddressOrMerchantText(req.FromPhone, fromMerchant.Phone),
		ToAddress:   imtAddressOrMerchantText(req.ToAddress, toMerchant.Address),
		ToPhone:     imtAddressOrMerchantText(req.ToPhone, toMerchant.Phone),
	}
	if dispatchTemp != nil {
		insertParams.DispatchTempC = numericFromTempC(*dispatchTemp)
	}
	t, err := q.InsertInterMerchantTransfer(c.Request.Context(), insertParams)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Baris draf: unit_cost 0 — HPP pengirim dihitung ulang saat kirim.
	zeroCost := pgtype.Numeric{Int: big.NewInt(0), Valid: true}
	for i, l := range lines {
		// A nil slice marshals to null → store an empty JSON array instead
		// (serial_nos CHECK requires jsonb_typeof = 'array').
		snJSON := []byte("[]")
		if len(serialNos[i]) > 0 {
			enc, errJ := json.Marshal(serialNos[i])
			if errJ != nil {
				respondInternalError(c, errJ)
				return
			}
			snJSON = enc
		}
		if _, err := q.InsertInterMerchantTransferLine(c.Request.Context(), sqlcgen.InsertInterMerchantTransferLineParams{
			CompanyID: AuthCompanyID(c), InterTransferID: t.ID,
			ItemID: l.ItemID, LotID: l.LotID, Source: l.Source, Status: l.Status,
			BaseQty: l.BaseQty, UnitCost: zeroCost, SerialNos: snJSON, CreatedBy: AuthUserID(c),
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	saved, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	enr, err := loadIMTEnrichment(c.Request.Context(), q, t, true)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Bukti serah terima hanya muncul setelah receive — draf selalu null.
	c.JSON(http.StatusCreated, gin.H{"data": interMerchantTransferJSON(t, saved, enr, nil), "meta": gin.H{}})
}

// SendInterMerchantTransferHandler godoc
// @Summary Send a draft transfer (lock balances, transfer_out moves, serials)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Transfer UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inter-merchant-transfers/{id}/send [post]
func SendInterMerchantTransferHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	t, ok := loadInterMerchantTransfer(c, q, c.Param("id"))
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, t.FromMerchantID) {
		return
	}
	if t.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "transfer is not draft"})
		return
	}
	// Body opsional (000134 spec §T D-E E1): field pengiriman, nil =
	// pertahankan nilai; pemanggil lama tanpa body tetap sah.
	var req imtShipmentFields
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	lines, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// dispatch_temp_c hanya sah bila ada baris cold-chain — baris di DB
	// (kontrak Task 3 (2)(ii)).
	hasCold, err := q.InterMerchantTransferHasColdChain(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var dispatchTemp *float64
	if len(req.DispatchTempC) > 0 {
		v, okT := resolveDispatchTempC(c, req.DispatchTempC, hasCold)
		if !okT {
			return
		}
		dispatchTemp = v
	}
	// Guard every line's sender balance before the first write.
	locked := make([]int64, 0, len(lines))
	suppliers := make([]pgtype.UUID, 0, len(lines))
	for _, l := range lines {
		row, err := q.LockStockBalance(c.Request.Context(), sqlcgen.LockStockBalanceParams{
			MerchantID: t.FromMerchantID, LocationID: t.FromLocationID,
			LotID: l.LotID, Source: l.Source, Status: l.Status,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "insufficient stock"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		// Consignment transfers keep the sender balance's supplier
		// dimension (amendment 2026-10-21).
		var supplierID pgtype.UUID
		if l.Source == "consignment" {
			supplierID, err = balanceSupplierByID(c.Request.Context(), TxFromContext(c), t.FromMerchantID, row.ID)
			if err != nil {
				respondInternalError(c, err)
				return
			}
		}
		balMilli, errB := numericToMilli(row.Quantity)
		needMilli, errN := numericToMilli(l.BaseQty)
		if errB != nil || errN != nil {
			respondInternalError(c, errors.New("balance quantity outside numeric(14,3) scale"))
			return
		}
		if balMilli < needMilli {
			c.JSON(http.StatusConflict, gin.H{"error": "insufficient stock"})
			return
		}
		locked = append(locked, needMilli)
		suppliers = append(suppliers, supplierID)
	}
	// transfer_out moves follow the sending merchant's business day.
	sendLoc, err := merchantLocation(c.Request.Context(), q, t.FromMerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moveDate, err := txDayStart(c.Request.Context(), q, sendLoc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for i, l := range lines {
		// unit_cost = the sender's avg cost at send time (0 for program/grant).
		var unitCost pgtype.Numeric
		if l.Source == "purchase" || l.Source == "consignment" {
			avg, errA := q.GetItemAvgCost(c.Request.Context(), sqlcgen.GetItemAvgCostParams{
				MerchantID: t.FromMerchantID, ItemID: l.ItemID,
			})
			if errA != nil {
				respondInternalError(c, errA)
				return
			}
			unitCost = avg
		} else {
			unitCost = pgtype.Numeric{Int: big.NewInt(0), Valid: true}
		}
		if err := q.UpdateInterMerchantTransferLineCost(c.Request.Context(), sqlcgen.UpdateInterMerchantTransferLineCostParams{
			UnitCost: unitCost, LineID: l.ID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		if _, err := applyStockMove(c.Request.Context(), q, t.FromMerchantID, t.CompanyID, AuthUserID(c), stockMoveInput{
			Key:      stockKey{LocationID: t.FromLocationID, LotID: l.LotID, Source: l.Source, Status: l.Status, SupplierID: suppliers[i]},
			ItemID:   l.ItemID,
			Qty:      numericFromMilli(-locked[i]),
			UnitCost: unitCost,
			MoveType: "transfer_out",
			RefType:  "inter_merchant_transfer",
			RefID:    t.ID,
			MoveDate: moveDate,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	// Serial transfer (spec 17b §6.2 #2): track_serial items move the
	// serial numbers stored on the draft line at send time; the receipt
	// leaves them untouched (already moved).
	for _, l := range lines {
		item, err := q.GetInventoryItemByID(c.Request.Context(), l.ItemID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if !item.TrackSerial {
			continue
		}
		var serials []string
		if len(l.SerialNos) > 0 {
			if err := json.Unmarshal(l.SerialNos, &serials); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		if len(serials) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "serial required"})
			return
		}
		if err := moveSerialsForTransfer(c.Request.Context(), q, TxFromContext(c), t.FromMerchantID, t.ToMerchantID, t.ToLocationID, l.ItemID, serials); err != nil {
			if !respondIdentityError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	sentParams := sqlcgen.MarkInterMerchantTransferSentParams{
		SentBy: AuthUserID(c), TransferID: t.ID,
		CarrierName: nargText(req.CarrierName), CarrierRef: nargText(req.CarrierRef),
		FromAddress: nargText(req.FromAddress), FromPhone: nargText(req.FromPhone),
		ToAddress: nargText(req.ToAddress), ToPhone: nargText(req.ToPhone),
	}
	if dispatchTemp != nil {
		sentParams.DispatchTempC = numericFromTempC(*dispatchTemp)
	}
	sent, err := q.MarkInterMerchantTransferSent(c.Request.Context(), sentParams)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "transfer is not draft"})
			return
		}
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	enr, err := loadIMTEnrichment(c.Request.Context(), q, sent, true)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Bukti serah terima hanya muncul setelah receive — status sent selalu null.
	c.JSON(http.StatusOK, gin.H{"data": interMerchantTransferJSON(sent, saved, enr, nil), "meta": gin.H{}})
}

// UpdateInterMerchantTransferShippingHandler godoc
// @Summary Update shipping fields of a draft or sent transfer (E2)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Transfer UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inter-merchant-transfers/{id}/shipping [patch]
func UpdateInterMerchantTransferShippingHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	t, ok := loadInterMerchantTransfer(c, q, c.Param("id"))
	if !ok {
		return
	}
	// Izin merchant `from` (spec §T D-E E2 — idem E1, pola send).
	if !RequirePermissionForMerchant(c, PermStockManage, t.FromMerchantID) {
		return
	}
	var req imtShipmentFields
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	hasCold, err := q.InterMerchantTransferHasColdChain(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var dispatchTemp *float64
	if len(req.DispatchTempC) > 0 {
		v, okT := resolveDispatchTempC(c, req.DispatchTempC, hasCold)
		if !okT {
			return
		}
		dispatchTemp = v
	}
	params := sqlcgen.UpdateInterMerchantTransferShippingParams{
		TransferID: t.ID, UpdatedBy: AuthUserID(c),
		CarrierName: nargText(req.CarrierName), CarrierRef: nargText(req.CarrierRef),
		FromAddress: nargText(req.FromAddress), FromPhone: nargText(req.FromPhone),
		ToAddress: nargText(req.ToAddress), ToPhone: nargText(req.ToPhone),
	}
	if dispatchTemp != nil {
		params.DispatchTempC = numericFromTempC(*dispatchTemp)
	}
	updated, err := q.UpdateInterMerchantTransferShipping(c.Request.Context(), params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Bukan draft/sent (id sudah lolos 404 di loadInterMerchantTransfer).
			c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition"})
			return
		}
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	enr, err := loadIMTEnrichment(c.Request.Context(), q, updated, true)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// PATCH shipping hanya draft/sent — bukti serah terima selalu null.
	c.JSON(http.StatusOK, gin.H{"data": interMerchantTransferJSON(updated, saved, enr, nil), "meta": gin.H{}})
}

// DeleteInterMerchantTransferHandler godoc
// @Summary Delete a draft inter-merchant transfer
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Transfer UUID"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inter-merchant-transfers/{id} [delete]
func DeleteInterMerchantTransferHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	t, ok := loadInterMerchantTransfer(c, q, c.Param("id"))
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, t.FromMerchantID) {
		return
	}
	// Kontrak review-ready 2026-12-08: hanya draf yang boleh dihapus
	// (baris ter-cascade lewat FK ON DELETE CASCADE).
	rows, err := q.DeleteInterMerchantTransferDraft(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if rows == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "INVALID_STATE"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": t.ID.String()}, "meta": gin.H{}})
}

// DeleteDestructionHandler godoc
// @Summary Delete a draft destruction
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Destruction UUID"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /destructions/{id} [delete]
func DeleteDestructionHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	d, ok := loadDestruction(c, q, c.Param("id"))
	if !ok {
		return
	}
	// Kontrak review-ready 2026-12-08: hanya draf yang boleh dihapus
	// (baris ter-cascade lewat FK ON DELETE CASCADE).
	rows, err := q.DeleteDestructionDraft(c.Request.Context(), d.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if rows == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "INVALID_STATE"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": d.ID.String()}, "meta": gin.H{}})
}

// ListInterMerchantTransfersHandler godoc
// @Summary List a sender merchant's inter-merchant transfers (?status=sent = in transit)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param status query string false "Filter by status (sent|received|cancelled)"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/inter-merchant-transfers [get]
func ListInterMerchantTransfersHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	var status pgtype.Text
	if v := c.Query("status"); v != "" {
		status = pgtype.Text{String: v, Valid: true}
	}
	q := sqlcgen.New(TxFromContext(c))
	// Dual-shape (plan 2026-12-05-gudang-p1a-api-list-stok Task 4): no
	// limit/offset → the legacy response, unchanged.
	if c.Query("limit") == "" && c.Query("offset") == "" {
		rows, err := q.ListInterMerchantTransfers(c.Request.Context(), sqlcgen.ListInterMerchantTransfersParams{
			CompanyID: AuthCompanyID(c), Status: status,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data := make([]gin.H, 0, len(rows))
		for _, t := range rows {
			enr, err := loadIMTEnrichment(c.Request.Context(), q, t, false)
			if err != nil {
				respondInternalError(c, err)
				return
			}
			data = append(data, interMerchantTransferJSON(t, nil, enr, nil))
		}
		c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
		return
	}
	filters := sqlcgen.CountInterMerchantTransfersParams{CompanyID: AuthCompanyID(c), Status: status}
	filters.Q = nargQueryText(c, "q")
	limit, offset := paginationParamsDefault(c, 20)
	rows, err := q.ListInterMerchantTransfersPaged(c.Request.Context(), sqlcgen.ListInterMerchantTransfersPagedParams{
		CompanyID: filters.CompanyID,
		Status:    filters.Status,
		Q:         filters.Q,
		Limit:     pgtype.Int4{Int32: limit, Valid: true},
		Offset:    pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountInterMerchantTransfers(c.Request.Context(), filters)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, t := range rows {
		attachments, err := q.CountInterMerchantTransferAttachments(c.Request.Context(), t.ID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data = append(data, imtListRowJSON(t, attachments))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// imtListRowJSON renders the paged IMT row (mockup V10b kolom Asal→Tujuan/
// Pengirim/Waktu kirim/Diterima: nama merchant & user + line_count).
// attachment_count (D-F) ditambah pada LIST — N+1 disengaja, pola compliance GR.
func imtListRowJSON(t sqlcgen.ListInterMerchantTransfersPagedRow, attachmentCount int64) gin.H {
	return gin.H{
		"id":                 t.ID.String(),
		"company_id":         t.CompanyID.String(),
		"from_merchant_id":   t.FromMerchantID.String(),
		"to_merchant_id":     t.ToMerchantID.String(),
		"from_location_id":   t.FromLocationID.String(),
		"to_location_id":     t.ToLocationID.String(),
		"imt_no":             t.ImtNo,
		"status":             t.Status,
		"note":               textOrNil(t.Note),
		"sent_at":            tsOrNil(t.SentAt),
		"sent_by":            uuidOrNil(t.SentBy),
		"received_at":        tsOrNil(t.ReceivedAt),
		"received_by":        uuidOrNil(t.ReceivedBy),
		"received_on":        dateOrNil(t.ReceivedOn),
		"created_at":         tsOrNil(t.CreatedAt),
		"row_version":        t.RowVersion,
		"from_merchant_name": t.FromMerchantName,
		"to_merchant_name":   t.ToMerchantName,
		"sent_by_name":       t.SentByName,
		"received_by_name":   t.ReceivedByName,
		"line_count":         t.LineCount,
		"attachment_count":   attachmentCount,
	}
}

// GetInterMerchantTransferHandler godoc
// @Summary Fetch one inter-merchant transfer with its lines
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Transfer UUID"
// @Success 200 {object} apiResponse
// @Router /inter-merchant-transfers/{id} [get]
func GetInterMerchantTransferHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	t, ok := loadInterMerchantTransfer(c, q, c.Param("id"))
	if !ok {
		return
	}
	if AuthMerchantID(c) == t.ToMerchantID {
		if !RequirePermissionForMerchant(c, PermStockManage, t.ToMerchantID) {
			return
		}
	} else if !RequirePermissionForMerchant(c, PermStockManage, t.FromMerchantID) {
		return
	}
	lines, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	enr, err := loadIMTEnrichment(c.Request.Context(), q, t, true)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// R-02/E10: bukti serah terima terbaca pengirim DAN penerima (RLS
	// company-level) — pengirim mencetak salinan "Rangkap".
	handover, okH := loadIMTHandoverProof(c, q, t.ID)
	if !okH {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": interMerchantTransferJSON(t, lines, enr, handover), "meta": gin.H{}})
}

// ReceiveInterMerchantTransferHandler godoc
// @Summary Receive an in-transit transfer (transfer_in moves + HPP at receiver)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Transfer UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inter-merchant-transfers/{id}/receive [post]
func ReceiveInterMerchantTransferHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	t, ok := loadInterMerchantTransfer(c, q, c.Param("id"))
	if !ok {
		return
	}
	// Only the receiving merchant may receive (spec §5.2 #4).
	if AuthMerchantID(c) != t.ToMerchantID {
		c.JSON(http.StatusForbidden, gin.H{"error": "wrong receiving merchant"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, t.ToMerchantID) {
		return
	}
	if t.Status != "sent" {
		c.JSON(http.StatusConflict, gin.H{"error": "transfer is not sent"})
		return
	}
	lines, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Lokasi masuk: penerima menentukan (000133) — wajib bila draf/kiriman
	// tidak membawa to_location_id; divalidasi milik merchant penerima.
	var toLocationID pgtype.UUID
	var req struct {
		ToLocationID string          `json:"to_location_id"`
		Signature    json.RawMessage `json:"signature"`
		ReceiveTempC json.RawMessage `json:"receive_temp_c"`
	}
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	// R-02: tanda tangan digital WAJIB — divalidasi SEBELUM tulis apa pun
	// (status dokumen tetap `sent`).
	if _, errSig := parseHandoverSignature(req.Signature); errSig != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "signature_required"})
		return
	}
	// Suhu terima (R-06): hanya untuk rantai dingin, angka, rentang −50…50 —
	// pelanggaran → 400 INVALID_PARAM (pola dispatch_temp_c).
	hasCold, err := q.InterMerchantTransferHasColdChain(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	receiveTemp, okT := resolveDispatchTempC(c, req.ReceiveTempC, hasCold)
	if !okT {
		return
	}
	if req.ToLocationID != "" {
		tl, okTL := parseUUID(req.ToLocationID)
		if !okTL {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to_location_id"})
			return
		}
		toLocationID = tl
	}
	if !toLocationID.Valid {
		toLocationID = t.ToLocationID
	}
	if !toLocationID.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "to_location_id required"})
		return
	}
	if locRow, err := q.GetLocationByID(c.Request.Context(), toLocationID); err != nil {
		respondInternalError(c, err)
		return
	} else if locRow.MerchantID != t.ToMerchantID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to_location_id"})
		return
	}
	// received_on follows the receiving merchant's business day (txDayStart).
	loc, err := merchantLocation(c.Request.Context(), q, t.ToMerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dayStart, err := txDayStart(c.Request.Context(), q, loc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, l := range lines {
		// HPP at the receiver moves forward with the shipped cost (spec §9.3).
		if l.Source == "purchase" {
			if _, err := q.ApplyReceiptMovingAverage(c.Request.Context(), sqlcgen.ApplyReceiptMovingAverageParams{
				CompanyID: t.CompanyID, MerchantID: t.ToMerchantID, ItemID: l.ItemID,
				UnitCost: l.UnitCost, BaseQty: l.BaseQty,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		if _, err := applyStockMove(c.Request.Context(), q, t.ToMerchantID, t.CompanyID, AuthUserID(c), stockMoveInput{
			Key:      stockKey{LocationID: toLocationID, LotID: l.LotID, Source: l.Source, Status: l.Status},
			ItemID:   l.ItemID,
			Qty:      l.BaseQty,
			UnitCost: l.UnitCost,
			MoveType: "transfer_in",
			RefType:  "inter_merchant_transfer",
			RefID:    t.ID,
			MoveDate: dayStart,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	receivedParams := sqlcgen.MarkInterMerchantTransferReceivedParams{
		ReceivedBy: AuthUserID(c), ReceivedOn: pgDate(dayStart), TransferID: t.ID,
		ToLocationID: toLocationID,
	}
	if receiveTemp != nil {
		receivedParams.ReceiveTempC = numericFromTempC(*receiveTemp)
	}
	received, err := q.MarkInterMerchantTransferReceived(c.Request.Context(), receivedParams)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "transfer is not sent"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// R-02/D-A: bukti serah terima bertanda tangan — SATU baris per dokumen
	// (UNIQUE owner_type+owner_id), dalam transaksi receive yang sama.
	receiverName, err := q.GetUserFullName(c.Request.Context(), AuthUserID(c))
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if _, err := q.InsertHandoverProof(c.Request.Context(), sqlcgen.InsertHandoverProofParams{
		CompanyID: t.CompanyID, MerchantID: t.ToMerchantID,
		OwnerType: "inter_merchant_transfer", OwnerID: t.ID,
		DocNo: t.ImtNo, ReceiverName: receiverName,
		ReceiverUserID: AuthUserID(c), Signature: []byte(req.Signature),
		CreatedBy: AuthUserID(c),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	enr, err := loadIMTEnrichment(c.Request.Context(), q, received, true)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	handover, okH := loadIMTHandoverProof(c, q, t.ID)
	if !okH {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": interMerchantTransferJSON(received, saved, enr, handover), "meta": gin.H{}})
}

// CancelInterMerchantTransferHandler godoc
// @Summary Cancel an in-transit transfer (stock + HPP back at the sender)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Transfer UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inter-merchant-transfers/{id}/cancel [post]
func CancelInterMerchantTransferHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	t, ok := loadInterMerchantTransfer(c, q, c.Param("id"))
	if !ok {
		return
	}
	// Cancel is the sender's prerogative (spec §5.2 #4): the active session
	// must be the sender merchant before the permission check.
	if AuthMerchantID(c) != t.FromMerchantID {
		c.JSON(http.StatusForbidden, gin.H{"error": "wrong sending merchant"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, t.FromMerchantID) {
		return
	}
	if t.Status != "sent" {
		c.JSON(http.StatusConflict, gin.H{"error": "transfer is not sent"})
		return
	}
	lines, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Cancelled-back moves follow the sending merchant's business day.
	cancelLoc, err := merchantLocation(c.Request.Context(), q, t.FromMerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moveDate, err := txDayStart(c.Request.Context(), q, cancelLoc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, l := range lines {
		// Re-apply the sender's HPP with the shipped cost (spec §9.3).
		if l.Source == "purchase" {
			if _, err := q.ApplyReceiptMovingAverage(c.Request.Context(), sqlcgen.ApplyReceiptMovingAverageParams{
				CompanyID: t.CompanyID, MerchantID: t.FromMerchantID, ItemID: l.ItemID,
				UnitCost: l.UnitCost, BaseQty: l.BaseQty,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		// Cancel restores the sender balance with its supplier dimension
		// (amendment 2026-10-21); the sender's slot still carries it.
		var supplierID pgtype.UUID
		if l.Source == "consignment" {
			sup, errS := balanceSupplierAtSlot(c.Request.Context(), TxFromContext(c),
				t.FromMerchantID, t.FromLocationID, l.LotID, l.Source, l.Status)
			if errors.Is(errS, errConsignmentSupplierAmbiguous) {
				c.JSON(http.StatusConflict, gin.H{"error": "consignment supplier ambiguous"})
				return
			}
			if errS != nil {
				respondInternalError(c, errS)
				return
			}
			supplierID = sup
		}
		if _, err := applyStockMove(c.Request.Context(), q, t.FromMerchantID, t.CompanyID, AuthUserID(c), stockMoveInput{
			Key:      stockKey{LocationID: t.FromLocationID, LotID: l.LotID, Source: l.Source, Status: l.Status, SupplierID: supplierID},
			ItemID:   l.ItemID,
			Qty:      l.BaseQty,
			UnitCost: l.UnitCost,
			MoveType: "transfer_in",
			RefType:  "inter_merchant_transfer",
			RefID:    t.ID,
			MoveDate: moveDate,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	cancelled, err := q.MarkInterMerchantTransferCancelled(c.Request.Context(), sqlcgen.MarkInterMerchantTransferCancelledParams{
		UpdatedBy: AuthUserID(c), TransferID: t.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "transfer is not sent"})
			return
		}
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListInterMerchantTransferLines(c.Request.Context(), t.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	enr, err := loadIMTEnrichment(c.Request.Context(), q, cancelled, true)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": interMerchantTransferJSON(cancelled, saved, enr, nil), "meta": gin.H{}})
}
