// internal/server/tariff_redesign.go
// Read-only tariff redesign endpoints (plan 2026-11-27-tariff-redesign-api
// Task 3, spec 2026-11-27-tariff-redesign-design §4.2/§4.5/§4.6): the
// completeness summary, the cross-list comparison grid and the price version
// history of one item in one list.
package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterTariffRedesignRoutes wires the read-only redesign endpoints plus
// the duplicate/preview-adjustment writes (spec §4.3/§4.4). Same permission
// convention as RegisterTariffRoutes: merchant-scoped reads check
// PermTariffManage against the path merchant.
func RegisterTariffRedesignRoutes(rg *gin.RouterGroup) {
	rg.GET("/merchants/:id/tariff-summary", TariffSummaryHandler)
	rg.GET("/price-lists/:id/items/:item_id/history", PriceItemHistoryHandler)
	rg.GET("/merchants/:id/tariff-comparison", TariffComparisonHandler)
	rg.POST("/price-lists/:id/duplicate", DuplicatePriceListHandler)
	rg.POST("/price-lists/:id/preview-adjustment", PreviewAdjustmentHandler)
	rg.GET("/price-lists/:id/prices-export.csv", AccessLog("price_list", "export_csv", "id"), ExportPricesHandler)
	rg.POST("/price-lists/:id/prices-import", ImportPricesHandler)
}

// trDateJSON renders a pgtype.Date as YYYY-MM-DD, or nil when NULL.
func trDateJSON(d pgtype.Date) any {
	if !d.Valid {
		return nil
	}
	return d.Time.Format("2006-01-02")
}

// TariffSummaryHandler godoc
// @Summary Tariff setup completeness summary of a merchant
// @Tags tariff
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/tariff-summary [get]
func TariffSummaryHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Existence first (pola loadPriceListAuthorized): under RLS another
	// tenant's merchant row is invisible, so a cross-tenant read is 404
	// before the permission check.
	defID, err := q.GetMerchantDefaultPriceListID(c.Request.Context(), merchantID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "merchant not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !RequirePermissionForMerchant(c, PermTariffManage, merchantID) {
		return
	}
	// "today" follows the merchant timezone (merchantLocation/localDayStart).
	onDate, okDate := requestDate(c, q, merchantID, "")
	if !okDate {
		return
	}
	activeItems, err := q.CountActiveServiceItems(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	rateComponents, err := q.CountRateComponentsByMerchant(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	priceLists, err := q.CountPriceListsByMerchant(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var priced, missing int64
	var defIDJSON any
	if defID.Valid {
		priced, err = q.CountDistinctPricedItemsInList(c.Request.Context(), sqlcgen.CountDistinctPricedItemsInListParams{
			PriceListID: defID, MerchantID: merchantID, OnDate: onDate,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		missing = activeItems - priced
		defIDJSON = defID.String()
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"active_items":          activeItems,
		"rate_components":       rateComponents,
		"price_lists":           priceLists,
		"default_price_list_id": defIDJSON,
		"priced_in_default":     priced,
		"missing_in_default":    missing,
	}, "meta": gin.H{}})
}

// PriceItemHistoryHandler godoc
// @Summary Price version history of one item in one list
// @Tags tariff
// @Produce json
// @Security BearerAuth
// @Param id path string true "Price list UUID"
// @Param item_id path string true "Service item UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /price-lists/{id}/items/{item_id}/history [get]
func PriceItemHistoryHandler(c *gin.Context) {
	list, ok := loadPriceListAuthorized(c, c.Param("id"))
	if !ok {
		return
	}
	itemID, okID := parseUUID(c.Param("item_id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid item_id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListRateVersionsByItemAndList(c.Request.Context(), sqlcgen.ListRateVersionsByItemAndListParams{
		PriceListID: list.ID, ServiceItemID: itemID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// The query orders by effective_from DESC, rc.code; group consecutive
	// rows of the same version (effective_from, effective_to).
	type histVersion struct {
		from pgtype.Date
		to   pgtype.Date
	}
	var data []gin.H
	var cur histVersion
	var comps []gin.H
	flush := func() {
		if comps != nil {
			data = append(data, gin.H{
				"effective_from": trDateJSON(cur.from),
				"effective_to":   trDateJSON(cur.to),
				"components":     comps,
			})
		}
	}
	for _, r := range rows {
		cents, errC := numericToCents(r.Amount)
		if errC != nil {
			respondInternalError(c, errC)
			return
		}
		if comps == nil || cur.from.Time != r.EffectiveFrom.Time || cur.to.Valid != r.EffectiveTo.Valid ||
			(cur.to.Valid && cur.to.Time != r.EffectiveTo.Time) {
			flush()
			cur = histVersion{from: r.EffectiveFrom, to: r.EffectiveTo}
			comps = []gin.H{}
		}
		comps = append(comps, gin.H{"code": r.Code, "name": r.Name, "amount": formatCents(cents)})
	}
	flush()
	if data == nil {
		data = []gin.H{}
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// trListCtx is one comparison column: the list's resolve context loaded once
// per list (spec §4.5), own and base live rows grouped per item.
type trListCtx struct {
	id   pgtype.UUID
	rule priceListRule
	own  map[string][]rateRow
	base map[string][]rateRow
}

// trToRows converts sqlc rate rows to resolver rows grouped per item.
func trToRows(c *gin.Context, rows []sqlcgen.ListEffectiveRatesForListRow) (map[string][]rateRow, bool) {
	byItem := map[string][]rateRow{}
	for _, r := range rows {
		cents, err := numericToCents(r.Amount)
		if err != nil {
			respondInternalError(c, err)
			return nil, false
		}
		id := r.ServiceItemID.String()
		byItem[id] = append(byItem[id], rateRow{ComponentID: r.RateComponentID.String(), Code: r.Code, Name: r.Name, Cents: cents})
	}
	return byItem, true
}

// TariffComparisonHandler godoc
// @Summary Compare prices of one merchant's items across 2-6 price lists
// @Tags tariff
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param list_ids query string true "Comma-separated price list UUIDs (2-6)"
// @Param baseline_id query string true "Baseline price list UUID (member of list_ids)"
// @Param item_type query string false "Filter by item type"
// @Param q query string false "Filter by code or name"
// @Param date query string false "Date (YYYY-MM-DD), default today in merchant timezone"
// @Param limit query int false "Page size"
// @Param offset query int false "Page offset"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/tariff-comparison [get]
func TariffComparisonHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermTariffManage, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ids := make([]string, 0, 6)
	for _, raw := range strings.Split(c.Query("list_ids"), ",") {
		if raw = strings.TrimSpace(raw); raw != "" {
			ids = append(ids, raw)
		}
	}
	if len(ids) < 2 || len(ids) > 6 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "pilih 2 sampai 6 daftar harga"})
		return
	}
	baselineID := c.Query("baseline_id")
	isMember := false
	for _, id := range ids {
		if id == baselineID {
			isMember = true
			break
		}
	}
	if !isMember {
		c.JSON(http.StatusBadRequest, gin.H{"error": "daftar acuan harus salah satu daftar yang dibandingkan"})
		return
	}
	onDate, okDate := requestDate(c, q, merchantID, c.Query("date"))
	if !okDate {
		return
	}
	// Resolve context loaded once per list, not per item.
	ctxs := make([]trListCtx, 0, len(ids))
	for _, rawID := range ids {
		list, okList := loadPriceListAuthorized(c, rawID)
		if !okList {
			return
		}
		rule, baseRows, okCtx := loadPriceResolveContext(c, q, list, onDate)
		if !okCtx {
			return
		}
		ownRows, err := q.ListEffectiveRatesForList(c.Request.Context(), sqlcgen.ListEffectiveRatesForListParams{
			PriceListID: list.ID, OnDate: onDate,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		ownByItem, okOwn := trToRows(c, ownRows)
		if !okOwn {
			return
		}
		baseByItem, okBase := trToRows(c, baseRows)
		if !okBase {
			return
		}
		ctxs = append(ctxs, trListCtx{id: list.ID, rule: rule, own: ownByItem, base: baseByItem})
	}
	limit, offset := paginationParams(c)
	var itemType, search pgtype.Text
	if v := c.Query("item_type"); v != "" {
		itemType = pgtype.Text{String: v, Valid: true}
	}
	if v := c.Query("q"); v != "" {
		search = pgtype.Text{String: v, Valid: true}
	}
	items, err := q.ListServiceItemsForGrid(c.Request.Context(), sqlcgen.ListServiceItemsForGridParams{
		MerchantID: merchantID, Limit: limit, Offset: offset, ItemType: itemType, Q: search,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountServiceItemsForGrid(c.Request.Context(), sqlcgen.CountServiceItemsForGridParams{
		MerchantID: merchantID, ItemType: itemType, Q: search,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(items))
	for _, item := range items {
		prices := make([]gin.H, 0, len(ctxs))
		for _, lc := range ctxs {
			res, errRes := resolvePrice(item.ItemType, lc.rule, lc.own[item.ID.String()], lc.base[item.ID.String()])
			if errors.Is(errRes, errPriceMissing) {
				prices = append(prices, gin.H{"price_list_id": lc.id.String(), "source": "missing", "total": nil})
				continue
			}
			if errRes != nil {
				respondInternalError(c, errRes)
				return
			}
			prices = append(prices, gin.H{
				"price_list_id": lc.id.String(),
				"source":        res.Source,
				"total":         formatCents(res.TotalCents),
			})
		}
		data = append(data, gin.H{
			"service_item_id": item.ID.String(),
			"code":            item.Code,
			"name":            item.Name,
			"item_type":       item.ItemType,
			"prices":          prices,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{"limit": limit, "offset": offset, "total": total}})
}
