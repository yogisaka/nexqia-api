// internal/server/material_request.go
// Material request lifecycle API (plan 2026-12-04-cppt-tindakan-revisi-api
// Task 4, spec 2026-12-04-cppt-tindakan-revisi-design §4.3, §5.3, §10 D,
// §12 G4–G5, §13 K9): list, manual create, prepare, ready, issue (FEFO
// transfer origin → target), receive (verification by the requesting unit),
// cancel and return (FEFO transfer back). Issue/return allocate lots WITHOUT
// writing moves first (ListAvailableLotsFEFO), then write exactly one
// transfer_out/transfer_in pair per chosen lot via applyStockMove — issueStock
// is deliberately NOT used (it writes issue moves + decrements the origin,
// which would double-decrement alongside transfer_out).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermInventoryStockPrepare — "Menyiapkan & menyerahkan request bahan
// tindakan" (migration 000117 §D); view reuses the existing PermStockView.
const PermInventoryStockPrepare = "inventory.stock.prepare"

// materialRequestMoveRefType keys the stock moves written by issue/return
// (plan Task 4: ref_type move stok = 'material_request', tanpa prefix).
const materialRequestMoveRefType = "material_request"

// RegisterMaterialRequestRoutes wires the material request endpoints under
// the authenticated tenant group (server.go).
func RegisterMaterialRequestRoutes(rg *gin.RouterGroup) {
	rg.GET("/merchants/:id/material-requests", ListMaterialRequestsHandler)
	rg.POST("/merchants/:id/material-requests", CreateMaterialRequestHandler)
	// requestId: c.Param mengambil wildcard PERTAMA dengan nama sama, jadi
	// param request tidak boleh ikut bernama :id (pola :serviceItemId kit).
	rg.POST("/merchants/:id/material-requests/:requestId/prepare", PrepareMaterialRequestHandler)
	rg.POST("/merchants/:id/material-requests/:requestId/ready", ReadyMaterialRequestHandler)
	rg.POST("/merchants/:id/material-requests/:requestId/issue", IssueMaterialRequestHandler)
	rg.POST("/merchants/:id/material-requests/:requestId/cancel", CancelMaterialRequestHandler)
	rg.POST("/merchants/:id/material-requests/:requestId/receive", ReceiveMaterialRequestHandler)
	rg.POST("/merchants/:id/material-requests/:requestId/return", ReturnMaterialRequestHandler)
}

// §5.3 JSON renderers — snake_case; status comes through pgtype.Text per the
// sqlc override (read-model scalar subqueries may be NULL).

func materialRequestBaseJSON(r sqlcgen.InventoryMaterialRequest) gin.H {
	return gin.H{
		"id":                 r.ID.String(),
		"status":             r.Status,
		"procedure_taken_id": r.ProcedureTakenID.String(),
		"admission_id":       r.AdmissionID.String(),
		"origin_location_id": r.OriginLocationID.String(),
		"target_location_id": r.TargetLocationID.String(),
		"requested_by":       uuidOrNil(r.RequestedBy),
		"requested_at":       tsOrNil(r.RequestedAt),
		"prepared_by":        uuidOrNil(r.PreparedBy),
		"prepared_at":        tsOrNil(r.PreparedAt),
		"issued_by":          uuidOrNil(r.IssuedBy),
		"issued_at":          tsOrNil(r.IssuedAt),
		"received_by":        uuidOrNil(r.ReceivedBy),
		"received_at":        tsOrNil(r.ReceivedAt),
		"cancelled_by":       uuidOrNil(r.CancelledBy),
		"cancelled_at":       tsOrNil(r.CancelledAt),
		"cancelled_reason":   textOrNil(r.CancelledReason),
		"note":               textOrNil(r.Note),
	}
}

func materialRequestLineJSON(l sqlcgen.ListMaterialRequestLinesWithItemRow) gin.H {
	return gin.H{
		"item_id":   l.ItemID.String(),
		"item_name": l.ItemName,
		"quantity":  numericExact(l.Quantity),
		"unit_name": l.UnitName,
	}
}

// materialRequestLinesJSON loads and renders the lines of one request.
func materialRequestLinesJSON(ctx context.Context, q *sqlcgen.Queries, reqID pgtype.UUID) ([]gin.H, error) {
	rows, err := q.ListMaterialRequestLinesWithItem(ctx, reqID)
	if err != nil {
		return nil, err
	}
	lines := make([]gin.H, 0, len(rows))
	for _, l := range rows {
		lines = append(lines, materialRequestLineJSON(l))
	}
	return lines, nil
}

// materialRequestListJSON renders one list row (patient/procedure/location
// display fields per plan Task 4; patient = nama + no. RM saja).
func materialRequestListJSON(r sqlcgen.ListMaterialRequestsByMerchantRow, lines []gin.H) gin.H {
	var rm any
	if r.PatientRm.Valid {
		rm = r.PatientRm.String
	}
	return gin.H{
		"id":                 r.ID.String(),
		"status":             r.Status,
		"procedure_taken_id": r.ProcedureTakenID.String(),
		"admission_id":       r.AdmissionID.String(),
		"patient":            gin.H{"name": r.PatientName, "rm_number": rm},
		"procedure":          gin.H{"name": r.ProcedureName, "cito": r.Cito},
		"origin_location":    gin.H{"id": r.OriginLocationID.String(), "name": r.OriginLocationName},
		"target_location":    gin.H{"id": r.TargetLocationID.String(), "name": r.TargetLocationName},
		"requested_by":       uuidOrNil(r.RequestedBy),
		"requested_at":       tsOrNil(r.RequestedAt),
		"prepared_by":        uuidOrNil(r.PreparedBy),
		"prepared_at":        tsOrNil(r.PreparedAt),
		"issued_by":          uuidOrNil(r.IssuedBy),
		"issued_at":          tsOrNil(r.IssuedAt),
		"cancelled_by":       uuidOrNil(r.CancelledBy),
		"cancelled_at":       tsOrNil(r.CancelledAt),
		"cancelled_reason":   textOrNil(r.CancelledReason),
		"line_count":         len(lines),
		"lines":              lines,
	}
}

// materialRequestPagedListJSON renders one paged list row: the SAME keys as
// materialRequestListJSON (legacy row keys must stay a subset of the paged
// keys — plan P1b Task 3).
func materialRequestPagedListJSON(r sqlcgen.ListMaterialRequestsByMerchantPagedRow, lines []gin.H) gin.H {
	var rm any
	if r.PatientRm.Valid {
		rm = r.PatientRm.String
	}
	return gin.H{
		"id":                 r.ID.String(),
		"status":             r.Status,
		"procedure_taken_id": r.ProcedureTakenID.String(),
		"admission_id":       r.AdmissionID.String(),
		"patient":            gin.H{"name": r.PatientName, "rm_number": rm},
		"procedure":          gin.H{"name": r.ProcedureName, "cito": r.Cito},
		"origin_location":    gin.H{"id": r.OriginLocationID.String(), "name": r.OriginLocationName},
		"target_location":    gin.H{"id": r.TargetLocationID.String(), "name": r.TargetLocationName},
		"requested_by":       uuidOrNil(r.RequestedBy),
		"requested_at":       tsOrNil(r.RequestedAt),
		"prepared_by":        uuidOrNil(r.PreparedBy),
		"prepared_at":        tsOrNil(r.PreparedAt),
		"issued_by":          uuidOrNil(r.IssuedBy),
		"issued_at":          tsOrNil(r.IssuedAt),
		"cancelled_by":       uuidOrNil(r.CancelledBy),
		"cancelled_at":       tsOrNil(r.CancelledAt),
		"cancelled_reason":   textOrNil(r.CancelledReason),
		"line_count":         len(lines),
		"lines":              lines,
	}
}

// ListMaterialRequestsHandler godoc
// @Summary List material requests of a merchant (gudang worklist)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Param status query string false "Comma-separated status filter"
// @Param admission_id query string false "Admission UUID filter"
// @Param unit_location_id query string false "Requesting unit location UUID filter (paged form only)"
// @Param q query string false "Search patient name / medical record no / procedure name (paged form only)"
// @Param limit query int false "Page size (paged form; default 20)"
// @Param offset query int false "Page offset (paged form)"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests [get]
func ListMaterialRequestsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	// Dual-shape (plan 2026-12-05-gudang-p1b Task 3): without limit/offset the
	// legacy list (status filter only) is returned unchanged ({"data":[…],
	// "meta":{}}) — q/unit_location_id apply to the paged form only.
	if c.Query("limit") == "" && c.Query("offset") == "" {
		var statuses []string
		if raw := strings.TrimSpace(c.Query("status")); raw != "" {
			list := []string{}
			for _, s := range strings.Split(raw, ",") {
				if s = strings.TrimSpace(s); s != "" {
					list = append(list, s)
				}
			}
			if len(list) > 0 {
				statuses = list
			}
		}
		var admissionID pgtype.UUID
		if raw := c.Query("admission_id"); raw != "" {
			var okA bool
			admissionID, okA = parseUUID(raw)
			if !okA {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid admission_id"})
				return
			}
		}
		rows, err := q.ListMaterialRequestsByMerchant(ctx, sqlcgen.ListMaterialRequestsByMerchantParams{
			MerchantID:  merchantID,
			Statuses:    statuses,
			AdmissionID: admissionID,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		out := make([]gin.H, 0, len(rows))
		for _, r := range rows {
			lines, errLines := materialRequestLinesJSON(ctx, q, r.ID)
			if errLines != nil {
				respondInternalError(c, errLines)
				return
			}
			out = append(out, materialRequestListJSON(r, lines))
		}
		c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{}})
		return
	}
	// Paged form: status/q/unit_location_id apply here only; limit falls back
	// to 20 (not clamped).
	limit, offset := paginationParamsDefault(c, 20)
	optText := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
	var unitLocationID pgtype.UUID
	if raw := c.Query("unit_location_id"); raw != "" {
		var okU bool
		unitLocationID, okU = parseUUID(raw)
		if !okU {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid unit_location_id"})
			return
		}
	}
	rows, err := q.ListMaterialRequestsByMerchantPaged(ctx, sqlcgen.ListMaterialRequestsByMerchantPagedParams{
		MerchantID:     merchantID,
		Status:         optText(c.Query("status")),
		UnitLocationID: unitLocationID,
		Q:              optText(c.Query("q")),
		RowLimit:       pgtype.Int4{Int32: limit, Valid: true},
		RowOffset:      pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountMaterialRequestsByMerchant(ctx, sqlcgen.CountMaterialRequestsByMerchantParams{
		MerchantID:     merchantID,
		Status:         optText(c.Query("status")),
		UnitLocationID: unitLocationID,
		Q:              optText(c.Query("q")),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// meta.counts: per-status counts of EVERY status CHECK value (000117:65-66)
	// in ONE query; it follows q/unit_location_id but NOT the active status.
	countsRow, err := q.CountMaterialRequestsByStatus(ctx, sqlcgen.CountMaterialRequestsByStatusParams{
		MerchantID:     merchantID,
		UnitLocationID: unitLocationID,
		Q:              optText(c.Query("q")),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	counts := gin.H{
		"requested": countsRow.Requested,
		"preparing": countsRow.Preparing,
		"ready":     countsRow.Ready,
		"issued":    countsRow.Issued,
		"received":  countsRow.Received,
		"cancelled": countsRow.Cancelled,
		"returned":  countsRow.Returned,
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		lines, errLines := materialRequestLinesJSON(ctx, q, r.ID)
		if errLines != nil {
			respondInternalError(c, errLines)
			return
		}
		out = append(out, materialRequestPagedListJSON(r, lines))
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{"limit": limit, "offset": offset, "total": total, "counts": counts}})
}

// mreqLinePayload is one manual create line.
type mreqLinePayload struct {
	ItemID   string `json:"item_id" binding:"required"`
	Quantity string `json:"quantity" binding:"required"`
	UnitID   string `json:"unit_id" binding:"required"`
}

// validateMaterialRequestLines validates the manual create lines: item active
// and owned by the company, unit belongs to the item, quantity > 0 (pola
// validateKitItems). ok=false when a response has been written.
func validateMaterialRequestLines(c *gin.Context, q *sqlcgen.Queries, payload []mreqLinePayload) ([]kitLineRow, bool) {
	out := make([]kitLineRow, 0, len(payload))
	for _, lr := range payload {
		itemID, okItem := parseUUID(lr.ItemID)
		unitID, okUnit := parseUUID(lr.UnitID)
		if !okItem || !okUnit {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_line", "message": "item_id/unit_id wajib UUID"})
			return nil, false
		}
		item, err := q.GetInventoryItemByID(c.Request.Context(), itemID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!item.IsActive || item.DeletedAt.Valid || item.CompanyID != AuthCompanyID(c))) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_item", "message": "item tidak ditemukan atau tidak aktif"})
			return nil, false
		}
		if err != nil {
			respondInternalError(c, err)
			return nil, false
		}
		// gate: is_consumable (spec fondasi barang §5.3)
		if !requireConsumable(c, &item) {
			return nil, false
		}
		unit, err := q.GetInventoryItemUnitByID(c.Request.Context(), unitID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && unit.ItemID != itemID) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_unit", "message": "unit bukan milik item"})
			return nil, false
		}
		if err != nil {
			respondInternalError(c, err)
			return nil, false
		}
		qty, errN := parseNumeric(lr.Quantity)
		if errN != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_qty", "message": "quantity harus numeric"})
			return nil, false
		}
		milli, errM := numericToMilli(qty)
		if errM != nil || milli <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_qty", "message": "quantity harus > 0"})
			return nil, false
		}
		stored, errS := parseNumeric(milliStr(milli))
		if errS != nil {
			respondInternalError(c, errS)
			return nil, false
		}
		out = append(out, kitLineRow{
			ItemID:   itemID,
			UnitID:   unitID,
			Quantity: stored,
			ItemKind: item.ItemKind,
		})
	}
	return out, true
}

// CreateMaterialRequestHandler godoc
// @Summary Create a manual material request for a procedure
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
// @Router /merchants/{id}/material-requests [post]
func CreateMaterialRequestHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalProcedureRequest, merchantID) {
		return
	}
	var req struct {
		ProcedureTakenID string            `json:"procedure_taken_id" binding:"required"`
		Lines            []mreqLinePayload `json:"lines" binding:"required,min=1,dive"`
		Note             string            `json:"note"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	procID, okP := parseUUID(req.ProcedureTakenID)
	if !okP {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid procedure_taken_id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	pt, err := q.GetProcedureTaken(ctx, procID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && pt.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if pt.Status != "requested" && pt.Status != "in_progress" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "request hanya untuk tindakan requested/in_progress"})
		return
	}
	lines, okLines := validateMaterialRequestLines(c, q, req.Lines)
	if !okLines {
		return
	}
	si, err := q.GetServiceItemByID(ctx, pt.ServiceItemID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// SATU request per lokasi asal (aturan Task 2) — kit_line_id NULL untuk
	// baris manual (000117: kit_line_id NULL = tambahan manual).
	p := procedureTakenRow{
		ID:            pt.ID,
		CompanyID:     pt.CompanyID,
		MerchantID:    pt.MerchantID,
		AdmissionID:   pt.AdmissionID,
		LocationID:    pt.LocationID,
		ProcedureName: si.Name,
	}
	ids, skipped, errC := createMaterialRequestsForProcedure(ctx, q, p, lines, AuthUserID(c))
	if errC != nil {
		respondInternalError(c, errC)
		return
	}
	if skipped {
		c.JSON(http.StatusConflict, gin.H{"error": "origin_location_missing", "message": "lokasi asal gudang/farmasi tidak ditemukan"})
		return
	}
	if note := strings.TrimSpace(req.Note); note != "" {
		for _, id := range ids {
			if _, err := q.SetMaterialRequestNote(ctx, sqlcgen.SetMaterialRequestNoteParams{
				ID: id, Note: note,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
	}
	out := make([]gin.H, 0, len(ids))
	for _, id := range ids {
		r, errG := q.GetMaterialRequest(ctx, id)
		if errG != nil {
			respondInternalError(c, errG)
			return
		}
		linesOut, errL := materialRequestLinesJSON(ctx, q, id)
		if errL != nil {
			respondInternalError(c, errL)
			return
		}
		body := materialRequestBaseJSON(r)
		body["line_count"] = len(linesOut)
		body["lines"] = linesOut
		if !appendMaterialRequestHandover(c, q, r, body) {
			return
		}
		out = append(out, body)
	}
	c.JSON(http.StatusCreated, gin.H{"data": out, "meta": gin.H{}})
}

// loadMaterialRequest fetches a live material request; rows of other
// merchants are hidden by RLS, so a cross-merchant read is 404 (pola
// loadPurchaseRequest).
func loadMaterialRequest(c *gin.Context, q *sqlcgen.Queries, rawID string, merchantID pgtype.UUID) (sqlcgen.InventoryMaterialRequest, bool) {
	id, ok := parseUUID(rawID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	r, err := q.GetMaterialRequest(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && r.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	return r, true
}

// mreqLegalFrom maps a generic transition target to the ONLY legal source
// status (state machine spec §4.3: requested→preparing→ready→issued→received).
var mreqLegalFrom = map[string]string{
	"preparing": "requested",
	"ready":     "preparing",
	"received":  "issued",
}

// transitionMaterialRequest applies one guarded status step (guarded UPDATE:
// ErrNoRows = concurrent/invalid transition → 409 invalid_transition) and
// marks the gudang notifications of the request read (G5).
func transitionMaterialRequest(c *gin.Context, q *sqlcgen.Queries, r sqlcgen.InventoryMaterialRequest, target string, params sqlcgen.UpdateMaterialRequestStatusParams) (sqlcgen.InventoryMaterialRequest, bool) {
	if legal, ok := mreqLegalFrom[target]; ok && r.Status.String != legal {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "request tidak ber-status " + legal})
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	params.ID = r.ID
	params.Status = target
	params.ExpectedStatus = r.Status.String
	updated, err := q.UpdateMaterialRequestStatus(c.Request.Context(), params)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "request tidak ber-status " + params.ExpectedStatus})
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	if _, err := readNotificationsByReference(c.Request.Context(), q, "inventory.material_request", r.ID); err != nil {
		respondInternalError(c, err)
		return sqlcgen.InventoryMaterialRequest{}, false
	}
	return updated, true
}

// respondMaterialRequest writes the shared 200 body of a transition.
func respondMaterialRequest(c *gin.Context, q *sqlcgen.Queries, r sqlcgen.InventoryMaterialRequest) {
	lines, err := materialRequestLinesJSON(c.Request.Context(), q, r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	body := materialRequestBaseJSON(r)
	body["line_count"] = len(lines)
	body["lines"] = lines
	if !appendMaterialRequestHandover(c, q, r, body) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": body, "meta": gin.H{}})
}

// appendMaterialRequestHandover overlays the SBBK print keys (plan-02 Task 1,
// spec §T D-E E4 / R-08): issued_by_name (nama lengkap — COALESCE
// person.full_name, username), issued_by_license (SIPA aktif petugas,
// string|null), handover (bukti serah terima `inventory.handover_proof`
// owner 'material_request' — objek|null) and issued_lots (lot transfer_out
// beraf request — HANYA baris issued). Returns false after writing a 500.
func appendMaterialRequestHandover(c *gin.Context, q *sqlcgen.Queries, r sqlcgen.InventoryMaterialRequest, body gin.H) bool {
	ctx := c.Request.Context()
	if r.IssuedBy.Valid {
		name, err := q.GetUserFullName(ctx, r.IssuedBy)
		if err != nil {
			respondInternalError(c, err)
			return false
		}
		body["issued_by_name"] = name
		// SIPA AKTIF petugas (pola appendPurchaseOrderCompliance); tanpa
		// kredensial aktif → null.
		if sipa, errS := q.GetActiveSipaByUser(ctx, r.IssuedBy); errS == nil {
			body["issued_by_license"] = sipa.LicenseNumber
		} else if !errors.Is(errS, pgx.ErrNoRows) {
			respondInternalError(c, errS)
			return false
		} else {
			body["issued_by_license"] = nil
		}
	} else {
		body["issued_by_name"] = nil
		body["issued_by_license"] = nil
	}
	// Bukti serah terima (R-08): objek|null — null sebelum issue.
	p, errH := q.GetHandoverProofByOwner(ctx, sqlcgen.GetHandoverProofByOwnerParams{
		OwnerType: materialRequestMoveRefType, OwnerID: r.ID,
	})
	if errors.Is(errH, pgx.ErrNoRows) {
		body["handover"] = nil
	} else if errH != nil {
		respondInternalError(c, errH)
		return false
	} else {
		body["handover"] = gin.H{
			"doc_no":        p.DocNo,
			"receiver_name": p.ReceiverName,
			"signed_at":     tsOrNil(p.SignedAt),
			"signature":     json.RawMessage(p.Signature),
		}
	}
	// Lot diserahkan (D-E E4): HANYA untuk baris issued.
	if r.Status.String == "issued" {
		rows, errL := q.ListIssuedLotsByRef(ctx, sqlcgen.ListIssuedLotsByRefParams{
			MerchantID: r.MerchantID, RefID: r.ID,
		})
		if errL != nil {
			respondInternalError(c, errL)
			return false
		}
		lots := make([]gin.H, 0, len(rows))
		for _, l := range rows {
			lots = append(lots, gin.H{
				"item_id":     l.ItemID.String(),
				"item_name":   l.ItemName,
				"batch_no":    l.BatchNo,
				"expiry_date": dateText(l.ExpiryDate),
				"unit_name":   textOrNil(l.UnitName),
				"quantity":    numericExact(l.Quantity),
				"drug_class":  textOrNil(l.DrugClass),
			})
		}
		body["issued_lots"] = lots
	} else {
		body["issued_lots"] = nil
	}
	return true
}

// mreqTransitionHandler builds a POST lifecycle handler for a guarded
// merchant-path transition: permission → load → guarded status step.
func mreqTransitionHandler(permCode string, anyPerms []string, target string, actor func(c *gin.Context, r sqlcgen.InventoryMaterialRequest) (sqlcgen.UpdateMaterialRequestStatusParams, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		merchantID, ok := parseUUID(c.Param("id"))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
			return
		}
		q := sqlcgen.New(TxFromContext(c))
		r, okLoad := loadMaterialRequest(c, q, c.Param("requestId"), merchantID)
		if !okLoad {
			return
		}
		if anyPerms != nil {
			if !RequireAnyPermissionForMerchant(c, r.MerchantID, anyPerms...) {
				return
			}
		} else if !RequirePermissionForMerchant(c, permCode, r.MerchantID) {
			return
		}
		params := sqlcgen.UpdateMaterialRequestStatusParams{}
		if actor != nil {
			var okActor bool
			params, okActor = actor(c, r)
			if !okActor {
				return
			}
		}
		updated, okT := transitionMaterialRequest(c, q, r, target, params)
		if !okT {
			return
		}
		respondMaterialRequest(c, q, updated)
	}
}

// PrepareMaterialRequestHandler godoc
// @Summary Mark a requested material request as preparing (gudang)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests/{id}/prepare [post]
func PrepareMaterialRequestHandler(c *gin.Context) {
	mreqTransitionHandler(PermInventoryStockPrepare, nil, "preparing", func(c *gin.Context, r sqlcgen.InventoryMaterialRequest) (sqlcgen.UpdateMaterialRequestStatusParams, bool) {
		return sqlcgen.UpdateMaterialRequestStatusParams{
			PreparedBy: AuthUserID(c),
			PreparedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
		}, true
	})(c)
}

// ReadyMaterialRequestHandler godoc
// @Summary Mark a preparing material request as ready
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests/{id}/ready [post]
func ReadyMaterialRequestHandler(c *gin.Context) {
	mreqTransitionHandler(PermInventoryStockPrepare, nil, "ready", nil)(c)
}

// fefoTake is one chosen FEFO allocation slice.
type fefoTake struct {
	Row  sqlcgen.ListAvailableLotsFEFORow
	Take int64
}

// allocateFEFOMilli locks the available balances of one item at one location
// in FEFO order and splits qtyMilli across them WITHOUT writing any move
// (spec §13 K9). Returns the chosen slices and the total available; shortage
// = qtyMilli - total when positive.
func allocateFEFOMilli(ctx context.Context, q *sqlcgen.Queries, merchantID, locationID, itemID pgtype.UUID, qtyMilli int64) ([]fefoTake, int64, error) {
	rows, err := q.ListAvailableLotsFEFO(ctx, sqlcgen.ListAvailableLotsFEFOParams{
		MerchantID: merchantID, LocationID: locationID, ItemID: itemID,
	})
	if err != nil {
		return nil, 0, err
	}
	var total int64
	takes := make([]fefoTake, 0, len(rows))
	remaining := qtyMilli
	for _, row := range rows {
		m, errM := numericToMilli(row.Quantity)
		if errM != nil {
			return nil, 0, errors.New("balance quantity outside numeric(14,3) scale")
		}
		total += m
		if remaining == 0 {
			continue
		}
		take := m
		if take > remaining {
			take = remaining
		}
		remaining -= take
		// Saldo 0 ikut FEFO — transfer 0-unit melanggar CHECK (quantity <> 0).
		if take == 0 {
			continue
		}
		takes = append(takes, fefoTake{Row: row, Take: take})
	}
	return takes, total, nil
}

// transferFEFOLots writes one transfer_out (from, negative) + transfer_in
// (to, positive) applyStockMove pair per chosen lot — exactly once each
// (pola StockTransferHandler, ref material_request per plan Task 4).
func transferFEFOLots(c *gin.Context, q *sqlcgen.Queries, r sqlcgen.InventoryMaterialRequest, fromLocation, toLocation pgtype.UUID, takes []fefoTake, itemID pgtype.UUID, reason string) bool {
	ctx := c.Request.Context()
	avg, err := q.GetItemAvgCost(ctx, sqlcgen.GetItemAvgCostParams{
		MerchantID: r.MerchantID, ItemID: itemID,
	})
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	moveDate := time.Now().UTC()
	for _, tk := range takes {
		base := stockMoveInput{
			ItemID:   itemID,
			UnitCost: avg,
			RefType:  materialRequestMoveRefType,
			RefID:    r.ID,
			Reason:   reason,
			MoveDate: moveDate,
		}
		out := base
		out.Key = stockKey{LocationID: fromLocation, LotID: tk.Row.LotID, Source: tk.Row.Source, Status: "available", SupplierID: tk.Row.SupplierID}
		out.Qty = numericFromMilli(-tk.Take)
		out.MoveType = "transfer_out"
		if _, err := applyStockMove(ctx, q, r.MerchantID, r.CompanyID, AuthUserID(c), out); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return false
		}
		in := base
		in.Key = stockKey{LocationID: toLocation, LotID: tk.Row.LotID, Source: tk.Row.Source, Status: "available", SupplierID: tk.Row.SupplierID}
		in.Qty = numericFromMilli(tk.Take)
		in.MoveType = "transfer_in"
		if _, err := applyStockMove(ctx, q, r.MerchantID, r.CompanyID, AuthUserID(c), in); err != nil {
			if !respondStockError(c, err) {
				respondInternalError(c, err)
			}
			return false
		}
	}
	return true
}

// issueReturnMaterialRequest runs the shared FEFO transfer core of issue
// (origin → target) and return (target → origin): per line, convert the
// package quantity to base units (qty_base = quantity × factor, 000067:132),
// allocate lots without writing moves, then transfer each chosen lot. A
// shortage on any line aborts with 409 insufficient_stock + per-line shortage
// list (RunRequestTx rolls back every earlier write of the request tx).
func issueReturnMaterialRequest(c *gin.Context, r sqlcgen.InventoryMaterialRequest, reason string) bool {
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	lines, err := q.ListMaterialRequestLines(ctx, r.ID)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	shortages := []gin.H{}
	allocErr := false
	// Chosen slices grouped per item (unit cost lookup is per item); item
	// order preserved from the lines.
	byItem := map[pgtype.UUID][]fefoTake{}
	order := []pgtype.UUID{}
	for _, line := range lines {
		unit, errU := q.GetInventoryItemUnitByID(ctx, line.UnitID)
		if errU != nil {
			respondInternalError(c, errU)
			return false
		}
		factorMilli := int64(1000) // factor NULL/non-set = base unit (1.000)
		if unit.Factor.Valid {
			f, errF := numericToMilli(unit.Factor)
			if errF != nil {
				respondInternalError(c, errF)
				return false
			}
			factorMilli = f
		}
		qtyMilli, errQ := numericToMilli(line.Quantity)
		if errQ != nil {
			respondInternalError(c, errQ)
			return false
		}
		// qty_base = quantity × factor (arah perkalian, 000067:132).
		qtyBase := new(big.Int).Div(
			new(big.Int).Mul(big.NewInt(qtyMilli), big.NewInt(factorMilli)),
			big.NewInt(1000),
		)
		if !qtyBase.IsInt64() || qtyBase.Int64() <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_qty", "message": "qty_base harus > 0"})
			return false
		}
		takes, total, errA := allocateFEFOMilli(ctx, q, r.MerchantID, r.OriginLocationID, line.ItemID, qtyBase.Int64())
		if errA != nil {
			respondInternalError(c, errA)
			return false
		}
		if total < qtyBase.Int64() {
			item, errI := q.GetInventoryItemByID(ctx, line.ItemID)
			name := line.ItemID.String()
			if errI == nil {
				name = item.Name
			}
			shortages = append(shortages, gin.H{
				"item_id":   line.ItemID.String(),
				"item_name": name,
				"shortage":  milliStr(qtyBase.Int64() - total),
			})
			allocErr = true
			break
		}
		if _, seen := byItem[line.ItemID]; !seen {
			order = append(order, line.ItemID)
		}
		byItem[line.ItemID] = append(byItem[line.ItemID], takes...)
	}
	if allocErr {
		c.JSON(http.StatusConflict, gin.H{
			"error":   "insufficient_stock",
			"message": "stok tidak mencukupi untuk serah terima bahan",
			"data":    gin.H{"lines": shortages},
		})
		return false
	}
	// One transfer pass per item (unit cost lookup is per item); every
	// chosen lot moves exactly once.
	for _, itemID := range order {
		if !transferFEFOLots(c, q, r, r.OriginLocationID, r.TargetLocationID, byItem[itemID], itemID, reason) {
			return false
		}
	}
	return true
}

// IssueMaterialRequestHandler godoc
// @Summary Issue a ready material request (FEFO transfer origin → target)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests/{id}/issue [post]
func IssueMaterialRequestHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	r, okLoad := loadMaterialRequest(c, q, c.Param("requestId"), merchantID)
	if !okLoad {
		return
	}
	if !RequirePermissionForMerchant(c, PermInventoryStockPrepare, r.MerchantID) {
		return
	}
	// R-08: nama penerima + tanda tangan digital WAJIB; divalidasi SEBELUM
	// tulis apa pun (stok/status tidak bergerak saat 400 — RunRequestTx
	// rollback menyeluruh).
	var req struct {
		ReceiverName string          `json:"receiver_name"`
		Signature    json.RawMessage `json:"signature"`
	}
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
	}
	if err := validateReceiverName(req.ReceiverName); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "receiver_name_required"})
		return
	}
	if _, errSig := parseHandoverSignature(req.Signature); errSig != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "signature_required"})
		return
	}
	if r.Status.String != "ready" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "request tidak ber-status ready"})
		return
	}
	if !issueReturnMaterialRequest(c, r, "Serah terima bahan tindakan") {
		return
	}
	// Nomor SBBK harian (R-08): lock harian per merchant lalu
	// SBBK-YYYYMMDD-0001 — hari dari txDayStart zona merchant (pola GR).
	docNo, _, errNo := nextProcurementNo(c.Request.Context(), q, r.MerchantID, "SBBK-", "sbbk:",
		func(dayStart time.Time) (int64, error) {
			return q.CountHandoverProofsSince(c.Request.Context(), sqlcgen.CountHandoverProofsSinceParams{
				MerchantID: r.MerchantID, CreatedAt: pgtype.Timestamptz{Time: dayStart, Valid: true},
			})
		})
	if errNo != nil {
		respondInternalError(c, errNo)
		return
	}
	// Bukti serah terima bertanda tangan dalam transaksi issue yang sama,
	// SETELAH FEFO transfer dan SEBELUM transisi status ke issued (R-08).
	if _, err := q.InsertHandoverProof(c.Request.Context(), sqlcgen.InsertHandoverProofParams{
		CompanyID:      r.CompanyID,
		MerchantID:     r.MerchantID,
		OwnerType:      materialRequestMoveRefType,
		OwnerID:        r.ID,
		DocNo:          docNo,
		ReceiverName:   strings.TrimSpace(req.ReceiverName),
		ReceiverUserID: pgtype.UUID{},
		Signature:      req.Signature,
		CreatedBy:      AuthUserID(c),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	updated, okT := transitionMaterialRequest(c, q, r, "issued", sqlcgen.UpdateMaterialRequestStatusParams{
		IssuedBy: AuthUserID(c),
		IssuedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	})
	if !okT {
		return
	}
	respondMaterialRequest(c, q, updated)
}

// CancelMaterialRequestHandler godoc
// @Summary Cancel a material request (reason required, before issue)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests/{id}/cancel [post]
func CancelMaterialRequestHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	r, okLoad := loadMaterialRequest(c, q, c.Param("requestId"), merchantID)
	if !okLoad {
		return
	}
	if !RequireAnyPermissionForMerchant(c, r.MerchantID, PermClinicalProcedureRequest, PermInventoryStockPrepare) {
		return
	}
	switch r.Status.String {
	case "requested", "preparing", "ready":
	default:
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "batal hanya sebelum serah terima"})
		return
	}
	var req struct {
		Reason string `json:"reason" binding:"required"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cancel_reason_required", "message": "alasan pembatalan wajib"})
		return
	}
	updated, okT := transitionMaterialRequest(c, q, r, "cancelled", sqlcgen.UpdateMaterialRequestStatusParams{
		CancelledBy:     AuthUserID(c),
		CancelledAt:     pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
		CancelledReason: pgText(strings.TrimSpace(req.Reason)),
	})
	if !okT {
		return
	}
	respondMaterialRequest(c, q, updated)
}

// ReceiveMaterialRequestHandler godoc
// @Summary Verify receipt of an issued material request (requesting unit)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests/{id}/receive [post]
func ReceiveMaterialRequestHandler(c *gin.Context) {
	mreqTransitionHandler("", []string{PermClinicalProcedurePerform, PermClinicalProcedureRequest}, "received", func(c *gin.Context, r sqlcgen.InventoryMaterialRequest) (sqlcgen.UpdateMaterialRequestStatusParams, bool) {
		return sqlcgen.UpdateMaterialRequestStatusParams{
			ReceivedBy: AuthUserID(c),
			ReceivedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
		}, true
	})(c)
}

// ReturnMaterialRequestHandler godoc
// @Summary Return an issued/received material request (order cancelled)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/material-requests/{id}/return [post]
func ReturnMaterialRequestHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	r, okLoad := loadMaterialRequest(c, q, c.Param("requestId"), merchantID)
	if !okLoad {
		return
	}
	if !RequirePermissionForMerchant(c, PermInventoryStockPrepare, r.MerchantID) {
		return
	}
	switch r.Status.String {
	case "issued", "received":
	default:
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "kembali hanya dari issued/received"})
		return
	}
	var req struct {
		Reason string `json:"reason" binding:"required"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	pt, err := q.GetProcedureTaken(c.Request.Context(), r.ProcedureTakenID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if pt.Status != "cancelled" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "kembali hanya bila tindakan dibatalkan"})
		return
	}
	// FEFO allocation at the TARGET location (the stock currently sits
	// there), then transfer back target → origin.
	q2 := sqlcgen.New(TxFromContext(c))
	lines, err := q2.ListMaterialRequestLines(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	byItem := map[pgtype.UUID][]fefoTake{}
	order := []pgtype.UUID{}
	for _, line := range lines {
		unit, errU := q2.GetInventoryItemUnitByID(c.Request.Context(), line.UnitID)
		if errU != nil {
			respondInternalError(c, errU)
			return
		}
		factorMilli := int64(1000)
		if unit.Factor.Valid {
			f, errF := numericToMilli(unit.Factor)
			if errF != nil {
				respondInternalError(c, errF)
				return
			}
			factorMilli = f
		}
		qtyMilli, errQ := numericToMilli(line.Quantity)
		if errQ != nil {
			respondInternalError(c, errQ)
			return
		}
		qtyBase := new(big.Int).Div(
			new(big.Int).Mul(big.NewInt(qtyMilli), big.NewInt(factorMilli)),
			big.NewInt(1000),
		)
		takes, total, errA := allocateFEFOMilli(c.Request.Context(), q2, r.MerchantID, r.TargetLocationID, line.ItemID, qtyBase.Int64())
		if errA != nil {
			respondInternalError(c, errA)
			return
		}
		if total < qtyBase.Int64() {
			item, errI := q2.GetInventoryItemByID(c.Request.Context(), line.ItemID)
			name := line.ItemID.String()
			if errI == nil {
				name = item.Name
			}
			c.JSON(http.StatusConflict, gin.H{
				"error":   "insufficient_stock",
				"message": "stok di lokasi tujuan tidak mencukupi pengembalian",
				"data":    gin.H{"lines": []gin.H{{"item_id": line.ItemID.String(), "item_name": name, "shortage": milliStr(qtyBase.Int64() - total)}}},
			})
			return
		}
		if _, seen := byItem[line.ItemID]; !seen {
			order = append(order, line.ItemID)
		}
		byItem[line.ItemID] = append(byItem[line.ItemID], takes...)
	}
	// Transfer back per item: out at target, in at origin (G4).
	for _, itemID := range order {
		if !transferFEFOLots(c, q2, r, r.TargetLocationID, r.OriginLocationID, byItem[itemID], itemID, "Pengembalian bahan tindakan") {
			return
		}
	}
	// returned: issued_by/at dicatat ulang dengan aktor/waktu return (plan
	// Task 4: "issued_by/at diisi aktor/waktu return").
	updated, okT := transitionMaterialRequest(c, q, r, "returned", sqlcgen.UpdateMaterialRequestStatusParams{
		IssuedBy: AuthUserID(c),
		IssuedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	})
	if !okT {
		return
	}
	respondMaterialRequest(c, q, updated)
}
