// internal/server/inventory_export.go
// Ekspor CSV master barang + template impor (spec
// 2026-12-05-barang-obat-fondasi §5.2, §5.6, §9.4). Kolom 16 sesuai §9.4;
// `packages` = `unit:factor;…` urut factor ASC; `category_path` level
// dipisah " > "; boolean true/false; nilai kosong = string kosong.
package server

import (
	"encoding/csv"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// inventoryCSVHeader is the exact 16-column template header (spec §9.4).
var inventoryCSVHeader = []string{
	"code", "name", "item_kind", "category_path", "base_unit", "packages",
	"is_prescribable", "is_consumable", "manufacturer", "kfa_code",
	"kfa_pov_code", "nie", "drug_class", "storage_temp", "min_fraction",
	"het_amount",
}

// inventoryImportTemplateExample is the single sample row shipped with the
// template. kfa_pov_code/nie dibiarkan kosong (kolom DDL nullable,
// 000067:62/:65); drug_class WAJIB terisi untuk item_kind drug
// (chk_item_drug_class 000067:96) dan storage_temp NOT NULL default 'room'
// (000067:83) → diisi nilai enum sah. Baris ini WAJIB lolos validasi
// dry-run impor (Task 3).
var inventoryImportTemplateExample = []string{
	"ITEM-CONTOH", "Paracetamol 500 mg Tablet", "drug",
	"Obat > Analgesik–Antipiretik", "tablet",
	"tablet:1;strip:10;box:100", "true", "false", "Kalbe Farma",
	"931502100011", "", "", "bebas_terbatas", "room", "1", "15000",
}

// writeInventoryCSV streams the header + rows as text/csv with an
// attachment filename and flushes the writer.
func writeInventoryCSV(c *gin.Context, filename string, rows [][]string) {
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w := csv.NewWriter(c.Writer)
	_ = w.Write(inventoryCSVHeader)
	for _, row := range rows {
		_ = w.Write(row)
	}
	w.Flush()
}

// writeInventoryCSVWithHeader streams an explicit header + rows as text/csv
// with an attachment filename, the X-Rows-Count response header (data rows
// only, without the CSV header line — consumed by the FE export toast, spec
// §6K) and flushes the writer. Shared by every gudang export endpoint.
func writeInventoryCSVWithHeader(c *gin.Context, filename string, header []string, rows [][]string) {
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	c.Header("X-Rows-Count", strconv.Itoa(len(rows)))
	w := csv.NewWriter(c.Writer)
	_ = w.Write(header)
	for _, row := range rows {
		_ = w.Write(row)
	}
	w.Flush()
}

// csvText renders a dateText()/textOrNil() value as a plain CSV string
// (nil → string kosong).
func csvText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// csvDate renders an optional date as YYYY-MM-DD ("" when NULL) — the export
// contract column format.
func csvDate(d pgtype.Date) string {
	if !d.Valid {
		return ""
	}
	return d.Time.Format("2006-01-02")
}

// §5.2 spec r4 — gudang export endpoints. Data = the paired Plan 1a list
// query called ONCE with a NULL limit (sqlc narg → Postgres LIMIT NULL =
// unbounded), streamed row by row (NFR-GM-01); permission = the paired list
// endpoint's permission (saldo/kartu stok/penerimaan/retur/pemusnahan all
// PermStockView) with AccessLog as the additional audit trail.

// RegisterInventoryExportRoutes wires the gudang export endpoints; dipanggil
// dari server.go (satu baris).
func RegisterInventoryExportRoutes(rg *gin.RouterGroup) {
	rg.GET("/merchants/:id/stock/export.csv",
		AccessLog("inventory_stock", "export", "view"), ExportStockOnHandCSVHandler)
	rg.GET("/merchants/:id/goods-receipts/export.csv",
		AccessLog("inventory_goods_receipts", "export", "view"), ExportGoodsReceiptsCSVHandler)
	rg.GET("/merchants/:id/stock-card/export.csv",
		AccessLog("inventory_stock_card", "export", "view"), ExportStockCardCSVHandler)
	rg.GET("/merchants/:id/supplier-returns/export.csv",
		AccessLog("inventory_supplier_returns", "export", "view"), ExportSupplierReturnsCSVHandler)
	rg.GET("/merchants/:id/destructions/export.csv",
		AccessLog("inventory_destructions", "export", "view"), ExportDestructionsCSVHandler)

	// §5.1 pengadaan + gudang lainnya (plan 2026-12-05-gudang-p2 Task 3) —
	// izin = izin endpoint list pasangannya.
	rg.GET("/merchants/:id/purchase-requests/export.csv",
		AccessLog("inventory_purchase_requests", "export", "view"), ExportPurchaseRequestsCSVHandler)
	rg.GET("/merchants/:id/purchase-orders/export.csv",
		AccessLog("inventory_purchase_orders", "export", "view"), ExportPurchaseOrdersCSVHandler)
	rg.GET("/contract-prices/export.csv",
		AccessLog("inventory_contract_prices", "export", "view"), ExportContractPricesCSVHandler)
	rg.GET("/companies/:id/procurement-central-items/export.csv",
		AccessLog("inventory_procurement_central_items", "export", "view"), ExportProcurementCentralItemsCSVHandler)
	rg.GET("/merchants/:id/material-requests/export.csv",
		AccessLog("inventory_material_requests", "export", "view"), ExportMaterialRequestsCSVHandler)
	rg.GET("/merchants/:id/stock-counts/export.csv",
		AccessLog("inventory_stock_counts", "export", "view"), ExportStockCountsCSVHandler)
	rg.GET("/merchants/:id/stock-levels/export.csv",
		AccessLog("inventory_stock_levels", "export", "view"), ExportStockLevelsCSVHandler)
	rg.GET("/merchants/:id/fridges/export.csv",
		AccessLog("inventory_fridges", "export", "view"), ExportFridgesCSVHandler)
	rg.GET("/merchants/:id/fridge-temp-logs/export.csv",
		AccessLog("inventory_fridge_temp_logs", "export", "view"), ExportFridgeTempLogsCSVHandler)
	rg.GET("/merchants/:id/emergency-kits/export.csv",
		AccessLog("inventory_emergency_kits", "export", "view"), ExportEmergencyKitsCSVHandler)
	rg.GET("/merchants/:id/consignment/report/export.csv",
		AccessLog("inventory_consignment_report", "export", "view"), ExportConsignmentReportCSVHandler)
	rg.GET("/merchants/:id/consignment-settlements/export.csv",
		AccessLog("inventory_consignment_settlements", "export", "view"), ExportConsignmentSettlementsCSVHandler)
	rg.GET("/merchants/:id/inter-merchant-transfers/export.csv",
		AccessLog("inventory_inter_merchant_transfers", "export", "view"), ExportInterMerchantTransfersCSVHandler)
	rg.GET("/merchants/:id/repacks/export.csv",
		AccessLog("inventory_repacks", "export", "view"), ExportRepacksCSVHandler)
	rg.GET("/merchants/:id/stock/ops-history/export.csv",
		AccessLog("inventory_ops_history", "export", "view"), ExportStockOpsHistoryCSVHandler)
	rg.GET("/merchants/:id/item-barcodes/export.csv",
		AccessLog("inventory_item_barcodes", "export", "view"), ExportItemBarcodesCSVHandler)
}

// stockExportCSVHeader is EXACTLY the opening-balance import template header.
var stockExportCSVHeader = []string{
	"item_code", "location_code", "batch_no", "exp_date", "qty",
	"unit_code", "source", "unit_cost", "serials",
}

// ExportStockOnHandCSVHandler godoc
// @Summary Export stock on hand as CSV (opening-balance template columns)
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock/export.csv [get]
func ExportStockOnHandCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	var f stockOnHandFilter
	f.MerchantID = merchantID
	if !parseStockOnHandPagedParams(c, &f) {
		return
	}
	_, ed30, edM1, edM2, okDay := stockOnHandBucketDates(c, q, merchantID)
	if !okDay {
		return
	}
	// Serial numbers grouped per lot ONCE (in_stock only): the serials column
	// is "|" joined when the item tracks serials, "" otherwise.
	serials, errSer := q.ListSerials(c.Request.Context(), sqlcgen.ListSerialsParams{MerchantID: merchantID})
	if errSer != nil {
		respondInternalError(c, errSer)
		return
	}
	serialsByLot := map[string][]string{}
	for _, s := range serials {
		if s.Status != "in_stock" || !s.LotID.Valid {
			continue
		}
		serialsByLot[s.LotID.String()] = append(serialsByLot[s.LotID.String()], s.SerialNo)
	}
	rows, err := q.ListStockOnHandPaged(c.Request.Context(), sqlcgen.ListStockOnHandPagedParams{
		MerchantID:    f.MerchantID,
		Q:             f.Q,
		ItemID:        f.ItemID,
		LocationID:    f.LocationID,
		Source:        f.Source,
		Status:        f.Status,
		DrugClass:     f.DrugClass,
		FlagOot:       f.FlagOot,
		FlagHighAlert: f.FlagHighAlert,
		FlagLasa:      f.FlagLasa,
		Chip:          f.Chip,
		ChipDateEd30:  ed30,
		ChipDateEdM1:  edM1,
		ChipDateEdM2:  edM2,
		Offset:        pgtype.Int4{},
		Limit:         pgtype.Int4{}, // NULL → unbounded (LIMIT NULL)
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			r.ItemCode, r.LocationCode, r.BatchNo, csvDate(r.ExpiryDate),
			numericExact(r.QtyOnHand), textOrNilString(r.UnitCode), r.Source,
			numericExact(r.UnitCost), strings.Join(serialsByLot[r.LotID.String()], "|"),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("saldo-stok", time.Now().In(loc)), stockExportCSVHeader, data)
}

// goodsReceiptsExportCSVHeader lists one column per goods receipt (§5.2).
var goodsReceiptsExportCSVHeader = []string{
	"receipt_no", "received_on", "supplier_name", "source", "location_name",
	"line_count", "total_value", "status", "note",
}

// ExportGoodsReceiptsCSVHandler godoc
// @Summary Export goods receipts as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/goods-receipts/export.csv [get]
func ExportGoodsReceiptsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	// Filters identical to goodsReceiptsPaged (§5.1 list).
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
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListGoodsReceiptsPaged(c.Request.Context(), sqlcgen.ListGoodsReceiptsPagedParams{
		MerchantID: filters.MerchantID,
		Status:     filters.Status,
		SupplierID: filters.SupplierID,
		Source:     filters.Source,
		Q:          filters.Q,
		FromDate:   filters.FromDate,
		ToDate:     filters.ToDate,
		Offset:     pgtype.Int4{},
		Limit:      pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		det, errD := q.GetGoodsReceiptCompliance(c.Request.Context(), r.ID)
		if errD != nil {
			respondInternalError(c, errD)
			return
		}
		lines, errL := q.ListGoodsReceiptLines(c.Request.Context(), r.ID)
		if errL != nil {
			respondInternalError(c, errL)
			return
		}
		total := new(big.Rat)
		for _, l := range lines {
			total.Add(total, new(big.Rat).Mul(
				ratFromString(numericExact(l.BaseQty)),
				ratFromString(numericExact(l.UnitCost))))
		}
		data = append(data, []string{
			r.ReceiptNo, csvDate(r.ReceivedOn), det.SupplierName, r.Source,
			det.LocationName, strconv.Itoa(len(lines)), total.FloatString(2),
			r.Status, textOrNilString(r.Note),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("penerimaan-barang", time.Now().In(loc)), goodsReceiptsExportCSVHeader, data)
}

// stockCardExportCSVHeader lists one column per stock card move (§5.2).
var stockCardExportCSVHeader = []string{
	"move_date", "move_type", "doc_no", "counterpart_location_name",
	"quantity_in", "quantity_out", "balance", "batch_no", "exp_date",
	"created_by_name", "reason",
}

// ExportStockCardCSVHandler godoc
// @Summary Export stock card moves as CSV (item_id required)
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param item_id query string true "Item UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock-card/export.csv [get]
func ExportStockCardCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	rawItem := c.Query("item_id")
	if rawItem == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return
	}
	itemID, okI := parseUUID(rawItem)
	if !okI {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return
	}
	locID, okL := optionalQueryUUID(c, "location_id")
	if !okL {
		return
	}
	fromDate, okF := optionalQueryDate(c, "date_from")
	if !okF {
		return
	}
	toDate, okT := optionalQueryDate(c, "date_to")
	if !okT {
		return
	}
	source := nargQueryText(c, "source")
	q := sqlcgen.New(TxFromContext(c))
	opening, err := q.SumStockCardOpening(c.Request.Context(), sqlcgen.SumStockCardOpeningParams{
		MerchantID: merchantID,
		ItemID:     itemID,
		LocationID: locID,
		FromDate:   fromDate,
		ToDate:     toDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moves, errM := q.ListStockCardMovesPaged(c.Request.Context(), sqlcgen.ListStockCardMovesPagedParams{
		MerchantID: merchantID,
		ItemID:     itemID,
		LocationID: locID,
		FromDate:   fromDate,
		ToDate:     toDate,
		Source:     source,
		Offset:     pgtype.Int4{},
		Limit:      pgtype.Int4{},
	})
	if errM != nil {
		respondInternalError(c, errM)
		return
	}
	balance := ratFromString(numericExact(opening))
	data := make([][]string, 0, len(moves))
	for _, m := range moves {
		qty := ratFromString(numericExact(m.Quantity))
		in, out := "", ""
		switch qty.Sign() {
		case 1:
			in = qty.FloatString(3)
		case -1:
			out = new(big.Rat).Neg(qty).FloatString(3)
		}
		balance.Add(balance, qty)
		// doc_no = the referenced document id when the move carries a ref
		// (desain baru — tidak ada konvensi doc_no di repo).
		docNo := ""
		if m.RefType.Valid && m.RefID.Valid {
			docNo = m.RefID.String()
		}
		data = append(data, []string{
			csvText(dateText(m.MoveDate)), m.MoveType, docNo,
			m.CounterpartLocationName, in, out, balance.FloatString(3),
			m.BatchNo, csvDate(m.ExpiryDate), m.CreatedByName,
			textOrNilString(m.Reason),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("kartu-stok", time.Now().In(loc)), stockCardExportCSVHeader, data)
}

// supplierReturnsExportCSVHeader lists one column per supplier return (§5.2).
var supplierReturnsExportCSVHeader = []string{
	"return_no", "created_on", "supplier_name", "status", "line_count",
	"total_value", "note",
}

// ExportSupplierReturnsCSVHandler godoc
// @Summary Export supplier returns as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/supplier-returns/export.csv [get]
func ExportSupplierReturnsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	// Filters identical to the paged supplier-return list (§5.1).
	status := nargQueryText(c, "status")
	qs := nargQueryText(c, "q")
	src := nargQueryText(c, "source")
	q := sqlcgen.New(TxFromContext(c))
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	rows, err := q.ListSupplierReturnsPaged(c.Request.Context(), sqlcgen.ListSupplierReturnsPagedParams{
		MerchantID: merchantID,
		Status:     status,
		Q:          qs,
		Source:     src,
		Offset:     pgtype.Int4{},
		Limit:      pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		supplierName := ""
		if r.SupplierID.Valid {
			sup, errS := q.GetSupplierByID(c.Request.Context(), r.SupplierID)
			if errS != nil {
				respondInternalError(c, errS)
				return
			}
			supplierName = sup.Name
		}
		lines, errL := q.ListSupplierReturnLines(c.Request.Context(), r.ID)
		if errL != nil {
			respondInternalError(c, errL)
			return
		}
		total := new(big.Rat)
		for _, l := range lines {
			total.Add(total, new(big.Rat).Mul(
				ratFromString(numericExact(l.BaseQty)),
				ratFromString(numericExact(l.UnitCost))))
		}
		createdOn := ""
		if r.CreatedAt.Valid {
			createdOn = r.CreatedAt.Time.In(loc).Format("2006-01-02")
		}
		data = append(data, []string{
			r.ReturnNo, createdOn, supplierName, r.Status,
			strconv.Itoa(len(lines)), total.FloatString(2), textOrNilString(r.Note),
		})
	}
	writeInventoryCSVWithHeader(c, csvFilename("retur-supplier", time.Now().In(loc)), supplierReturnsExportCSVHeader, data)
}

// destructionsExportCSVHeader lists one column per destruction (§5.2).
var destructionsExportCSVHeader = []string{
	"destruction_no", "occurred_on", "location_name", "method", "status", "note",
}

// ExportDestructionsCSVHandler godoc
// @Summary Export destructions as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/destructions/export.csv [get]
func ExportDestructionsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	// Filters identical to the paged destruction list (§5.1).
	status := nargQueryText(c, "status")
	qs := nargQueryText(c, "q")
	src := nargQueryText(c, "source")
	q := sqlcgen.New(TxFromContext(c))
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	rows, err := q.ListDestructionsPaged(c.Request.Context(), sqlcgen.ListDestructionsPagedParams{
		MerchantID: merchantID,
		Status:     status,
		Q:          qs,
		Source:     src,
		Offset:     pgtype.Int4{},
		Limit:      pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, d := range rows {
		locationName := ""
		if d.LocationID.Valid {
			l, errL := q.GetLocationByID(c.Request.Context(), d.LocationID)
			if errL != nil {
				respondInternalError(c, errL)
				return
			}
			locationName = l.Name
		}
		data = append(data, []string{
			d.DestructionNo, csvDate(d.OccurredOn), locationName, d.Method,
			d.Status, textOrNilString(d.Note),
		})
	}
	writeInventoryCSVWithHeader(c, csvFilename("pemusnahan", time.Now().In(loc)), destructionsExportCSVHeader, data)
}

// textOrNilString renders an optional text as a plain CSV string
// (NULL → string kosong), unlike textOrNil which yields nil for JSON.
func textOrNilString(t pgtype.Text) string {
	if !t.Valid {
		return ""
	}
	return t.String
}

// formatCSVScaled renders a numeric as decimal string without trailing
// zeros ("1.00" → "1", "0.50" → "0.5", "0.25" → "0.25").
func formatCSVScaled(milli int64, frac int) string {
	s := formatScaled(milli, frac)
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = strings.TrimRight(s[:i+1]+s[i+1:], "0")
		s = strings.TrimSuffix(s, ".")
	}
	return s
}

// ExportInventoryItemsCSVHandler godoc
// @Summary Export active inventory items as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/items-export.csv [get]
func ExportInventoryItemsCSVHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListInventoryItemsExport(c.Request.Context(), AuthCompanyID(c))
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		het := ""
		if r.HetAmount.Valid {
			cents, errC := numericToCents(r.HetAmount)
			if errC != nil {
				respondInternalError(c, errC)
				return
			}
			if cents%100 == 0 {
				het = strconv.FormatInt(cents/100, 10)
			} else {
				het = formatCents(cents)
			}
		}
		data = append(data, []string{
			r.Code, r.Name, r.ItemKind, string(r.CategoryPath), r.BaseUnitCode,
			string(r.Packages),
			strconv.FormatBool(r.IsPrescribable), strconv.FormatBool(r.IsConsumable),
			textOrNilString(r.ManufacturerName), textOrNilString(r.KfaCode),
			textOrNilString(r.KfaPovCode), textOrNilString(r.Nie), textOrNilString(r.DrugClass),
			r.StorageTemp, formatCSVScaled(mustNumericScaled(r.MinFraction, 2), 2),
			het,
		})
	}
	// Nama file memakai hari kalinder zona waktu default merchant (fallback
	// Asia/Jakarta) — pola het_effective_from inventory_import.go — bukan
	// zona waktu server.
	loc, errLoc := merchantLocation(c.Request.Context(), q, pgtype.UUID{})
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	day := localDayStart(time.Now(), loc)
	writeInventoryCSV(c, fmt.Sprintf("master-barang-%s.csv", day.Format("20060102")), data)
}

// DownloadItemsImportTemplateHandler godoc
// @Summary Download the inventory item import CSV template
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/items-import/template [get]
func DownloadItemsImportTemplateHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	writeInventoryCSV(c, "template-impor-barang.csv", [][]string{inventoryImportTemplateExample})
}
