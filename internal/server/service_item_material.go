// internal/server/service_item_material.go
// Kit bahan standar endpoints (plan 2026-12-04-cppt-tindakan-revisi-api
// Task 2, spec 2026-12-04-cppt-tindakan-revisi-design §4.2, §13 K5/K16a):
// GET/PUT /merchants/:id/service-items/:serviceItemId/kit — read needs
// clinical.procedure.view, replace needs core.tariff.manage; every kit line
// resolves its own origin location (drug → pharmacy, else warehouse) and the
// available saldo there.
package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterServiceItemMaterialRoutes wires the kit endpoints under the
// authenticated tenant group (wired in server.go next to the procurement
// routes). Param name serviceItemId: gin rejects a repeated :id wildcard in
// one path.
func RegisterServiceItemMaterialRoutes(rg *gin.RouterGroup) {
	rg.GET("/merchants/:id/service-items/:serviceItemId/kit", GetServiceItemKitHandler)
	rg.PUT("/merchants/:id/service-items/:serviceItemId/kit", PutServiceItemKitHandler)
}

// RegisterMaterialRequestRoutes wires the material request endpoints; the
// prepare/issue lifecycle endpoints land with the order tasks (Task 3/4) —
// the gudang worklist route is registered there.
func RegisterMaterialRequestRoutes(rg *gin.RouterGroup) {
	_ = rg // routes: Task 3/4 (order create/cancel + gudang prepare)
}

// kitOriginLocation returns the first merchant location carrying the origin
// function of the item kind; cached per function within one request.
func kitOriginLocation(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, itemKind string, cache map[string]pgtype.UUID) (pgtype.UUID, bool) {
	fn := kitOriginFunction(itemKind)
	if loc, seen := cache[fn]; seen {
		return loc, loc.Valid
	}
	loc, err := firstLocationByFunction(c.Request.Context(), q, merchantID, fn)
	if err != nil {
		respondInternalError(c, err)
		return pgtype.UUID{}, false
	}
	cache[fn] = loc
	return loc, loc.Valid
}

// kitLinesJSON builds the shared GET response shape from the active kit rows.
func kitLinesJSON(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, rows []sqlcgen.ListServiceItemMaterialActiveRow) ([]gin.H, bool) {
	origins := map[string]pgtype.UUID{}
	lines := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		origin, ok := kitOriginLocation(c, q, merchantID, r.ItemKind, origins)
		if !ok {
			return nil, false
		}
		var stockOnHand any
		if origin.Valid {
			qty, err := q.SumAvailableByItemLocation(c.Request.Context(), sqlcgen.SumAvailableByItemLocationParams{
				MerchantID: merchantID,
				LocationID: origin,
				ItemID:     r.ItemID,
			})
			if err != nil {
				respondInternalError(c, err)
				return nil, false
			}
			milli, err := numericToMilli(qty)
			if err != nil {
				respondInternalError(c, err)
				return nil, false
			}
			stockOnHand = milliStr(milli)
		}
		var originID any
		if origin.Valid {
			originID = origin.String()
		}
		qtyMilli, err := numericToMilli(r.Quantity)
		if err != nil {
			respondInternalError(c, err)
			return nil, false
		}
		lines = append(lines, gin.H{
			"kit_line_id":        r.ID.String(),
			"item_id":            r.ItemID.String(),
			"item_name":          r.ItemName,
			"quantity":           milliStr(qtyMilli),
			"unit_id":            r.UnitID.String(),
			"unit_name":          r.UnitName,
			"origin_location_id": originID,
			"stock_on_hand":      stockOnHand,
		})
	}
	return lines, true
}

// kitNotFound writes the shared 404 when the service item is missing or not
// owned by the path merchant.
func kitNotFound(c *gin.Context, si sqlcgen.CoreServiceItem, merchantID pgtype.UUID) bool {
	if si.MerchantID != merchantID {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return true
	}
	return false
}

// GetServiceItemKitHandler godoc
// @Summary List the standard material kit of a procedure service item
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param serviceItemId path string true "Service item UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/service-items/{serviceItemId}/kit [get]
func GetServiceItemKitHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	serviceItemID, ok := parseUUID(c.Param("serviceItemId"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalProcedureView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	si, err := q.GetServiceItemByID(c.Request.Context(), serviceItemID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if kitNotFound(c, si, merchantID) {
		return
	}
	rows, err := q.ListServiceItemMaterialActive(c.Request.Context(), serviceItemID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	lines, okLines := kitLinesJSON(c, q, merchantID, rows)
	if !okLines {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"lines": lines}, "meta": gin.H{}})
}

// kitItemPayload is one PUT kit entry.
type kitItemPayload struct {
	ItemID   string  `json:"item_id"`
	Quantity string  `json:"quantity"`
	UnitID   string  `json:"unit_id"`
	Note     *string `json:"note"`
}

// validateKitItems checks the PUT payload: each item must exist for the
// merchant's company, be active, carry a unit of its own, and a quantity > 0;
// items may not repeat. Returns the parsed rows or false after writing the
// 400.
func validateKitItems(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, items []kitItemPayload) ([]sqlcgen.UpsertServiceItemMaterialParams, bool) {
	seen := map[string]bool{}
	out := make([]sqlcgen.UpsertServiceItemMaterialParams, 0, len(items))
	for _, it := range items {
		itemID, okItem := parseUUID(it.ItemID)
		if !okItem {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_item", "message": "item_id wajib UUID"})
			return nil, false
		}
		if seen[it.ItemID] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "duplicate_item", "message": "item duplikat di payload kit"})
			return nil, false
		}
		seen[it.ItemID] = true
		item, err := q.GetInventoryItemByID(c.Request.Context(), itemID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_item", "message": "item tidak ditemukan atau tidak aktif"})
				return nil, false
			}
			respondInternalError(c, err)
			return nil, false
		}
		if !item.IsActive || item.DeletedAt.Valid || item.CompanyID != AuthCompanyID(c) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_item", "message": "item tidak ditemukan atau tidak aktif"})
			return nil, false
		}
		unitID, okUnit := parseUUID(it.UnitID)
		if !okUnit {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_unit", "message": "unit_id wajib UUID"})
			return nil, false
		}
		unit, err := q.GetInventoryItemUnitByID(c.Request.Context(), unitID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_unit", "message": "unit bukan milik item"})
				return nil, false
			}
			respondInternalError(c, err)
			return nil, false
		}
		if unit.ItemID != itemID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_unit", "message": "unit bukan milik item"})
			return nil, false
		}
		qty, err := parseNumeric(it.Quantity)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_qty", "message": "quantity harus numeric"})
			return nil, false
		}
		milli, err := numericToMilli(qty)
		if err != nil || milli <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_qty", "message": "quantity harus > 0"})
			return nil, false
		}
		stored, err := parseNumeric(milliStr(milli))
		if err != nil {
			respondInternalError(c, err)
			return nil, false
		}
		// Merchant diambil dari param path (pola purchase_request.go), bukan
		// klaim "mid" token — sesi tanpa merchant aktif punya mid kosong.
		out = append(out, sqlcgen.UpsertServiceItemMaterialParams{
			CompanyID:     AuthCompanyID(c),
			MerchantID:    merchantID,
			ServiceItemID: pgtype.UUID{},
			ItemID:        itemID,
			Quantity:      stored,
			UnitID:        unitID,
			Note:          pgText(ptrStringOr(it.Note, "")),
			CreatedBy:     AuthUserID(c),
		})
	}
	return out, true
}

// ptrStringOr dereferences an optional string.
func ptrStringOr(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}

// PutServiceItemKitHandler godoc
// @Summary Replace the standard material kit of a procedure service item
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param serviceItemId path string true "Service item UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/service-items/{serviceItemId}/kit [put]
func PutServiceItemKitHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	serviceItemID, ok := parseUUID(c.Param("serviceItemId"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermTariffManage, merchantID) {
		return
	}
	var req struct {
		Items []kitItemPayload `json:"items"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	if len(req.Items) > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "too_many_items", "message": "kit maksimal 50 item"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	si, err := q.GetServiceItemByID(c.Request.Context(), serviceItemID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if kitNotFound(c, si, merchantID) {
		return
	}
	if si.ItemType != "procedure" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_item_type", "message": "kit hanya untuk service item prosedur"})
		return
	}
	rows, okItems := validateKitItems(c, q, merchantID, req.Items)
	if !okItems {
		return
	}
	// One tx (request tx): soft-delete any active row per payload item, then
	// reactivate/insert via the upsert (the upsert only lifts soft-deleted
	// rows; an active row would collide with uq_service_item_material_active),
	// finally soft-delete lines no longer in the payload.
	for i := range rows {
		rows[i].ServiceItemID = serviceItemID
		if _, err := q.SoftDeleteServiceItemMaterial(c.Request.Context(), sqlcgen.SoftDeleteServiceItemMaterialParams{
			ServiceItemID: serviceItemID,
			ItemID:        rows[i].ItemID,
			DeletedBy:     AuthUserID(c),
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		if _, err := q.UpsertServiceItemMaterial(c.Request.Context(), rows[i]); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	itemIDs := make([]pgtype.UUID, 0, len(rows))
	for i := range rows {
		itemIDs = append(itemIDs, rows[i].ItemID)
	}
	if _, err := q.SoftDeleteServiceItemsNotIn(c.Request.Context(), sqlcgen.SoftDeleteServiceItemsNotInParams{
		ServiceItemID: serviceItemID,
		Column2:       itemIDs,
		DeletedBy:     AuthUserID(c),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	active, err := q.ListServiceItemMaterialActive(c.Request.Context(), serviceItemID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	lines, okLines := kitLinesJSON(c, q, merchantID, active)
	if !okLines {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"lines": lines}, "meta": gin.H{}})
}
