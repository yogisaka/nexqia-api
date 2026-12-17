// internal/server/goods_receipt.go
// Supplier master data and goods-receipt API (plan 2026-10-07-inventory-17a
// Task 4, spec 2026-10-07-inventory-17-stock-procurement §4.1): supplier CRUD
// (company- and merchant-level), receipt drafts and posting — lots, stock
// balances, moving-average HPP, formulary reference price + proposals — and
// void with per-line availability checks and reversal moves.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermStockReceive guards supplier master data and goods receipts
// (permission inventory.stock.receive, migration 000071).
const PermStockReceive = "inventory.stock.receive"

// RegisterStockRoutes registers the supplier and goods-receipt endpoints
// under the authenticated router group (wired in server.go right after
// RegisterFeeRoutes).
func RegisterStockRoutes(rg *gin.RouterGroup) {
	rg.GET("/merchants/:id/suppliers", ListSuppliersHandler)
	rg.POST("/suppliers", CreateSupplierHandler)
	rg.PATCH("/suppliers/:id", UpdateSupplierHandler)
	rg.DELETE("/suppliers/:id", DeleteSupplierHandler)

	rg.POST("/merchants/:id/goods-receipts", CreateGoodsReceiptHandler)
	rg.GET("/merchants/:id/goods-receipts", ListGoodsReceiptsHandler)
	rg.GET("/goods-receipts/:id", GetGoodsReceiptHandler)
	rg.PATCH("/goods-receipts/:id", UpdateGoodsReceiptHandler)
	rg.POST("/goods-receipts/:id/post", PostGoodsReceiptHandler)
	rg.POST("/goods-receipts/:id/void", VoidGoodsReceiptHandler)

	// Gudang P3b (plan 2026-12-06-gudang-p3b-api-kepatuhan Task 2 (d)/(e)):
	// lampiran dokumen penerimaan + hapus draf. AccessLog mengikuti kontrak.
	rg.POST("/goods-receipts/:id/attachments",
		AccessLog("goods_receipt", "attachment-upload", ":id"), UploadGoodsReceiptAttachmentHandler)
	rg.GET("/goods-receipts/:id/attachments", ListGoodsReceiptAttachmentsHandler)
	rg.GET("/goods-receipts/:id/attachments/:mediaId/content",
		AccessLog("goods_receipt", "attachment-download", ":id"), DownloadGoodsReceiptAttachmentHandler)
	rg.DELETE("/goods-receipts/:id/attachments/:mediaId",
		AccessLog("goods_receipt", "attachment-delete", ":id"), DeleteGoodsReceiptAttachmentHandler)
	rg.DELETE("/goods-receipts/:id",
		AccessLog("goods_receipt", "delete", ":id"), DeleteGoodsReceiptHandler)

	// Stock reports (Task 6, spec §4.6) — read-only, PermStockView.
	rg.GET("/merchants/:id/stock", StockOnHandHandler)
	rg.GET("/merchants/:id/stock/near-expiry", StockNearExpiryHandler)
	rg.GET("/merchants/:id/stock/reorder", StockReorderHandler)
	rg.GET("/merchants/:id/stock-card", StockCardHandler)

	// Stock operations (Task 5, spec §4.3–4.5).
	rg.POST("/merchants/:id/stock/usage", StockUsageHandler)
	rg.POST("/merchants/:id/stock/transfers", StockTransferHandler)
	rg.POST("/merchants/:id/stock/adjustments", StockAdjustmentHandler)
	rg.POST("/merchants/:id/stock/status-change", StockStatusChangeHandler)
	rg.PATCH("/lots/:id/recall", RecallLotHandler)
	rg.POST("/merchants/:id/stock-counts", CreateStockCountHandler)
	rg.PUT("/stock-counts/:id/lines", UpdateStockCountLinesHandler)
	rg.POST("/stock-counts/:id/post", PostStockCountHandler)
	rg.DELETE("/stock-counts/:id", DeleteStockCountHandler)
	rg.PUT("/merchants/:id/stock-levels", PutStockLevelsHandler)
	// Gudang list endpoints (plan 2026-12-05-gudang-p1a-api-list-stok
	// Task 6 (b)): read-only, PermStockView di dalam handler.
	rg.GET("/merchants/:id/stock-levels", GetStockLevelsHandler)
	rg.GET("/merchants/:id/stock/ops-history", StockOpsHistoryHandler)
	// Bukti serah terima (plan 2026-12-10-inventory-dokumen-bukti plan-02
	// Task 3, E10): read one signed handover proof per owner document,
	// PermStockView + guard milik di dalam handler.
	rg.GET("/merchants/:id/handovers/:ownerType/:ownerId",
		AccessLog("handover_proof", "read", ":ownerId"), GetHandoverProofHandler)

	// Lampiran dokumen generik (plan 2026-12-10-inventory-dokumen-bukti
	// plan-02 Task 6, E6–E8): whitelist per kind — satu grup route per
	// ownerType agar AccessLog mencatat ownerType sebagai resource literal;
	// ownerType di luar whitelist tidak punya route → 404.
	for _, ownerType := range documentAttachmentOwnerTypes {
		base := "/merchants/:id/document-attachments/" + ownerType
		rg.POST(base+"/:ownerId",
			AccessLog(ownerType, "attachment-upload", ":ownerId"),
			func(c *gin.Context) { UploadDocumentAttachmentHandler(c, ownerType) })
		rg.GET(base+"/:ownerId", func(c *gin.Context) { ListDocumentAttachmentsHandler(c, ownerType) })
		rg.GET(base+"/:ownerId/:mediaId/content",
			AccessLog(ownerType, "attachment-download", ":ownerId"),
			func(c *gin.Context) { DownloadDocumentAttachmentHandler(c, ownerType) })
		rg.DELETE(base+"/:ownerId/:mediaId",
			AccessLog(ownerType, "attachment-delete", ":ownerId"),
			func(c *gin.Context) { DeleteDocumentAttachmentHandler(c, ownerType) })
	}
	rg.GET("/merchants/:id/stock-counts", ListStockCountsHandler)
	rg.GET("/merchants/:id/stock-counts/last", StockCountsLastHandler)
	rg.GET("/stock-counts/:id", GetStockCountDetailHandler)
	rg.GET("/merchants/:id/inventory-settings", GetInventorySettingsHandler)
	rg.PATCH("/merchants/:id/inventory-settings", PatchInventorySettingsHandler)
}

// numericExact renders a pgtype numeric as its exact decimal string
// (scale taken from Exp), e.g. numeric(19,6) → "10000.000000".
func numericExact(n pgtype.Numeric) string {
	if !n.Valid || n.Int == nil {
		return "0"
	}
	s := n.Int.String()
	if n.Exp >= 0 {
		return s + strings.Repeat("0", int(n.Exp))
	}
	frac := -int(n.Exp)
	if len(s) <= frac {
		s = strings.Repeat("0", frac-len(s)+1) + s
	}
	return s[:len(s)-frac] + "." + s[len(s)-frac:]
}

// numericExactOrNil is numericExact for nullable result columns.
func numericExactOrNil(n pgtype.Numeric) any {
	if !n.Valid {
		return nil
	}
	return numericExact(n)
}

// parseNumeric reads a decimal string (JSON input) into a pgtype numeric.
func parseNumeric(s string) (pgtype.Numeric, error) {
	var n pgtype.Numeric
	if err := n.Scan(strings.TrimSpace(s)); err != nil {
		return pgtype.Numeric{}, err
	}
	return n, nil
}

// numericToRat converts a stored numeric to an exact rational for the pure
// landed-cost engine (receipt_cost.go).
func numericToRat(n pgtype.Numeric) *big.Rat {
	if !n.Valid || n.Int == nil {
		return new(big.Rat)
	}
	r := new(big.Rat).SetInt(n.Int)
	if n.Exp != 0 {
		scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(absI64(int64(n.Exp)))), nil)
		sr := new(big.Rat).SetInt(scale)
		if n.Exp > 0 {
			r.Mul(r, sr)
		} else {
			r.Quo(r, sr)
		}
	}
	return r
}

func absI64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// negateNumeric returns -n exactly (used for reversal move quantities).
func negateNumeric(n pgtype.Numeric) pgtype.Numeric {
	if !n.Valid || n.Int == nil {
		return pgtype.Numeric{Valid: true}
	}
	return pgtype.Numeric{Int: new(big.Int).Neg(n.Int), Exp: n.Exp, Valid: true}
}

// parseDateStr reads a YYYY-MM-DD JSON string into a pgtype date.
func parseDateStr(s string) (pgtype.Date, bool) {
	var d pgtype.Date
	if s == "" {
		return d, true
	}
	if err := d.Scan(s); err != nil {
		return pgtype.Date{}, false
	}
	return d, true
}

// monthsLeft is the whole months of shelf life between from and to; a
// not-yet-reached day of month counts the running month as partial.
func monthsLeft(from, to time.Time) int {
	m := (to.Year()-from.Year())*12 + int(to.Month()) - int(from.Month())
	if to.Day() < from.Day() {
		m--
	}
	if m < 0 {
		m = 0
	}
	return m
}

func int4OrNil(n pgtype.Int4) any {
	if !n.Valid {
		return nil
	}
	return n.Int32
}

// §4.1 suppliers.

func supplierJSON(s sqlcgen.CoreSupplier) gin.H {
	var bank any
	if len(s.BankAccount) > 0 {
		bank = json.RawMessage(s.BankAccount)
	}
	return gin.H{
		"id":                  s.ID.String(),
		"merchant_id":         uuidOrNil(s.MerchantID),
		"code":                s.Code,
		"name":                s.Name,
		"pic_name":            textOrNil(s.PicName),
		"pic_phone":           textOrNil(s.PicPhone),
		"address":             textOrNil(s.Address),
		"npwp":                textOrNil(s.Npwp),
		"bank_account":        bank,
		"credit_limit":        numericJSON(s.CreditLimit),
		"lead_time_days":      int4OrNil(s.LeadTimeDays),
		"lead_time_cito_days": int4OrNil(s.LeadTimeCitoDays),
		"payment_term_days":   int4OrNil(s.PaymentTermDays),
		"contract_start_date": dateOrNil(s.ContractStartDate),
		"contract_end_date":   dateOrNil(s.ContractEndDate),
		"is_active":           s.IsActive,
		"row_version":         s.RowVersion,
	}
}

type createSupplierRequest struct {
	MerchantID        string          `json:"merchant_id"`
	Code              string          `json:"code" binding:"required"`
	Name              string          `json:"name" binding:"required"`
	PicName           string          `json:"pic_name"`
	PicPhone          string          `json:"pic_phone"`
	Address           string          `json:"address"`
	Npwp              string          `json:"npwp"`
	BankAccount       json.RawMessage `json:"bank_account"`
	CreditLimit       *string         `json:"credit_limit"`
	LeadTimeDays      *int32          `json:"lead_time_days"`
	LeadTimeCitoDays  *int32          `json:"lead_time_cito_days"`
	PaymentTermDays   *int32          `json:"payment_term_days"`
	ContractStartDate string          `json:"contract_start_date"`
	ContractEndDate   string          `json:"contract_end_date"`
	IsActive          *bool           `json:"is_active"`
}

type patchSupplierRequest struct {
	Name              *string         `json:"name"`
	PicName           *string         `json:"pic_name"`
	PicPhone          *string         `json:"pic_phone"`
	Address           *string         `json:"address"`
	Npwp              *string         `json:"npwp"`
	BankAccount       json.RawMessage `json:"bank_account"`
	CreditLimit       *string         `json:"credit_limit"`
	LeadTimeDays      *int32          `json:"lead_time_days"`
	LeadTimeCitoDays  *int32          `json:"lead_time_cito_days"`
	PaymentTermDays   *int32          `json:"payment_term_days"`
	ContractStartDate *string         `json:"contract_start_date"`
	ContractEndDate   *string         `json:"contract_end_date"`
	IsActive          *bool           `json:"is_active"`
	RowVersion        int64           `json:"row_version"`
}

// loadSupplier fetches a live supplier and checks PermStockReceive at its
// scope: merchant-level rows need the merchant permission, company-level
// rows the company-level permission.
func loadSupplier(c *gin.Context, q *sqlcgen.Queries, rawID string) (sqlcgen.CoreSupplier, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.CoreSupplier{}, false
	}
	s, err := q.GetSupplierByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "supplier not found"})
		return sqlcgen.CoreSupplier{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.CoreSupplier{}, false
	}
	if s.MerchantID.Valid {
		if !RequirePermissionForMerchant(c, PermStockReceive, s.MerchantID) {
			return sqlcgen.CoreSupplier{}, false
		}
	} else if !RequireCompanyLevelPermission(c, PermStockReceive) {
		return sqlcgen.CoreSupplier{}, false
	}
	return s, true
}

// ListSuppliersHandler godoc
// @Summary List the suppliers visible to a merchant (company + its own)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/suppliers [get]
func ListSuppliersHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockReceive, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListSuppliers(c.Request.Context(), sqlcgen.ListSuppliersParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, s := range rows {
		data = append(data, supplierJSON(s))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// CreateSupplierHandler godoc
// @Summary Create a merchant-level or company-level supplier
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body createSupplierRequest true "Supplier fields"
// @Success 201 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /suppliers [post]
func CreateSupplierHandler(c *gin.Context) {
	var req createSupplierRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var merchantID pgtype.UUID
	if req.MerchantID != "" {
		id, ok := parseUUID(req.MerchantID)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid merchant_id"})
			return
		}
		if !RequirePermissionForMerchant(c, PermStockReceive, id) {
			return
		}
		// RLS pins supplier rows to the session merchant (X-Merchant-ID); a
		// cross-merchant create could only fail deep inside the transaction.
		if header := c.GetHeader("X-Merchant-ID"); header != "" {
			hid, okH := parseUUID(header)
			if !okH {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid X-Merchant-ID"})
				return
			}
			if hid != id {
				c.JSON(http.StatusForbidden, gin.H{"error": "supplier merchant mismatch"})
				return
			}
		}
		merchantID = id
	} else if !RequireCompanyLevelPermission(c, PermStockReceive) {
		return
	}
	start, errS := optDate(req.ContractStartDate)
	end, errE := optDate(req.ContractEndDate)
	if errS != nil || errE != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid contract date"})
		return
	}
	var creditLimit pgtype.Numeric
	if req.CreditLimit != nil && *req.CreditLimit != "" {
		var err error
		if creditLimit, err = parseNumeric(*req.CreditLimit); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid credit_limit"})
			return
		}
	}
	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}
	q := sqlcgen.New(TxFromContext(c))
	s, err := q.InsertSupplier(c.Request.Context(), sqlcgen.InsertSupplierParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		Code: req.Code, Name: req.Name,
		PicName: pgText(req.PicName), PicPhone: pgText(req.PicPhone),
		Address: pgText(req.Address), Npwp: pgText(req.Npwp),
		BankAccount: []byte(req.BankAccount), CreditLimit: creditLimit,
		LeadTimeDays: optInt4(req.LeadTimeDays), LeadTimeCitoDays: optInt4(req.LeadTimeCitoDays),
		PaymentTermDays:   optInt4(req.PaymentTermDays),
		ContractStartDate: start, ContractEndDate: end,
		IsActive: isActive, CreatedBy: AuthUserID(c),
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			c.JSON(http.StatusConflict, gin.H{"error": "supplier code already exists"})
			return
		}
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": supplierJSON(s), "meta": gin.H{}})
}

// UpdateSupplierHandler godoc
// @Summary Update a supplier (optimistic locking)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Supplier UUID"
// @Param request body patchSupplierRequest true "Supplier fields"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /suppliers/{id} [patch]
func UpdateSupplierHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	s, ok := loadSupplier(c, q, c.Param("id"))
	if !ok {
		return
	}
	var req patchSupplierRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.RowVersion <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "row_version is required"})
		return
	}
	if req.RowVersion != int64(s.RowVersion) {
		c.JSON(http.StatusConflict, gin.H{"error": "supplier changed, reload"})
		return
	}
	var creditLimit pgtype.Numeric
	if req.CreditLimit != nil && *req.CreditLimit != "" {
		var err error
		if creditLimit, err = parseNumeric(*req.CreditLimit); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid credit_limit"})
			return
		}
	}
	start := pgtype.Date{}
	if req.ContractStartDate != nil {
		if v, okD := parseDateStr(*req.ContractStartDate); !okD {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid contract date"})
			return
		} else {
			start = v
		}
	}
	end := pgtype.Date{}
	if req.ContractEndDate != nil {
		if v, okD := parseDateStr(*req.ContractEndDate); !okD {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid contract date"})
			return
		} else {
			end = v
		}
	}
	updated, err := q.UpdateSupplier(c.Request.Context(), sqlcgen.UpdateSupplierParams{
		Name: nargText(req.Name), PicName: nargText(req.PicName),
		PicPhone: nargText(req.PicPhone), Address: nargText(req.Address),
		Npwp: nargText(req.Npwp), BankAccount: []byte(req.BankAccount),
		CreditLimit:  creditLimit,
		LeadTimeDays: optInt4(req.LeadTimeDays), LeadTimeCitoDays: optInt4(req.LeadTimeCitoDays),
		PaymentTermDays:   optInt4(req.PaymentTermDays),
		ContractStartDate: start,
		ContractEndDate:   end,
		IsActive:          nargBool(req.IsActive),
		UpdatedBy:         AuthUserID(c), SupplierID: s.ID, ExpectedRowVersion: s.RowVersion,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "supplier changed, reload"})
			return
		}
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": supplierJSON(updated), "meta": gin.H{}})
}

// DeleteSupplierHandler godoc
// @Summary Soft-delete a supplier
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Supplier UUID"
// @Success 200 {object} apiResponse
// @Router /suppliers/{id} [delete]
func DeleteSupplierHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	s, ok := loadSupplier(c, q, c.Param("id"))
	if !ok {
		return
	}
	if _, err := q.SoftDeleteSupplier(c.Request.Context(), sqlcgen.SoftDeleteSupplierParams{
		SupplierID: s.ID, DeletedBy: AuthUserID(c),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": s.ID.String()}, "meta": gin.H{}})
}

// §4.1 goods receipts.

// receiptLineMeta carries per-line response facts that are not columns of
// inventory.goods_receipt_line: the requested consignment supplier (kept only
// for create/patch responses) and the line's registered serial count.
type receiptLineMeta struct {
	SupplierID  pgtype.UUID
	SerialCount int
}

func receiptLineJSON(l sqlcgen.InventoryGoodsReceiptLine, meta receiptLineMeta, hasMeta bool) gin.H {
	var supplier any
	serialCount := any(nil)
	if hasMeta {
		supplier = uuidOrNil(meta.SupplierID)
		if meta.SerialCount > 0 {
			serialCount = meta.SerialCount
		}
	}
	return gin.H{
		"id":                      l.ID.String(),
		"item_id":                 l.ItemID.String(),
		"item_unit_id":            l.ItemUnitID.String(),
		"pack_qty":                numericExact(l.PackQty),
		"pack_content":            numericExact(l.PackContent),
		"bonus_pack_qty":          numericExact(l.BonusPackQty),
		"pack_price":              numericExact(l.PackPrice),
		"line_discount_percent":   numericExact(l.LineDiscountPercent),
		"batch_no":                textOrNil(l.BatchNo),
		"expiry_date":             dateOrNil(l.ExpiryDate),
		"short_shelf_life_reason": textOrNil(l.ShortShelfLifeReason),
		"base_qty":                numericExactOrNil(l.BaseQty),
		"unit_cost":               numericExactOrNil(l.UnitCost),
		"hna_ppn_per_pack":        numericExactOrNil(l.HnaPpnPerPack),
		"lot_id":                  uuidOrNil(l.LotID),
		"purchase_order_line_id":  uuidOrNil(l.PurchaseOrderLineID),
		"supplier_id":             supplier,
		"serial_count":            serialCount,
	}
}

// receiptSerialCounts counts still-unissued in-stock serials per item at the
// receipt's location — receive-registered serials carry no line link, so the
// count is per item+location (spec 17b §6.2 #2).
func receiptSerialCounts(c *gin.Context, r sqlcgen.InventoryGoodsReceipt, lines []sqlcgen.InventoryGoodsReceiptLine) map[pgtype.UUID]receiptLineMeta {
	counts := map[pgtype.UUID]receiptLineMeta{}
	rows, err := TxFromContext(c).Query(c.Request.Context(), `
		SELECT item_id, count(*) FROM inventory.serial
		WHERE merchant_id = $1 AND location_id = $2
		  AND status = 'in_stock' AND issued_ref_type IS NULL
		GROUP BY item_id`, r.MerchantID, r.LocationID)
	if err != nil {
		return counts
	}
	defer rows.Close()
	perItem := map[pgtype.UUID]int{}
	for rows.Next() {
		var itemID pgtype.UUID
		var n int
		if err := rows.Scan(&itemID, &n); err == nil {
			perItem[itemID] = n
		}
	}
	for _, l := range lines {
		counts[l.ID] = receiptLineMeta{SerialCount: perItem[l.ItemID]}
	}
	return counts
}

func goodsReceiptJSON(r sqlcgen.InventoryGoodsReceipt, lines []sqlcgen.InventoryGoodsReceiptLine, lineMeta map[pgtype.UUID]receiptLineMeta) gin.H {
	out := gin.H{
		"id":                r.ID.String(),
		"merchant_id":       r.MerchantID.String(),
		"receipt_no":        r.ReceiptNo,
		"supplier_id":       uuidOrNil(r.SupplierID),
		"location_id":       r.LocationID.String(),
		"source":            r.Source,
		"purchase_order_id": uuidOrNil(r.PurchaseOrderID),
		"invoice_no":        textOrNil(r.InvoiceNo),
		"invoice_date":      dateOrNil(r.InvoiceDate),
		"received_on":       dateText(r.ReceivedOn),
		"invoice_discount":  numericJSON(r.InvoiceDiscount),
		"freight":           numericJSON(r.Freight),
		"vat_included":      r.VatIncluded,
		"vat_percent":       numericJSON(r.VatPercent),
		"status":            r.Status,
		"note":              textOrNil(r.Note),
		"void_reason":       textOrNil(r.VoidReason),
		"posted_at":         tsOrNil(r.PostedAt),
		"row_version":       r.RowVersion,
	}
	if lines != nil {
		rendered := make([]gin.H, 0, len(lines))
		for _, l := range lines {
			meta, ok := lineMeta[l.ID]
			rendered = append(rendered, receiptLineJSON(l, meta, ok))
		}
		out["lines"] = rendered
	}
	return out
}

type receiptLineRequest struct {
	ItemID               string `json:"item_id" binding:"required"`
	ItemUnitID           string `json:"item_unit_id" binding:"required"`
	PackQty              string `json:"pack_qty" binding:"required"`
	PackContent          string `json:"pack_content"`
	BonusPackQty         string `json:"bonus_pack_qty"`
	PackPrice            string `json:"pack_price"`
	LineDiscountPercent  string `json:"line_discount_percent"`
	BatchNo              string `json:"batch_no"`
	ExpiryDate           string `json:"expiry_date"`
	ShortShelfLifeReason string `json:"short_shelf_life_reason"`
	// Catatan inspeksi penerimaan per baris (P3b T3 (a), migrasi 000127):
	// alasan tertulis bila harga/ED/kondisi baris menyimpang dari PO.
	InspectionNote string `json:"inspection_note"`
	// Optional PO linkage (spec §4.2 #4): the PO line this receipt line
	// fulfils; null/empty = a line without a purchase order.
	PurchaseOrderLineID *string `json:"purchase_order_line_id"`
	// Consignment dimension (spec 17b §6.2 #1): required on every line of a
	// consignment receipt, ignored for other sources.
	SupplierID *string `json:"supplier_id"`
	// Serial numbers (spec 17b §6.2 #2): one per base unit when the item
	// tracks serials.
	Serials []string `json:"serials"`
}

type receiptRequest struct {
	SupplierID      string `json:"supplier_id"`
	LocationID      string `json:"location_id" binding:"required"`
	Source          string `json:"source"`
	InvoiceNo       string `json:"invoice_no"`
	InvoiceDate     string `json:"invoice_date"`
	ReceivedOn      string `json:"received_on" binding:"required"`
	InvoiceDiscount string `json:"invoice_discount"`
	Freight         string `json:"freight"`
	VatIncluded     *bool  `json:"vat_included"`
	VatPercent      string `json:"vat_percent"`
	Note            string `json:"note"`
	// Optional PO linkage: receiving against this purchase order validates
	// the supplier, the referenced lines and the order status.
	PurchaseOrderID *string              `json:"purchase_order_id"`
	Lines           []receiptLineRequest `json:"lines" binding:"required,min=1,dive"`
	RowVersion      int64                `json:"row_version"`
}

// validReceiptSource reports whether s is one of the receipt sources.
func validReceiptSource(s string) bool {
	switch s {
	case "purchase", "program", "grant", "consignment":
		return true
	}
	return false
}

// loadGoodsReceipt fetches a live receipt and checks PermStockReceive at its
// merchant. Writes 400/403/404 and returns false on failure.
func loadGoodsReceipt(c *gin.Context, q *sqlcgen.Queries, rawID string) (sqlcgen.InventoryGoodsReceipt, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.InventoryGoodsReceipt{}, false
	}
	r, err := q.GetGoodsReceiptByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "goods receipt not found"})
		return sqlcgen.InventoryGoodsReceipt{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryGoodsReceipt{}, false
	}
	if !RequirePermissionForMerchant(c, PermStockReceive, r.MerchantID) {
		return sqlcgen.InventoryGoodsReceipt{}, false
	}
	return r, true
}

// receiptLine is a parsed draft line ready for insert.
type receiptLine struct {
	ItemID               pgtype.UUID
	ItemUnitID           pgtype.UUID
	PackQty              pgtype.Numeric
	PackContent          pgtype.Numeric
	BonusPackQty         pgtype.Numeric
	PackPrice            pgtype.Numeric
	LineDiscountPercent  pgtype.Numeric
	BatchNo              pgtype.Text
	ExpiryDate           pgtype.Date
	ShortShelfLifeReason pgtype.Text
	InspectionNote       pgtype.Text
	PurchaseOrderLineID  pgtype.UUID
	// Consignment supplier of the line (validated against the header
	// supplier; the line table carries no supplier column, so posting keys
	// the balance with the header supplier).
	SupplierID pgtype.UUID
	// Serial numbers to register with the receipt (lot set at posting time
	// by the ledger; stored unlinked to the line row).
	Serials []string
}

// parseReceiptRequest validates the shared draft body and returns the
// receipt-level fields plus the parsed lines (pack_content defaulted to the
// packaging factor when 0/empty — spec §4.1.1). When the body carries
// purchase_order_id the order is fetched and validated (status, supplier and
// line membership — spec §4.2 #4) and returned. Returns ok=false when the
// response is already written.
func parseReceiptRequest(c *gin.Context, q *sqlcgen.Queries, req receiptRequest, merchantID pgtype.UUID) (supplierID, locationID pgtype.UUID, source string, invoiceDate, receivedOn pgtype.Date, invoiceDiscount, freight pgtype.Numeric, vatIncluded bool, vatPercent pgtype.Numeric, po sqlcgen.InventoryPurchaseOrder, lines []receiptLine, ok bool) {
	source = req.Source
	if source == "" {
		source = "purchase"
	}
	if !validReceiptSource(source) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source"})
		return
	}
	if req.SupplierID != "" {
		id, okS := parseUUID(req.SupplierID)
		if !okS {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid supplier_id"})
			return
		}
		sup, err := q.GetSupplierByID(c.Request.Context(), id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && sup.MerchantID.Valid && sup.MerchantID != merchantID) {
			c.JSON(http.StatusNotFound, gin.H{"error": "supplier not found"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		supplierID = id
	}
	// chk_goods_receipt_supplier: purchase/consignment receipts need one.
	if (source == "purchase" || source == "consignment") && !supplierID.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "supplier is required for purchase receipts"})
		return
	}
	// Optional PO linkage (spec §4.2 #4): validate order, supplier and the
	// set of PO lines the request may reference.
	validPOLine := map[pgtype.UUID]bool{}
	if req.PurchaseOrderID != nil && strings.TrimSpace(*req.PurchaseOrderID) != "" {
		pid, okP := parseUUID(*req.PurchaseOrderID)
		if !okP {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid purchase_order_id"})
			return
		}
		p, err := q.GetPurchaseOrderByID(c.Request.Context(), pid)
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "purchase order not found"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if p.MerchantID != merchantID {
			c.JSON(http.StatusNotFound, gin.H{"error": "purchase order not found"})
			return
		}
		if p.Status != "sent" && p.Status != "partial" && p.Status != "received" {
			c.JSON(http.StatusConflict, gin.H{"error": "order is not receivable"})
			return
		}
		if supplierID.Valid && supplierID != p.SupplierID {
			c.JSON(http.StatusConflict, gin.H{"error": "receipt supplier mismatch"})
			return
		}
		if !supplierID.Valid {
			supplierID = p.SupplierID
		}
		poLines, err := q.ListPurchaseOrderLines(c.Request.Context(), p.ID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, pl := range poLines {
			validPOLine[pl.ID] = true
		}
		po = p
	}
	locID, okL := parseUUID(req.LocationID)
	if !okL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid location_id"})
		return
	}
	loc, err := q.GetLocationByID(c.Request.Context(), locID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && loc.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "location not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Receipts land in a ruangan (room) of the merchant — building/site/bed
	// locations of the same merchant are rejected.
	if err == nil && loc.Kind != "room" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "location is not a room"})
		return
	}
	locationID = locID
	invDate, okI := parseDateStr(req.InvoiceDate)
	if !okI {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid invoice_date"})
		return
	}
	recv, okR := parseDateStr(req.ReceivedOn)
	if !okR {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid received_on"})
		return
	}
	receivedOn = recv
	invoiceDate = invDate
	var errD error
	if invoiceDiscount, errD = numericOrZero(req.InvoiceDiscount); errD != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid invoice_discount"})
		return
	}
	if freight, errD = numericOrZero(req.Freight); errD != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid freight"})
		return
	}
	vatIncluded = true
	if req.VatIncluded != nil {
		vatIncluded = *req.VatIncluded
	}
	if vatPercent, errD = numericOrZero(req.VatPercent); errD != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid vat_percent"})
		return
	}
	if !vatPercent.Valid {
		vatPercent = pgtype.Numeric{Int: big.NewInt(11), Exp: 0, Valid: true}
	}
	for _, lr := range req.Lines {
		var line receiptLine
		itemID, ok1 := parseUUID(lr.ItemID)
		unitID, ok2 := parseUUID(lr.ItemUnitID)
		if !ok1 || !ok2 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid line reference"})
			return
		}
		unit, err := q.GetInventoryItemUnitByID(c.Request.Context(), unitID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!unit.IsActive || unit.ItemID != itemID)) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid packaging unit"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		var errN error
		if line.PackQty, errN = numericOrZero(lr.PackQty); errN != nil || !line.PackQty.Valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid pack_qty"})
			return
		}
		// pack_content defaults to the packaging factor when 0/empty.
		if strings.TrimSpace(lr.PackContent) == "" || lr.PackContent == "0" {
			line.PackContent = unit.Factor
			line.PackContent.Valid = true
		} else if line.PackContent, errN = numericOrZero(lr.PackContent); errN != nil || !line.PackContent.Valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid pack_content"})
			return
		}
		if line.BonusPackQty, errN = numericOrZero(lr.BonusPackQty); errN != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid bonus_pack_qty"})
			return
		}
		if line.PackPrice, errN = numericOrZero(lr.PackPrice); errN != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid pack_price"})
			return
		}
		if line.LineDiscountPercent, errN = numericOrZero(lr.LineDiscountPercent); errN != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid line_discount_percent"})
			return
		}
		line.ItemID = itemID
		line.ItemUnitID = unitID
		line.BatchNo = pgText(lr.BatchNo)
		ed, okE := parseDateStr(lr.ExpiryDate)
		if !okE {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid expiry_date"})
			return
		}
		line.ExpiryDate = ed
		line.ShortShelfLifeReason = pgText(lr.ShortShelfLifeReason)
		line.InspectionNote = pgText(lr.InspectionNote)
		if lr.PurchaseOrderLineID != nil && strings.TrimSpace(*lr.PurchaseOrderLineID) != "" {
			plid, okPL := parseUUID(*lr.PurchaseOrderLineID)
			if !okPL || !validPOLine[plid] {
				c.JSON(http.StatusBadRequest, gin.H{"error": "receipt line does not match order"})
				return
			}
			line.PurchaseOrderLineID = plid
		}
		// Consignment dimension (spec 17b §6.2 #1): every line of a
		// consignment receipt names its supplier; other sources ignore the
		// field. The line supplier must match the header supplier — the line
		// table carries no supplier column, so posting keys the balance with
		// the header supplier.
		if source == "consignment" {
			if lr.SupplierID == nil || strings.TrimSpace(*lr.SupplierID) == "" {
				c.JSON(http.StatusConflict, gin.H{"error": "consignment supplier required"})
				return
			}
			sid, okSup := parseUUID(*lr.SupplierID)
			if !okSup {
				c.JSON(http.StatusConflict, gin.H{"error": "consignment supplier required"})
				return
			}
			if supplierID.Valid && sid != supplierID {
				c.JSON(http.StatusConflict, gin.H{"error": "consignment supplier mismatch"})
				return
			}
			line.SupplierID = sid
		}
		// Serial numbers (spec 17b §6.2 #2): one per integral base unit on a
		// serial-tracked item.
		if len(lr.Serials) > 0 {
			serialItem, err := q.GetInventoryItemByID(c.Request.Context(), itemID)
			if errors.Is(err, pgx.ErrNoRows) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid line reference"})
				return
			}
			if err != nil {
				respondInternalError(c, err)
				return
			}
			if !serialItem.TrackSerial {
				c.JSON(http.StatusBadRequest, gin.H{"error": "item is not serial tracked"})
				return
			}
			baseRat := new(big.Rat).Mul(numericToRat(line.PackQty), numericToRat(line.PackContent))
			baseRat.Add(baseRat, new(big.Rat).Mul(numericToRat(line.BonusPackQty), numericToRat(line.PackContent)))
			if !baseRat.IsInt() || !baseRat.Num().IsInt64() || int(baseRat.Num().Int64()) != len(lr.Serials) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "serial quantity mismatch"})
				return
			}
			line.Serials = make([]string, 0, len(lr.Serials))
			for _, sn := range lr.Serials {
				trimmed := strings.TrimSpace(sn)
				if trimmed == "" {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid serial_no"})
					return
				}
				line.Serials = append(line.Serials, trimmed)
			}
		}
		lines = append(lines, line)
	}
	ok = true
	return
}

// linkGoodsReceiptPO persists the optional PO header linkage (the sqlc stock
// queries predate migration 000080 and don't carry the column); line links
// are stamped inside insertReceiptLines.
func linkGoodsReceiptPO(c *gin.Context, receipt sqlcgen.InventoryGoodsReceipt, poID pgtype.UUID) bool {
	if !poID.Valid {
		return true
	}
	if _, err := TxFromContext(c).Exec(c.Request.Context(),
		"UPDATE inventory.goods_receipt SET purchase_order_id = $1 WHERE id = $2", poID, receipt.ID); err != nil {
		respondInternalError(c, err)
		return false
	}
	return true
}

// purchaseOrderReceiptTarget derives the PO status after a received-qty
// change (spec §4.2 #4): every line fully received → received, everything
// back at zero → sent, otherwise partial. Empty line lists read as sent.
func purchaseOrderReceiptTarget(lines []sqlcgen.InventoryPurchaseOrderLine) string {
	allZero, allFull := true, true
	for _, l := range lines {
		received := numericToRat(l.ReceivedBaseQty)
		needed := new(big.Rat).Mul(numericToRat(l.PackQty), numericToRat(l.PackContent))
		if received.Sign() != 0 {
			allZero = false
		}
		if received.Cmp(needed) < 0 {
			allFull = false
		}
	}
	switch {
	case allZero:
		return "sent"
	case allFull:
		return "received"
	default:
		return "partial"
	}
}

// recomputePurchaseOrderStatus rewrites the PO status after received
// quantities moved, but only while the order is still active
// (sent|partial|received); closed/cancelled/draft orders keep their status.
func recomputePurchaseOrderStatus(c *gin.Context, q *sqlcgen.Queries, poID pgtype.UUID) bool {
	po, err := q.GetPurchaseOrderByID(c.Request.Context(), poID)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	if po.Status != "sent" && po.Status != "partial" && po.Status != "received" {
		return true
	}
	lines, err := q.ListPurchaseOrderLines(c.Request.Context(), poID)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	target := purchaseOrderReceiptTarget(lines)
	if target == po.Status {
		return true
	}
	if _, err := q.SetPurchaseOrderStatus(c.Request.Context(), sqlcgen.SetPurchaseOrderStatusParams{
		ID: poID, Status: target, UpdatedBy: AuthUserID(c),
	}); err != nil {
		respondInternalError(c, err)
		return false
	}
	return true
}

// numericOrZero parses "" as 0 (the columns are NOT NULL DEFAULT 0) and any
// decimal string as a numeric.
func numericOrZero(s string) (pgtype.Numeric, error) {
	if strings.TrimSpace(s) == "" {
		return pgtype.Numeric{Int: big.NewInt(0), Exp: -2, Valid: true}, nil
	}
	return parseNumeric(s)
}

// insertReceiptLines writes the parsed lines of a draft (full replace is a
// delete + insert of the same shape), stamping each PO-linked line with its
// purchase_order_line_id (spec §4.2 #4).
func insertReceiptLines(c *gin.Context, q *sqlcgen.Queries, receipt sqlcgen.InventoryGoodsReceipt, lines []receiptLine) bool {
	for i, l := range lines {
		row, err := q.InsertGoodsReceiptLine(c.Request.Context(), sqlcgen.InsertGoodsReceiptLineParams{
			CompanyID: receipt.CompanyID, MerchantID: receipt.MerchantID,
			ReceiptID: receipt.ID, ItemID: l.ItemID, ItemUnitID: l.ItemUnitID,
			PackQty: l.PackQty, PackContent: l.PackContent, BonusPackQty: l.BonusPackQty,
			PackPrice: l.PackPrice, LineDiscountPercent: l.LineDiscountPercent,
			BatchNo: l.BatchNo, ExpiryDate: l.ExpiryDate,
			ShortShelfLifeReason: l.ShortShelfLifeReason,
			InspectionNote:       l.InspectionNote, SortOrder: int32(i),
		})
		if err != nil {
			respondInternalError(c, err)
			return false
		}
		if l.PurchaseOrderLineID.Valid {
			if _, err := TxFromContext(c).Exec(c.Request.Context(),
				"UPDATE inventory.goods_receipt_line SET purchase_order_line_id = $1 WHERE id = $2",
				l.PurchaseOrderLineID, row.ID); err != nil {
				respondInternalError(c, err)
				return false
			}
		}
		// Serial registration (spec 17b §6.2 #2): one in_stock serial per
		// number at the receipt location; the lot is resolved at posting and
		// is left NULL on the draft.
		for _, sn := range l.Serials {
			if _, err := q.InsertSerial(c.Request.Context(), sqlcgen.InsertSerialParams{
				CompanyID: receipt.CompanyID, MerchantID: receipt.MerchantID,
				ItemID: l.ItemID, SerialNo: sn, LocationID: receipt.LocationID,
				CreatedBy: AuthUserID(c),
			}); err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" {
					c.JSON(http.StatusConflict, gin.H{"error": "serial already registered"})
					return false
				}
				respondInternalError(c, err)
				return false
			}
		}
	}
	return true
}

// deleteDraftSerials removes still-unassigned in-stock serials by number so a
// draft replace can re-register them (uq_serial is per merchant+item+number).
func deleteDraftSerials(c *gin.Context, merchantID pgtype.UUID, serials []string) bool {
	if len(serials) == 0 {
		return true
	}
	if _, err := TxFromContext(c).Exec(c.Request.Context(), `
		DELETE FROM inventory.serial
		WHERE merchant_id = $1 AND serial_no = ANY($2)
		  AND status = 'in_stock' AND lot_id IS NULL AND issued_ref_type IS NULL`,
		merchantID, serials); err != nil {
		respondInternalError(c, err)
		return false
	}
	return true
}

// CreateGoodsReceiptHandler godoc
// @Summary Create a goods-receipt draft with lines
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body receiptRequest true "Receipt draft"
// @Success 201 {object} apiResponse
// @Router /merchants/{id}/goods-receipts [post]
func CreateGoodsReceiptHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockReceive, merchantID) {
		return
	}
	var req receiptRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	supplierID, locationID, source, invoiceDate, receivedOn, invoiceDiscount, freight, vatIncluded, vatPercent, po, lines, ok := parseReceiptRequest(c, q, req, merchantID)
	if !ok {
		return
	}
	// Nomor dokumen penerimaan (plan P3b kontrak (a)): assigned saat Create,
	// bukan saat post — lock harian per merchant lalu GR-YYYYMMDD-NNNN.
	receiptNo, _, err := nextProcurementNo(c.Request.Context(), q, merchantID, "GR-", "gr:",
		func(dayStart time.Time) (int64, error) {
			return q.CountGoodsReceiptsSince(c.Request.Context(), sqlcgen.CountGoodsReceiptsSinceParams{
				MerchantID: merchantID, CreatedAt: pgtype.Timestamptz{Time: dayStart, Valid: true},
			})
		})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	receipt, err := q.InsertGoodsReceipt(c.Request.Context(), sqlcgen.InsertGoodsReceiptParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		SupplierID: supplierID, LocationID: locationID, Source: source,
		InvoiceNo: pgText(req.InvoiceNo), InvoiceDate: invoiceDate, ReceivedOn: receivedOn,
		InvoiceDiscount: invoiceDiscount, Freight: freight,
		VatIncluded: vatIncluded, VatPercent: vatPercent,
		Note: pgText(req.Note), CreatedBy: AuthUserID(c),
		ReceiptNo: receiptNo,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !insertReceiptLines(c, q, receipt, lines) {
		return
	}
	if !linkGoodsReceiptPO(c, receipt, po.ID) {
		return
	}
	saved, err := q.ListGoodsReceiptLines(c.Request.Context(), receipt.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Draft responses report the requested per-line supplier and serial
	// count (the line table itself carries neither).
	lineMeta := make(map[pgtype.UUID]receiptLineMeta, len(saved))
	for i := range saved {
		if i < len(lines) {
			lineMeta[saved[i].ID] = receiptLineMeta{
				SupplierID: lines[i].SupplierID, SerialCount: len(lines[i].Serials),
			}
		}
	}
	c.JSON(http.StatusCreated, gin.H{"data": goodsReceiptJSON(receipt, saved, lineMeta), "meta": gin.H{}})
}

// ListGoodsReceiptsHandler godoc
// @Summary List a merchant's goods receipts
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param status query string false "Filter by status"
// @Param from query string false "received_on >= (YYYY-MM-DD)"
// @Param to query string false "received_on <= (YYYY-MM-DD)"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/goods-receipts [get]
func ListGoodsReceiptsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockReceive, merchantID) {
		return
	}
	// Dual-shape (plan 2026-12-05-gudang-p1a-api-list-stok Task 3 (a)): no
	// limit/offset → the legacy response, unchanged.
	if c.Query("limit") == "" && c.Query("offset") == "" {
		goodsReceiptsLegacy(c, merchantID)
		return
	}
	goodsReceiptsPaged(c, merchantID)
}

// goodsReceiptsLegacy is the pre-r4 goods-receipt list response (legacy shape
// kept byte-compatible; additive-only rollout).
func goodsReceiptsLegacy(c *gin.Context, merchantID pgtype.UUID) {
	var status pgtype.Text
	if v := c.Query("status"); v != "" {
		status = pgtype.Text{String: v, Valid: true}
	}
	var from, to pgtype.Date
	if v := c.Query("from"); v != "" {
		if d, okF := parseDateStr(v); okF {
			from = d
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from"})
			return
		}
	}
	if v := c.Query("to"); v != "" {
		if d, okT := parseDateStr(v); okT {
			to = d
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to"})
			return
		}
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListGoodsReceipts(c.Request.Context(), sqlcgen.ListGoodsReceiptsParams{
		MerchantID: merchantID, Status: status, FromDate: from, ToDate: to,
		Q: nargQueryText(c, "q"),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, goodsReceiptJSON(r, nil, nil))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// goodsReceiptsPaged serves the envelope mode: {data:[rows],meta:{limit,
// offset,total}} with the legacy filters plus supplier_id/source/q and
// date_from/date_to (received_on bounds). Filters are built ONCE and reused
// by the list and the count (pola incident.go).
func goodsReceiptsPaged(c *gin.Context, merchantID pgtype.UUID) {
	filters := sqlcgen.CountGoodsReceiptsParams{MerchantID: merchantID}
	if v := c.Query("status"); v != "" {
		filters.Status = pgtype.Text{String: v, Valid: true}
	}
	if v := c.Query("supplier_id"); v != "" {
		id, okS := parseUUID(v)
		if !okS {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return
		}
		filters.SupplierID = id
	}
	filters.Source = nargQueryText(c, "source")
	filters.Q = nargQueryText(c, "q")
	from, okF := optionalQueryDate(c, "date_from")
	if !okF {
		return
	}
	filters.FromDate = from
	to, okT := optionalQueryDate(c, "date_to")
	if !okT {
		return
	}
	filters.ToDate = to
	limit, offset := paginationParamsDefault(c, 20)
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListGoodsReceiptsPaged(c.Request.Context(), sqlcgen.ListGoodsReceiptsPagedParams{
		MerchantID: filters.MerchantID,
		Status:     filters.Status,
		SupplierID: filters.SupplierID,
		Source:     filters.Source,
		Q:          filters.Q,
		FromDate:   filters.FromDate,
		ToDate:     filters.ToDate,
		Limit:      pgtype.Int4{Int32: limit, Valid: true},
		Offset:     pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountGoodsReceipts(c.Request.Context(), filters)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	// Enrichment kolom daftar (supplier_name, location_name, line_count,
	// total_amount) — kolom yang dirender FE daftar; detail tetap kaya via
	// appendGoodsReceiptCompliance. Satu query untuk seluruh halaman.
	ids := make([]pgtype.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	enrich := map[string]sqlcgen.ListGoodsReceiptsEnrichRow{}
	if len(ids) > 0 {
		enrichRows, errE := q.ListGoodsReceiptsEnrich(c.Request.Context(), ids)
		if errE != nil {
			respondInternalError(c, errE)
			return
		}
		for _, e := range enrichRows {
			enrich[e.ID.String()] = e
		}
	}
	for _, r := range rows {
		out := goodsReceiptJSON(r, nil, nil)
		if e, ok := enrich[r.ID.String()]; ok {
			out["location_name"] = e.LocationName
			out["supplier_name"] = e.SupplierName
			out["line_count"] = e.LineCount
			out["total_amount"] = numericExact(e.TotalAmount)
		}
		data = append(data, out)
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// GetGoodsReceiptHandler godoc
// @Summary Fetch one goods receipt with its lines
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Receipt UUID"
// @Success 200 {object} apiResponse
// @Router /goods-receipts/{id} [get]
func GetGoodsReceiptHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	lines, err := q.ListGoodsReceiptLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := goodsReceiptJSON(r, lines, receiptSerialCounts(c, r, lines))
	if !appendGoodsReceiptCompliance(c, q, r, out) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{}})
}

// appendGoodsReceiptCompliance overlays the P3b document-print keys onto a
// rendered receipt map (kontrak (b)): root location_name, supplier_name,
// created_by_name, posted_by_name, receiver_license, po_no and the per-line
// item_code/item_name/item_kind/unit_label/ordered_pack_qty/ordered_pack_price/
// price_diff/inspection_note/short_shelf_life_reason. Writes the response and
// returns false on failure.
func appendGoodsReceiptCompliance(c *gin.Context, q *sqlcgen.Queries, r sqlcgen.InventoryGoodsReceipt, out gin.H) bool {
	ctx := c.Request.Context()
	det, err := q.GetGoodsReceiptCompliance(ctx, r.ID)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	out["location_name"] = det.LocationName
	out["supplier_name"] = det.SupplierName
	out["created_by_name"] = det.CreatedByName
	out["posted_by_name"] = det.PostedByName
	out["po_no"] = textOrNil(det.PoNo)
	// receiver_license = SIPA AKTIF milik created_by (null bila tidak ada /
	// created_by kosong).
	if r.CreatedBy.Valid {
		if sipa, errS := q.GetActiveSipaByUser(ctx, r.CreatedBy); errS == nil {
			vu := any(nil)
			if sipa.ValidUntil.Valid {
				vu = dateText(sipa.ValidUntil)
			}
			out["receiver_license"] = gin.H{
				"kind": "sipa", "license_number": sipa.LicenseNumber, "valid_until": vu,
			}
		} else if !errors.Is(errS, pgx.ErrNoRows) {
			respondInternalError(c, errS)
			return false
		} else {
			out["receiver_license"] = nil
		}
	} else {
		out["receiver_license"] = nil
	}
	comp, err := q.ListGoodsReceiptComplianceLines(ctx, r.ID)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	byID := make(map[string]sqlcgen.ListGoodsReceiptComplianceLinesRow, len(comp))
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
		rendered[i]["item_kind"] = cl.ItemKind
		rendered[i]["unit_label"] = cl.UnitLabel
		rendered[i]["ordered_pack_qty"] = numericOrNil(cl.OrderedPackQty)
		rendered[i]["ordered_pack_price"] = numericOrNil(cl.OrderedPackPrice)
		rendered[i]["price_diff"] = numericOrNil(cl.PriceDiff)
		rendered[i]["inspection_note"] = textOrNil(cl.InspectionNote)
		rendered[i]["short_shelf_life_reason"] = textOrNil(cl.ShortShelfLifeReason)
	}
	return true
}

// DeleteGoodsReceiptHandler godoc
// @Summary Delete a draft goods receipt
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Receipt UUID"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /goods-receipts/{id} [delete]
func DeleteGoodsReceiptHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	// Kontrak (e): hanya draf yang boleh dihapus (baris + serial draf
	// ter-cascade lewat FK ON DELETE CASCADE / pembersihan serial).
	rows, err := q.DeleteGoodsReceiptDraft(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if rows == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "INVALID_STATE"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": r.ID.String()}, "meta": gin.H{}})
}

// UpdateGoodsReceiptHandler godoc
// @Summary Replace a draft receipt (header + full line replace)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Receipt UUID"
// @Param request body receiptRequest true "Receipt draft"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /goods-receipts/{id} [patch]
func UpdateGoodsReceiptHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	if r.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "receipt is not draft"})
		return
	}
	// Merge Patch (RFC 7396, plan P3b kontrak (c)): decode the body twice —
	// into the full draft request and the raw key set — so omitted keys keep
	// the stored value and JSON null clears the field. Only note/invoice_no
	// are clearable; null on any other registered field → 400 fields.<f>.
	raw, errR := c.GetRawData()
	if errR != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errR.Error()})
		return
	}
	var req receiptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawFields); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	clearable := map[string]bool{"note": true, "invoice_no": true}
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
	if req.RowVersion <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "row_version is required"})
		return
	}
	if req.RowVersion != int64(r.RowVersion) {
		c.JSON(http.StatusConflict, gin.H{"error": "receipt changed, reload"})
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
	invoiceNoSet := false
	invoiceNoVal := pgText(req.InvoiceNo)
	if rawInv, okI := rawFields["invoice_no"]; okI {
		invoiceNoSet = true
		if string(rawInv) == "null" {
			invoiceNoVal = pgtype.Text{}
		}
	}
	supplierID, locationID, source, invoiceDate, receivedOn, invoiceDiscount, freight, vatIncluded, vatPercent, po, lines, ok := parseReceiptRequest(c, q, req, r.MerchantID)
	if !ok {
		return
	}
	updated, err := q.UpdateGoodsReceiptDraft(c.Request.Context(), sqlcgen.UpdateGoodsReceiptDraftParams{
		SupplierID: supplierID, LocationID: locationID, Source: source,
		InvoiceNo: invoiceNoVal, InvoiceNoSet: invoiceNoSet,
		InvoiceDate: invoiceDate, ReceivedOn: receivedOn,
		InvoiceDiscount: invoiceDiscount, Freight: freight,
		VatIncluded: vatIncluded, VatPercent: vatPercent,
		Note: noteVal, NoteSet: noteSet,
		UpdatedBy: AuthUserID(c), ReceiptID: r.ID, ExpectedRowVersion: r.RowVersion,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "receipt changed, reload"})
			return
		}
		respondInternalError(c, err)
		return
	}
	if err := q.DeleteGoodsReceiptLines(c.Request.Context(), r.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	// Draft replace: free the still-unassigned serial numbers of the previous
	// draft so the re-submitted lines can re-register them (uq_serial).
	serials := make([]string, 0)
	for _, l := range lines {
		serials = append(serials, l.Serials...)
	}
	if !deleteDraftSerials(c, r.MerchantID, serials) {
		return
	}
	if !insertReceiptLines(c, q, updated, lines) {
		return
	}
	if po.ID.Valid {
		if !linkGoodsReceiptPO(c, updated, po.ID) {
			return
		}
	} else if r.PurchaseOrderID.Valid {
		// The PATCH dropped the PO linkage: clear the stale header link so
		// the close guard does not read a phantom receipt. Only while the
		// old order is still unused — cancel-guard semantics (every line
		// received_base_qty = 0).
		oldLines, err := q.ListPurchaseOrderLines(c.Request.Context(), r.PurchaseOrderID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, l := range oldLines {
			if numericToRat(l.ReceivedBaseQty).Sign() != 0 {
				c.JSON(http.StatusConflict, gin.H{"error": "order cannot be unlinked"})
				return
			}
		}
		if _, err := TxFromContext(c).Exec(c.Request.Context(),
			"UPDATE inventory.goods_receipt SET purchase_order_id = NULL WHERE id = $1", r.ID); err != nil {
			respondInternalError(c, err)
			return
		}
		// `updated` was read before the unlink — keep the response honest.
		updated.PurchaseOrderID = pgtype.UUID{}
	}
	saved, err := q.ListGoodsReceiptLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	lineMeta := make(map[pgtype.UUID]receiptLineMeta, len(saved))
	for i := range saved {
		if i < len(lines) {
			lineMeta[saved[i].ID] = receiptLineMeta{
				SupplierID: lines[i].SupplierID, SerialCount: len(lines[i].Serials),
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": goodsReceiptJSON(updated, saved, lineMeta), "meta": gin.H{}})
}

// receiptLinePosting carries the pure cost-engine results for one line.
type receiptLinePosting struct {
	Line     sqlcgen.InventoryGoodsReceiptLine
	Item     sqlcgen.InventoryItem
	BaseQty  pgtype.Numeric
	UnitCost pgtype.Numeric
	HnaPpn   pgtype.Numeric
}

// validateReceiptLines checks batch/ED/minimum shelf life per line (spec
// §4.1.3). Past EDs are always 400; short shelf life collects a 409 line
// report unless the line carries an override reason. P3b T3: per-line
// field errors use respondFieldErrors with `lines.<i>.<field>` keys
// (kontrak (c)) and PO-linked lines priced differently from their order
// line without an inspection note answer 409 PRICE_MISMATCH (kontrak (b)).
func validateReceiptLines(c *gin.Context, q *sqlcgen.Queries, r sqlcgen.InventoryGoodsReceipt, lines []sqlcgen.InventoryGoodsReceiptLine, setting stockSetting) ([]receiptLinePosting, bool) {
	posting := make([]receiptLinePosting, 0, len(lines))
	shorts := make([]gin.H, 0)
	// Per-line field errors (kontrak (c)): collected so one response lists
	// every offending line, keyed lines.<i>.<field> (1-based).
	fields := make(map[string]string)
	// PO line prices for the price-mismatch rule (kontrak (b)); every
	// PO-linked receipt line belongs to the header order (validated at
	// draft parse time).
	poPrices := map[pgtype.UUID]pgtype.Numeric{}
	if r.PurchaseOrderID.Valid {
		poLines, err := q.ListPurchaseOrderLines(c.Request.Context(), r.PurchaseOrderID)
		if err != nil {
			respondInternalError(c, err)
			return nil, false
		}
		for _, pl := range poLines {
			poPrices[pl.ID] = pl.PackPrice
		}
	}
	mismatches := make([]gin.H, 0)
	for i, l := range lines {
		item, err := q.GetInventoryItemByID(c.Request.Context(), l.ItemID)
		if err != nil {
			respondInternalError(c, err)
			return nil, false
		}
		if item.TrackExpiry && !l.ExpiryDate.Valid {
			fields[fmt.Sprintf("lines.%d.expiry_date", i+1)] = "Tanggal kedaluwarsa wajib diisi"
		}
		if item.TrackBatch && !l.BatchNo.Valid {
			fields[fmt.Sprintf("lines.%d.batch_no", i+1)] = "Nomor bets wajib diisi"
		}
		if l.ExpiryDate.Valid && l.ExpiryDate.Time.Before(r.ReceivedOn.Time) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "expiry date is in the past"})
			return nil, false
		}
		// Price mismatch (kontrak (b)): a PO-linked line priced differently
		// from its order line is allowed only with a written inspection note.
		if l.PurchaseOrderLineID.Valid {
			if orderPrice, okP := poPrices[l.PurchaseOrderLineID]; okP &&
				numericToRat(l.PackPrice).Cmp(numericToRat(orderPrice)) != 0 &&
				!(l.InspectionNote.Valid && strings.TrimSpace(l.InspectionNote.String) != "") {
				mismatches = append(mismatches, gin.H{
					"line":    i + 1,
					"receipt": numericOrNil(l.PackPrice),
					"order":   numericOrNil(orderPrice),
				})
			}
		}
		if l.ExpiryDate.Valid {
			minMonths := setting.MinShelfLife
			if item.PricingCategory == "vaccine" {
				minMonths = setting.MinShelfLifeVaccine
			}
			left := monthsLeft(r.ReceivedOn.Time, l.ExpiryDate.Time)
			reasonSet := l.ShortShelfLifeReason.Valid && strings.TrimSpace(l.ShortShelfLifeReason.String) != ""
			if left < minMonths && !reasonSet {
				shorts = append(shorts, gin.H{
					"line_id":     l.ID.String(),
					"item":        item.Code,
					"expiry_date": dateText(l.ExpiryDate),
					"months_left": left,
				})
			}
		}
		posting = append(posting, receiptLinePosting{Line: l, Item: item})
	}
	if len(fields) > 0 {
		respondFieldErrors(c, "validation_failed", fields)
		return nil, false
	}
	if len(mismatches) > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "PRICE_MISMATCH", "data": gin.H{"lines": mismatches}})
		return nil, false
	}
	if len(shorts) > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "short_shelf_life", "lines": shorts})
		return nil, false
	}
	return posting, true
}

// stockSetting is the merchant warehouse setting subset posting needs; the
// migration defaults apply when no row exists yet.
type stockSetting struct {
	MinShelfLife        int
	MinShelfLifeVaccine int
	VatCreditable       bool
}

func loadStockSetting(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (stockSetting, error) {
	setting := stockSetting{MinShelfLife: 12, MinShelfLifeVaccine: 6}
	row, err := q.GetMerchantStockSetting(c.Request.Context(), merchantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return setting, nil
	}
	if err != nil {
		return setting, err
	}
	setting.MinShelfLife = int(row.MinShelfLifeMonths)
	setting.MinShelfLifeVaccine = int(row.MinShelfLifeVaccineMonths)
	setting.VatCreditable = row.InputVatCreditable
	return setting, nil
}

// PostGoodsReceiptHandler godoc
// @Summary Post a draft goods receipt (lots, balances, HPP, reference price)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Receipt UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /goods-receipts/{id}/post [post]
func PostGoodsReceiptHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	if r.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "receipt is not draft"})
		return
	}
	lines, err := q.ListGoodsReceiptLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	setting, err := loadStockSetting(c, q, r.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	posting, ok := validateReceiptLines(c, q, r, lines, setting)
	if !ok {
		return
	}
	// Pure landed-cost engine over the stored draft lines.
	input := receiptCostInput{
		VatIncluded:   r.VatIncluded,
		VatPercent:    numericToRat(r.VatPercent),
		VatCreditable: setting.VatCreditable,
	}
	for _, p := range posting {
		input.Lines = append(input.Lines, receiptLineInput{
			PackQty:             numericToRat(p.Line.PackQty),
			PackContent:         numericToRat(p.Line.PackContent),
			BonusPackQty:        numericToRat(p.Line.BonusPackQty),
			PackPrice:           numericToRat(p.Line.PackPrice),
			LineDiscountPercent: numericToRat(p.Line.LineDiscountPercent),
		})
	}
	costs := computeReceiptLineCosts(input)
	receivedAt := time.Now().UTC()
	for i, p := range posting {
		var errP error
		if p.BaseQty, errP = parseNumeric(costs[i].BaseQty); errP != nil {
			respondInternalError(c, errP)
			return
		}
		if p.UnitCost, errP = parseNumeric(costs[i].UnitCost); errP != nil {
			respondInternalError(c, errP)
			return
		}
		if p.HnaPpn, errP = parseNumeric(costs[i].HnaPpnPerPack); errP != nil {
			respondInternalError(c, errP)
			return
		}
		// Lot: one '-' lot without ED for items without batch tracking.
		batch := "-"
		if p.Item.TrackBatch {
			batch = p.Line.BatchNo.String
		}
		var ed pgtype.Date
		if p.Item.TrackExpiry {
			ed = p.Line.ExpiryDate
		}
		lot, err := q.UpsertReceiptLot(c.Request.Context(), sqlcgen.UpsertReceiptLotParams{
			CompanyID: r.CompanyID, ItemID: p.Line.ItemID, BatchNo: batch, ExpiryDate: ed,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		// Moving-average HPP in SQL numeric, BEFORE the balance moves.
		if r.Source == "purchase" {
			if _, err := q.ApplyReceiptMovingAverage(c.Request.Context(), sqlcgen.ApplyReceiptMovingAverageParams{
				CompanyID: r.CompanyID, MerchantID: r.MerchantID, ItemID: p.Line.ItemID,
				UnitCost: p.UnitCost, BaseQty: p.BaseQty,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		if _, err := applyStockMove(c.Request.Context(), q, r.MerchantID, r.CompanyID, AuthUserID(c), stockMoveInput{
			Key: stockKey{
				LocationID: r.LocationID, LotID: lot.ID,
				Source: r.Source, Status: "available",
				// Consignment balances carry the receipt's supplier
				// (spec 17b §6.2 #1); every other source stays NULL.
				SupplierID: func() pgtype.UUID {
					if r.Source == "consignment" {
						return r.SupplierID
					}
					return pgtype.UUID{}
				}(),
			},
			ItemID:     p.Line.ItemID,
			Qty:        p.BaseQty,
			UnitCost:   p.UnitCost,
			MoveType:   "receipt",
			RefType:    "goods_receipt",
			RefID:      r.ID,
			MoveDate:   r.ReceivedOn.Time,
			ReceivedAt: receivedAt,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
		// Persist the posting results back so the PO accumulation below
		// sees the same base quantities.
		posting[i] = p
		if _, err := q.CompleteGoodsReceiptLine(c.Request.Context(), sqlcgen.CompleteGoodsReceiptLineParams{
			BaseQty: p.BaseQty, UnitCost: p.UnitCost, HnaPpnPerPack: p.HnaPpn,
			LotID: lot.ID, LineID: p.Line.ID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		// Active formulary entry: reference price = HNA+PPN per pack, then
		// proposal regeneration (spec §4.1.6).
		mi, err := q.GetMerchantItemByMerchantItem(c.Request.Context(), sqlcgen.GetMerchantItemByMerchantItemParams{
			MerchantID: r.MerchantID, ItemID: p.Line.ItemID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			respondInternalError(c, err)
			return
		}
		// Harga 0 (barang gratis/hibah) tidak boleh mengubah harga referensi
		// formularium — DDL CHECK reference_amount > 0 (000067:176) menolak 0
		// dan posting jadi 500 (bug e2e 2026-12-09). Skip update saat 0.
		if err == nil && mi.IsActive && numericToRat(p.HnaPpn).Sign() > 0 {
			updated, err := q.SetMerchantItemReference(c.Request.Context(), sqlcgen.SetMerchantItemReferenceParams{
				MerchantItemID:      mi.ID,
				ReferenceAmount:     p.HnaPpn,
				ReferenceItemUnitID: p.Line.ItemUnitID,
				ReferenceFactor:     scaledToNumeric(mustNumericScaled(p.Line.PackContent, 3), 3),
				ReferenceUpdatedBy:  AuthUserID(c),
			})
			if err != nil {
				respondInternalError(c, err)
				return
			}
			if err := regenerateProposals(c, q, updated, "reference_changed"); err != nil {
				respondRegenerateError(c, err)
				return
			}
		}
	}
	posted, err := q.MarkGoodsReceiptPosted(c.Request.Context(), sqlcgen.MarkGoodsReceiptPostedParams{
		PostedBy: AuthUserID(c), ReceiptID: r.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "receipt is not draft"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// PO linkage (spec §4.2 #4): all stock moves succeeded — accumulate each
	// line's base qty on its purchase order line, then recompute the order
	// status (received|partial, only while the order is active).
	if r.PurchaseOrderID.Valid {
		for _, p := range posting {
			if !p.Line.PurchaseOrderLineID.Valid {
				continue
			}
			if err := q.AddPurchaseOrderLineReceived(c.Request.Context(), sqlcgen.AddPurchaseOrderLineReceivedParams{
				ReceivedBaseQty: p.BaseQty, ID: p.Line.PurchaseOrderLineID,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		if !recomputePurchaseOrderStatus(c, q, r.PurchaseOrderID) {
			return
		}
	}
	saved, err := q.ListGoodsReceiptLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": goodsReceiptJSON(posted, saved, receiptSerialCounts(c, posted, saved)), "meta": gin.H{}})
}

type voidReceiptRequest struct {
	Reason string `json:"reason" binding:"required"`
}

// VoidGoodsReceiptHandler godoc
// @Summary Void a posted goods receipt (reversal moves + HPP rollback)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Receipt UUID"
// @Param request body voidReceiptRequest true "Void reason"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /goods-receipts/{id}/void [post]
func VoidGoodsReceiptHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	if r.Status != "posted" {
		c.JSON(http.StatusConflict, gin.H{"error": "receipt is not posted"})
		return
	}
	var req voidReceiptRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	lines, err := q.ListGoodsReceiptLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Every line's stock must still be fully on hand (spec §4.1.7). A
	// consignment receipt's balances carry its supplier, so the lock names
	// the same supplier dimension (amendment 2026-10-21).
	type voidLine struct {
		Line       sqlcgen.InventoryGoodsReceiptLine
		BaseMilli  int64
		SupplierID pgtype.UUID
	}
	plans := make([]voidLine, 0, len(lines))
	for _, l := range lines {
		baseMilli, errM := numericToMilli(l.BaseQty)
		if errM != nil {
			respondInternalError(c, errM)
			return
		}
		var supplierID pgtype.UUID
		if r.Source == "consignment" {
			sup, errS := balanceSupplierAtSlot(c.Request.Context(), TxFromContext(c),
				r.MerchantID, r.LocationID, l.LotID, r.Source, "available")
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
			MerchantID: r.MerchantID, LocationID: r.LocationID,
			LotID: l.LotID, Source: r.Source, Status: "available",
			SupplierID: supplierID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "received stock was already used"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		balMilli, errB := numericToMilli(row.Quantity)
		if errB != nil {
			respondInternalError(c, errB)
			return
		}
		if balMilli < baseMilli {
			c.JSON(http.StatusConflict, gin.H{"error": "received stock was already used"})
			return
		}
		plans = append(plans, voidLine{Line: l, BaseMilli: baseMilli})
	}
	// Roll the average back while the balances still include the receipt.
	if r.Source == "purchase" {
		for _, p := range plans {
			if _, err := q.ReverseReceiptMovingAverage(c.Request.Context(), sqlcgen.ReverseReceiptMovingAverageParams{
				CompanyID: r.CompanyID, MerchantID: r.MerchantID, ItemID: p.Line.ItemID,
				UnitCost: p.Line.UnitCost, BaseQty: p.Line.BaseQty,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
	}
	for _, p := range plans {
		moveID, err := q.FindStockMoveReceipt(c.Request.Context(), sqlcgen.FindStockMoveReceiptParams{
			RefID: r.ID, LotID: p.Line.LotID,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if _, err := applyStockMove(c.Request.Context(), q, r.MerchantID, r.CompanyID, AuthUserID(c), stockMoveInput{
			Key:        stockKey{LocationID: r.LocationID, LotID: p.Line.LotID, Source: r.Source, Status: "available", SupplierID: p.SupplierID},
			ItemID:     p.Line.ItemID,
			Qty:        negateNumeric(p.Line.BaseQty),
			UnitCost:   p.Line.UnitCost,
			MoveType:   "reversal",
			RefType:    "goods_receipt",
			RefID:      r.ID,
			ReversalOf: moveID,
			Reason:     req.Reason,
			MoveDate:   r.ReceivedOn.Time,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	voided, err := q.MarkGoodsReceiptVoid(c.Request.Context(), sqlcgen.MarkGoodsReceiptVoidParams{
		VoidReason: req.Reason, UpdatedBy: AuthUserID(c), ReceiptID: r.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "receipt is not posted"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// PO linkage (spec §4.2 #4): give every fulfilled order line its
	// quantity back and recompute the order status (closed orders stay
	// closed).
	if r.PurchaseOrderID.Valid {
		for _, p := range plans {
			if !p.Line.PurchaseOrderLineID.Valid {
				continue
			}
			// Lock the PO line first (spec §4.2 #4) so concurrent receipts
			// cannot race the decrement below; same void transaction.
			if _, err := q.LockPurchaseOrderLineForUpdate(c.Request.Context(), p.Line.PurchaseOrderLineID); err != nil {
				respondInternalError(c, err)
				return
			}
			if err := q.SubPurchaseOrderLineReceived(c.Request.Context(), sqlcgen.SubPurchaseOrderLineReceivedParams{
				ReceivedBaseQty: p.Line.BaseQty, ID: p.Line.PurchaseOrderLineID,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		// Clear the stale GR↔PO line links (intent d816550) so PO aggregation
		// over goods_receipt_line stops counting the voided receipt.
		if err := q.ClearGoodsReceiptLinesPOLink(c.Request.Context(), r.ID); err != nil {
			respondInternalError(c, err)
			return
		}
		if !recomputePurchaseOrderStatus(c, q, r.PurchaseOrderID) {
			return
		}
	}
	saved, err := q.ListGoodsReceiptLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": goodsReceiptJSON(voided, saved, receiptSerialCounts(c, voided, saved)), "meta": gin.H{}})
}
