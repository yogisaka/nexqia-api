// internal/server/tariff_redesign_duplicate.go
// Price list duplication and adjustment-impact preview (plan
// 2026-11-27-tariff-redesign-api Task 4, spec
// 2026-11-27-tariff-redesign-design §4.3/§4.4).
package server

import (
	"net/http"
	"sort"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

type duplicatePriceListRequest struct {
	Code              string `json:"code" binding:"required"`
	Name              string `json:"name" binding:"required"`
	Mode              string `json:"mode" binding:"required"`
	AdjustmentPercent string `json:"adjustment_percent"`
	RoundingUnit      string `json:"rounding_unit"`
}

// DuplicatePriceListHandler godoc
// @Summary Duplicate a price list (manual copy or derived)
// @Tags tariff
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Source price list UUID"
// @Param request body duplicatePriceListRequest true "Duplicate options"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /price-lists/{id}/duplicate [post]
func DuplicatePriceListHandler(c *gin.Context) {
	source, ok := loadPriceListAuthorized(c, c.Param("id"))
	if !ok {
		return
	}
	var req duplicatePriceListRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	derivedMode := req.Mode == "derived"
	if req.Mode != "manual" && !derivedMode {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mode harus manual atau derived"})
		return
	}
	// One level of derivation: a derived source cannot spawn another derived list.
	if derivedMode && source.BasePriceListID.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "daftar turunan tidak bisa punya turunan lagi (satu tingkat)"})
		return
	}
	if derivedMode && req.AdjustmentPercent == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "persen penyesuaian wajib untuk daftar turunan"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// rounding_unit / percent share the existing validation path (spec §4.3).
	createReq := createPriceListRequest{
		AdjustmentPercent: req.AdjustmentPercent,
		RoundingUnit:      req.RoundingUnit,
	}
	if derivedMode {
		createReq.BasePriceListID = source.ID.String()
	}
	baseID, adjustBP, roundCents, okFields := validatePriceListFields(c, q, source.MerchantID, createReq)
	if !okFields {
		return
	}
	created, err := q.CreatePriceList(c.Request.Context(), sqlcgen.CreatePriceListParams{
		CompanyID: AuthCompanyID(c), MerchantID: source.MerchantID, Code: req.Code, Name: req.Name,
		BasePriceListID: baseID, AdjustmentPercent: centsToNumeric(adjustBP), RoundingUnit: centsToNumeric(roundCents),
		CreatedBy: AuthUserID(c),
	})
	if err != nil {
		if isUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "kode daftar sudah dipakai"})
			return
		}
		respondInternalError(c, err)
		return
	}
	var copied int
	if !derivedMode {
		// manual: copy the source's live rows at today (merchant timezone)
		// into the fresh standalone list, in this same transaction.
		onDate, okDate := requestDate(c, q, source.MerchantID, "")
		if !okDate {
			return
		}
		rows, errRates := q.ListEffectiveRatesForList(c.Request.Context(), sqlcgen.ListEffectiveRatesForListParams{
			PriceListID: source.ID, OnDate: onDate,
		})
		if errRates != nil {
			respondInternalError(c, errRates)
			return
		}
		// Group by item so the advisory lock and copied_items are per item.
		byItem := map[pgtype.UUID][]sqlcgen.ListEffectiveRatesForListRow{}
		for _, r := range rows {
			byItem[r.ServiceItemID] = append(byItem[r.ServiceItemID], r)
		}
		items := make([]pgtype.UUID, 0, len(byItem))
		for id := range byItem {
			items = append(items, id)
		}
		sort.Slice(items, func(i, j int) bool { return items[i].String() < items[j].String() })
		for _, itemID := range items {
			if !lockItemPrice(c, q, source.MerchantID, created.ID, itemID) {
				return
			}
			for _, r := range byItem[itemID] {
				if err := q.InsertPriceRow(c.Request.Context(), sqlcgen.InsertPriceRowParams{
					CompanyID: AuthCompanyID(c), MerchantID: source.MerchantID,
					ServiceItemID: itemID, RateComponentID: r.RateComponentID, PriceListID: created.ID,
					Amount: r.Amount, EffectiveFrom: onDate, CreatedBy: AuthUserID(c),
				}); err != nil {
					respondInternalError(c, err)
					return
				}
			}
		}
		copied = len(items)
	}
	if derivedMode {
		c.JSON(http.StatusCreated, gin.H{"data": gin.H{"price_list": priceListJSON(c, created)}, "meta": gin.H{}})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"price_list": priceListJSON(c, created), "copied_items": copied,
	}, "meta": gin.H{}})
}

type previewAdjustmentRequest struct {
	AdjustmentPercent string `json:"adjustment_percent" binding:"required"`
}

// PreviewAdjustmentHandler godoc
// @Summary Preview the impact of a new adjustment percent on a derived list
// @Tags tariff
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Derived price list UUID"
// @Param request body previewAdjustmentRequest true "New adjustment percent"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /price-lists/{id}/preview-adjustment [post]
func PreviewAdjustmentHandler(c *gin.Context) {
	list, ok := loadPriceListAuthorized(c, c.Param("id"))
	if !ok {
		return
	}
	// Only derived lists take an adjustment to preview.
	if !list.BasePriceListID.Valid {
		c.JSON(http.StatusConflict, gin.H{"error": "pratinjau hanya untuk daftar turunan"})
		return
	}
	var req previewAdjustmentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid adjustment_percent"})
		return
	}
	newBP, err := parsePercentBP(req.AdjustmentPercent)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid adjustment_percent"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	onDate, okDate := requestDate(c, q, list.MerchantID, "")
	if !okDate {
		return
	}
	currentRule, baseRows, okCtx := loadPriceResolveContext(c, q, list, onDate)
	if !okCtx {
		return
	}
	// Manual prices inside the derived list are not affected: own rows win
	// in resolvePrice, so items that have them are excluded entirely.
	ownRows, err := q.ListEffectiveRatesForList(c.Request.Context(), sqlcgen.ListEffectiveRatesForListParams{
		PriceListID: list.ID, OnDate: onDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	manual := map[pgtype.UUID]bool{}
	for _, r := range ownRows {
		manual[r.ServiceItemID] = true
	}
	// Base rows grouped per item, component cents converted once.
	byItem := map[pgtype.UUID][]rateRow{}
	for _, r := range baseRows {
		if manual[r.ServiceItemID] {
			continue
		}
		cents, errC := numericToCents(r.Amount)
		if errC != nil {
			respondInternalError(c, errC)
			return
		}
		byItem[r.ServiceItemID] = append(byItem[r.ServiceItemID], rateRow{
			ComponentID: r.RateComponentID.String(), Code: r.Code, Name: r.Name, Cents: cents,
		})
	}
	newRule := currentRule
	newRule.AdjustmentBP = newBP
	ids := make([]pgtype.UUID, 0, len(byItem))
	for id := range byItem {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	type previewSample struct {
		itemID string
		code   string
		name   string
		delta  int64
		body   gin.H
	}
	var affected int
	var samples []previewSample
	for _, id := range ids {
		item, errItem := q.GetServiceItemByID(c.Request.Context(), id)
		if errItem != nil {
			respondInternalError(c, errItem)
			return
		}
		cur, errCur := resolvePrice(item.ItemType, currentRule, nil, byItem[id])
		if errCur != nil {
			respondInternalError(c, errCur)
			return
		}
		nw, errNew := resolvePrice(item.ItemType, newRule, nil, byItem[id])
		if errNew != nil {
			respondInternalError(c, errNew)
			return
		}
		delta := nw.TotalCents - cur.TotalCents
		if delta == 0 {
			continue
		}
		affected++
		samples = append(samples, previewSample{
			itemID: id.String(), code: item.Code, name: item.Name, delta: delta,
			body: gin.H{
				"service_item_id": id.String(),
				"code":            item.Code,
				"name":            item.Name,
				"current_total":   formatCents(cur.TotalCents),
				"new_total":       formatCents(nw.TotalCents),
				"delta":           formatCents(delta),
			},
		})
	}
	// All changed items ordered by code, at most five samples.
	sort.Slice(samples, func(i, j int) bool { return samples[i].code < samples[j].code })
	if len(samples) > 5 {
		samples = samples[:5]
	}
	data := make([]gin.H, 0, len(samples))
	for _, s := range samples {
		data = append(data, s.body)
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"affected": affected, "samples": data}, "meta": gin.H{}})
}
