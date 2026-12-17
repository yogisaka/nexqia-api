// internal/server/stock_ops.go
// Stock operations API (plan 2026-10-07-inventory-17a Task 5, spec
// 2026-10-07-inventory-17-stock-procurement §4.3–4.5): usage issues, transfers
// between locations, signed adjustments, status changes, lot recall, stock
// counts (opname), min/max levels and merchant inventory settings including
// the stock period lock. Every balance mutation goes through the locked
// ledger in stock_ledger.go — this file never writes stock_balance or
// stock_move directly.
package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermStockManage guards stock mutations: usage, transfers, adjustments,
// status changes, counts, min/max and warehouse settings (permission
// inventory.stock.manage, migration 000071).
const PermStockManage = "inventory.stock.manage"

// validStockStatus reports whether s is one of the stock balance statuses.
func validStockStatus(s string) bool {
	switch s {
	case "available", "quarantine", "damaged":
		return true
	}
	return false
}

// lotJSON renders a lot for stock operation responses.
func lotJSON(l sqlcgen.InventoryLot) gin.H {
	return gin.H{
		"id":          l.ID.String(),
		"batch_no":    l.BatchNo,
		"expiry_date": dateOrNil(l.ExpiryDate),
		"is_recalled": l.IsRecalled,
		"recall_note": textOrNil(l.RecallNote),
	}
}

// stockMoveJSON renders one ledger move for operation responses.
func stockMoveJSON(m sqlcgen.InventoryStockMove) gin.H {
	return gin.H{
		"id":          m.ID.String(),
		"move_type":   m.MoveType,
		"move_date":   dateText(m.MoveDate),
		"location_id": m.LocationID.String(),
		"item_id":     m.ItemID.String(),
		"lot_id":      m.LotID.String(),
		"source":      m.Source,
		"status":      m.Status,
		"quantity":    numericExact(m.Quantity),
		"unit_cost":   numericExact(m.UnitCost),
		"ref_type":    textOrNil(m.RefType),
		"ref_id":      uuidOrNil(m.RefID),
		"reason":      textOrNil(m.Reason),
	}
}

// issuedPartJSON renders one allocation of a usage issue (spec §4.4).
func issuedPartJSON(p issuedPart, lot sqlcgen.InventoryLot) gin.H {
	return gin.H{
		"lot":       lotJSON(lot),
		"source":    p.Source,
		"quantity":  numericExact(p.Qty),
		"unit_cost": numericExact(p.UnitCost),
	}
}

// loadMerchantRoom validates that a location exists and belongs to the
// merchant; writes 404 and returns false otherwise.
func loadMerchantRoom(c *gin.Context, q *sqlcgen.Queries, locID, merchantID pgtype.UUID) (sqlcgen.CoreLocation, bool) {
	loc, err := q.GetLocationByID(c.Request.Context(), locID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && loc.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "location not found"})
		return sqlcgen.CoreLocation{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.CoreLocation{}, false
	}
	return loc, true
}

// §4.4 usage.

type stockUsageRequest struct {
	LocationID     string `json:"location_id" binding:"required"`
	ItemID         string `json:"item_id" binding:"required"`
	Quantity       string `json:"quantity" binding:"required"`
	Reason         string `json:"reason"`
	AdmissionID    string `json:"admission_id"`
	OverrideLotID  string `json:"override_lot_id"`
	OverrideReason string `json:"override_reason"`
	// Serial numbers (spec 17b §6.2 #2): required for track_serial items,
	// one per base unit.
	SerialIDs []string `json:"serial_ids"`
	// Cold chain additions (spec 17b §7.2): using from an opened container
	// decrements its remaining quantity; vaccine items require a VVM stage.
	OpenedContainerID *string `json:"opened_container_id"`
	VvmStage          *int    `json:"vvm_stage"`
}

// StockUsageHandler godoc
// @Summary Issue stock for usage (FEFO) or an admission
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body stockUsageRequest true "Usage"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/stock/usage [post]
func StockUsageHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req stockUsageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Cold chain gate (spec 17b §7.3): using an opened container may pass
	// with inventory.coldchain.log alone (vaccine staff without full stock
	// manage). userHasPermissionNoWrite never writes a response, so the
	// RequirePermissionForMerchant below stays the SINGLE permission call
	// allowed to write the 403 — never two in a row (auth.go writes the
	// response then returns false).
	hasCC, err := userHasPermissionNoWrite(c, q, merchantID, PermColdChainLog)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	gate := PermStockManage
	if req.OpenedContainerID != nil && *req.OpenedContainerID != "" && hasCC {
		gate = PermColdChainLog
	}
	if !RequirePermissionForMerchant(c, gate, merchantID) {
		return
	}
	locID, okL := parseUUID(req.LocationID)
	itemID, okI := parseUUID(req.ItemID)
	if !okL || !okI {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reference"})
		return
	}
	if _, ok := loadMerchantRoom(c, q, locID, merchantID); !ok {
		return
	}
	qty, err := parseNumeric(req.Quantity)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid quantity"})
		return
	}
	var overrideLot pgtype.UUID
	if req.OverrideLotID != "" {
		if overrideLot, ok = parseUUID(req.OverrideLotID); !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid override_lot_id"})
			return
		}
	}
	// ref_type is admission when an admission is given, else usage.
	ref := stockRef{RefType: "usage"}
	if req.AdmissionID != "" {
		admissionID, okA := parseUUID(req.AdmissionID)
		if !okA {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid admission_id"})
			return
		}
		ref = stockRef{RefType: "admission", RefID: admissionID}
	}
	// Serial enforcement (spec 17b §6.2 #2): track_serial items require
	// serial_ids; untracked items keep the legacy behavior.
	item, err := q.GetInventoryItemByID(c.Request.Context(), itemID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if item.TrackSerial && len(req.SerialIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "serial required"})
		return
	}
	// Opened container (spec 17b §7.2 #1): every guard runs BEFORE the first
	// write; the container's lot/item must match the line and the quantity
	// must fit in the remaining amount (the CHECK only rejects negatives).
	hasContainer := req.OpenedContainerID != nil && *req.OpenedContainerID != ""
	var container sqlcgen.InventoryOpenedContainer
	if hasContainer {
		containerID, okC := parseUUID(*req.OpenedContainerID)
		if !okC {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reference"})
			return
		}
		container, err = q.GetOpenedContainerByID(c.Request.Context(), containerID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && container.MerchantID != merchantID) {
			c.JSON(http.StatusNotFound, gin.H{"error": "container not found"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if container.Status != "open" {
			c.JSON(http.StatusConflict, gin.H{"error": "container not open"})
			return
		}
		txTime, errT := q.TransactionTime(c.Request.Context())
		if errT != nil {
			respondInternalError(c, errT)
			return
		}
		if container.BudAt.Valid && container.BudAt.Time.Before(txTime.Time) {
			c.JSON(http.StatusConflict, gin.H{"error": "beyond use date"})
			return
		}
		if container.ItemID != itemID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "container item mismatch"})
			return
		}
		if overrideLot.Valid && overrideLot != container.LotID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "container item mismatch"})
			return
		}
		qtyMilli, errQ := numericToMilli(qty)
		remMilli, errR := numericToMilli(container.RemainingBaseQty)
		if errQ != nil || errR != nil {
			respondInternalError(c, errors.New("container quantity outside numeric(14,3) scale"))
			return
		}
		if qtyMilli > remMilli {
			c.JSON(http.StatusBadRequest, gin.H{"error": "container qty exceeds remaining"})
			return
		}
		// VVM stage (spec 17b §7.2 #2): vaccine vials record the test result
		// on every use; stage >= 3 rejects the use AFTER the log is stored
		// (KeepTxOnError keeps the audit row).
		if item.ItemKind == "vaccine" {
			if req.VvmStage == nil || *req.VvmStage < 1 || *req.VvmStage > 4 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "vvm stage required"})
				return
			}
			if _, err := q.InsertVvmLog(c.Request.Context(), sqlcgen.InsertVvmLogParams{
				CompanyID: AuthCompanyID(c), MerchantID: merchantID,
				OpenedContainerID: container.ID, CheckedAt: txTime,
				Stage: int16(*req.VvmStage), CheckedBy: AuthUserID(c),
			}); err != nil {
				respondInternalError(c, err)
				return
			}
			if *req.VvmStage >= 3 {
				KeepTxOnError(c)
				c.JSON(http.StatusConflict, gin.H{"error": "vvm failed"})
				return
			}
		}
	}
	parts, err := issueStock(c.Request.Context(), q, merchantID, AuthCompanyID(c), AuthUserID(c),
		locID, itemID, qty, time.Now().UTC(), ref, overrideLot, req.OverrideReason)
	if err != nil {
		if !respondStockError(c, err) {
			respondInternalError(c, err)
		}
		return
	}
	if hasContainer {
		// The issued lots must come from the container's lot (guard after the
		// ledger refused to write anything on failure); then decrement the
		// container — zero remaining closes it as finished (spec §7.2 #1).
		for _, p := range parts {
			if p.LotID != container.LotID {
				c.JSON(http.StatusBadRequest, gin.H{"error": "container item mismatch"})
				return
			}
		}
		remaining, errD := q.DecrementOpenedContainer(c.Request.Context(), sqlcgen.DecrementOpenedContainerParams{
			ID: container.ID, Qty: qty, UpdatedBy: AuthUserID(c),
		})
		if errD != nil {
			respondInternalError(c, errD)
			return
		}
		if remMilli, errM := numericToMilli(remaining); errM != nil {
			respondInternalError(c, errM)
			return
		} else if remMilli == 0 {
			if _, err := q.SetOpenedContainerStatus(c.Request.Context(), sqlcgen.SetOpenedContainerStatusParams{
				ID: container.ID, Status: "finished", UpdatedBy: AuthUserID(c),
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
	}
	if item.TrackSerial {
		serials, okS := cleanSerialNos(c, req.SerialIDs)
		if !okS {
			return
		}
		if err := enforceSerialIssue(c.Request.Context(), q, merchantID, locID, itemID, serials, "issued", ref); err != nil {
			if !respondIdentityError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	data := make([]gin.H, 0, len(parts))
	for _, p := range parts {
		lot, err := q.GetLotByID(c.Request.Context(), p.LotID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data = append(data, issuedPartJSON(p, lot))
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"parts": data}, "meta": gin.H{}})
}

// §4.5 transfers.

type stockTransferLineRequest struct {
	ItemID   string `json:"item_id" binding:"required"`
	LotID    string `json:"lot_id" binding:"required"`
	Source   string `json:"source" binding:"required"`
	Quantity string `json:"quantity" binding:"required"`
	// Serial numbers (spec 17b §6.2 #2): required for track_serial items.
	SerialIDs []string `json:"serial_ids"`
}

type stockTransferRequest struct {
	FromLocationID string                     `json:"from_location_id" binding:"required"`
	ToLocationID   string                     `json:"to_location_id" binding:"required"`
	TransferDate   string                     `json:"transfer_date"`
	Lines          []stockTransferLineRequest `json:"lines" binding:"required,min=1,dive"`
	// Bukti serah terima (R-08, plan-02 Task 2): wajib divalidasi manual
	// setelah bind (bukan tag binding) agar error = kode kontrak.
	ReceiverName string          `json:"receiver_name"`
	Signature    json.RawMessage `json:"signature"`
}

// StockTransferHandler godoc
// @Summary Transfer stock between two locations of the merchant
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body stockTransferRequest true "Transfer lines"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/stock/transfers [post]
func StockTransferHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	var req stockTransferRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Bukti serah terima (R-08): nama + tanda tangan divalidasi SEBELUM
	// tulis apa pun — stok tidak berubah saat 400.
	if err := validateReceiverName(req.ReceiverName); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "receiver_name_required"})
		return
	}
	if _, errSig := parseHandoverSignature(req.Signature); errSig != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "signature_required"})
		return
	}
	fromID, okF := parseUUID(req.FromLocationID)
	toID, okT := parseUUID(req.ToLocationID)
	if !okF || !okT {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid location"})
		return
	}
	if fromID == toID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "locations must differ"})
		return
	}
	moveDate := time.Now().UTC()
	if req.TransferDate != "" {
		d, okD := parseDateStr(req.TransferDate)
		if !okD {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid transfer_date"})
			return
		}
		moveDate = d.Time
	}
	q := sqlcgen.New(TxFromContext(c))
	if _, ok := loadMerchantRoom(c, q, fromID, merchantID); !ok {
		return
	}
	if _, ok := loadMerchantRoom(c, q, toID, merchantID); !ok {
		return
	}
	// One shared ref_id for every move of this transfer (no document table
	// in #17a — moves are grouped by ref).
	refID, err := q.NewStockRefID(c.Request.Context())
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moves := make([]gin.H, 0, 2*len(req.Lines))
	for _, lr := range req.Lines {
		itemID, ok1 := parseUUID(lr.ItemID)
		lotID, ok2 := parseUUID(lr.LotID)
		if !ok1 || !ok2 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid line reference"})
			return
		}
		if !validReceiptSource(lr.Source) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source"})
			return
		}
		lot, err := q.GetLotByID(c.Request.Context(), lotID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && lot.ItemID != itemID) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "lot does not belong to item"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		qty, errN := parseNumeric(lr.Quantity)
		if errN != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid quantity"})
			return
		}
		avg, errC := q.GetItemAvgCost(c.Request.Context(), sqlcgen.GetItemAvgCostParams{
			MerchantID: merchantID, ItemID: itemID,
		})
		if errC != nil {
			respondInternalError(c, errC)
			return
		}
		// Consignment balances carry their supplier (amendment 2026-10-21):
		// both sides of the transfer key the source balance's supplier.
		var supplierID pgtype.UUID
		if lr.Source == "consignment" {
			sup, errS := balanceSupplierAtSlot(c.Request.Context(), TxFromContext(c),
				merchantID, fromID, lotID, lr.Source, "available")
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
		base := stockMoveInput{
			ItemID: itemID, UnitCost: avg, MoveType: "transfer_out",
			RefType: "transfer", RefID: refID, MoveDate: moveDate,
		}
		out := base
		out.Key = stockKey{LocationID: fromID, LotID: lotID, Source: lr.Source, Status: "available", SupplierID: supplierID}
		out.Qty = negateNumeric(qty)
		moveID, errM := applyStockMove(c.Request.Context(), q, merchantID, AuthCompanyID(c), AuthUserID(c), out)
		if errM != nil {
			if !respondStockError(c, errM) {
				respondInternalError(c, errM)
			}
			return
		}
		if m, err := q.GetStockMoveByID(c.Request.Context(), moveID); err == nil {
			moves = append(moves, stockMoveJSON(m))
		} else {
			respondInternalError(c, err)
			return
		}
		in := base
		in.Key = stockKey{LocationID: toID, LotID: lotID, Source: lr.Source, Status: "available", SupplierID: supplierID}
		in.Qty = qty
		in.MoveType = "transfer_in"
		moveID, errM = applyStockMove(c.Request.Context(), q, merchantID, AuthCompanyID(c), AuthUserID(c), in)
		if errM != nil {
			if !respondStockError(c, errM) {
				respondInternalError(c, errM)
			}
			return
		}
		if m, err := q.GetStockMoveByID(c.Request.Context(), moveID); err == nil {
			moves = append(moves, stockMoveJSON(m))
		} else {
			respondInternalError(c, err)
			return
		}
		// Serial transfer (spec 17b §6.2 #2): track_serial items move their
		// serials with the stock; the status stays in_stock.
		item, errI := q.GetInventoryItemByID(c.Request.Context(), itemID)
		if errI != nil {
			respondInternalError(c, errI)
			return
		}
		if item.TrackSerial {
			if len(lr.SerialIDs) == 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "serial required"})
				return
			}
			serials, okS := cleanSerialNos(c, lr.SerialIDs)
			if !okS {
				return
			}
			if err := moveSerialsForTransfer(c.Request.Context(), q, TxFromContext(c), merchantID, merchantID, toID, itemID, serials); err != nil {
				if !respondIdentityError(c, err) {
					respondInternalError(c, err)
				}
				return
			}
		}
	}
	// Nomor SBBK harian (R-08): lock harian per merchant lalu
	// SBBK-YYYYMMDD-0001 — hari dari txDayStart zona merchant (pola Task 1).
	docNo, _, errNo := nextProcurementNo(c.Request.Context(), q, merchantID, "SBBK-", "sbbk:",
		func(dayStart time.Time) (int64, error) {
			return q.CountHandoverProofsSince(c.Request.Context(), sqlcgen.CountHandoverProofsSinceParams{
				MerchantID: merchantID, CreatedAt: pgtype.Timestamptz{Time: dayStart, Valid: true},
			})
		})
	if errNo != nil {
		respondInternalError(c, errNo)
		return
	}
	// Bukti serah terima bertanda tangan dalam transaksi transfer yang sama,
	// SETELAH kedua move (pasangan transfer_out/transfer_in ber-refID) (R-08).
	proof, errP := q.InsertHandoverProof(c.Request.Context(), sqlcgen.InsertHandoverProofParams{
		CompanyID:      AuthCompanyID(c),
		MerchantID:     merchantID,
		OwnerType:      "stock_transfer",
		OwnerID:        refID,
		DocNo:          docNo,
		ReceiverName:   strings.TrimSpace(req.ReceiverName),
		ReceiverUserID: pgtype.UUID{},
		Signature:      req.Signature,
		CreatedBy:      AuthUserID(c),
	})
	if errP != nil {
		respondInternalError(c, errP)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"transfer_id": refID.String(), "moves": moves,
		"handover": gin.H{
			"doc_no":        proof.DocNo,
			"receiver_name": proof.ReceiverName,
			"signed_at":     tsOrNil(proof.SignedAt),
		},
	}, "meta": gin.H{}})
}

// §4.5 adjustments.

type stockAdjustmentRequest struct {
	LocationID string `json:"location_id"`
	ItemID     string `json:"item_id" binding:"required"`
	LotID      string `json:"lot_id" binding:"required"`
	Source     string `json:"source" binding:"required"`
	Status     string `json:"status" binding:"required"`
	Quantity   string `json:"quantity" binding:"required"`
	Reason     string `json:"reason"`
}

// StockAdjustmentHandler godoc
// @Summary Signed stock adjustment per lot/source/status (reason required)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body stockAdjustmentRequest true "Adjustment"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/stock/adjustments [post]
func StockAdjustmentHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	var req stockAdjustmentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason is required"})
		return
	}
	if !validReceiptSource(req.Source) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source"})
		return
	}
	if !validStockStatus(req.Status) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
		return
	}
	qty, err := parseNumeric(req.Quantity)
	if err != nil || !qty.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid quantity"})
		return
	}
	if m, errM := numericToMilli(qty); errM != nil || m == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "quantity must not be zero"})
		return
	}
	locID, okL := pgtype.UUID{}, true
	if req.LocationID != "" {
		locID, okL = parseUUID(req.LocationID)
	}
	itemID, okI := parseUUID(req.ItemID)
	lotID, okR := parseUUID(req.LotID)
	if !okL || !okI || !okR {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reference"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Inline panel default (plan 2026-12-07-gudang-p2b-api-mockup-align):
	// location_id hilang → lokasi lot pada inventory.stock_balance.
	if req.LocationID == "" {
		slot, okS := narrowOpsSlot(c, q, merchantID, lotID, "", pgtype.UUID{}, req.Source, req.Status)
		if !okS {
			return
		}
		locID = slot.LocationID
	}
	if _, ok := loadMerchantRoom(c, q, locID, merchantID); !ok {
		return
	}
	lot, errL := q.GetLotByID(c.Request.Context(), lotID)
	if errors.Is(errL, pgx.ErrNoRows) || (errL == nil && lot.ItemID != itemID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "lot does not belong to item"})
		return
	}
	if errL != nil {
		respondInternalError(c, errL)
		return
	}
	// Valuation = current average cost; a positive purchase adjustment does
	// not touch the HPP (spec §4.5).
	avg, errC := q.GetItemAvgCost(c.Request.Context(), sqlcgen.GetItemAvgCostParams{
		MerchantID: merchantID, ItemID: itemID,
	})
	if errC != nil {
		respondInternalError(c, errC)
		return
	}
	// A consignment adjustment joins the existing balance's supplier
	// dimension (amendment 2026-10-21); no balance yet reads as NULL.
	var supplierID pgtype.UUID
	if req.Source == "consignment" {
		sup, errS := balanceSupplierAtSlot(c.Request.Context(), TxFromContext(c),
			merchantID, locID, lotID, req.Source, req.Status)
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
	moveID, errM := applyStockMove(c.Request.Context(), q, merchantID, AuthCompanyID(c), AuthUserID(c), stockMoveInput{
		Key:      stockKey{LocationID: locID, LotID: lotID, Source: req.Source, Status: req.Status, SupplierID: supplierID},
		ItemID:   itemID,
		Qty:      qty,
		UnitCost: avg,
		MoveType: "adjustment",
		RefType:  "adjustment",
		Reason:   req.Reason,
		MoveDate: time.Now().UTC(),
	})
	if errM != nil {
		if !respondStockError(c, errM) {
			respondInternalError(c, errM)
		}
		return
	}
	move, err := q.GetStockMoveByID(c.Request.Context(), moveID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": stockMoveJSON(move), "meta": gin.H{}})
}

// §4.3 status change.

// narrowOpsSlot lists the lot's active (quantity > 0) stock_balance slots and
// narrows them with the optional inline-panel inputs (plan 2026-12-07-gudang-
// p2b-api-mockup-align). ok=false with the 400 response already written when
// no slot matches or the slot stays ambiguous.
func narrowOpsSlot(c *gin.Context, q *sqlcgen.Queries, merchantID, lotID pgtype.UUID, locationID string, locFilter pgtype.UUID, source, status string) (sqlcgen.ListLotActiveBalancesRow, bool) {
	slots, err := q.ListLotActiveBalances(c.Request.Context(), sqlcgen.ListLotActiveBalancesParams{
		MerchantID: merchantID, LotID: lotID,
	})
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.ListLotActiveBalancesRow{}, false
	}
	if locationID != "" {
		if parsed, ok := parseUUID(locationID); ok {
			locFilter = parsed
		}
	}
	var out []sqlcgen.ListLotActiveBalancesRow
	for _, s := range slots {
		if locFilter.Valid && s.LocationID != locFilter {
			continue
		}
		if source != "" && s.Source != source {
			continue
		}
		if status != "" && s.Status != status {
			continue
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "lot has no matching stock balance"})
		return sqlcgen.ListLotActiveBalancesRow{}, false
	}
	if len(out) > 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "lot balance is ambiguous; specify location, source and status"})
		return sqlcgen.ListLotActiveBalancesRow{}, false
	}
	return out[0], true
}

type stockStatusChangeRequest struct {
	LocationID    string `json:"location_id"`
	LotID         string `json:"lot_id" binding:"required"`
	Source        string `json:"source"`
	FromStatus    string `json:"from_status"`
	ToStatus      string `json:"to_status" binding:"required"`
	Quantity      string `json:"quantity"`
	Reason        string `json:"reason"`
	EffectiveDate string `json:"effective_date"`
}

// StockStatusChangeHandler godoc
// @Summary Move quantity from one balance status to another (two moves)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body stockStatusChangeRequest true "Status change"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/stock/status-change [post]
func StockStatusChangeHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	var req stockStatusChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	lotID, okR := parseUUID(req.LotID)
	if !okR {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reference"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// The item id comes from the lot (the request carries only the lot).
	lot, errL := q.GetLotByID(c.Request.Context(), lotID)
	if errors.Is(errL, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "lot not found"})
		return
	}
	if errL != nil {
		respondInternalError(c, errL)
		return
	}
	// Inline panel defaults (plan 2026-12-07-gudang-p2b-api-mockup-align):
	// location_id/source/from_status/quantity yang hilang diambil dari slot
	// saldo aktif lot pada inventory.stock_balance (quantity = sisa saldo
	// status kini). Source mengikuti enum saldo existing — CHECK
	// stock_balance_source membatasi purchase|program|grant|consignment.
	locID := pgtype.UUID{}
	var source, fromStatus, quantity string
	if req.LocationID != "" {
		parsed, okL := parseUUID(req.LocationID)
		if !okL {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reference"})
			return
		}
		locID = parsed
	}
	source, fromStatus, quantity = req.Source, req.FromStatus, req.Quantity
	if req.LocationID == "" || req.Source == "" || req.FromStatus == "" || req.Quantity == "" {
		slot, okS := narrowOpsSlot(c, q, merchantID, lotID, req.LocationID, locID, req.Source, req.FromStatus)
		if !okS {
			return
		}
		if !locID.Valid {
			locID = slot.LocationID
		}
		if source == "" {
			source = slot.Source
		}
		if fromStatus == "" {
			fromStatus = slot.Status
		}
		if quantity == "" {
			quantity = numericExact(slot.Quantity)
		}
	}
	if !validStockStatus(fromStatus) || !validStockStatus(req.ToStatus) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
		return
	}
	if fromStatus == req.ToStatus {
		c.JSON(http.StatusBadRequest, gin.H{"error": "statuses must differ"})
		return
	}
	if !validReceiptSource(source) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source"})
		return
	}
	qty, err := parseNumeric(quantity)
	if err != nil || !qty.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid quantity"})
		return
	}
	if m, errM := numericToMilli(qty); errM != nil || m <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "quantity must be positive"})
		return
	}
	// Tanggal efektif opsional; hilang → catatan memakai waktu transaksi
	// (kolom effective_date NULL, riwayat menampilkan COALESCE ke created_at).
	var effectiveDate pgtype.Date
	if req.EffectiveDate != "" {
		d, okD := parseDateStr(req.EffectiveDate)
		if !okD || !d.Valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid effective_date"})
			return
		}
		effectiveDate = d
	}
	if _, ok := loadMerchantRoom(c, q, locID, merchantID); !ok {
		return
	}
	avg, errC := q.GetItemAvgCost(c.Request.Context(), sqlcgen.GetItemAvgCostParams{
		MerchantID: merchantID, ItemID: lot.ItemID,
	})
	if errC != nil {
		respondInternalError(c, errC)
		return
	}
	// A consignment status change keys both moves with the source balance's
	// supplier (amendment 2026-10-21).
	var supplierID pgtype.UUID
	if source == "consignment" {
		sup, errS := balanceSupplierAtSlot(c.Request.Context(), TxFromContext(c),
			merchantID, locID, lotID, source, fromStatus)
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
	base := stockMoveInput{
		ItemID: lot.ItemID, Qty: qty, UnitCost: avg, MoveType: "status_change",
		RefType: "status_change", Reason: req.Reason, MoveDate: time.Now().UTC(),
		EffectiveDate: effectiveDate,
	}
	moves := make([]gin.H, 0, 2)
	out := base
	out.Key = stockKey{LocationID: locID, LotID: lotID, Source: source, Status: fromStatus, SupplierID: supplierID}
	out.Qty = negateNumeric(qty)
	for _, in := range []stockMoveInput{out, func() stockMoveInput {
		v := base
		v.Key = stockKey{LocationID: locID, LotID: lotID, Source: source, Status: req.ToStatus, SupplierID: supplierID}
		return v
	}()} {
		moveID, errM := applyStockMove(c.Request.Context(), q, merchantID, AuthCompanyID(c), AuthUserID(c), in)
		if errM != nil {
			if !respondStockError(c, errM) {
				respondInternalError(c, errM)
			}
			return
		}
		move, err := q.GetStockMoveByID(c.Request.Context(), moveID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		moves = append(moves, stockMoveJSON(move))
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"moves": moves}, "meta": gin.H{}})
}

// §4.3 lot recall (company level).

type recallLotRequest struct {
	IsRecalled *bool  `json:"is_recalled" binding:"required"`
	RecallNote string `json:"recall_note"`
}

// RecallLotHandler godoc
// @Summary Recall (or release) a lot company-wide
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Lot UUID"
// @Param request body recallLotRequest true "Recall flag and note"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /lots/{id}/recall [patch]
func RecallLotHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermStockManage) {
		return
	}
	lotID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req recallLotRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if *req.IsRecalled && strings.TrimSpace(req.RecallNote) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "recall note is required"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	lot, err := q.UpdateLotRecall(c.Request.Context(), sqlcgen.UpdateLotRecallParams{
		ID: lotID, IsRecalled: *req.IsRecalled, RecallNote: pgText(req.RecallNote),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "lot not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": lotJSON(lot), "meta": gin.H{}})
}

// §4.5 opname (stock counts).

func stockCountJSON(r sqlcgen.InventoryStockCount, lines []sqlcgen.ListStockCountLinesRow) gin.H {
	out := gin.H{
		"id":          r.ID.String(),
		"merchant_id": r.MerchantID.String(),
		"location_id": r.LocationID.String(),
		"count_date":  dateText(r.CountDate),
		"status":      r.Status,
		"note":        textOrNil(r.Note),
		"posted_at":   tsOrNil(r.PostedAt),
		"created_at":  tsOrNil(r.CreatedAt),
	}
	if lines != nil {
		rendered := make([]gin.H, 0, len(lines))
		for _, l := range lines {
			rendered = append(rendered, stockCountLineJSON(l))
		}
		out["lines"] = rendered
	}
	return out
}

func stockCountLineJSON(l sqlcgen.ListStockCountLinesRow) gin.H {
	return gin.H{
		"id":          l.ID.String(),
		"balance_id":  l.BalanceID.String(),
		"item_code":   l.ItemCode,
		"item_name":   l.ItemName,
		"batch_no":    l.BatchNo,
		"expiry_date": dateOrNil(l.ExpiryDate),
		"source":      l.Source,
		"status":      l.Status,
		"system_qty":  numericExact(l.SystemQty),
		"counted_qty": numericExactOrNil(l.CountedQty),
		"reason":      textOrNil(l.Reason),
	}
}

type createStockCountRequest struct {
	LocationID string `json:"location_id" binding:"required"`
	CountDate  string `json:"count_date"`
}

// CreateStockCountHandler godoc
// @Summary Start a stock count: snapshot every balance with qty > 0
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body createStockCountRequest true "Count"
// @Success 201 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/stock-counts [post]
func CreateStockCountHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	var req createStockCountRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	locID, okL := parseUUID(req.LocationID)
	if !okL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid location_id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if _, ok := loadMerchantRoom(c, q, locID, merchantID); !ok {
		return
	}
	countDate := time.Now().UTC()
	if req.CountDate != "" {
		d, okD := parseDateStr(req.CountDate)
		if !okD {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid count_date"})
			return
		}
		countDate = d.Time
	}
	count, err := q.InsertStockCount(c.Request.Context(), sqlcgen.InsertStockCountParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		LocationID: locID, CountDate: pgDate(countDate), CreatedBy: AuthUserID(c),
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			c.JSON(http.StatusConflict, gin.H{"error": "a draft count already exists for this location"})
			return
		}
		respondInternalError(c, err)
		return
	}
	if _, err := q.SnapshotStockCountLines(c.Request.Context(), sqlcgen.SnapshotStockCountLinesParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, CountID: count.ID, LocationID: locID,
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	lines, err := q.ListStockCountLines(c.Request.Context(), count.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": stockCountJSON(count, lines), "meta": gin.H{}})
}

// loadStockCount fetches a count and checks PermStockManage at its merchant.
func loadStockCount(c *gin.Context, q *sqlcgen.Queries, rawID string) (sqlcgen.InventoryStockCount, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.InventoryStockCount{}, false
	}
	r, err := q.GetStockCountByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "stock count not found"})
		return sqlcgen.InventoryStockCount{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryStockCount{}, false
	}
	if !RequirePermissionForMerchant(c, PermStockManage, r.MerchantID) {
		return sqlcgen.InventoryStockCount{}, false
	}
	return r, true
}

type stockCountLineInput struct {
	BalanceID  string `json:"balance_id" binding:"required"`
	CountedQty string `json:"counted_qty" binding:"required"`
	Reason     string `json:"reason"`
}

type stockCountLinesRequest struct {
	Lines []stockCountLineInput `json:"lines" binding:"required,min=1,dive"`
}

// UpdateStockCountLinesHandler godoc
// @Summary Replace counted quantities on draft count lines
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Stock count UUID"
// @Param request body stockCountLinesRequest true "Counted lines"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /stock-counts/{id}/lines [put]
func UpdateStockCountLinesHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	count, ok := loadStockCount(c, q, c.Param("id"))
	if !ok {
		return
	}
	if count.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "stock count is not draft"})
		return
	}
	var req stockCountLinesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	for _, lr := range req.Lines {
		balanceID, okB := parseUUID(lr.BalanceID)
		if !okB {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid balance_id"})
			return
		}
		counted, err := parseNumeric(lr.CountedQty)
		if err != nil || !counted.Valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid counted_qty"})
			return
		}
		if m, errM := numericToMilli(counted); errM != nil || m < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid counted_qty"})
			return
		}
		rows, err := q.SetStockCountLine(c.Request.Context(), sqlcgen.SetStockCountLineParams{
			CountID: count.ID, BalanceID: balanceID,
			CountedQty: counted, Reason: nargText(&lr.Reason),
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if rows == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unknown balance in this count"})
			return
		}
	}
	lines, err := q.ListStockCountLines(c.Request.Context(), count.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": stockCountJSON(count, lines), "meta": gin.H{}})
}

// strPtr returns a pointer to s (empty string keeps nargText NULL).
func strPtr(s string) *string { return &s }

// PostStockCountHandler godoc
// @Summary Post a draft stock count: one count move per differing line
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Stock count UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /stock-counts/{id}/post [post]
func PostStockCountHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	count, ok := loadStockCount(c, q, c.Param("id"))
	if !ok {
		return
	}
	if count.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "stock count is not draft"})
		return
	}
	lines, err := q.ListStockCountLines(c.Request.Context(), count.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Lines are ordered by their snapshot (balance id) order, so the FOR
	// UPDATE locks follow a stable order.
	for _, l := range lines {
		bal, err := q.LockStockCountBalance(c.Request.Context(), l.BalanceID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		sysMilli, errS := numericToMilli(l.SystemQty)
		curMilli, errC := numericToMilli(bal.Quantity)
		if errS != nil || errC != nil {
			respondInternalError(c, errS)
			return
		}
		if curMilli != sysMilli {
			c.JSON(http.StatusConflict, gin.H{"error": "stock changed since the count started"})
			return
		}
		if !l.CountedQty.Valid {
			continue
		}
		diff := mustNumericScaled(l.CountedQty, 3) - sysMilli
		if diff == 0 {
			continue
		}
		// A difference needs a reason (spec §4.5).
		if !l.Reason.Valid || strings.TrimSpace(l.Reason.String) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "count difference needs a reason"})
			return
		}
		// A consignment count adjustment keys the snapshotted balance's
		// supplier (amendment 2026-10-21).
		var supplierID pgtype.UUID
		if bal.Source == "consignment" {
			sup, errS := balanceSupplierByID(c.Request.Context(), TxFromContext(c), count.MerchantID, bal.ID)
			if errS != nil {
				respondInternalError(c, errS)
				return
			}
			supplierID = sup
		}
		if _, err := applyStockMove(c.Request.Context(), q, count.MerchantID, count.CompanyID, AuthUserID(c), stockMoveInput{
			Key:      stockKey{LocationID: count.LocationID, LotID: bal.LotID, Source: bal.Source, Status: bal.Status, SupplierID: supplierID},
			ItemID:   bal.ItemID,
			Qty:      numericFromMilli(diff),
			UnitCost: pgtype.Numeric{Valid: true},
			MoveType: "count",
			RefType:  "stock_count",
			RefID:    count.ID,
			Reason:   l.Reason.String,
			MoveDate: count.CountDate.Time,
		}); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return
		}
	}
	posted, err := q.MarkStockCountPosted(c.Request.Context(), sqlcgen.MarkStockCountPostedParams{
		CountID: count.ID, PostedBy: AuthUserID(c),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "stock count is not draft"})
			return
		}
		respondInternalError(c, err)
		return
	}
	saved, err := q.ListStockCountLines(c.Request.Context(), count.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": stockCountJSON(posted, saved), "meta": gin.H{}})
}

// DeleteStockCountHandler godoc
// @Summary Delete a draft stock count
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Stock count UUID"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /stock-counts/{id} [delete]
func DeleteStockCountHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	count, ok := loadStockCount(c, q, c.Param("id"))
	if !ok {
		return
	}
	rows, err := q.DeleteStockCount(c.Request.Context(), count.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if rows == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "stock count is not draft"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": count.ID.String()}, "meta": gin.H{}})
}

// §4.5 min/max stock levels.

type stockLevelInput struct {
	LocationID string `json:"location_id" binding:"required"`
	ItemID     string `json:"item_id" binding:"required"`
	MinQty     string `json:"min_qty" binding:"required"`
	MaxQty     string `json:"max_qty" binding:"required"`
}

type stockLevelsRequest struct {
	Levels []stockLevelInput `json:"levels" binding:"required,min=1,dive"`
}

func stockLevelJSON(l sqlcgen.InventoryStockLevel) gin.H {
	return gin.H{
		"id":          l.ID.String(),
		"location_id": l.LocationID.String(),
		"item_id":     l.ItemID.String(),
		"min_qty":     numericExact(l.MinQty),
		"max_qty":     numericExact(l.MaxQty),
	}
}

// PutStockLevelsHandler godoc
// @Summary Upsert min/max rows sent (per item×location); other rows untouched
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body stockLevelsRequest true "Levels"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /merchants/{id}/stock-levels [put]
func PutStockLevelsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	var req stockLevelsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Bug 2026-12-08 (laporan user): semula tiap lokasi yang dikirim di-DELETE
	// seluruh set-nya → menyimpan SATU baris dari halaman minmax menghapus
	// min/max barang lain di lokasi yang sama. Sekarang upsert per baris;
	// baris yang tidak dikirim tidak disentuh. (Impor CSV tetap replace penuh
	// per lokasi — jalurnya delete+insert sendiri di inventory_import_2.go.)
	saved := make([]gin.H, 0, len(req.Levels))
	seen := map[string]bool{}
	for _, lr := range req.Levels {
		locID, okL := parseUUID(lr.LocationID)
		itemID, okI := parseUUID(lr.ItemID)
		if !okL || !okI {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid level reference"})
			return
		}
		minQty, errMin := parseNumeric(lr.MinQty)
		maxQty, errMax := parseNumeric(lr.MaxQty)
		if errMin != nil || errMax != nil || !minQty.Valid || !maxQty.Valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid min_qty/max_qty"})
			return
		}
		minMilli, err1 := numericToMilli(minQty)
		maxMilli, err2 := numericToMilli(maxQty)
		if err1 != nil || err2 != nil || minMilli < 0 || maxMilli < minMilli {
			c.JSON(http.StatusBadRequest, gin.H{"error": "max_qty must be >= min_qty"})
			return
		}
		dup := locID.String() + "/" + itemID.String()
		if seen[dup] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "duplicate item for location"})
			return
		}
		seen[dup] = true
		if _, ok := loadMerchantRoom(c, q, locID, merchantID); !ok {
			return
		}
		if _, err := q.GetInventoryItemByID(c.Request.Context(), itemID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "unknown item"})
				return
			}
			respondInternalError(c, err)
			return
		}
		level, err := q.UpsertStockLevel(c.Request.Context(), sqlcgen.UpsertStockLevelParams{
			CompanyID: AuthCompanyID(c), MerchantID: merchantID,
			LocationID: locID, ItemID: itemID, MinQty: minQty, MaxQty: maxQty,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		saved = append(saved, stockLevelJSON(level))
	}
	c.JSON(http.StatusOK, gin.H{"data": saved, "meta": gin.H{}})
}

// §4.2/§4.5 merchant inventory settings.

func inventorySettingJSON(s sqlcgen.InventoryMerchantSetting) gin.H {
	return gin.H{
		"merchant_id":                   s.MerchantID.String(),
		"near_expiry_months_1":          s.NearExpiryMonths1,
		"near_expiry_months_2":          s.NearExpiryMonths2,
		"min_shelf_life_months":         s.MinShelfLifeMonths,
		"min_shelf_life_vaccine_months": s.MinShelfLifeVaccineMonths,
		"input_vat_creditable":          s.InputVatCreditable,
		"default_vat_percent":           numericJSON(s.DefaultVatPercent),
		"stock_locked_until":            dateOrNil(s.StockLockedUntil),
		"idle_days":                     s.IdleDays,
		"fridge_validation_months":      s.FridgeValidationMonths,
		"opname_interval_days":          s.OpnameIntervalDays,
		"updated_at":                    tsOrNil(s.UpdatedAt),
	}
}

// GetInventorySettingsHandler godoc
// @Summary Read the merchant's inventory settings (defaults created on demand)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/inventory-settings [get]
func GetInventorySettingsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	s, err := q.GetOrCreateMerchantSettingFull(c.Request.Context(), sqlcgen.GetOrCreateMerchantSettingFullParams{
		MerchantID: merchantID, CompanyID: AuthCompanyID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": inventorySettingJSON(s), "meta": gin.H{}})
}

type patchInventorySettingsRequest struct {
	NearExpiryMonths1         *int16  `json:"near_expiry_months_1"`
	NearExpiryMonths2         *int16  `json:"near_expiry_months_2"`
	MinShelfLifeMonths        *int16  `json:"min_shelf_life_months"`
	MinShelfLifeVaccineMonths *int16  `json:"min_shelf_life_vaccine_months"`
	InputVatCreditable        *bool   `json:"input_vat_creditable"`
	DefaultVatPercent         *string `json:"default_vat_percent"`
	StockLockedUntil          *string `json:"stock_locked_until"`
	IdleDays                  *int32  `json:"idle_days"`
	FridgeValidationMonths    *int32  `json:"fridge_validation_months"`
	OpnameIntervalDays        *int32  `json:"opname_interval_days"`
}

// PatchInventorySettingsHandler godoc
// @Summary Update the merchant's inventory settings (lock date may not move backwards)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body patchInventorySettingsRequest true "Settings"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /merchants/{id}/inventory-settings [patch]
func PatchInventorySettingsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	var req patchInventorySettingsRequest
	raw, errR := c.GetRawData()
	if errR != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errR.Error()})
		return
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Merge Patch (D15, P3b Task 6 a): stock_locked_until is the only
	// clearable field — sending null opens the lock; any other field sent
	// as null is rejected; an omitted field keeps its stored value.
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawFields); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	clearable := map[string]bool{"stock_locked_until": true}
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
	// Threshold fields must be strictly positive (kontrak (a)).
	positive := map[string]*int32{
		"idle_days":                req.IdleDays,
		"fridge_validation_months": req.FridgeValidationMonths,
		"opname_interval_days":     req.OpnameIntervalDays,
	}
	badPositive := map[string]string{}
	for name, p := range positive {
		if p != nil && *p <= 0 {
			badPositive[name] = "Harus lebih dari 0"
		}
	}
	if len(badPositive) > 0 {
		respondFieldErrors(c, "validation_failed", badPositive)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	existing, err := q.GetOrCreateMerchantSettingFull(c.Request.Context(), sqlcgen.GetOrCreateMerchantSettingFullParams{
		MerchantID: merchantID, CompanyID: AuthCompanyID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var lockedUntil pgtype.Date
	lockedSet := false
	if rawLocked, okL := rawFields["stock_locked_until"]; okL {
		lockedSet = true
		if string(rawLocked) != "null" {
			if req.StockLockedUntil == nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid stock_locked_until"})
				return
			}
			d, okD := parseDateStr(*req.StockLockedUntil)
			if !okD {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid stock_locked_until"})
				return
			}
			if existing.StockLockedUntil.Valid && d.Valid && d.Time.Before(existing.StockLockedUntil.Time) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "lock date cannot move backwards"})
				return
			}
			lockedUntil = d
		}
	}
	var vatPercent pgtype.Numeric
	if req.DefaultVatPercent != nil {
		if vatPercent, err = parseNumeric(*req.DefaultVatPercent); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid default_vat_percent"})
			return
		}
	}
	updated, err := q.UpdateMerchantSetting(c.Request.Context(), sqlcgen.UpdateMerchantSettingParams{
		NearExpiryMonths1:         nargInt2(req.NearExpiryMonths1),
		NearExpiryMonths2:         nargInt2(req.NearExpiryMonths2),
		MinShelfLifeMonths:        nargInt2(req.MinShelfLifeMonths),
		MinShelfLifeVaccineMonths: nargInt2(req.MinShelfLifeVaccineMonths),
		InputVatCreditable:        nargBool(req.InputVatCreditable),
		DefaultVatPercent:         vatPercent,
		StockLockedUntil:          lockedUntil,
		StockLockedUntilSet:       lockedSet,
		IdleDays:                  nargInt4(req.IdleDays),
		FridgeValidationMonths:    nargInt4(req.FridgeValidationMonths),
		OpnameIntervalDays:        nargInt4(req.OpnameIntervalDays),
		UpdatedBy:                 AuthUserID(c),
		MerchantID:                merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": inventorySettingJSON(updated), "meta": gin.H{}})
}

// nargInt2 maps an optional JSON integer to a nullable smallint.
func nargInt2(p *int16) pgtype.Int2 {
	if p == nil {
		return pgtype.Int2{}
	}
	return pgtype.Int2{Int16: *p, Valid: true}
}

// §r4.2 min/max stock levels list (plan 2026-12-05-gudang-p1a-api-list-stok
// Task 2 (b), spec gudang-menu-review r4).

// stockLevelStatus computes the row status: below_min bila min_qty > 0 dan
// saldo available < min, selain itu ok (kontrak Task 2 (b)).
func stockLevelStatus(minQty pgtype.Numeric, qtyOnHand pgtype.Numeric) string {
	minMilli, errMin := numericToMilli(minQty)
	if errMin != nil {
		return "ok"
	}
	qtyMilli, errQty := numericToMilli(qtyOnHand)
	if errQty != nil {
		return "ok"
	}
	if minQty.Valid && minMilli > 0 && qtyMilli < minMilli {
		return "below_min"
	}
	return "ok"
}

// GetStockLevelsHandler godoc
// @Summary Paged min/max stock levels with available saldo per slot
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param q query string false "Search item name"
// @Param location_id query string false "Filter by location UUID"
// @Param below_min query bool false "Only below-min slots"
// @Param chip query string false "below_min|out"
// @Param limit query int false "Page size (fallback default 20)"
// @Param offset query int false "Page offset"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /merchants/{id}/stock-levels [get]
func GetStockLevelsHandler(c *gin.Context) {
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
	limit, offset := paginationParamsDefault(c, 20)
	q := sqlcgen.New(TxFromContext(c))
	filters := sqlcgen.CountStockLevelsParams{
		MerchantID: merchantID,
		Q:          nargQueryText(c, "q"),
		LocationID: locationID,
		BelowMin:   belowMin,
		Chip:       chip,
	}
	rows, err := q.ListStockLevelsPaged(c.Request.Context(), sqlcgen.ListStockLevelsPagedParams{
		MerchantID: filters.MerchantID,
		Q:          filters.Q,
		LocationID: filters.LocationID,
		BelowMin:   filters.BelowMin,
		Chip:       filters.Chip,
		Limit:      pgtype.Int4{Int32: limit, Valid: true},
		Offset:     pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountStockLevels(c.Request.Context(), filters)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	buckets, err := q.CountStockLevelBuckets(c.Request.Context(), sqlcgen.CountStockLevelBucketsParams{
		MerchantID: filters.MerchantID,
		Q:          filters.Q,
		LocationID: filters.LocationID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, gin.H{
			"item_id":       r.ItemID.String(),
			"item_code":     r.ItemCode,
			"item_name":     r.ItemName,
			"location_id":   r.LocationID.String(),
			"location_name": r.LocationName,
			"min_qty":       numericExactOrNil(r.MinQty),
			"max_qty":       numericExactOrNil(r.MaxQty),
			"qty_on_hand":   numericExact(r.QtyOnHand),
			"unit_code":     textOrNil(r.UnitCode),
			"status":        stockLevelStatus(r.MinQty, r.QtyOnHand),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
		"counts": gin.H{"below_min": buckets.BelowMin, "out": buckets.OutCount},
	}})
}

// §r4.3 operations history (plan 2026-12-05-gudang-p1a-api-list-stok
// Task 2 (c), spec gudang-menu-review r4).

// validOpsHistoryKind reports whether k is an operational move_type of
// migration 000082 accepted by the ops-history kind filter.
func validOpsHistoryKind(k string) bool {
	switch k {
	case "adjustment", "status_change", "repack_out", "repack_in",
		"issue", "transfer_out", "transfer_in":
		return true
	}
	return false
}

// StockOpsHistoryHandler godoc
// @Summary Paged operational move history (kind single value or comma list)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param kind query string false "adjustment|status_change|repack_out|repack_in|issue|transfer_out|transfer_in (comma list allowed)"
// @Param item_id query string false "Filter by item UUID"
// @Param location_id query string false "Filter by location UUID"
// @Param source query string false "Balance source filter"
// @Param date_from query string false "YYYY-MM-DD inclusive"
// @Param date_to query string false "YYYY-MM-DD inclusive"
// @Param q query string false "Search item name, lot batch no, or reason (ILIKE)"
// @Param ref_id query string false "Filter by ref UUID (e.g. transfer_id)"
// @Param limit query int false "Page size (fallback default 20)"
// @Param offset query int false "Page offset"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /merchants/{id}/stock/ops-history [get]
func StockOpsHistoryHandler(c *gin.Context) {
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
		for _, k := range strings.Split(raw, ",") {
			k = strings.TrimSpace(k)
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
	// E11 (plan 2026-12-10-inventory-dokumen-bukti plan-02 Task 4): filter
	// opsional ref_id — bukan uuid → 400 INVALID_PARAM (kontrak literal);
	// kosong = filter mati = perilaku lama.
	var refID pgtype.UUID
	if raw := c.Query("ref_id"); raw != "" {
		id, okR := parseUUID(raw)
		if !okR {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return
		}
		refID = id
	}
	limit, offset := paginationParamsDefault(c, 20)
	q := sqlcgen.New(TxFromContext(c))
	filters := sqlcgen.CountStockOpsHistoryParams{
		MerchantID: merchantID,
		Kinds:      kinds,
		ItemID:     itemID,
		LocationID: locationID,
		Source:     nargQueryText(c, "source"),
		FromDate:   fromDate,
		ToDate:     toDate,
		RefID:      refID,
		Q:          nargQueryText(c, "q"),
	}
	rows, err := q.ListStockOpsHistoryPaged(c.Request.Context(), sqlcgen.ListStockOpsHistoryPagedParams{
		MerchantID: filters.MerchantID,
		Kinds:      filters.Kinds,
		ItemID:     filters.ItemID,
		LocationID: filters.LocationID,
		Source:     filters.Source,
		FromDate:   filters.FromDate,
		ToDate:     filters.ToDate,
		RefID:      filters.RefID,
		Q:          filters.Q,
		Limit:      pgtype.Int4{Int32: limit, Valid: true},
		Offset:     pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountStockOpsHistory(c.Request.Context(), filters)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		var createdByName any
		if r.CreatedByName != "" {
			createdByName = r.CreatedByName
		}
		out = append(out, gin.H{
			"id":              r.ID.String(),
			"kind":            r.Kind,
			"item_id":         r.ItemID.String(),
			"item_code":       r.ItemCode,
			"item_name":       r.ItemName,
			"location_id":     r.LocationID.String(),
			"location_name":   r.LocationName,
			"lot_id":          r.LotID.String(),
			"batch_no":        r.BatchNo,
			"qty_delta":       numericExact(r.QtyDelta),
			"source":          r.Source,
			"reason":          textOrNil(r.Reason),
			"expiry_date":     dateOrNil(r.ExpiryDate),
			"unit_name":       textOrNil(r.UnitName),
			"ref_id":          uuidOrNil(r.RefID),
			"effective_date":  tsOrNil(r.EffectiveAt),
			"created_at":      tsOrNil(r.CreatedAt),
			"created_by_name": createdByName,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
	// The AccessLog middleware is registered at route level in Task 6; until
	// then the handler invokes it inline after the response is written so the
	// audit row still lands (contract Task 2 (c)).
	AccessLog("inventory_ops_history", "view", "")(c)
}

// §gudang opname list / detail / last (plan 2026-12-05-gudang-p1a-api-list-stok
// Task 3 (b)–(d), spec gudang-menu-review r4 §5.5): read-only, PermStockView.
// Registrasi route dilakukan di Task 6 — handler belum terdaftar.

// stockCountListRowJSON renders one list row — kontrak (b): no `number`
// column (skema 000071:182-198).
func stockCountListRowJSON(r sqlcgen.ListStockCountsPagedRow) gin.H {
	var postedByName any
	if r.PostedByName != "" {
		postedByName = r.PostedByName
	}
	return gin.H{
		"id":         r.ID.String(),
		"count_date": dateText(r.CountDate),
		// Jam snapshot (mockup V7: "05 Des 07.00 · N lot") + NET selisih qty
		// untuk badge bertanda +/− (positif warning, negatif critical).
		"created_at":     tsOrNil(r.CreatedAt),
		"variance_qty":   numericExact(r.VarianceQty),
		"status":         r.Status,
		"location_id":    r.LocationID.String(),
		"location_name":  r.LocationName,
		"note":           textOrNil(r.Note),
		"posted_at":      tsOrNil(r.PostedAt),
		"posted_by_name": postedByName,
		"total_lines":    r.TotalLines,
		"variance_lines": r.VarianceLines,
	}
}

// ListStockCountsHandler godoc
// @Summary List a merchant's stock counts (opname) with pagination
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param status query string false "draft|posted"
// @Param location_id query string false "Filter by location UUID"
// @Param date_from query string false "count_date >= (YYYY-MM-DD)"
// @Param date_to query string false "count_date <= (YYYY-MM-DD)"
// @Param limit query int false "Page size (fallback default 20)"
// @Param offset query int false "Page offset"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/stock-counts [get]
func ListStockCountsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	filters := sqlcgen.CountStockCountsParams{MerchantID: merchantID}
	filters.Status = nargQueryText(c, "status")
	locationID, okL := optionalQueryUUID(c, "location_id")
	if !okL {
		return
	}
	filters.LocationID = locationID
	fromDate, okF := optionalQueryDate(c, "date_from")
	if !okF {
		return
	}
	filters.FromDate = fromDate
	toDate, okT := optionalQueryDate(c, "date_to")
	if !okT {
		return
	}
	filters.ToDate = toDate
	limit, offset := paginationParamsDefault(c, 20)
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListStockCountsPaged(c.Request.Context(), sqlcgen.ListStockCountsPagedParams{
		MerchantID: filters.MerchantID,
		Status:     filters.Status,
		LocationID: filters.LocationID,
		FromDate:   filters.FromDate,
		ToDate:     filters.ToDate,
		Limit:      pgtype.Int4{Int32: limit, Valid: true},
		Offset:     pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountStockCounts(c.Request.Context(), filters)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, stockCountListRowJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// stockCountDetailLineJSON renders one detail line — kontrak (c) line keys;
// expiring_6m dihitung di query (expiry_date ≤ count_date + 6 bulan).
func stockCountDetailLineJSON(r sqlcgen.ListStockCountDetailLinesRow) gin.H {
	return gin.H{
		"id": r.ID.String(),
		// balance_id langsung dari snapshot — FE tidak perlu menebak saldo
		// saat menyimpan hitungan (bug E2E 2026-12-10: resolve gagal di lot
		// tanpa batch; fallback FE tetap ada untuk data lama).
		"balance_id":  r.BalanceID.String(),
		"item_id":     r.ItemID.String(),
		"item_code":   r.ItemCode,
		"item_name":   r.ItemName,
		"unit_code":   textOrNil(r.UnitCode),
		"batch_no":    r.BatchNo,
		"expiry_date": dateOrNil(r.ExpiryDate),
		"source":      r.Source,
		"status":      r.Status,
		"system_qty":  numericExact(r.SystemQty),
		"counted_qty": numericExactOrNil(r.CountedQty),
		"reason":      textOrNil(r.Reason),
		"expiring_6m": r.Expiring6m,
	}
}

// GetStockCountDetailHandler godoc
// @Summary Fetch one stock count with its snapshot lines
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Stock count UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /stock-counts/{id} [get]
func GetStockCountDetailHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	r, err := q.GetStockCountDetail(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "stock count not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, r.MerchantID) {
		return
	}
	lines, err := q.ListStockCountDetailLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var createdBy, postedBy any
	if r.CreatedByName != "" {
		createdBy = r.CreatedByName
	}
	if r.PostedByName != "" {
		postedBy = r.PostedByName
	}
	rendered := make([]gin.H, 0, len(lines))
	for _, l := range lines {
		rendered = append(rendered, stockCountDetailLineJSON(l))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"id":              r.ID.String(),
		"count_date":      dateText(r.CountDate),
		"status":          r.Status,
		"location_id":     r.LocationID.String(),
		"location_name":   r.LocationName,
		"note":            textOrNil(r.Note),
		"created_by_name": createdBy,
		"posted_at":       tsOrNil(r.PostedAt),
		"posted_by_name":  postedBy,
		"lines":           rendered,
	}, "meta": gin.H{}})
}

// StockCountsLastHandler godoc
// @Summary Last posted opname per warehouse/pharmacy location
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/stock-counts/last [get]
func StockCountsLastHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	// "Hari ini" = zona merchant (merchant_day.go), bukan UTC mentah.
	today := localDayStart(time.Now(), loc)
	rows, err := q.LastPostedStockCountPerLocation(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		var daysAgo, lastPosted any
		if r.LastPostedOn.Valid {
			lastPosted = dateText(r.LastPostedOn)
			daysAgo = int(today.Sub(r.LastPostedOn.Time).Hours() / 24)
		}
		data = append(data, gin.H{
			"location_id":    r.LocationID.String(),
			"location_name":  r.LocationName,
			"last_posted_on": lastPosted,
			"days_ago":       daysAgo,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}
