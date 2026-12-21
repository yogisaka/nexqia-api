// internal/server/coldchain.go
// Cold chain API (spec 2026-10-20-inventory-17b-procurement-special-cases §7,
// migration 000083): opened containers with beyond-use dating (BUD), VVM
// stage checks, vaccine fridges and their temperature logs. Routes are
// registered here but wired from server.go in the emergency task; every
// handler runs inside the request transaction. Single-write 403 rule:
// RequirePermissionForMerchant writes the response itself, so a handler may
// call it AT MOST ONCE — membership checks go through userHasPermissionNoWrite,
// which never writes a response.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

const (
	// PermColdChainLog guards cold chain records: fridge temperature entries,
	// VVM checks and opened-container open/waste (permission
	// inventory.coldchain.log, migration 000083).
	PermColdChainLog = "inventory.coldchain.log"
	// PermEmergencyUse guards emergency kit seal lifecycle (permission
	// inventory.emergency.use, migration 000083) — used by emergency.go.
	PermEmergencyUse = "inventory.emergency.use"

	// Acceptable vaccine fridge temperature range in °C (spec §7.1): entries
	// outside +2..+8 are flagged out_of_range; quarantine stays manual.
	// Since plan 2026-12-06-gudang-p3b-api-kepatuhan T4 these are DEFAULTS
	// for new fridge rows only; range checks use the row's own limits.
	fridgeTempMin = 2.0
	fridgeTempMax = 8.0

	// Room temperature limits in °C (spec §5.5-F, D13): kind=room defaults.
	roomTempMin = 15.0
	roomTempMax = 25.0
)

// errNoBudRule marks an item without the BUD attribute needed for the chosen
// branch (spec §7.2 #1: mapped to 400 "no bud rule").
var errNoBudRule = errors.New("no bud rule")

// userHasPermissionNoWrite mirrors RequirePermissionForMerchant WITHOUT
// writing a response: it resolves the session's active role and reports
// whether it holds `code` at merchantID. Errors are returned for the caller
// to map (respondInternalError); a caller without a role simply reads false.
// Use it before the single RequirePermissionForMerchant call whenever a
// handler may pass with either of two permissions.
func userHasPermissionNoWrite(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, code string) (bool, error) {
	roleID, err := effectiveRoleID(c, q, AuthUserID(c), merchantID)
	if err != nil {
		return false, err
	}
	if !roleID.Valid {
		return false, nil
	}
	return q.UserHasPermission(c.Request.Context(), sqlcgen.UserHasPermissionParams{
		UserID: AuthUserID(c), MerchantID: merchantID, Code: code, RoleID: roleID,
	})
}

// fridgeTempOutOfRange reports whether a temperature reading falls outside
// the +2..+8 °C vaccine range (spec §7.1). Kept for the legacy unit test;
// live range checks use the per-row helper below (T4c).
func fridgeTempOutOfRange(t float64) bool {
	return fridgeTempOutOfRangeLimits(t, fridgeTempMin, fridgeTempMax)
}

// fridgeTempOutOfRangeLimits reports whether a reading falls outside the
// given per-row limits (plan 2026-12-06-gudang-p3b-api-kepatuhan T4c): each
// device is judged by its own temp_min/temp_max, inclusive bounds.
func fridgeTempOutOfRangeLimits(t, min, max float64) bool {
	return t < min || t > max
}

// computeBudAt derives the beyond-use date of an opened container (spec
// §7.2 #1): reconstituted containers follow the reconstitution rule, others
// the open rule; an item without the attribute for the chosen branch fails
// with errNoBudRule.
func computeBudAt(openedAt time.Time, reconstituted bool, openHours, reconstHours *int32) (time.Time, error) {
	hours := openHours
	if reconstituted {
		hours = reconstHours
	}
	if hours == nil {
		return time.Time{}, errNoBudRule
	}
	return openedAt.Add(time.Duration(*hours) * time.Hour), nil
}

// int4Hours maps a nullable item BUD attribute to the pure helper's input.
func int4Hours(v pgtype.Int4) *int32 {
	if !v.Valid {
		return nil
	}
	h := v.Int32
	return &h
}

// RegisterColdChainRoutes registers the cold chain endpoints under the
// authenticated router group (wired in server.go).
func RegisterColdChainRoutes(rg *gin.RouterGroup) {
	rg.POST("/merchants/:id/opened-containers", CreateOpenedContainerHandler)
	rg.GET("/merchants/:id/opened-containers", ListOpenedContainersHandler)
	rg.POST("/opened-containers/:id/waste", WasteOpenedContainerHandler)

	rg.POST("/merchants/:id/fridges", CreateFridgeHandler)
	rg.GET("/merchants/:id/fridges", ListFridgesHandler)
	rg.GET("/fridges/:id", GetFridgeHandler)
	rg.PATCH("/fridges/:id", UpdateFridgeHandler)

	rg.POST("/merchants/:id/fridge-temp-logs", CreateFridgeTempLogHandler)
	rg.GET("/merchants/:id/fridge-temp-logs", ListFridgeTempLogsHandler)

	rg.GET("/merchants/:id/vvm-logs", ListVvmLogsHandler)
}

// openedContainerJSON renders an opened container for responses. item_name /
// batch_no come from the item/lot join in the list query (amandemen 2026-10-21,
// FE panel); write handlers pass nil so the create/waste shape stays unchanged.
func openedContainerJSON(r sqlcgen.InventoryOpenedContainer, itemName, batchNo *string) gin.H {
	out := gin.H{
		"id":                 r.ID.String(),
		"merchant_id":        r.MerchantID.String(),
		"item_id":            r.ItemID.String(),
		"lot_id":             r.LotID.String(),
		"location_id":        r.LocationID.String(),
		"opened_at":          tsOrNil(r.OpenedAt),
		"reconstituted":      r.Reconstituted,
		"bud_at":             tsOrNil(r.BudAt),
		"remaining_base_qty": numericExact(r.RemainingBaseQty),
		"status":             r.Status,
		"note":               textOrNil(r.Note),
	}
	if itemName != nil {
		out["item_name"] = *itemName
	}
	if batchNo != nil {
		out["batch_no"] = *batchNo
	}
	return out
}

// vvmLogJSON renders one VVM stage check for responses.
func vvmLogJSON(r sqlcgen.InventoryVvmLog) gin.H {
	return gin.H{
		"id":                  r.ID.String(),
		"merchant_id":         r.MerchantID.String(),
		"opened_container_id": r.OpenedContainerID.String(),
		"checked_at":          tsOrNil(r.CheckedAt),
		"stage":               r.Stage,
		"checked_by":          uuidOrNil(r.CheckedBy),
		"created_at":          tsOrNil(r.CreatedAt),
	}
}

func fridgeJSON(r sqlcgen.InventoryFridge) gin.H {
	return gin.H{
		"id":           r.ID.String(),
		"merchant_id":  r.MerchantID.String(),
		"name":         r.Name,
		"location_id":  uuidOrNil(r.LocationID),
		"note":         textOrNil(r.Note),
		"is_active":    r.IsActive,
		"kind":         r.Kind,
		"temp_min":     numericExact(r.TempMin),
		"temp_max":     numericExact(r.TempMax),
		"validated_at": dateOrNil(r.ValidatedAt),
	}
}

// fridgeListJSON renders one fridge list row with the per-device compliance
// summary (plan 2026-12-06-gudang-p3b-api-kepatuhan T4d): latest reading,
// today's morning/afternoon coverage (merchant timezone), validation status.
func fridgeListJSON(r sqlcgen.ListFridgesRow) gin.H {
	out := fridgeJSON(sqlcgen.InventoryFridge{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID, Name: r.Name,
		LocationID: r.LocationID, Note: r.Note, IsActive: r.IsActive,
		CreatedAt: r.CreatedAt, CreatedBy: r.CreatedBy, UpdatedAt: r.UpdatedAt,
		UpdatedBy: r.UpdatedBy, Kind: r.Kind, TempMin: r.TempMin,
		TempMax: r.TempMax, ValidatedAt: r.ValidatedAt,
	})
	out["location_name"] = textOrNil(r.LocationName)
	out["last_logged_at"] = tsOrNil(r.LastLoggedAt)
	out["last_temperature"] = numericExactOrNil(r.LastTemperature)
	out["logged_morning"] = r.LoggedMorning
	out["logged_afternoon"] = r.LoggedAfternoon
	// NULL validated_at (NULL-safe comparison) counts as overdue per contract.
	out["validation_overdue"] = !r.ValidationOverdue.Valid || r.ValidationOverdue.Bool
	return out
}

// fridgeListPagedJSON maps the paged fridge row (identical columns) onto the
// shared renderer.
func fridgeListPagedJSON(r sqlcgen.ListFridgesPagedRow) gin.H {
	return fridgeListJSON(sqlcgen.ListFridgesRow{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID, Name: r.Name,
		LocationID: r.LocationID, Note: r.Note, IsActive: r.IsActive,
		CreatedAt: r.CreatedAt, CreatedBy: r.CreatedBy, UpdatedAt: r.UpdatedAt,
		UpdatedBy: r.UpdatedBy, Kind: r.Kind, TempMin: r.TempMin,
		TempMax: r.TempMax, ValidatedAt: r.ValidatedAt, LocationName: r.LocationName,
		LastLoggedAt: r.LastLoggedAt, LastTemperature: r.LastTemperature,
		LoggedMorning: r.LoggedMorning, LoggedAfternoon: r.LoggedAfternoon,
		ValidationOverdue: r.ValidationOverdue,
	})
}

// fridgeTempLogJSON renders one temperature entry; out_of_range is computed
// server-side from the numeric reading against the owning fridge's per-row
// limits (spec §7.1, plan 2026-12-06-gudang-p3b-api-kepatuhan T4c).
func fridgeTempLogJSON(r sqlcgen.InventoryFridgeTempLog, min, max float64) gin.H {
	out := gin.H{
		"id":          r.ID.String(),
		"merchant_id": r.MerchantID.String(),
		"fridge_id":   r.FridgeID.String(),
		"logged_at":   tsOrNil(r.LoggedAt),
		"temperature": numericExact(r.Temperature),
		"taken_by":    uuidOrNil(r.TakenBy),
		"note":        textOrNil(r.Note),
	}
	if f, err := strconv.ParseFloat(numericExact(r.Temperature), 64); err == nil {
		out["out_of_range"] = fridgeTempOutOfRangeLimits(f, min, max)
	}
	return out
}

// fridgeTempLogListJSON renders one list row: the base entry plus the
// acknowledged flag, the handler's name (T4d2) and per-row range judgment.
func fridgeTempLogListJSON(r sqlcgen.ListFridgeTempLogsRow) gin.H {
	out := fridgeTempLogJSON(sqlcgen.InventoryFridgeTempLog{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID,
		FridgeID: r.FridgeID, LoggedAt: r.LoggedAt, Temperature: r.Temperature,
		TakenBy: r.TakenBy, Note: r.Note, CreatedAt: r.CreatedAt,
	}, numericFloat(r.TempMin), numericFloat(r.TempMax))
	out["acknowledged"] = r.Acknowledged
	out["created_by_name"] = r.CreatedByName
	return out
}

// fridgeTempLogPagedJSON maps the paged log row (identical columns) onto the
// shared renderer.
func fridgeTempLogPagedJSON(r sqlcgen.ListFridgeTempLogsPagedRow) gin.H {
	return fridgeTempLogListJSON(sqlcgen.ListFridgeTempLogsRow{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID,
		FridgeID: r.FridgeID, LoggedAt: r.LoggedAt, Temperature: r.Temperature,
		TakenBy: r.TakenBy, Note: r.Note, CreatedAt: r.CreatedAt,
		Acknowledged: r.Acknowledged, CreatedByName: r.CreatedByName,
		TempMin: r.TempMin, TempMax: r.TempMax,
	})
}

// §7.2 #1 — opened containers with BUD.

type openedContainerRequest struct {
	ItemID           string `json:"item_id" binding:"required"`
	LotID            string `json:"lot_id" binding:"required"`
	LocationID       string `json:"location_id" binding:"required"`
	OpenedAt         string `json:"opened_at" binding:"required"`
	Reconstituted    bool   `json:"reconstituted"`
	RemainingBaseQty string `json:"remaining_base_qty" binding:"required"`
	Note             string `json:"note"`
}

// CreateOpenedContainerHandler godoc
// @Summary Open a multidose vial and stamp its beyond-use date (no balance change)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body openedContainerRequest true "Opened container"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /merchants/{id}/opened-containers [post]
func CreateOpenedContainerHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermColdChainLog, merchantID) {
		return
	}
	var req openedContainerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	itemID, okI := parseUUID(req.ItemID)
	lotID, okL := parseUUID(req.LotID)
	locID, okR := parseUUID(req.LocationID)
	if !okI || !okL || !okR {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reference"})
		return
	}
	openedAt, err := time.Parse(time.RFC3339, req.OpenedAt)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid opened_at"})
		return
	}
	qty, err := parseNumeric(req.RemainingBaseQty)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid quantity"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	item, err := q.GetInventoryItemByID(c.Request.Context(), itemID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "item not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	budAt, err := computeBudAt(openedAt, req.Reconstituted,
		int4Hours(item.BudAfterOpenHours), int4Hours(item.BudAfterReconstitutionHours))
	if errors.Is(err, errNoBudRule) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no bud rule"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if _, ok := loadMerchantRoom(c, q, locID, merchantID); !ok {
		return
	}
	container, err := q.InsertOpenedContainer(c.Request.Context(), sqlcgen.InsertOpenedContainerParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		ItemID: itemID, LotID: lotID, LocationID: locID,
		OpenedAt:         pgtype.Timestamptz{Time: openedAt, Valid: true},
		Reconstituted:    req.Reconstituted,
		BudAt:            pgtype.Timestamptz{Time: budAt, Valid: true},
		RemainingBaseQty: qty,
		Note:             nargText(&req.Note),
		CreatedBy:        AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// The vial is still an asset: NO balance move is written here (spec §7.2 #1).
	c.JSON(http.StatusCreated, gin.H{"data": openedContainerJSON(container, nil, nil), "meta": gin.H{}})
}

// ListOpenedContainersHandler godoc
// @Summary List the merchant's opened containers (optionally by status, BUD order)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param status query string false "Filter by status (open|finished|expired|wasted)"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/opened-containers [get]
func ListOpenedContainersHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Single-write 403: cold chain members pass without any response write;
	// non-members get exactly one RequirePermissionForMerchant attempt.
	has, err := userHasPermissionNoWrite(c, q, merchantID, PermColdChainLog)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !has && !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	rows, err := q.ListOpenedContainers(c.Request.Context(), sqlcgen.ListOpenedContainersParams{
		MerchantID: merchantID,
		Status:     optTextValue(c.Query("status")),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, openedContainerJSON(r.InventoryOpenedContainer, &r.ItemName, &r.BatchNo))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

type wasteOpenedContainerRequest struct {
	Reason string `json:"reason"`
}

// WasteOpenedContainerHandler godoc
// @Summary Waste an open container: one negative issue move plus status wasted
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Opened container UUID"
// @Param request body wasteOpenedContainerRequest true "Reason"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /opened-containers/{id}/waste [post]
func WasteOpenedContainerHandler(c *gin.Context) {
	containerID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	container, err := q.GetOpenedContainerByID(c.Request.Context(), containerID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "container not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !RequirePermissionForMerchant(c, PermColdChainLog, container.MerchantID) {
		return
	}
	var req wasteOpenedContainerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason required"})
		return
	}
	// Only an OPEN container may be wasted; an expired BUD is exactly the
	// case waste exists for, so the date is NOT a guard here (spec §7.2 #1).
	if container.Status != "open" {
		c.JSON(http.StatusConflict, gin.H{"error": "container not open"})
		return
	}
	txTime, err := q.TransactionTime(c.Request.Context())
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Waste = the remaining quantity leaves the balance through the locked
	// ledger as one negative issue referencing the container.
	if _, err := issueStock(c.Request.Context(), q, container.MerchantID, container.CompanyID, AuthUserID(c),
		container.LocationID, container.ItemID, container.RemainingBaseQty, txTime.Time,
		stockRef{RefType: "opened_container", RefID: container.ID}, pgtype.UUID{}, ""); err != nil {
		if !respondStockError(c, err) {
			respondInternalError(c, err)
		}
		return
	}
	wasted, err := q.SetOpenedContainerStatus(c.Request.Context(), sqlcgen.SetOpenedContainerStatusParams{
		ID: container.ID, Status: "wasted", UpdatedBy: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": openedContainerJSON(wasted, nil, nil), "meta": gin.H{}})
}

// §7.2 #3 — fridges.

type fridgeRequest struct {
	Name        string   `json:"name" binding:"required"`
	LocationID  *string  `json:"location_id"`
	Note        *string  `json:"note"`
	IsActive    *bool    `json:"is_active"`
	Kind        *string  `json:"kind"`
	TempMin     *float64 `json:"temp_min"`
	TempMax     *float64 `json:"temp_max"`
	ValidatedAt *string  `json:"validated_at"`
}

// fridgePatchRequest is the Merge Patch (RFC 7396, D15) body of
// PATCH /fridges/:id: every field is optional; location_id / note /
// validated_at accept null to clear, the rest must not be null.
type fridgePatchRequest struct {
	Name        *string  `json:"name"`
	LocationID  *string  `json:"location_id"`
	Note        *string  `json:"note"`
	IsActive    *bool    `json:"is_active"`
	Kind        *string  `json:"kind"`
	TempMin     *float64 `json:"temp_min"`
	TempMax     *float64 `json:"temp_max"`
	ValidatedAt *string  `json:"validated_at"`
}

// defaultFridgeLimits returns the default temp range for a device kind
// (spec §5.5-F): fridge 2..8, room 15..25.
func defaultFridgeLimits(kind string) (float64, float64) {
	if kind == "room" {
		return roomTempMin, roomTempMax
	}
	return fridgeTempMin, fridgeTempMax
}

// parseFridgeKind validates the device kind (default fridge) and returns the
// per-field error key kind on failure.
func parseFridgeKind(c *gin.Context, kind string) (string, bool) {
	if kind != "fridge" && kind != "room" {
		fieldErr(c, "validation_failed", "kind", "Jenis harus fridge atau room")
		return "", false
	}
	return kind, true
}

// parseValidatedAt parses the YYYY-MM-DD validation date (null/empty = NULL).
func parseValidatedAt(c *gin.Context, raw *string) (pgtype.Date, bool) {
	if raw == nil || *raw == "" {
		return pgtype.Date{}, true
	}
	parsed, err := time.Parse("2006-01-02", *raw)
	if err != nil {
		fieldErr(c, "validation_failed", "validated_at", "Format tanggal validasi harus YYYY-MM-DD")
		return pgtype.Date{}, false
	}
	return pgtype.Date{Time: parsed, Valid: true}, true
}

// CreateFridgeHandler godoc
// @Summary Register a vaccine fridge
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body fridgeRequest true "Fridge"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /merchants/{id}/fridges [post]
func CreateFridgeHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermColdChainLog, merchantID) {
		return
	}
	var req fridgeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	kind := "fridge"
	if req.Kind != nil && *req.Kind != "" {
		kind = *req.Kind
	}
	if _, ok := parseFridgeKind(c, kind); !ok {
		return
	}
	// Per-row limits (T4a): explicit values win, otherwise the kind default.
	min, max := defaultFridgeLimits(kind)
	if req.TempMin != nil {
		min = *req.TempMin
	}
	if req.TempMax != nil {
		max = *req.TempMax
	}
	if min >= max {
		fieldErr(c, "validation_failed", "temp_max", "Batas atas harus lebih besar dari batas bawah")
		return
	}
	validatedAt, okV := parseValidatedAt(c, req.ValidatedAt)
	if !okV {
		return
	}
	var locID pgtype.UUID
	if req.LocationID != nil && *req.LocationID != "" {
		var okL bool
		if locID, okL = parseUUID(*req.LocationID); !okL {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid location_id"})
			return
		}
	}
	q := sqlcgen.New(TxFromContext(c))
	if locID.Valid {
		if _, ok := loadMerchantRoom(c, q, locID, merchantID); !ok {
			return
		}
	}
	minNum, errMin := parseNumeric(strconv.FormatFloat(min, 'f', -1, 64))
	maxNum, errMax := parseNumeric(strconv.FormatFloat(max, 'f', -1, 64))
	if errMin != nil || errMax != nil {
		respondInternalError(c, errors.Join(errMin, errMax))
		return
	}
	fridge, err := q.InsertFridge(c.Request.Context(), sqlcgen.InsertFridgeParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		Name: req.Name, LocationID: locID, Note: nargText(req.Note),
		IsActive: nargBool(req.IsActive), CreatedBy: AuthUserID(c),
		Kind: kind, TempMin: minNum, TempMax: maxNum, ValidatedAt: validatedAt,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": fridgeJSON(fridge), "meta": gin.H{}})
}

// ListFridgesHandler godoc
// @Summary List the merchant's vaccine fridges
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/fridges [get]
func ListFridgesHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	// Dual-shape (plan 2026-12-05-gudang-p1a-api-list-stok Task 5): no
	// limit/offset → the legacy response, unchanged.
	if c.Query("limit") == "" && c.Query("offset") == "" {
		fridgesLegacy(c, merchantID)
		return
	}
	fridgesPaged(c, merchantID)
}

// fridgeListScope resolves the merchant-local "today" bounds and the
// validation-overdue cutoff (today − fridge_validation_months) shared by
// both fridge list shapes (plan 2026-12-06-gudang-p3b-api-kepatuhan T4d).
func fridgeListScope(ctx context.Context, q *sqlcgen.Queries, merchantID, companyID pgtype.UUID) (pgtype.Timestamptz, pgtype.Date, error) {
	loc, errL := merchantLocation(ctx, q, merchantID)
	if errL != nil {
		loc, _ = time.LoadLocation(defaultMerchantTimezone)
	}
	ts, errT := q.TransactionTime(ctx)
	if errT != nil {
		return pgtype.Timestamptz{}, pgtype.Date{}, errT
	}
	dayStart := localDayStart(ts.Time, loc)
	setting, errS := q.GetOrCreateMerchantSettingFull(ctx, sqlcgen.GetOrCreateMerchantSettingFullParams{
		MerchantID: merchantID, CompanyID: companyID,
	})
	if errS != nil {
		return pgtype.Timestamptz{}, pgtype.Date{}, errS
	}
	cutoff := pgtype.Date{Time: dayStart.AddDate(0, -int(setting.FridgeValidationMonths), 0), Valid: true}
	return pgtype.Timestamptz{Time: dayStart, Valid: true}, cutoff, nil
}

// fridgesLegacy is the pre-r4 fridge list response (legacy shape kept
// byte-compatible; additive-only rollout).
func fridgesLegacy(c *gin.Context, merchantID pgtype.UUID) {
	if !RequirePermissionForMerchant(c, PermColdChainLog, merchantID) {
		return
	}
	ctx := c.Request.Context()
	q := sqlcgen.New(TxFromContext(c))
	dayStart, cutoff, errS := fridgeListScope(ctx, q, merchantID, AuthCompanyID(c))
	if errS != nil {
		respondInternalError(c, errS)
		return
	}
	rows, err := q.ListFridges(ctx, sqlcgen.ListFridgesParams{
		MerchantID: merchantID, DayStart: dayStart, OverdueCutoff: cutoff,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, fridgeListJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// fridgesPaged is the envelope mode: name search + limit/offset + total.
// Single-write 403: cold chain members pass without any response write;
// non-members get exactly one RequirePermissionForMerchant(PermStockView)
// attempt.
func fridgesPaged(c *gin.Context, merchantID pgtype.UUID) {
	ctx := c.Request.Context()
	q := sqlcgen.New(TxFromContext(c))
	has, err := userHasPermissionNoWrite(c, q, merchantID, PermColdChainLog)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !has && !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	limit, offset := paginationParamsDefault(c, 20)
	// kind/warning are optional additive filters (plan
	// 2026-12-21-coldchain-monitoring-tabel Task 1); empty = no filter.
	kind := nargQueryText(c, "kind")
	warning := nargQueryText(c, "warning")
	switch warning.String {
	case "", "out_range", "unlogged_today", "validation_overdue", "any":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid warning"})
		return
	}
	filter := sqlcgen.CountFridgesParams{
		MerchantID: merchantID,
		Q:          nargQueryText(c, "q"),
		Kind:       kind,
		Warning:    warning,
	}
	dayStart, cutoff, errS := fridgeListScope(ctx, q, merchantID, AuthCompanyID(c))
	if errS != nil {
		respondInternalError(c, errS)
		return
	}
	// The count query evaluates the same aggregate expressions as the list
	// (validation_overdue cutoff, unlogged_today day bounds) — it needs the
	// same scope values, otherwise NULL bounds miscount warning totals.
	filter.DayStart = dayStart
	filter.OverdueCutoff = cutoff
	rows, err := q.ListFridgesPaged(ctx, sqlcgen.ListFridgesPagedParams{
		MerchantID:    filter.MerchantID,
		Q:             filter.Q,
		Kind:          filter.Kind,
		Warning:       filter.Warning,
		DayStart:      dayStart,
		OverdueCutoff: cutoff,
		Limit:         pgtype.Int4{Int32: limit, Valid: true},
		Offset:        pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountFridges(c.Request.Context(), filter)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, fridgeListPagedJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// GetFridgeHandler godoc
// @Summary Read one vaccine fridge
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Fridge UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /fridges/{id} [get]
func GetFridgeHandler(c *gin.Context) {
	fridgeID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	fridge, err := q.GetFridgeByID(c.Request.Context(), fridgeID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "fridge not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Same fallback as fridgesPaged (:699): view-only stock users can read
	// one fridge (detail page, AC-5 2026-12-21-coldchain-monitoring-tabel).
	has, errPerm := userHasPermissionNoWrite(c, q, fridge.MerchantID, PermColdChainLog)
	if errPerm != nil {
		respondInternalError(c, errPerm)
		return
	}
	if !has && !RequirePermissionForMerchant(c, PermStockView, fridge.MerchantID) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": fridgeJSON(fridge), "meta": gin.H{}})
}

// UpdateFridgeHandler godoc
// @Summary Update a vaccine fridge (partial)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Fridge UUID"
// @Param request body fridgeRequest true "Fridge fields"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /fridges/{id} [patch]
func UpdateFridgeHandler(c *gin.Context) {
	fridgeID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	fridge, err := q.GetFridgeByID(c.Request.Context(), fridgeID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "fridge not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !RequirePermissionForMerchant(c, PermColdChainLog, fridge.MerchantID) {
		return
	}
	// Merge Patch (RFC 7396, D15): pointer fields distinguish "absent" (keep)
	// from "null" (clear, only for the registered clearable fields) and
	// "value" (set). Plan 2026-12-06-gudang-p3b-api-kepatuhan T4b.
	raw, errR := c.GetRawData()
	if errR != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errR.Error()})
		return
	}
	var req fridgePatchRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawFields); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	clearable := map[string]bool{"location_id": true, "note": true, "validated_at": true}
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
	setFlag := func(k string) bool { _, ok := rawFields[k]; return ok }
	if req.Kind != nil {
		if _, ok := parseFridgeKind(c, *req.Kind); !ok {
			return
		}
	}
	if req.TempMin != nil && req.TempMax != nil && *req.TempMin >= *req.TempMax {
		fieldErr(c, "validation_failed", "temp_max", "Batas atas harus lebih besar dari batas bawah")
		return
	}
	validatedAt, okV := parseValidatedAt(c, req.ValidatedAt)
	if !okV {
		return
	}
	params := sqlcgen.UpdateFridgeParams{ID: fridgeID, UpdatedBy: AuthUserID(c)}
	if setFlag("name") && req.Name != nil {
		params.NameSet = true
		params.Name = *req.Name
	}
	if setFlag("location_id") {
		params.LocationIDSet = true
		if req.LocationID != nil && *req.LocationID != "" {
			var okL bool
			if params.LocationID, okL = parseUUID(*req.LocationID); !okL {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid location_id"})
				return
			}
			if _, ok := loadMerchantRoom(c, q, params.LocationID, fridge.MerchantID); !ok {
				return
			}
		}
	}
	if setFlag("note") {
		params.NoteSet = true
		params.Note = nargText(req.Note)
	}
	if setFlag("is_active") && req.IsActive != nil {
		params.IsActiveSet = true
		params.IsActive = *req.IsActive
	}
	if setFlag("kind") && req.Kind != nil {
		params.KindSet = true
		params.Kind = *req.Kind
	}
	if setFlag("temp_min") && req.TempMin != nil {
		num, errN := parseNumeric(strconv.FormatFloat(*req.TempMin, 'f', -1, 64))
		if errN != nil {
			respondInternalError(c, errN)
			return
		}
		params.TempMinSet = true
		params.TempMin = num
	}
	if setFlag("temp_max") && req.TempMax != nil {
		num, errN := parseNumeric(strconv.FormatFloat(*req.TempMax, 'f', -1, 64))
		if errN != nil {
			respondInternalError(c, errN)
			return
		}
		params.TempMaxSet = true
		params.TempMax = num
	}
	if setFlag("validated_at") {
		params.ValidatedAtSet = true
		params.ValidatedAt = validatedAt
	}
	updated, err := q.UpdateFridge(c.Request.Context(), params)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": fridgeJSON(updated), "meta": gin.H{}})
}

// §7.2 #3 — temperature logs.

type fridgeTempLogRequest struct {
	FridgeID    string  `json:"fridge_id" binding:"required"`
	LoggedAt    string  `json:"logged_at"`
	Temperature string  `json:"temperature" binding:"required"`
	Note        *string `json:"note"`
}

// CreateFridgeTempLogHandler godoc
// @Summary Record a fridge temperature reading (flagged outside +2..+8 °C)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param request body fridgeTempLogRequest true "Reading"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/fridge-temp-logs [post]
func CreateFridgeTempLogHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermColdChainLog, merchantID) {
		return
	}
	var req fridgeTempLogRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	fridgeID, okF := parseUUID(req.FridgeID)
	if !okF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid fridge_id"})
		return
	}
	temperature, err := parseNumeric(req.Temperature)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid temperature"})
		return
	}
	if _, errF := strconv.ParseFloat(strings.TrimSpace(req.Temperature), 64); errF != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid temperature"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	loggedAt, errT := q.TransactionTime(c.Request.Context())
	if errT != nil {
		respondInternalError(c, errT)
		return
	}
	if req.LoggedAt != "" {
		parsed, errP := time.Parse(time.RFC3339, req.LoggedAt)
		if errP != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid logged_at"})
			return
		}
		loggedAt = pgtype.Timestamptz{Time: parsed, Valid: true}
	}
	fridge, err := q.GetFridgeByID(c.Request.Context(), fridgeID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && fridge.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "fridge not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	entry, err := q.InsertFridgeTempLog(c.Request.Context(), sqlcgen.InsertFridgeTempLogParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		FridgeID: fridgeID, LoggedAt: loggedAt, Temperature: temperature,
		TakenBy: AuthUserID(c), Note: nargText(req.Note),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// out_of_range follows the owning fridge's per-row limits (T4c) and is
	// already set inside fridgeTempLogJSON.
	data := fridgeTempLogJSON(entry, numericFloat(fridge.TempMin), numericFloat(fridge.TempMax))
	c.JSON(http.StatusCreated, gin.H{"data": data, "meta": gin.H{}})
}

// ListFridgeTempLogsHandler godoc
// @Summary List fridge temperature readings (date range, newest first)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param from query string false "From date YYYY-MM-DD (inclusive)"
// @Param to query string false "To date YYYY-MM-DD (inclusive)"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/fridge-temp-logs [get]
func ListFridgeTempLogsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	// Dual-shape (plan 2026-12-05-gudang-p1a-api-list-stok Task 5): no
	// limit/offset → the legacy response, unchanged.
	if c.Query("limit") == "" && c.Query("offset") == "" {
		fridgeTempLogsLegacy(c, merchantID)
		return
	}
	fridgeTempLogsPaged(c, merchantID)
}

// fridgeTempLogsLegacy is the pre-r4 temperature log list response (legacy
// shape kept byte-compatible; additive-only rollout).
func fridgeTempLogsLegacy(c *gin.Context, merchantID pgtype.UUID) {
	q := sqlcgen.New(TxFromContext(c))
	// Single-write 403: cold chain members pass without any response write;
	// non-members get exactly one RequirePermissionForMerchant attempt.
	has, err := userHasPermissionNoWrite(c, q, merchantID, PermColdChainLog)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !has && !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	params := sqlcgen.ListFridgeTempLogsParams{MerchantID: merchantID}
	if raw := c.Query("from"); raw != "" {
		d, okD := parseDateStr(raw)
		if !okD {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid date range"})
			return
		}
		params.FromDate = d
	}
	if raw := c.Query("to"); raw != "" {
		d, okD := parseDateStr(raw)
		if !okD {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid date range"})
			return
		}
		params.ToDate = d
	}
	rows, err := q.ListFridgeTempLogs(c.Request.Context(), params)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, fridgeTempLogListJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// fridgeTempLogsPaged is the envelope mode: fridge_id + date_from/date_to
// (YYYY-MM-DD, bounds computed in the merchant timezone) + limit/offset +
// total. Single-write 403 same as the legacy branch.
func fridgeTempLogsPaged(c *gin.Context, merchantID pgtype.UUID) {
	ctx := c.Request.Context()
	q := sqlcgen.New(TxFromContext(c))
	has, err := userHasPermissionNoWrite(c, q, merchantID, PermColdChainLog)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !has && !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	limit, offset := paginationParamsDefault(c, 20)
	filter := sqlcgen.CountFridgeTempLogsParams{MerchantID: merchantID}
	if raw := c.Query("fridge_id"); raw != "" {
		id, okF := parseUUID(raw)
		if !okF {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return
		}
		filter.FridgeID = id
	}
	// Day bounds in the merchant timezone (merchantLocation, merchant_day.go):
	// from = local midnight, to = local midnight of the day AFTER date_to.
	loc, errL := merchantLocation(ctx, q, merchantID)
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
	filter.FromTs = fromTs
	filter.ToTs = toTs
	rows, err := q.ListFridgeTempLogsPaged(ctx, sqlcgen.ListFridgeTempLogsPagedParams{
		MerchantID: filter.MerchantID,
		FridgeID:   filter.FridgeID,
		FromTs:     filter.FromTs,
		ToTs:       filter.ToTs,
		Limit:      pgtype.Int4{Int32: limit, Valid: true},
		Offset:     pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountFridgeTempLogs(ctx, filter)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, fridgeTempLogPagedJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

// §7.2 #2 — VVM stage log history (read-only, amandemen 2026-10-21).

// ListVvmLogsHandler godoc
// @Summary List VVM stage checks (newest first, optional lot filter, paginated)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param lot_id query string false "Filter by the container's lot UUID"
// @Param limit query int false "Page size (default 50, max 200)"
// @Param offset query int false "Page offset (default 0)"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/vvm-logs [get]
func ListVvmLogsHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Single-write 403: cold chain members pass without any response write;
	// non-members get exactly one RequirePermissionForMerchant attempt.
	has, err := userHasPermissionNoWrite(c, q, merchantID, PermColdChainLog)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !has && !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	params := sqlcgen.ListVvmLogsParams{MerchantID: merchantID, RowLimit: 50}
	if raw := c.Query("lot_id"); raw != "" {
		lotID, okL := parseUUID(raw)
		if !okL {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid lot_id"})
			return
		}
		params.LotID = lotID
	}
	if raw := c.Query("limit"); raw != "" {
		n, errL := strconv.Atoi(raw)
		if errL != nil || n < 1 || n > 200 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit"})
			return
		}
		params.RowLimit = int32(n)
	}
	if raw := c.Query("offset"); raw != "" {
		n, errO := strconv.Atoi(raw)
		if errO != nil || n < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid offset"})
			return
		}
		params.RowOffset = int32(n)
	}
	rows, err := q.ListVvmLogs(c.Request.Context(), params)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, vvmLogJSON(r))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}
