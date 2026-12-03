// internal/server/procedure.go
// CPPT Tab Tindakan core handlers (plan
// 2026-12-03-cppt-tindakan-consent-api Task 2, spec
// 2026-12-03-cppt-tindakan-consent-design §5.2–§5.4, §6):
// request → start → complete, cancel, emergency override, PATCH, and the
// combined exec+SOAP read-model list. Material/finding/photo routes are
// Task 3 (registerProcedureExtraRoutes).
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
	"github.com/yogisaka/nexqia-api/internal/storage"
)

// Permission codes (migration 000116 §F, UUID …0060/61/62).
const (
	PermClinicalProcedureView    = "clinical.procedure.view"
	PermClinicalProcedureRequest = "clinical.procedure.request"
	PermClinicalProcedurePerform = "clinical.procedure.perform"
)

// RegisterProcedureRoutes wires the core procedure endpoints (plan kontrak)
// plus the Task 3 extra routes (material/finding/photo — registerProcedureExtraRoutes).
func RegisterProcedureRoutes(rg *gin.RouterGroup, store storage.ObjectStorage) {
	rg.GET("/admissions/:id/procedures", AccessLog("procedure", "view", "id"), ListProceduresHandler)
	rg.POST("/admissions/:id/procedures", CreateProcedureRequestHandler)
	rg.POST("/procedures/:id/start", StartProcedureHandler)
	rg.POST("/procedures/:id/complete", CompleteProcedureHandler)
	rg.POST("/procedures/:id/cancel", CancelProcedureHandler)
	rg.POST("/procedures/:id/emergency-override", EmergencyOverrideProcedureHandler)
	rg.PATCH("/procedures/:id", PatchProcedureHandler)
	registerProcedureExtraRoutes(rg, store)
}

// ── DTO helpers (spec §6 ProcedureDTO, snake_case) ────────────────────────

// procedureChildren is the batched list enrichment (materials/findings/photos)
// keyed by procedure id; single-procedure responses reuse the same shape.
type procedureChildren struct {
	materials map[pgtype.UUID][]gin.H
	findings  map[pgtype.UUID][]gin.H
	photos    map[pgtype.UUID][]gin.H
}

func newProcedureChildren() procedureChildren {
	return procedureChildren{
		materials: map[pgtype.UUID][]gin.H{},
		findings:  map[pgtype.UUID][]gin.H{},
		photos:    map[pgtype.UUID][]gin.H{},
	}
}

// procedureConsentStatus derives none|draft|signed (spec §5.4).
func procedureConsentStatus(signed, anyConsent bool) string {
	switch {
	case signed:
		return "signed"
	case anyConsent:
		return "draft"
	default:
		return "none"
	}
}

func procedureUserJSON(ctx context.Context, q *sqlcgen.Queries, id pgtype.UUID) any {
	if !id.Valid {
		return nil
	}
	name, err := q.GetUserDisplayName(ctx, id)
	if err != nil {
		name = ""
	}
	return gin.H{"id": id.String(), "name": name}
}

func procedureMaterialJSON(m sqlcgen.ListMaterialsByProcedureIDsRow) gin.H {
	var unit any
	if m.UnitCode.Valid {
		unit = m.UnitCode.String
	}
	var loc any
	if m.LocationID.Valid {
		loc = gin.H{"id": uuidJSON(m.LocationID), "name": m.LocationName.String}
	}
	return gin.H{
		"id":         uuidJSON(m.ID),
		"item":       gin.H{"id": uuidJSON(m.ItemID), "name": m.ItemName, "unit": unit},
		"qty":        numericJSON(m.QtyInput),
		"unit_cost":  numericJSON(m.UnitCost),
		"line_total": m.LineTotal,
		"location":   loc,
	}
}

// procedureRowTaken maps the batched read-model row onto the table struct
// consumed by procedureItemJSON (sqlc flattens `p.*` + joins into one Row).
func procedureRowTaken(r sqlcgen.ListProceduresByAdmissionRow) sqlcgen.ClinicalProcedureTaken {
	return sqlcgen.ClinicalProcedureTaken{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID,
		AdmissionID: r.AdmissionID, Status: r.Status, ServiceItemID: r.ServiceItemID,
		ProcedureConceptID: r.ProcedureConceptID, RequestedBy: r.RequestedBy,
		RequestedAt: r.RequestedAt, PerformedBy: r.PerformedBy,
		StartedAt: r.StartedAt, PerformedAt: r.PerformedAt, Cito: r.Cito,
		Note: r.Note, CancelReason: r.CancelReason, ResultNote: r.ResultNote,
		EmergencyOverrideAt: r.EmergencyOverrideAt, TarifSnapshot: r.TarifSnapshot,
		CreatedBy: r.CreatedBy,
	}
}

// procedureItemJSON renders one exec ProcedureDTO (spec §6).
func procedureItemJSON(ctx context.Context, q *sqlcgen.Queries, p sqlcgen.ClinicalProcedureTaken,
	itemName string, conceptCode, conceptDisplay pgtype.Text, requiresConsent bool,
	consentStatus string, ch procedureChildren) gin.H {
	var concept any
	if p.ProcedureConceptID.Valid {
		concept = gin.H{"code": conceptCode.String, "display": conceptDisplay.String}
	}
	return gin.H{
		"id":                 uuidJSON(p.ID),
		"source":             "exec",
		"status":             p.Status,
		"cito":               p.Cito,
		"note":               textJSON(p.Note),
		"cancel_reason":      textJSON(p.CancelReason),
		"result_note":        textJSON(p.ResultNote),
		"requires_consent":   requiresConsent,
		"consent_status":     consentStatus,
		"emergency_override": p.EmergencyOverrideAt.Valid,
		"service_item": gin.H{
			"id":                uuidJSON(p.ServiceItemID),
			"name":              itemName,
			"procedure_concept": concept,
		},
		"tarif_snapshot": textJSON(p.TarifSnapshot),
		"requested_by":   procedureUserJSON(ctx, q, p.RequestedBy),
		"requested_at":   tsJSON(p.RequestedAt),
		"performed_by":   procedureUserJSON(ctx, q, p.PerformedBy),
		"performed_at":   tsJSON(p.PerformedAt),
		"started_at":     tsJSON(p.StartedAt),
		"materials":      ch.materials[p.ID],
		"findings":       ch.findings[p.ID],
		"photos":         ch.photos[p.ID],
	}
}

// loadEnrichment runs the batched per-procedure child queries.
func loadEnrichment(ctx context.Context, q *sqlcgen.Queries, ids []pgtype.UUID) (procedureChildren, error) {
	ch := newProcedureChildren()
	if len(ids) == 0 {
		return ch, nil
	}
	mats, err := q.ListMaterialsByProcedureIDs(ctx, ids)
	if err != nil {
		return ch, err
	}
	for _, m := range mats {
		ch.materials[m.ProcedureTakenID] = append(ch.materials[m.ProcedureTakenID], procedureMaterialJSON(m))
	}
	finds, err := q.ListFindingsByProcedureIDs(ctx, ids)
	if err != nil {
		return ch, err
	}
	for _, f := range finds {
		ch.findings[f.ProcedureTakenID] = append(ch.findings[f.ProcedureTakenID], gin.H{
			"id": uuidJSON(f.ID), "note": textJSON(f.FindingText), "created_at": tsJSON(f.CreatedAt),
		})
	}
	photos, err := q.ListProcedurePhotos(ctx, ids)
	if err != nil {
		return ch, err
	}
	for _, ph := range photos {
		ch.photos[ph.OwnerID] = append(ch.photos[ph.OwnerID], gin.H{
			"id": uuidJSON(ph.MediaID), "url": ph.StorageKey,
		})
	}
	return ch, nil
}

// procedureSingleDTO renders the ProcedureDTO for one procedure (action
// responses): service item, consent status and children in a few reads.
func procedureSingleDTO(ctx context.Context, q *sqlcgen.Queries, p sqlcgen.ClinicalProcedureTaken) (gin.H, error) {
	si, err := q.GetServiceItemByID(ctx, p.ServiceItemID)
	if err != nil {
		return nil, err
	}
	var conceptCode, conceptDisplay pgtype.Text
	if si.ProcedureConceptID.Valid {
		cc, err := q.GetConceptCodeDisplay(ctx, si.ProcedureConceptID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			conceptCode = pgtype.Text{String: cc.Code, Valid: true}
			conceptDisplay = pgtype.Text{String: cc.Display, Valid: true}
		}
	}
	signed, err := q.ProcedureHasSignedConsent(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	anyConsent, err := q.ProcedureHasAnyConsent(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	ch, err := loadEnrichment(ctx, q, []pgtype.UUID{p.ID})
	if err != nil {
		return nil, err
	}
	return procedureItemJSON(ctx, q, p, si.Name, conceptCode, conceptDisplay,
		si.RequiresConsent, procedureConsentStatus(signed, anyConsent), ch), nil
}

// consentStatusMap batches consent statuses for the list read-model.
func consentStatusMap(ctx context.Context, q *sqlcgen.Queries, ids []pgtype.UUID) (map[pgtype.UUID]string, error) {
	out := map[pgtype.UUID]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListProcedureConsentStatuses(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.ProcedureTakenID] = procedureConsentStatus(r.HasSigned, r.HasAny)
	}
	return out, nil
}

// ── Shared handler helpers ────────────────────────────────────────────────

// parseRFC3339Ptr parses an optional RFC3339 body timestamp.
func parseRFC3339Ptr(s string) (pgtype.Timestamptz, bool) {
	if s == "" {
		return pgtype.Timestamptz{}, true
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return pgtype.Timestamptz{}, false
	}
	return pgtype.Timestamptz{Time: t, Valid: true}, true
}

// loadProcedure fetches (optionally FOR UPDATE) the procedure row; writes the
// 404 not_found response itself and returns ok=false.
func loadProcedure(c *gin.Context, q *sqlcgen.Queries, id pgtype.UUID, forUpdate bool) (sqlcgen.ClinicalProcedureTaken, bool) {
	var (
		p   sqlcgen.ClinicalProcedureTaken
		err error
	)
	if forUpdate {
		p, err = q.GetProcedureTakenForUpdate(c.Request.Context(), id)
	} else {
		p, err = q.GetProcedureTaken(c.Request.Context(), id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return sqlcgen.ClinicalProcedureTaken{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.ClinicalProcedureTaken{}, false
	}
	return p, true
}

// respondDTO renders {"data": dto} after a successful action write.
func respondProcedureDTO(c *gin.Context, status int, dto gin.H) {
	c.JSON(status, gin.H{"data": dto, "meta": gin.H{}})
}

// ── Handlers ──────────────────────────────────────────────────────────────

// soapRowString reads a string field from a soap form_data tindakan row.
func soapRowString(row map[string]any, key string) any {
	if s, ok := row[key].(string); ok && s != "" {
		return s
	}
	return nil
}

// ListProceduresHandler godoc
// @Summary Combined procedure worklist for an admission (exec + SOAP rows)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Admission UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Router /admissions/{id}/procedures [get]
func ListProceduresHandler(c *gin.Context) {
	admissionID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	merchantID := AuthMerchantID(c)
	if !RequirePermissionForMerchant(c, PermClinicalProcedureView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	rows, err := q.ListProceduresByAdmission(ctx, admissionID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ids := make([]pgtype.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	statuses, err := consentStatusMap(ctx, q, ids)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ch, err := loadEnrichment(ctx, q, ids)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Exec items first (created_at DESC, spec §5.4), then the read-only SOAP
	// rows from soap_dokter form_data->'tindakan' (key = template v3 section
	// P①, migration 000095:64-74) mapped to source:'soap'.
	items := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		items = append(items, procedureItemJSON(ctx, q, procedureRowTaken(r),
			r.ServiceItemName, r.ConceptCode, r.ConceptDisplay, r.RequiresConsent,
			statuses[r.ID], ch))
	}
	forms, err := q.ListClinicalFormInstancesByAdmission(ctx, sqlcgen.ListClinicalFormInstancesByAdmissionParams{
		AdmissionID: admissionID, Column2: false,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, f := range forms {
		if f.FormType != "soap_dokter" {
			continue
		}
		var fd map[string]any
		if err := json.Unmarshal(f.FormData, &fd); err != nil {
			continue
		}
		tindakan, _ := fd["tindakan"].([]any)
		for i, el := range tindakan {
			row, _ := el.(map[string]any)
			var performer any
			if s, ok := row["dokter"].(string); ok && s != "" {
				performer = gin.H{"name": s}
			}
			items = append(items, gin.H{
				"id":           f.ID.String() + "#" + strconv.Itoa(i),
				"source":       "soap",
				"service_item": gin.H{"code": soapRowString(row, "kode"), "display": soapRowString(row, "nama")},
				"cito":         row["cito"] == true,
				"result_note":  soapRowString(row, "catatan_hasil"),
				"performed_at": soapRowString(row, "waktu"),
				"performed_by": performer,
			})
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"items": items}, "meta": gin.H{}})
}

// CreateProcedureRequestHandler godoc
// @Summary Create a procedure request (status requested)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Admission UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /admissions/{id}/procedures [post]
func CreateProcedureRequestHandler(c *gin.Context) {
	admissionID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	merchantID := AuthMerchantID(c)
	var req struct {
		ServiceItemID string  `json:"service_item_id"`
		RequestedAt   string  `json:"requested_at"`
		Cito          bool    `json:"cito"`
		Note          *string `json:"note"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	if !RequireAnyPermissionForMerchant(c, merchantID, PermClinicalProcedureRequest, PermClinicalProcedurePerform) {
		return
	}
	if req.RequestedAt == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "requested_at_required", "message": "requested_at wajib"})
		return
	}
	requestedAt, okTs := parseRFC3339Ptr(req.RequestedAt)
	if !okTs {
		c.JSON(http.StatusBadRequest, gin.H{"error": "requested_at_required", "message": "requested_at harus RFC3339"})
		return
	}
	itemID, okItem := parseUUID(req.ServiceItemID)
	if !okItem {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_service_item", "message": "service_item_id wajib"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	si, err := q.GetServiceItemByID(ctx, itemID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (si.MerchantID != merchantID || si.ItemType != "procedure")) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_service_item", "message": "service item prosedur milik merchant tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	admission, err := q.GetAdmissionByID(ctx, admissionID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && admission.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Tarif snapshot = rate efektif terakhir (tariff.sql ListServiceRatesByServiceItem
	// orders price_list_id, effective_from DESC); tanpa rate → NULL (plan kontrak).
	var tarif pgtype.Text
	rates, err := q.ListServiceRatesByServiceItem(ctx, sqlcgen.ListServiceRatesByServiceItemParams{
		MerchantID: merchantID, ServiceItemID: si.ID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if len(rates) > 0 {
		tarif = pgtype.Text{String: numStr2(rates[0].Amount), Valid: true}
	}
	var note pgtype.Text
	if req.Note != nil {
		note = pgtype.Text{String: *req.Note, Valid: *req.Note != ""}
	}
	p, err := q.CreateProcedureTaken(ctx, sqlcgen.CreateProcedureTakenParams{
		CompanyID:          AuthCompanyID(c),
		MerchantID:         merchantID,
		AdmissionID:        admissionID,
		ServiceItemID:      si.ID,
		ProcedureConceptID: si.ProcedureConceptID,
		RequestedBy:        AuthUserID(c),
		RequestedAt:        requestedAt,
		Cito:               req.Cito,
		Note:               note,
		TarifSnapshot:      tarif,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dto, err := procedureSingleDTO(ctx, q, p)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	respondProcedureDTO(c, http.StatusCreated, dto)
}

// StartProcedureHandler godoc
// @Summary Start a requested procedure (consent gate, spec §5.2)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /procedures/{id}/start [post]
func StartProcedureHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req struct {
		StartedAt   string `json:"started_at"`
		PerformedBy string `json:"performed_by"`
	}
	if !bindJSONOrFields(c, &req) {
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
	if p.Status != "requested" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "hanya permintaan yang bisa dimulai"})
		return
	}
	startedAt, okTs := parseRFC3339Ptr(req.StartedAt)
	if !okTs {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid timestamp"})
		return
	}
	performedBy := AuthUserID(c)
	if req.PerformedBy != "" {
		uid, okU := parseUUID(req.PerformedBy)
		if !okU {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
			return
		}
		performedBy = uid
	}
	// Consent gate: requires_consent ∧ ¬signed ∧ ¬override → 409 (plan literal).
	si, err := q.GetServiceItemByID(ctx, p.ServiceItemID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if si.RequiresConsent && !p.EmergencyOverrideAt.Valid {
		signed, err := q.ProcedureHasSignedConsent(ctx, p.ID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if !signed {
			c.JSON(http.StatusConflict, gin.H{
				"error": "consent_required",
				"data":  gin.H{"procedure_id": p.ID.String()},
			})
			return
		}
	}
	updated, err := q.StartProcedureTaken(ctx, sqlcgen.StartProcedureTakenParams{
		ID: p.ID, PerformedBy: performedBy, StartedAt: startedAt,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dto, err := procedureSingleDTO(ctx, q, updated)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	respondProcedureDTO(c, http.StatusOK, dto)
}

// CompleteProcedureHandler godoc
// @Summary Complete an in-progress procedure (result_note required)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /procedures/{id}/complete [post]
func CompleteProcedureHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req struct {
		CompletedAt string `json:"completed_at"`
		ResultNote  string `json:"result_note"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	p, okP := loadProcedure(c, q, id, true)
	if !okP {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalProcedurePerform, p.MerchantID) {
		return
	}
	if p.Status != "in_progress" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "hanya tindakan berjalan yang bisa diselesaikan"})
		return
	}
	if strings.TrimSpace(req.ResultNote) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "result_note_required", "message": "result_note wajib"})
		return
	}
	completedAt, okTs := parseRFC3339Ptr(req.CompletedAt)
	if !okTs {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid timestamp"})
		return
	}
	updated, err := q.CompleteProcedureTaken(c.Request.Context(), sqlcgen.CompleteProcedureTakenParams{
		ID: p.ID, PerformedAt: completedAt,
		ResultNote: pgtype.Text{String: req.ResultNote, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dto, err := procedureSingleDTO(c.Request.Context(), q, updated)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	respondProcedureDTO(c, http.StatusOK, dto)
}

// CancelProcedureHandler godoc
// @Summary Cancel a requested procedure (cancel_reason required)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /procedures/{id}/cancel [post]
func CancelProcedureHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	p, okP := loadProcedure(c, q, id, true)
	if !okP {
		return
	}
	if !RequireAnyPermissionForMerchant(c, p.MerchantID, PermClinicalProcedureRequest, PermClinicalProcedurePerform) {
		return
	}
	if p.Status != "requested" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "hanya permintaan yang bisa dibatalkan"})
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cancel_reason_required", "message": "alasan pembatalan wajib"})
		return
	}
	updated, err := q.CancelProcedureTaken(c.Request.Context(), sqlcgen.CancelProcedureTakenParams{
		ID:           p.ID,
		CancelReason: pgtype.Text{String: req.Reason, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dto, err := procedureSingleDTO(c.Request.Context(), q, updated)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	respondProcedureDTO(c, http.StatusOK, dto)
}

// EmergencyOverrideProcedureHandler godoc
// @Summary Emergency override of the consent gate (spec §5.2, Ps 293(9)-(11))
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /procedures/{id}/emergency-override [post]
func EmergencyOverrideProcedureHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req struct {
		Reason     string `json:"reason"`
		PostInfoAt string `json:"post_info_at"`
		PostInfoBy string `json:"post_info_by"`
		StartedAt  string `json:"started_at"`
	}
	if !bindJSONOrFields(c, &req) {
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
	// Override hanya bila status requested ∧ requires_consent ∧ ¬signed (plan kontrak).
	si, err := q.GetServiceItemByID(ctx, p.ServiceItemID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	signed, err := q.ProcedureHasSignedConsent(ctx, p.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if p.Status != "requested" || !si.RequiresConsent || signed {
		c.JSON(http.StatusConflict, gin.H{"error": "override_not_allowed", "message": "override emergensi tidak berlaku untuk prosedur ini"})
		return
	}
	if strings.TrimSpace(req.Reason) == "" || req.PostInfoAt == "" || req.PostInfoBy == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "emergency_fields_required", "message": "reason, post_info_at, post_info_by wajib"})
		return
	}
	postInfoAt, okTs := parseRFC3339Ptr(req.PostInfoAt)
	if !okTs {
		c.JSON(http.StatusBadRequest, gin.H{"error": "emergency_fields_required", "message": "post_info_at harus RFC3339"})
		return
	}
	postInfoBy, okBy := parseUUID(req.PostInfoBy)
	if !okBy {
		c.JSON(http.StatusBadRequest, gin.H{"error": "emergency_fields_required", "message": "post_info_by harus UUID"})
		return
	}
	startedAt, okStarted := parseRFC3339Ptr(req.StartedAt)
	if !okStarted {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid timestamp"})
		return
	}
	updated, err := q.EmergencyOverrideProcedureTaken(ctx, sqlcgen.EmergencyOverrideProcedureTakenParams{
		ID:                      p.ID,
		PerformedBy:             AuthUserID(c),
		StartedAt:               startedAt,
		EmergencyOverrideReason: pgtype.Text{String: req.Reason, Valid: true},
		PostInfoAt:              postInfoAt,
		PostInfoBy:              postInfoBy,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dto, err := procedureSingleDTO(ctx, q, updated)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	respondProcedureDTO(c, http.StatusOK, dto)
}

// PatchProcedureHandler godoc
// @Summary Patch result_note (append revision) and post-info fields
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /procedures/{id} [patch]
func PatchProcedureHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req struct {
		ResultNote *string `json:"result_note"`
		PostInfoAt *string `json:"post_info_at"`
		PostInfoBy *string `json:"post_info_by"`
	}
	if !bindJSONOrFields(c, &req) {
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
	if req.ResultNote == nil && req.PostInfoAt == nil && req.PostInfoBy == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request", "message": "tidak ada perubahan"})
		return
	}
	if req.ResultNote != nil {
		// Revision trail {at, by, prev, next} appended to result_note_revisions
		// (FR-TC-09, plan kontrak jsonb ||).
		var prev any
		if p.ResultNote.Valid {
			prev = p.ResultNote.String
		}
		revision, err := json.Marshal(map[string]any{
			"at":   time.Now().Format(time.RFC3339),
			"by":   AuthUserID(c).String(),
			"prev": prev,
			"next": *req.ResultNote,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		updated, err := q.PatchProcedureResultNote(ctx, sqlcgen.PatchProcedureResultNoteParams{
			ID:                  p.ID,
			ResultNote:          pgtype.Text{String: *req.ResultNote, Valid: true},
			ResultNoteRevisions: revision,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		p = updated
	}
	if req.PostInfoAt != nil || req.PostInfoBy != nil {
		// Post info hanya bisa diubah pada jalur emergensi (plan kontrak).
		if !p.EmergencyOverrideAt.Valid {
			c.JSON(http.StatusConflict, gin.H{"error": "invalid_transition", "message": "post_info hanya untuk override emergensi"})
			return
		}
		var postInfoAt pgtype.Timestamptz
		if req.PostInfoAt != nil {
			ts, okTs := parseRFC3339Ptr(*req.PostInfoAt)
			if !okTs {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid timestamp"})
				return
			}
			postInfoAt = ts
		}
		postInfoBy := p.PostInfoBy
		if req.PostInfoBy != nil {
			uid, okU := parseUUID(*req.PostInfoBy)
			if !okU {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
				return
			}
			postInfoBy = uid
		}
		updated, err := q.PatchProcedurePostInfo(ctx, sqlcgen.PatchProcedurePostInfoParams{
			ID: p.ID, PostInfoAt: postInfoAt, PostInfoBy: postInfoBy,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		p = updated
	}
	dto, err := procedureSingleDTO(ctx, q, p)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	respondProcedureDTO(c, http.StatusOK, dto)
}
