// internal/server/inventory_export_2.go
// Ekspor CSV gudang gelombang 2 (plan 2026-12-05-gudang-p2-api-ekspor-impor
// Task 3): pengadaan (PR/PO/contract price/central item) + list stok & rantai
// dingin + konsinyasi + IMT/repack + ops-history + barcode. Setiap handler
// memanggil query list Plan 1a/1b pasangannya SEKALI dengan limit NULL
// (sqlc narg → LIMIT NULL, unbounded) lalu stream baris-per-baris lewat
// writeInventoryCSVWithHeader (X-Rows-Count otomatis); izin = izin endpoint
// list pasangannya; AccessLog ditulis di registrar route.
package server

import (
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// csvMaxInt32Limit is the largest int4 page size — substitutes `limit NULL`
// for the few list queries whose limit parameter is not sqlc.narg (desain
// baru: satu panggilan tetap unbounded secara praktis).
const csvMaxInt32Limit = math.MaxInt32

// locationCodeByID renders a location's code ("" bila NULL/tidak ketemu —
// kolom ekspor tetap terisi agar baris tidak bergeser).
func locationCodeByID(c *gin.Context, q *sqlcgen.Queries, id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	l, err := q.GetLocationByID(c.Request.Context(), id)
	if err != nil {
		return ""
	}
	return l.Code
}

// §4.1 pengadaan — purchase requests / purchase orders.

// purchaseRequestsExportCSVHeader lists one column per purchase request.
var purchaseRequestsExportCSVHeader = []string{
	"request_no", "needed_on", "status", "location_name", "line_count",
	"total_value", "note",
}

// ExportPurchaseRequestsCSVHandler godoc
// @Summary Export purchase requests as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/purchase-requests/export.csv [get]
func ExportPurchaseRequestsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermPurchaseRequest, merchantID) {
		return
	}
	// Filters identical to ListPurchaseRequestsHandler paged form (§5.1).
	optText := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListPurchaseRequestsPaged(c.Request.Context(), sqlcgen.ListPurchaseRequestsPagedParams{
		MerchantID: merchantID,
		Status:     optText(c.Query("status")),
		Q:          optText(c.Query("q")),
		RowLimit:   pgtype.Int4{}, // NULL → unbounded
		RowOffset:  pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		lines, errL := q.ListPurchaseRequestLines(c.Request.Context(), r.ID)
		if errL != nil {
			respondInternalError(c, errL)
			return
		}
		locationName := ""
		if loc, errLoc := q.GetLocationByID(c.Request.Context(), r.LocationID); errLoc == nil {
			locationName = loc.Name
		}
		data = append(data, []string{
			r.PrNo, csvDate(r.NeededOn), r.Status, locationName,
			strconv.Itoa(len(lines)), "", textOrNilString(r.Note),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("pengajuan-pembelian", time.Now().In(loc)), purchaseRequestsExportCSVHeader, data)
}

// purchaseOrdersExportCSVHeader lists one column per purchase order.
var purchaseOrdersExportCSVHeader = []string{
	"order_no", "supplier_name", "status", "location_name", "line_count",
	"total_value", "note",
}

// ExportPurchaseOrdersCSVHandler godoc
// @Summary Export purchase orders as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/purchase-orders/export.csv [get]
func ExportPurchaseOrdersCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermPurchaseManage, merchantID) {
		return
	}
	// Filters identical to ListPurchaseOrdersHandler paged form (§5.1).
	optText := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
	var supplierID pgtype.UUID
	if v := c.Query("supplier_id"); v != "" {
		id, okS := parseUUID(v)
		if !okS {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid supplier_id"})
			return
		}
		supplierID = id
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListPurchaseOrdersPaged(c.Request.Context(), sqlcgen.ListPurchaseOrdersPagedParams{
		MerchantID: merchantID,
		Status:     optText(c.Query("status")),
		SupplierID: supplierID,
		Q:          optText(c.Query("q")),
		RowLimit:   pgtype.Int4{}, // NULL → unbounded
		RowOffset:  pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		lines, errL := q.ListPurchaseOrderLines(c.Request.Context(), r.ID)
		if errL != nil {
			respondInternalError(c, errL)
			return
		}
		supplierName := ""
		if r.SupplierID.Valid {
			sup, errS := q.GetSupplierByID(c.Request.Context(), r.SupplierID)
			if errS != nil {
				respondInternalError(c, errS)
				return
			}
			supplierName = sup.Name
		}
		locationName := ""
		if loc, errLoc := q.GetLocationByID(c.Request.Context(), r.LocationID); errLoc == nil {
			locationName = loc.Name
		}
		total := new(big.Rat)
		for _, l := range lines {
			qty := new(big.Rat).Mul(
				ratFromString(numericExact(l.PackQty)),
				ratFromString(numericExact(l.PackContent)))
			total.Add(total, qty.Mul(qty, ratFromString(numericExact(l.PackPrice))))
		}
		data = append(data, []string{
			r.PoNo, supplierName, r.Status, locationName,
			strconv.Itoa(len(lines)), total.FloatString(2), textOrNilString(r.Note),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("order-pembelian", time.Now().In(loc)), purchaseOrdersExportCSVHeader, data)
}

// §4.3 contract prices + central items (company-level, PermPurchaseManage).

// contractPricesExportCSVHeader lists one column per contract price row.
var contractPricesExportCSVHeader = []string{
	"supplier_name", "item_code", "item_name", "price", "valid_from",
	"valid_to", "active",
}

// ExportContractPricesCSVHandler godoc
// @Summary Export the company's contract prices as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /contract-prices/export.csv [get]
func ExportContractPricesCSVHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermPurchaseManage) {
		return
	}
	// Filters identical to ListContractPricesHandler paged form.
	var supplierID pgtype.UUID
	if v := c.Query("supplier_id"); v != "" {
		id, okS := parseUUID(v)
		if !okS {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid supplier_id"})
			return
		}
		supplierID = id
	}
	var isActive pgtype.Bool
	switch c.Query("active") {
	case "true":
		isActive = pgtype.Bool{Bool: true, Valid: true}
	case "false":
		isActive = pgtype.Bool{Bool: false, Valid: true}
	case "":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid active"})
		return
	}
	qv := c.Query("q")
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListContractPricesPaged(c.Request.Context(), sqlcgen.ListContractPricesPagedParams{
		CompanyID:  AuthCompanyID(c),
		SupplierID: supplierID,
		Q:          pgtype.Text{String: qv, Valid: qv != ""},
		IsActive:   isActive,
		RowLimit:   pgtype.Int4{}, // NULL → unbounded
		RowOffset:  pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			r.SupplierName, r.ItemCode, r.ItemName, numericExact(r.PackPrice),
			csvDate(r.ValidFrom), csvDate(r.ValidUntil), strconv.FormatBool(r.Active.Bool),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, pgtype.UUID{})
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("harga-kontrak", time.Now().In(loc)), contractPricesExportCSVHeader, data)
}

// procurementCentralItemsExportCSVHeader is the single-column import template.
var procurementCentralItemsExportCSVHeader = []string{"item_code"}

// ExportProcurementCentralItemsCSVHandler godoc
// @Summary Export the company's central procurement items as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Company UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /companies/{id}/procurement-central-items/export.csv [get]
func ExportProcurementCentralItemsCSVHandler(c *gin.Context) {
	companyID, ok := requireCompanyPathID(c)
	if !ok {
		return
	}
	if !RequireCompanyLevelPermission(c, PermPurchaseManage) {
		return
	}
	var isActive pgtype.Bool
	switch c.Query("active") {
	case "true":
		isActive = pgtype.Bool{Bool: true, Valid: true}
	case "false":
		isActive = pgtype.Bool{Bool: false, Valid: true}
	case "":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid active"})
		return
	}
	qv := c.Query("q")
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListProcurementCentralItemsPaged(c.Request.Context(), sqlcgen.ListProcurementCentralItemsPagedParams{
		CompanyID: companyID,
		Q:         pgtype.Text{String: qv, Valid: qv != ""},
		IsActive:  isActive,
		RowLimit:  pgtype.Int4{}, // NULL → unbounded
		RowOffset: pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{r.ItemCode})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, pgtype.UUID{})
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("item-sentral", time.Now().In(loc)), procurementCentralItemsExportCSVHeader, data)
}

// §5.3 permintaan bahan + opname + level stok + ops history.

// materialRequestsExportCSVHeader lists one column per material request.
var materialRequestsExportCSVHeader = []string{
	"request_no", "unit_location_name", "status", "created_at", "item_count",
	"note",
}

// ExportMaterialRequestsCSVHandler godoc
// @Summary Export material requests as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests/export.csv [get]
func ExportMaterialRequestsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	// Filters identical to ListMaterialRequestsHandler paged form.
	optText := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
	var unitLocationID pgtype.UUID
	if raw := c.Query("unit_location_id"); raw != "" {
		id, okU := parseUUID(raw)
		if !okU {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid unit_location_id"})
			return
		}
		unitLocationID = id
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListMaterialRequestsByMerchantPaged(c.Request.Context(), sqlcgen.ListMaterialRequestsByMerchantPagedParams{
		MerchantID:     merchantID,
		Status:         optText(c.Query("status")),
		UnitLocationID: unitLocationID,
		Q:              optText(c.Query("q")),
		RowLimit:       pgtype.Int4{}, // NULL → unbounded
		RowOffset:      pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		lines, errLines := materialRequestLinesJSON(c.Request.Context(), q, r.ID)
		if errLines != nil {
			respondInternalError(c, errLines)
			return
		}
		data = append(data, []string{
			"", r.TargetLocationName, textOrNilString(r.Status),
			csvText(tsOrNil(r.CreatedAt)), strconv.Itoa(len(lines)),
			textOrNilString(r.Note),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("permintaan-bahan", time.Now().In(loc)), materialRequestsExportCSVHeader, data)
}

// stockCountsExportCSVHeader lists one column per stock count.
var stockCountsExportCSVHeader = []string{
	"count_date", "location_name", "status", "total_lines", "variance_lines",
	"note",
}

// ExportStockCountsCSVHandler godoc
// @Summary Export stock counts (opname) as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock-counts/export.csv [get]
func ExportStockCountsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	locationID, okL := optionalQueryUUID(c, "location_id")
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
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListStockCountsPaged(c.Request.Context(), sqlcgen.ListStockCountsPagedParams{
		MerchantID: merchantID,
		Status:     nargQueryText(c, "status"),
		LocationID: locationID,
		FromDate:   fromDate,
		ToDate:     toDate,
		Limit:      pgtype.Int4{}, // NULL → unbounded
		Offset:     pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			csvText(dateText(r.CountDate)), r.LocationName, r.Status,
			strconv.FormatInt(r.TotalLines, 10),
			strconv.FormatInt(r.VarianceLines, 10), textOrNilString(r.Note),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("opname", time.Now().In(loc)), stockCountsExportCSVHeader, data)
}

// stockLevelsExportCSVHeader is the min/max import template header.
var stockLevelsExportCSVHeader = []string{"item_code", "location_code", "min_qty", "max_qty"}

// ExportStockLevelsCSVHandler godoc
// @Summary Export stock level thresholds as CSV (import template columns)
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock-levels/export.csv [get]
func ExportStockLevelsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	belowMin := false
	switch v := c.Query("below_min"); v {
	case "", "false", "0":
	case "true", "1":
		belowMin = true
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return
	}
	var chip pgtype.Text
	switch v := c.Query("chip"); v {
	case "":
	case "below_min", "out":
		chip = pgtype.Text{String: v, Valid: true}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return
	}
	locationID, okL := optionalQueryUUID(c, "location_id")
	if !okL {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListStockLevelsPaged(c.Request.Context(), sqlcgen.ListStockLevelsPagedParams{
		MerchantID: merchantID,
		Q:          nargQueryText(c, "q"),
		LocationID: locationID,
		BelowMin:   belowMin,
		Chip:       chip,
		Limit:      pgtype.Int4{}, // NULL → unbounded
		Offset:     pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			r.ItemCode, locationCodeByID(c, q, r.LocationID),
			csvText(numericExactOrNil(r.MinQty)), csvText(numericExactOrNil(r.MaxQty)),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("level-stok", time.Now().In(loc)), stockLevelsExportCSVHeader, data)
}

// stockOpsHistoryExportCSVHeader lists one column per operational move.
var stockOpsHistoryExportCSVHeader = []string{
	"created_at", "kind", "item_code", "item_name", "location_name",
	"qty_delta", "source", "reason", "created_by_name",
}

// ExportStockOpsHistoryCSVHandler godoc
// @Summary Export the operational move history as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock/ops-history/export.csv [get]
func ExportStockOpsHistoryCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	var kinds []string
	if raw := c.Query("kind"); raw != "" {
		for _, k := range splitCommaList(raw) {
			if !validOpsHistoryKind(k) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
				return
			}
			kinds = append(kinds, k)
		}
	}
	itemID, okI := optionalQueryUUID(c, "item_id")
	if !okI {
		return
	}
	locationID, okL := optionalQueryUUID(c, "location_id")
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
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListStockOpsHistoryPaged(c.Request.Context(), sqlcgen.ListStockOpsHistoryPagedParams{
		MerchantID: merchantID,
		Kinds:      kinds,
		ItemID:     itemID,
		LocationID: locationID,
		Source:     nargQueryText(c, "source"),
		FromDate:   fromDate,
		ToDate:     toDate,
		Limit:      pgtype.Int4{}, // NULL → unbounded
		Offset:     pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			csvText(tsOrNil(r.CreatedAt)), r.Kind, r.ItemCode, r.ItemName,
			r.LocationName, numericExact(r.QtyDelta), r.Source,
			textOrNilString(r.Reason), r.CreatedByName,
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("riwayat-operasi", time.Now().In(loc)), stockOpsHistoryExportCSVHeader, data)
}

// splitCommaList splits a comma-separated query value into trimmed non-empty
// parts (mirror of StockOpsHistoryHandler parsing).
func splitCommaList(raw string) []string {
	out := []string{}
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// §7.1 rantai dingin — fridges + temperature logs.

// fridgesExportCSVHeader is the fridge import template header.
var fridgesExportCSVHeader = []string{"name", "location_code", "kind", "temp_min", "temp_max"}

// requireFridgeExportPermission mirrors the dual gate of fridgesPaged:
// cold chain members pass without a write; non-members get exactly one
// RequirePermissionForMerchant(PermStockView) attempt.
func requireFridgeExportPermission(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) bool {
	has, err := userHasPermissionNoWrite(c, q, merchantID, PermColdChainLog)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	if !has && !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return false
	}
	return true
}

// ExportFridgesCSVHandler godoc
// @Summary Export vaccine fridges as CSV (import template columns)
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/fridges/export.csv [get]
func ExportFridgesCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if !requireFridgeExportPermission(c, q, merchantID) {
		return
	}
	dayStart, cutoff, errS := fridgeListScope(c.Request.Context(), q, merchantID, AuthCompanyID(c))
	if errS != nil {
		respondInternalError(c, errS)
		return
	}
	rows, err := q.ListFridgesPaged(c.Request.Context(), sqlcgen.ListFridgesPagedParams{
		MerchantID:    merchantID,
		Q:             nargQueryText(c, "q"),
		DayStart:      dayStart,
		OverdueCutoff: cutoff,
		Limit:         pgtype.Int4{}, // NULL → unbounded
		Offset:        pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			r.Name, locationCodeByID(c, q, r.LocationID), r.Kind,
			numericExact(r.TempMin), numericExact(r.TempMax),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("lemari", time.Now().In(loc)), fridgesExportCSVHeader, data)
}

// fridgeTempLogsExportCSVHeader lists one column per temperature log.
var fridgeTempLogsExportCSVHeader = []string{
	"logged_at", "fridge_name", "temperature", "out_of_range", "note",
	"taken_by_name",
}

// ExportFridgeTempLogsCSVHandler godoc
// @Summary Export fridge temperature logs as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/fridge-temp-logs/export.csv [get]
func ExportFridgeTempLogsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if !requireFridgeExportPermission(c, q, merchantID) {
		return
	}
	// Filters identical to fridgeTempLogsPaged: fridge_id + day bounds in the
	// merchant timezone (from = local midnight, to = next local midnight).
	var fridgeID pgtype.UUID
	if raw := c.Query("fridge_id"); raw != "" {
		id, okF := parseUUID(raw)
		if !okF {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return
		}
		fridgeID = id
	}
	loc, errL := merchantLocation(c.Request.Context(), q, merchantID)
	if errL != nil {
		loc, _ = time.LoadLocation(defaultMerchantTimezone)
	}
	localBound := func(raw string) (pgtype.Timestamptz, bool) {
		d, okD := parseDateStr(raw)
		if !okD {
			return pgtype.Timestamptz{}, false
		}
		y, m, day := d.Time.Date()
		start := time.Date(y, m, day, 0, 0, 0, 0, loc)
		return pgtype.Timestamptz{Time: start, Valid: true}, true
	}
	var fromTs, toTs pgtype.Timestamptz
	if raw := c.Query("date_from"); raw != "" {
		var okB bool
		if fromTs, okB = localBound(raw); !okB {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return
		}
	}
	if raw := c.Query("date_to"); raw != "" {
		var okB bool
		if toTs, okB = localBound(raw); !okB {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return
		}
		toTs.Time = toTs.Time.AddDate(0, 0, 1) // exclusive upper bound
	}
	rows, err := q.ListFridgeTempLogsPaged(c.Request.Context(), sqlcgen.ListFridgeTempLogsPagedParams{
		MerchantID: merchantID,
		FridgeID:   fridgeID,
		FromTs:     fromTs,
		ToTs:       toTs,
		Limit:      pgtype.Int4{}, // NULL → unbounded
		Offset:     pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	fridgeNames := map[pgtype.UUID]string{}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		name, seen := fridgeNames[r.FridgeID]
		if !seen {
			f, errF := q.GetFridgeByID(c.Request.Context(), r.FridgeID)
			if errF != nil {
				respondInternalError(c, errF)
				return
			}
			name = f.Name
			fridgeNames[r.FridgeID] = name
		}
		outOfRange := fridgeTempOutOfRangeLimits(numericFloat(r.Temperature), numericFloat(r.TempMin), numericFloat(r.TempMax))
		data = append(data, []string{
			csvText(tsOrNil(r.LoggedAt)), name, numericExact(r.Temperature),
			strconv.FormatBool(outOfRange), textOrNilString(r.Note), r.CreatedByName,
		})
	}
	writeInventoryCSVWithHeader(c, csvFilename("log-suhu", time.Now().In(loc)), fridgeTempLogsExportCSVHeader, data)
}

// §7.2 #4 — emergency kits.

// emergencyKitsExportCSVHeader is the kit composition import template header.
var emergencyKitsExportCSVHeader = []string{"kit_code", "item_code", "standard_qty"}

// ExportEmergencyKitsCSVHandler godoc
// @Summary Export emergency kit compositions as CSV (import template columns)
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/emergency-kits/export.csv [get]
func ExportEmergencyKitsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermEmergencyUse, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListEmergencyKitsPaged(c.Request.Context(), sqlcgen.ListEmergencyKitsPagedParams{
		MerchantID: merchantID,
		Q:          nargQueryText(c, "q"),
		Limit:      pgtype.Int4{}, // NULL → unbounded
		Offset:     pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		items, errI := q.ListEmergencyKitItems(c.Request.Context(), r.ID)
		if errI != nil {
			respondInternalError(c, errI)
			return
		}
		for _, it := range items {
			item, errItem := q.GetInventoryItemByID(c.Request.Context(), it.ItemID)
			if errItem != nil {
				respondInternalError(c, errItem)
				return
			}
			data = append(data, []string{r.Name, item.Code, numericExact(it.BaseQty)})
		}
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("kotak-darurat", time.Now().In(loc)), emergencyKitsExportCSVHeader, data)
}

// §6.2 — konsinyasi + settlement + IMT + repack.

// consignmentReportExportCSVHeader enumerates the flattened item-row keys of
// the paged consignment report (plan P1a T4): supplier_id/supplier_name are
// prepended so the grouped JSON stays usable as flat CSV rows; the nested
// details array is not CSV-renderable and is omitted (KEPUTUSAN laporan T3).
var consignmentReportExportCSVHeader = []string{
	"supplier_id", "supplier_name", "item_id", "item_name", "qty", "value",
}

// ExportConsignmentReportCSVHandler godoc
// @Summary Export the consignment billing report as CSV (from & to required)
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/consignment/report/export.csv [get]
func ExportConsignmentReportCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	from, to, supplierID, okF := consignmentReportFilters(c, false)
	if !okF {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListConsignmentReportPaged(c.Request.Context(), sqlcgen.ListConsignmentReportPagedParams{
		MerchantID: merchantID,
		FromDate:   from,
		ToDate:     to,
		SupplierID: supplierID,
		Q:          nargQueryText(c, "q"),
		Limit:      pgtype.Int4{}, // NULL → unbounded
		Offset:     pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	supplierNames := map[pgtype.UUID]string{}
	itemNames := map[pgtype.UUID]string{}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		supName, seen := supplierNames[r.SupplierID]
		if !seen {
			s, errS := q.GetSupplierByID(c.Request.Context(), r.SupplierID)
			if errS != nil {
				respondInternalError(c, errS)
				return
			}
			supName = s.Name
			supplierNames[r.SupplierID] = supName
		}
		itName, seen := itemNames[r.ItemID]
		if !seen {
			it, errI := q.GetInventoryItemByID(c.Request.Context(), r.ItemID)
			if errI != nil {
				respondInternalError(c, errI)
				return
			}
			itName = it.Name
			itemNames[r.ItemID] = itName
		}
		data = append(data, []string{
			r.SupplierID.String(), supName, r.ItemID.String(), itName,
			numericExact(r.Qty), numericExact(r.Value),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("laporan-konsinyasi", time.Now().In(loc)), consignmentReportExportCSVHeader, data)
}

// consignmentSettlementsExportCSVHeader lists one column per settlement
// (kunci LIST P3 T5 dipin).
var consignmentSettlementsExportCSVHeader = []string{
	"settlement_no", "supplier_name", "period_start", "period_end",
	"total_qty", "total_amount", "status",
}

// ExportConsignmentSettlementsCSVHandler godoc
// @Summary Export consignment settlements as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/consignment-settlements/export.csv [get]
func ExportConsignmentSettlementsCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermConsignmentSettle, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListConsignmentSettlements(c.Request.Context(), sqlcgen.ListConsignmentSettlementsParams{
		MerchantID: merchantID,
		Status:     optTextValue(c.Query("status")),
		Limit:      csvMaxInt32Limit, // non-narg limit → unbounded secara praktis
		Offset:     0,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			r.SettlementNo, r.SupplierName, csvDate(r.PeriodStart),
			csvDate(r.PeriodEnd), numericExact(r.TotalQty),
			numericExact(r.TotalAmount), r.Status,
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("penyelesaian-konsinyasi", time.Now().In(loc)), consignmentSettlementsExportCSVHeader, data)
}

// interMerchantTransfersExportCSVHeader enumerates the scalar keys of
// interMerchantTransferJSON (plan P1a T4); the nested lines array is not
// CSV-renderable and is omitted (KEPUTUSAN laporan T3).
var interMerchantTransfersExportCSVHeader = []string{
	"id", "company_id", "from_merchant_id", "to_merchant_id",
	"from_location_id", "to_location_id", "imt_no", "status", "note",
	"sent_at", "sent_by", "received_at", "received_by", "received_on",
	"created_at", "row_version",
}

// ExportInterMerchantTransfersCSVHandler godoc
// @Summary Export inter-merchant transfers as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/inter-merchant-transfers/export.csv [get]
func ExportInterMerchantTransfersCSVHandler(c *gin.Context) {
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
	rows, err := q.ListInterMerchantTransfersPaged(c.Request.Context(), sqlcgen.ListInterMerchantTransfersPagedParams{
		CompanyID: AuthCompanyID(c),
		Status:    status,
		Q:         nargQueryText(c, "q"),
		Limit:     pgtype.Int4{}, // NULL → unbounded
		Offset:    pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, t := range rows {
		data = append(data, []string{
			t.ID.String(), t.CompanyID.String(), t.FromMerchantID.String(),
			t.ToMerchantID.String(), t.FromLocationID.String(),
			t.ToLocationID.String(), t.ImtNo, t.Status,
			textOrNilString(t.Note), csvText(tsOrNil(t.SentAt)),
			csvText(uuidOrNil(t.SentBy)), csvText(tsOrNil(t.ReceivedAt)),
			csvText(uuidOrNil(t.ReceivedBy)), csvText(dateOrNil(t.ReceivedOn)),
			csvText(tsOrNil(t.CreatedAt)), strconv.FormatInt(int64(t.RowVersion), 10),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("transfer-antar-cabang", time.Now().In(loc)), interMerchantTransfersExportCSVHeader, data)
}

// repacksExportCSVHeader enumerates the scalar keys of repackJSON (plan P1a
// T4); the nested out_lines/in_lines arrays are not CSV-renderable and are
// omitted (KEPUTUSAN laporan T3).
var repacksExportCSVHeader = []string{
	"id", "merchant_id", "out_location_id", "in_location_id", "status",
	"note", "posted_at", "void_reason", "created_at", "row_version",
}

// ExportRepacksCSVHandler godoc
// @Summary Export repacks as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/repacks/export.csv [get]
func ExportRepacksCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListRepacksPaged(c.Request.Context(), sqlcgen.ListRepacksPagedParams{
		MerchantID: merchantID,
		Status:     nargQueryText(c, "status"),
		Q:          nargQueryText(c, "q"),
		Limit:      pgtype.Int4{}, // NULL → unbounded
		Offset:     pgtype.Int4{},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			r.ID.String(), r.MerchantID.String(), r.OutLocationID.String(),
			r.InLocationID.String(), r.Status, textOrNilString(r.Note),
			csvText(tsOrNil(r.PostedAt)), textOrNilString(r.VoidReason),
			csvText(tsOrNil(r.CreatedAt)), strconv.FormatInt(int64(r.RowVersion), 10),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("repack", time.Now().In(loc)), repacksExportCSVHeader, data)
}

// §8 — barcode aktif.

// itemBarcodesExportCSVHeader is the barcode import template header.
var itemBarcodesExportCSVHeader = []string{"barcode", "item_code", "kind"}

// ExportItemBarcodesCSVHandler godoc
// @Summary Export item barcodes as CSV (import template columns)
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/item-barcodes/export.csv [get]
func ExportItemBarcodesCSVHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermBarcodeManage, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListMerchantItemBarcodes(c.Request.Context(), sqlcgen.ListMerchantItemBarcodesParams{
		MerchantID: merchantID,
		Q:          optTextValue(c.Query("q")),
		Limit:      csvMaxInt32Limit, // non-narg limit → unbounded secara praktis
		Offset:     0,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{r.Barcode, r.ItemCode, r.Kind})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("barcode", time.Now().In(loc)), itemBarcodesExportCSVHeader, data)
}
