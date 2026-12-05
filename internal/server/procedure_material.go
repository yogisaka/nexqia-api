// internal/server/procedure_material.go
// CPPT Tab Tindakan — BHP/material endpoints (plan
// 2026-12-03-cppt-tindakan-consent-api Task 3, spec §5.2 + §5.3 no.8-9):
// POST issues stock FEFO via issueStock inside the request transaction;
// DELETE reverses each allocation (applyStockMove move_type 'reversal',
// ReversalOf the original move) and soft-deletes the row.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
	"github.com/yogisaka/nexqia-api/internal/storage"
)

// registerProcedureExtraRoutes wires the Task 3 endpoints (plan kontrak
// wiring lintas task: dipanggil dari RegisterProcedureRoutes).
func registerProcedureExtraRoutes(rg *gin.RouterGroup, store storage.ObjectStorage) {
	rg.POST("/procedures/:id/materials", AddProcedureMaterialHandler)
	rg.DELETE("/procedures/:id/materials/:materialId", DeleteProcedureMaterialHandler)
	rg.GET("/procedures/:id/findings", ListProcedureFindingsHandler)
	rg.POST("/procedures/:id/findings", AddProcedureFindingHandler)
	rg.POST("/procedures/:id/photos", UploadProcedurePhotoHandler(store))
	rg.GET("/procedures/:id/photos", ListProcedurePhotosHandler)
}

// materialAllocation is one FEFO allocation snapshot stored in
// material_used.allocations (spec §5.2: [{lot_id, source, supplier_id, qty,
// unit_cost}]) — the DELETE handler replays these as reversal moves.
type materialAllocation struct {
	LotID      string  `json:"lot_id"`
	Source     string  `json:"source"`
	SupplierID *string `json:"supplier_id"`
	Qty        string  `json:"qty"`
	UnitCost   string  `json:"unit_cost"`
}

// milliStr formats thousandths as a numeric(14,3)-compatible decimal string
// (callers pass non-negative values: qty > 0, unit_cost >= 0).
func milliStr(milli int64) string {
	return fmt.Sprintf("%d.%03d", milli/1000, milli%1000)
}

// procedureDayStart resolves the merchant-local midnight of the current
// transaction (shared by add + delete so move_date follows the merchant day).
func procedureDayStart(ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (time.Time, error) {
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		return time.Time{}, err
	}
	return txDayStart(ctx, q, loc)
}

// AddProcedureMaterialHandler godoc
// @Summary Add a BHP material to an in-progress procedure (FEFO stock issue)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /procedures/{id}/materials [post]
func AddProcedureMaterialHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req struct {
		ItemID     string  `json:"item_id"`
		Qty        string  `json:"qty"`
		UnitID     *string `json:"unit_id"`
		LocationID string  `json:"location_id"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	itemID, okItem := parseUUID(req.ItemID)
	if !okItem {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_item", "message": "item_id wajib UUID"})
		return
	}
	qtyNum, err := parseNumeric(req.Qty)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_qty", "message": "qty harus numeric"})
		return
	}
	qtyMilli, err := numericToMilli(qtyNum)
	if err != nil || qtyMilli <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_qty", "message": "qty harus > 0"})
		return
	}
	locationID, okLoc := parseUUID(req.LocationID)
	if !okLoc {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_location", "message": "location_id wajib UUID"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	p, okP := loadProcedure(c, q, id, true)
	if !okP {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalProcedurePerform, p.MerchantID) {
		return
	}
	if p.Status != "in_progress" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "material hanya untuk tindakan berjalan"})
		return
	}
	// unit_id null → base unit (factor 1); otherwise qty_base = qty_input ×
	// item_unit.factor (000067:132-140).
	factorMilli := int64(1000)
	var itemUnitID pgtype.UUID
	if req.UnitID != nil && *req.UnitID != "" {
		unitID, okU := parseUUID(*req.UnitID)
		if !okU {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_unit", "message": "unit_id wajib UUID"})
			return
		}
		iu, err := q.GetInventoryItemUnitByID(ctx, unitID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && iu.ItemID != itemID) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_unit", "message": "item_unit tidak ditemukan untuk item ini"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		f, err := numericToMilli(iu.Factor)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_unit", "message": "factor di luar skala"})
			return
		}
		factorMilli = f
		itemUnitID = iu.ID
	}
	// gate: is_consumable (spec fondasi barang §5.3)
	gateItem, err := q.GetInventoryItemByID(ctx, itemID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_item", "message": "item tidak ditemukan atau tidak aktif"})
			return
		}
		respondInternalError(c, err)
		return
	}
	if !gateItem.IsActive {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_item", "message": "item tidak ditemukan atau tidak aktif"})
		return
	}
	if !requireConsumable(c, &gateItem) {
		return
	}
	qtyBase := new(big.Int).Div(
		new(big.Int).Mul(big.NewInt(qtyMilli), big.NewInt(factorMilli)),
		big.NewInt(1000),
	)
	if !qtyBase.IsInt64() || qtyBase.Int64() <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_qty", "message": "qty_base harus > 0"})
		return
	}
	day, err := procedureDayStart(ctx, q, p.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	m, err := q.CreateMaterialUsed(ctx, sqlcgen.CreateMaterialUsedParams{
		CompanyID:        AuthCompanyID(c),
		MerchantID:       p.MerchantID,
		ProcedureTakenID: p.ID,
		ItemID:           itemID,
		ItemUnitID:       itemUnitID,
		QtyBase:          numericFromMilli(qtyBase.Int64()),
		QtyInput:         qtyNum,
		Allocations:      []byte("[]"),
		LocationID:       locationID,
		CreatedBy:        AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// FEFO allocation inside the same tx; nothing is written when stock is
	// short — the tx rollback removes the material_used row too (plan kontrak).
	parts, err := issueStock(ctx, q, p.MerchantID, AuthCompanyID(c), AuthUserID(c),
		locationID, itemID, numericFromMilli(qtyBase.Int64()), day,
		stockRef{RefType: "material_used", RefID: m.ID}, pgtype.UUID{}, "")
	if errors.Is(err, errInsufficientStock) {
		c.JSON(http.StatusConflict, gin.H{"error": "insufficient_stock", "message": "stok tidak mencukupi"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	allocs := make([]materialAllocation, 0, len(parts))
	var costMilli, qtySum int64
	for _, part := range parts {
		qm, err := numericToMilli(part.Qty)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		cm, err := numericToMilli(part.UnitCost)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		var supplier *string
		if part.SupplierID.Valid {
			s := part.SupplierID.String()
			supplier = &s
		}
		allocs = append(allocs, materialAllocation{
			LotID: part.LotID.String(), Source: part.Source,
			SupplierID: supplier, Qty: milliStr(qm), UnitCost: milliStr(cm),
		})
		qtySum += qm
		costMilli += qm * cm
	}
	// Biaya rata-rata tertimbang: Σ qty×unit_cost / Σ qty (numeric(14,3)).
	var unitCostMilli int64
	if qtySum > 0 {
		unitCostMilli = costMilli / qtySum
	}
	allocJSON, err := json.Marshal(allocs)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	m, err = q.UpdateMaterialUsedCost(ctx, sqlcgen.UpdateMaterialUsedCostParams{
		ID: m.ID, UnitCost: numericFromMilli(unitCostMilli), Allocations: allocJSON,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Render with the batched read-model row so the shape matches the list DTO.
	rows, err := q.ListMaterialsByProcedureIDs(ctx, []pgtype.UUID{p.ID})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, row := range rows {
		if row.ID == m.ID {
			respondProcedureDTO(c, http.StatusCreated, procedureMaterialJSON(row))
			return
		}
	}
	respondInternalError(c, errors.New("material row missing after insert"))
}

// DeleteProcedureMaterialHandler godoc
// @Summary Delete a BHP material (reverse its issue moves, soft delete)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Param materialId path string true "Material UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /procedures/{id}/materials/{materialId} [delete]
func DeleteProcedureMaterialHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	materialID, okM := parseUUID(c.Param("materialId"))
	if !okM {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	m, err := q.GetMaterialUsedForUpdate(ctx, materialID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if m.ProcedureTakenID != id {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	p, okP := loadProcedure(c, q, id, true)
	if !okP {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalProcedurePerform, p.MerchantID) {
		return
	}
	if p.Status != "in_progress" && p.Status != "performed" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "material hanya bisa dihapus pada tindakan berjalan/selesai"})
		return
	}
	day, err := procedureDayStart(ctx, q, p.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var allocs []materialAllocation
	if err := json.Unmarshal(m.Allocations, &allocs); err != nil {
		respondInternalError(c, err)
		return
	}
	// Original issue moves of this material, matched per allocation.
	moves, err := q.ListStockMovesByRef(ctx, sqlcgen.ListStockMovesByRefParams{
		RefType: pgText("material_used"), RefID: m.ID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	reversed := make(map[pgtype.UUID]bool, len(moves))
	n := 0
	for _, alloc := range allocs {
		lotID, okL := parseUUID(alloc.LotID)
		if !okL {
			respondInternalError(c, errors.New("allocation lot_id invalid"))
			return
		}
		var supplierID pgtype.UUID
		if alloc.SupplierID != nil && *alloc.SupplierID != "" {
			supplierID, _ = parseUUID(*alloc.SupplierID)
		}
		allocQty, err := parseNumeric(alloc.Qty)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		allocCost, err := parseNumeric(alloc.UnitCost)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		var moveID pgtype.UUID
		for _, mv := range moves {
			if !reversed[mv.ID] && mv.LotID == lotID && mv.Source == alloc.Source {
				moveID = mv.ID
				break
			}
		}
		if !moveID.Valid {
			respondInternalError(c, errors.New("original issue move not found"))
			return
		}
		reversed[moveID] = true
		// Qty positive → balance returns to the same lot (status available:
		// LockIssuableStock only allocates available balances, stock.sql:44).
		if _, err := applyStockMove(ctx, q, p.MerchantID, AuthCompanyID(c), AuthUserID(c),
			stockMoveInput{
				Key: stockKey{
					LocationID: m.LocationID, LotID: lotID, Source: alloc.Source,
					SupplierID: supplierID, Status: "available",
				},
				ItemID:     m.ItemID,
				Qty:        allocQty,
				UnitCost:   allocCost,
				MoveType:   "reversal",
				RefType:    "material_used",
				RefID:      m.ID,
				ReversalOf: moveID,
				Reason:     "hapus BHP",
				MoveDate:   day,
			}); err != nil {
			if respondStockError(c, err) {
				return
			}
			respondInternalError(c, err)
			return
		}
		n++
	}
	if err := q.SoftDeleteMaterialUsed(ctx, m.ID); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"reversed_moves": n}, "meta": gin.H{}})
}
