// internal/server/pharmacy_prescription.go
// Farmasi Rajal v1 (spec 2026-12-22-farmasi-rajal-rebaseline §R2/§R2b):
// order resep (CPPT tab Resep), resep luar (external_in), worklist, detail
// gabungan, iterasi, dan template resep pribadi dokter.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// Izin farmasi (seed migrasi 000139).
const (
	PermPharmacyPrescriptionView     = "pharmacy.prescription.view"
	PermPharmacyPrescriptionCreate   = "pharmacy.prescription.create"
	PermPharmacyPrescriptionManage   = "pharmacy.prescription.manage"
	PermPharmacyPrescriptionDispense = "pharmacy.prescription.dispense"
	PermPharmacyPrescriptionReturn   = "pharmacy.prescription.return"
	PermPharmacySettingManage        = "pharmacy.setting.manage"
)

// drugClassesControlled = narkotika/psikotropika/prekursor (spec D21/R3-a).
var drugClassesControlled = map[string]bool{
	"narkotika": true, "psikotropika": true, "prekursor": true,
}

// externalOriginKinds = jenis asal resep luar (spec §R2b.2 iii).
var externalOriginKinds = map[string]bool{
	"rs": true, "klinik": true, "puskesmas": true, "apotek": true, "praktik_mandiri": true,
}

// RegisterPharmacyRoutes registers every pharmacy route under the merchant
// middleware group (server.go). Order/detail/iterate share the /pharmacy/
// prescriptions prefix; gin ≥1.7 allows the static sibling /external.
func RegisterPharmacyRoutes(rg *gin.RouterGroup) {
	rg.POST("/pharmacy/prescriptions", CreatePrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/external", CreateExternalPrescriptionHandler)
	rg.GET("/pharmacy/prescriptions", ListPrescriptionsHandler)
	rg.GET("/pharmacy/prescriptions/:id", GetPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/iterate", IteratePrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/review", ReviewPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/verify", VerifyPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/revision-request", RevisionRequestHandler)
	rg.POST("/pharmacy/prescriptions/:id/revision-decision", RevisionDecisionHandler)
	rg.POST("/pharmacy/prescriptions/:id/phone-cosign", PhoneCosignHandler)
	rg.POST("/pharmacy/prescriptions/:id/takeover", TakeoverPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/hold", HoldPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/release-hold", ReleaseHoldPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/cancel", CancelPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/escalate", EscalatePrescriptionHandler)
	rg.GET("/pharmacy/templates", ListPrescriptionTemplatesHandler)
	rg.GET("/pharmacy/active-admissions", AccessLog("pharmacy", "list", "active-admissions"), ListPharmacyActiveAdmissionsHandler)
	rg.POST("/pharmacy/templates", CreatePrescriptionTemplateHandler)
	rg.DELETE("/pharmacy/templates/:id", DeletePrescriptionTemplateHandler)
}

// ---- payload ----

type rxItemPayload struct {
	ItemID      string   `json:"item_id" binding:"required"`
	Dose        string   `json:"dose" binding:"required"`
	Route       string   `json:"route" binding:"required"`
	Frequency   string   `json:"frequency" binding:"required"`
	Days        int      `json:"days" binding:"required,min=1"`
	Quantity    *float64 `json:"quantity" binding:"required"`
	Instruction string   `json:"instruction"`
}

type rxBlockPayload struct {
	BlockNo     int             `json:"block_no" binding:"required,min=1"`
	BlockKind   string          `json:"block_kind" binding:"required,oneof=non_racikan racikan"`
	RacikanName string          `json:"racikan_name"`
	RacikanForm string          `json:"racikan_form"`
	RacikanNote string          `json:"racikan_note"`
	Items       []rxItemPayload `json:"items" binding:"required,min=1,dive"`
}

type rxExternalPrescriber struct {
	Name    string `json:"name"`
	Sip     string `json:"sip"`
	Address string `json:"address"`
	Phone   string `json:"phone"`
}

type rxExternalOrigin struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Address   string `json:"address"`
	LicenseNo string `json:"license_no"`
}

type createPrescriptionRequest struct {
	AdmissionID      string           `json:"admission_id" binding:"required"`
	ApotekLocationID string           `json:"apotek_location_id" binding:"required"`
	PharmacyNote     string           `json:"pharmacy_note"`
	IsCito           bool             `json:"is_cito"`
	IterRequested    bool             `json:"iter_requested"`
	IterQuota        *int             `json:"iter_quota"`
	IsChronic        bool             `json:"is_chronic"`
	IsPrb            bool             `json:"is_prb"`
	IsDischargeMed   bool             `json:"is_discharge_med"`
	IsExternal       bool             `json:"is_external"`
	PatientWeightKg  *float64         `json:"patient_weight_kg"`
	PrescriberUserID string           `json:"prescriber_user_id"`
	Blocks           []rxBlockPayload `json:"blocks" binding:"required,min=1,dive"`

	// external_in only:
	ExternalScanMediaID string                `json:"external_scan_media_id"`
	ExternalPrescriber  *rxExternalPrescriber `json:"prescriber"`
	ExternalOrigin      *rxExternalOrigin     `json:"origin"`
	ExternalRxDate      string                `json:"external_rx_date"`
}

type iteratePrescriptionRequest struct {
	AdmissionID string `json:"admission_id" binding:"required"`
}

type templateRequest struct {
	Name   string           `json:"name" binding:"required"`
	Note   string           `json:"note"`
	Blocks []rxBlockPayload `json:"blocks" binding:"required,min=1,dive"`
}

// ---- shared helpers ----

// quantityMatchesFraction reports whether quantity is an exact multiple of
// min_fraction (guard 400 invalid quantity fraction).
func quantityMatchesFraction(quantity, minFraction pgtype.Numeric) bool {
	q := numericToRat(quantity)
	f := numericToRat(minFraction)
	if q == nil || f == nil || f.Sign() == 0 {
		return false
	}
	return new(big.Rat).Quo(q, f).IsInt()
}

// floatToNumeric renders a JSON float exactly (no binary noise) into a
// pgtype.Numeric.
func floatToNumeric(v float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(strconv.FormatFloat(v, 'f', -1, 64))
	return n
}

func rawJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return json.RawMessage(b)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func textPtr(t pgtype.Text) any {
	if !t.Valid {
		return nil
	}
	return t.String
}

func textVal(t pgtype.Text) string {
	if !t.Valid {
		return ""
	}
	return t.String
}

func boolPtrJSON(v pgtype.Bool) any {
	if !v.Valid {
		return nil
	}
	return v.Bool
}

func intPtrJSON(v pgtype.Int4) any {
	if !v.Valid {
		return nil
	}
	return v.Int32
}

// prescriberIdentity is the resolved prescriber snapshot source (isi minimum:
// nama + SIP + alamat + telepon SAAT order).
type prescriberIdentity struct {
	Name    string
	Sip     string
	Address string
	Phone   string
}

func (p prescriberIdentity) snapshotJSON() []byte {
	return mustJSON(map[string]any{
		"name": p.Name, "sip": p.Sip, "address": p.Address, "phone": p.Phone,
	})
}

func (p prescriberIdentity) incomplete() bool {
	return p.Name == "" || p.Sip == "" || p.Address == "" || p.Phone == ""
}

// resolvePrescriberIdentity: default DPJP admission (ASUMSI (c) binding —
// opsional override prescriber_user_id dari payload).
func resolvePrescriberIdentity(ctx context.Context, q *sqlcgen.Queries, admission sqlcgen.OperationsAdmission, prescriberUserID pgtype.UUID) (*prescriberIdentity, error) {
	if prescriberUserID.Valid {
		row, err := q.GetPrescriberIdentityByUser(ctx, prescriberUserID)
		if err != nil {
			return nil, err
		}
		return &prescriberIdentity{
			Name: row.FullName, Sip: textVal(row.SipNumber),
			Address: textVal(row.Address), Phone: textVal(row.Phone),
		}, nil
	}
	if admission.PhysicianID.Valid {
		row, err := q.GetPrescriberIdentityByPhysician(ctx, admission.PhysicianID)
		if err != nil {
			return nil, err
		}
		return &prescriberIdentity{
			Name: row.FullName, Sip: textVal(row.SipNumber),
			Address: textVal(row.Address), Phone: textVal(row.Phone),
		}, nil
	}
	return nil, nil
}

// patientWeightKg resolves the isi-minimum weight: payload override, else the
// last vital-sign reading of the visit. No existing vital-sign query exists in
// internal/db/queries/ (grep 2026-12-22 — kontrak melarang query baru untuk
// tanda vital), so the fallback is always empty → 400 prescription incomplete.
func patientWeightKg(payload *float64) (pgtype.Numeric, bool) {
	if payload != nil && *payload > 0 {
		return floatToNumeric(*payload), true
	}
	return pgtype.Numeric{}, false
}

// validatedItem pairs one payload item with its resolved formulary row.
type validatedItem struct {
	block rxBlockPayload
	item  rxItemPayload
	info  sqlcgen.GetPrescribableMerchantItemRow
}

// validatePrescriptionBlocks runs the prescribable + fraction + narcotic
// gates; returns the literal error message ("" = ok), the resolved items and
// whether any controlled drug is present.
func validatePrescriptionBlocks(ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, blocks []rxBlockPayload, iterRequested bool) ([]validatedItem, bool, string, error) {
	var out []validatedItem
	containsNarcotic := false
	for _, block := range blocks {
		for _, item := range block.Items {
			itemID, ok := parseUUID(item.ItemID)
			if !ok {
				return nil, false, "item not prescribable", nil
			}
			info, err := q.GetPrescribableMerchantItem(ctx, sqlcgen.GetPrescribableMerchantItemParams{
				MerchantID: merchantID, ItemID: itemID,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, false, "item not prescribable", nil
			}
			if err != nil {
				return nil, false, "", err
			}
			quantity := floatToNumeric(*item.Quantity)
			if !quantityMatchesFraction(quantity, info.MinFraction) {
				return nil, false, "invalid quantity fraction", nil
			}
			if info.DrugClass.Valid && drugClassesControlled[info.DrugClass.String] {
				containsNarcotic = true
				if iterRequested {
					return nil, true, "iter not allowed for narcotics", nil
				}
			}
			out = append(out, validatedItem{block: block, item: item, info: info})
		}
	}
	return out, containsNarcotic, "", nil
}

func itemSnapshotJSON(info sqlcgen.GetPrescribableMerchantItemRow) []byte {
	return mustJSON(map[string]any{
		"item_id": uuidJSON(info.ItemID), "name": info.ItemName, "code": info.ItemCode,
		"dosage_form": textPtr(info.DosageForm), "drug_class": textPtr(info.DrugClass),
		"base_unit":     info.BaseUnitCode,
		"is_high_alert": info.IsHighAlert, "is_lasa": info.IsLasa,
	})
}

func (v validatedItem) toCreateItemParams(companyID, prescriptionID, userID pgtype.UUID) sqlcgen.CreatePrescriptionItemParams {
	itemID, _ := parseUUID(v.item.ItemID)
	return sqlcgen.CreatePrescriptionItemParams{
		CompanyID: companyID, PrescriptionID: prescriptionID,
		BlockNo: int32(v.block.BlockNo), BlockKind: v.block.BlockKind,
		RacikanName: optText(v.block.RacikanName), RacikanForm: optText(v.block.RacikanForm), RacikanNote: optText(v.block.RacikanNote),
		ItemID: itemID, ItemSnapshot: itemSnapshotJSON(v.info),
		Dose: v.item.Dose, Route: v.item.Route, Frequency: v.item.Frequency,
		Days: int32(v.item.Days), Quantity: floatToNumeric(*v.item.Quantity),
		Instruction: optText(v.item.Instruction),
		IsHighAlert: v.info.IsHighAlert, IsLasa: v.info.IsLasa,
		CreatedBy: userID, UpdatedBy: userID,
	}
}

// nextPrescriptionNo mints RX-YYYYMMDD-0001 under the daily sequence lock
// (scope rx:<merchantID>, hari dari txDayStart zona merchant — Global #4).
func nextPrescriptionNo(ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, dayStart time.Time) (string, error) {
	if err := lockDailySequence(ctx, q, merchantID, "rx:"+merchantID.String(), dayStart); err != nil {
		return "", err
	}
	seq, err := q.CountPrescriptionsByMerchantSince(ctx, sqlcgen.CountPrescriptionsByMerchantSinceParams{
		MerchantID: merchantID, Since: pgtype.Timestamptz{Time: dayStart, Valid: true},
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("RX-%s-%04d", dayStart.Format("20060102"), seq+1), nil
}

// checkExternalOutSettings validates the is_external gates (AC-27, D21):
// handover_mode must allow external, controlled drugs may never leave.
func checkExternalOutSettings(setting sqlcgen.GetPharmacyMerchantSettingRow, containsNarcotic bool) string {
	if setting.HandoverMode != "external" && setting.HandoverMode != "both" {
		return "external out not allowed"
	}
	if containsNarcotic {
		return "external narcotics not allowed"
	}
	return ""
}

// requireSetting lazy-creates pharmacy.merchant_setting (INSERT ON CONFLICT).
func requireSetting(ctx context.Context, q *sqlcgen.Queries, companyID, merchantID pgtype.UUID) (sqlcgen.GetPharmacyMerchantSettingRow, error) {
	return q.GetPharmacyMerchantSetting(ctx, sqlcgen.GetPharmacyMerchantSettingParams{
		MerchantID: merchantID, CompanyID: companyID,
	})
}

// ---- respons entity (snake_case helper) ----

func prescriptionJSON(rx sqlcgen.PharmacyPrescription) gin.H {
	return gin.H{
		"id":                     uuidJSON(rx.ID),
		"company_id":             uuidJSON(rx.CompanyID),
		"merchant_id":            uuidJSON(rx.MerchantID),
		"admission_id":           uuidJSON(rx.AdmissionID),
		"prescription_no":        rx.PrescriptionNo,
		"status":                 rx.Status,
		"kind":                   rx.Kind,
		"is_cito":                rx.IsCito,
		"iter_requested":         rx.IterRequested,
		"iter_quota":             intPtrJSON(rx.IterQuota),
		"is_chronic":             rx.IsChronic,
		"is_prb":                 rx.IsPrb,
		"is_discharge_med":       rx.IsDischargeMed,
		"contains_narcotic":      rx.ContainsNarcotic,
		"prescriber_user_id":     uuidJSON(rx.PrescriberUserID),
		"prescriber_snapshot":    rawJSON(rx.PrescriberSnapshot),
		"external_origin":        rawJSON(rx.ExternalOrigin),
		"external_scan_media_id": uuidJSON(rx.ExternalScanMediaID),
		"external_rx_date":       dateJSON(rx.ExternalRxDate),
		"apotek_location_id":     uuidJSON(rx.ApotekLocationID),
		"pharmacy_note":          textJSON(rx.PharmacyNote),
		"patient_weight_kg":      numericJSON(rx.PatientWeightKg),
		"copied_from_id":         uuidJSON(rx.CopiedFromID),
		"iter_no":                intPtrJSON(rx.IterNo),
		"billing_blocked_c6":     rx.BillingBlockedC6,
		"hold_reason":            textJSON(rx.HoldReason),
		"hold_at":                tsJSON(rx.HoldAt),
		"escalate_at":            tsJSON(rx.EscalateAt),
		"dispensed_at":           tsJSON(rx.DispensedAt),
		"dispensed_by":           uuidJSON(rx.DispensedBy),
		"sipa_snapshot":          textJSON(rx.SipaSnapshot),
		"taker_snapshot":         rawJSON(rx.TakerSnapshot),
		"education_note":         textJSON(rx.EducationNote),
		"education_at":           tsJSON(rx.EducationAt),
		"cancelled_at":           tsJSON(rx.CancelledAt),
		"cancelled_by":           uuidJSON(rx.CancelledBy),
		"cancel_reason":          textJSON(rx.CancelReason),
		"cancel_actor":           textJSON(rx.CancelActor),
		"created_at":             tsJSON(rx.CreatedAt),
		"created_by":             uuidJSON(rx.CreatedBy),
		"updated_at":             tsJSON(rx.UpdatedAt),
		"row_version":            rx.RowVersion,
	}
}

func insertPrescriptionEvent(ctx context.Context, q *sqlcgen.Queries, companyID, rxID, userID pgtype.UUID, kind string, payload []byte) error {
	_, err := q.InsertPrescriptionEvent(ctx, sqlcgen.InsertPrescriptionEventParams{
		CompanyID: companyID, PrescriptionID: rxID, Kind: kind,
		ActorUserID: userID, Payload: payload, CreatedBy: userID,
	})
	return err
}

// ---- order (POST /pharmacy/prescriptions) ----

// CreatePrescriptionHandler godoc
// @Summary Order resep farmasi (CPPT tab Resep / resep keluar)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body createPrescriptionRequest true "Resep"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions [post]
func CreatePrescriptionHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionCreate, merchantID) {
		return
	}
	var req createPrescriptionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	admissionID, okA := parseUUID(req.AdmissionID)
	apotekID, okL := parseUUID(req.ApotekLocationID)
	if !okA || !okL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	admission, err := q.GetAdmissionByID(ctx, admissionID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "admission required"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}

	var prescriberUserID pgtype.UUID
	if req.PrescriberUserID != "" {
		id, ok := parseUUID(req.PrescriberUserID)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid prescriber_user_id"})
			return
		}
		prescriberUserID = id
	}

	blocks, containsNarcotic, literal, err := validatePrescriptionBlocks(ctx, q, merchantID, req.Blocks, req.IterRequested)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if literal != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": literal})
		return
	}

	// Isi minimum (spec §R2.2 / D3): snapshot penulis + tanggal + berat badan.
	identity, err := resolvePrescriberIdentity(ctx, q, admission, prescriberUserID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Narkotika: SIP aktif penulis WAJIB — dicek SEBELUM guard incomplete
	// (identity.incomplete() juga true bila Sip kosong, jadi urutan terbalik
	// membuat guard ini tak terjangkau).
	if containsNarcotic && (identity == nil || identity.Sip == "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "prescriber sip required"})
		return
	}
	if identity == nil || identity.incomplete() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
		return
	}
	weight, weightOK := patientWeightKg(req.PatientWeightKg)
	if !weightOK {
		c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
		return
	}

	kind := "internal"
	if req.IsExternal {
		setting, err := requireSetting(ctx, q, companyID, merchantID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if literal := checkExternalOutSettings(setting, containsNarcotic); literal != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": literal})
			return
		}
		kind = "external_out"
	}

	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dayStart, err := txDayStart(ctx, q, loc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	no, err := nextPrescriptionNo(ctx, q, merchantID, dayStart)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	var iterQuota pgtype.Int4
	if req.IterQuota != nil {
		iterQuota = pgtype.Int4{Int32: int32(*req.IterQuota), Valid: true}
	}
	rx, err := q.CreatePrescription(ctx, sqlcgen.CreatePrescriptionParams{
		CompanyID: companyID, MerchantID: merchantID, AdmissionID: admissionID,
		PrescriptionNo: no, Status: "ordered", Kind: kind,
		IsCito: req.IsCito, IterRequested: req.IterRequested, IterQuota: iterQuota,
		IsChronic: req.IsChronic, IsPrb: req.IsPrb, IsDischargeMed: req.IsDischargeMed,
		ContainsNarcotic: containsNarcotic, PrescriberUserID: prescriberUserID,
		PrescriberSnapshot: identity.snapshotJSON(),
		ApotekLocationID:   apotekID, PharmacyNote: optText(req.PharmacyNote), PatientWeightKg: weight,
		CreatedBy: userID, UpdatedBy: userID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, v := range blocks {
		if _, err := q.CreatePrescriptionItem(ctx, v.toCreateItemParams(companyID, rx.ID, userID)); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "received", []byte("{}")); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": prescriptionJSON(rx)})
}

// ---- resep luar (POST /pharmacy/prescriptions/external) ----

// CreateExternalPrescriptionHandler godoc
// @Summary Terima resep luar (external_in)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body createPrescriptionRequest true "Resep luar"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/external [post]
func CreateExternalPrescriptionHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionManage, merchantID) {
		return
	}
	var req createPrescriptionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	admissionID, okA := parseUUID(req.AdmissionID)
	apotekID, okL := parseUUID(req.ApotekLocationID)
	if !okA || !okL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	admission, err := q.GetAdmissionByID(ctx, admissionID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "admission required"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	_ = admission // kunjungan hanya divalidasi ada; penulis = payload eksternal

	// (i) pindai resep asli WAJIB.
	scanID, hasScan := parseUUID(req.ExternalScanMediaID)
	if !hasScan {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external scan required"})
		return
	}
	// (ii) identitas penulis WAJIB.
	ext := req.ExternalPrescriber
	if ext == nil || ext.Name == "" || ext.Sip == "" || ext.Address == "" || ext.Phone == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external identity required"})
		return
	}
	identity := prescriberIdentity{Name: ext.Name, Sip: ext.Sip, Address: ext.Address, Phone: ext.Phone}
	// (iii) asal resep WAJIB, kind valid.
	origin := req.ExternalOrigin
	if origin == nil || !externalOriginKinds[origin.Kind] || origin.Name == "" || origin.Address == "" || origin.LicenseNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external origin required"})
		return
	}

	blocks, containsNarcotic, literal, err := validatePrescriptionBlocks(ctx, q, merchantID, req.Blocks, req.IterRequested)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if literal != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": literal})
		return
	}

	setting, err := requireSetting(ctx, q, companyID, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if containsNarcotic && !setting.AllowExternalNarcotic {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external narcotics not allowed"})
		return
	}

	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dayStart, err := txDayStart(ctx, q, loc)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// (iv) tanggal resep WAJIB, umur ≤ setting external_rx_max_age_days.
	if req.ExternalRxDate == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external rx too old"})
		return
	}
	rxDate, err := time.ParseInLocation("2006-01-02", req.ExternalRxDate, loc)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external rx too old"})
		return
	}
	ageDays := int(dayStart.Sub(rxDate).Hours() / 24)
	if ageDays > int(setting.ExternalRxMaxAgeDays) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external rx too old"})
		return
	}

	// Isi minimum resep tercatat: berat badan pasien.
	weight, weightOK := patientWeightKg(req.PatientWeightKg)
	if !weightOK {
		c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
		return
	}

	no, err := nextPrescriptionNo(ctx, q, merchantID, dayStart)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	var iterQuota pgtype.Int4
	if req.IterQuota != nil {
		iterQuota = pgtype.Int4{Int32: int32(*req.IterQuota), Valid: true}
	}
	rx, err := q.CreatePrescription(ctx, sqlcgen.CreatePrescriptionParams{
		CompanyID: companyID, MerchantID: merchantID, AdmissionID: admissionID,
		PrescriptionNo: no, Status: "ordered", Kind: "external_in",
		IsCito: req.IsCito, IterRequested: req.IterRequested, IterQuota: iterQuota,
		IsChronic: req.IsChronic, IsPrb: req.IsPrb, IsDischargeMed: req.IsDischargeMed,
		ContainsNarcotic:    containsNarcotic,
		PrescriberSnapshot:  identity.snapshotJSON(),
		ExternalOrigin:      mustJSON(map[string]any{"kind": origin.Kind, "name": origin.Name, "address": origin.Address, "license_no": origin.LicenseNo}),
		ExternalScanMediaID: scanID,
		ExternalRxDate:      pgtype.Date{Time: rxDate, Valid: true},
		ApotekLocationID:    apotekID, PharmacyNote: optText(req.PharmacyNote), PatientWeightKg: weight,
		CreatedBy: userID, UpdatedBy: userID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, v := range blocks {
		if _, err := q.CreatePrescriptionItem(ctx, v.toCreateItemParams(companyID, rx.ID, userID)); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "received", []byte("{}")); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": prescriptionJSON(rx)})
}

// ---- pemilih kunjungan aktif (GET /pharmacy/active-admissions) ----

// ListPharmacyActiveAdmissionsHandler godoc
// @Summary Daftar kunjungan rajal aktif (pemilih resep luar farmasi)
// @Description Kunjungan outpatient berstatus registered milik merchant,
// @Description dicari nama pasien / no. RM lewat q opsional — dipakai halaman
// @Description "Terima resep luar" yang diakses apoteker (izin
// @Description pharmacy.prescription.view, bukan visit.manage).
// @Tags pharmacy
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param q query string false "Cari nama pasien / no. RM"
// @Success 200 {object} apiResponse
// @Router /pharmacy/active-admissions [get]
func ListPharmacyActiveAdmissionsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionView, merchantID) {
		return
	}
	limit, offset := paginationParams(c)
	var qText pgtype.Text
	if raw := c.Query("q"); raw != "" {
		qText = pgtype.Text{String: raw, Valid: true}
	}
	rows, err := sqlcgen.New(TxFromContext(c)).ListPharmacyActiveAdmissions(c.Request.Context(),
		sqlcgen.ListPharmacyActiveAdmissionsParams{
			MerchantID: merchantID, Q: qText,
			RowLimit: limit, RowOffset: offset,
		})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		data = append(data, gin.H{
			"id":                r.ID,
			"person_id":         r.PersonID,
			"patient_name":      r.PatientName,
			"medical_record_no": optTextStr(r.MedicalRecordNo),
			"admission_at":      r.AdmissionAt,
			"admission_type":    r.AdmissionType,
			"payer_name":        r.PayerName,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{"limit": limit, "offset": offset}})
}

// ---- worklist (GET /pharmacy/prescriptions) ----

// worklistEntry pairs one rendered row with its sort keys.
type worklistEntry struct {
	item       gin.H
	problem    bool
	isCito     bool
	waitingMin float64
}

// ListPrescriptionsHandler godoc
// @Summary Worklist farmasi (filter status/q/cito/admission/arsip narkotika)
// @Tags pharmacy
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Router /pharmacy/prescriptions [get]
func ListPrescriptionsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	companyID := AuthCompanyID(c)
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	// Worklist membaca setting via lazy-create (INSERT ON CONFLICT menulis
	// baris default dalam tx request).
	if _, err := requireSetting(ctx, q, companyID, merchantID); err != nil {
		respondInternalError(c, err)
		return
	}

	var statuses []string
	if raw := c.Query("status"); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			if s = strings.TrimSpace(s); s != "" {
				statuses = append(statuses, s)
			}
		}
	}
	// Tanpa filter status = status aktif saja (spec §R: NOT IN
	// cancelled/returned) — cardinality NULL menghasilkan WHERE false.
	if len(statuses) == 0 {
		statuses = []string{
			"ordered", "revision_requested", "on_hold", "verified", "prepared",
			"ready", "blocked_c6", "dispensed", "external",
		}
	}
	var dateFrom, dateTo pgtype.Timestamptz
	if raw := c.Query("date"); raw != "" {
		loc, err := merchantLocation(ctx, q, merchantID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		day, err := time.ParseInLocation("2006-01-02", raw, loc)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid date, expected YYYY-MM-DD"})
			return
		}
		dateFrom = pgtype.Timestamptz{Time: day, Valid: true}
		dateTo = pgtype.Timestamptz{Time: day.Add(24 * time.Hour), Valid: true}
	}
	var cito pgtype.Bool
	if raw := c.Query("cito"); raw != "" {
		cito = pgtype.Bool{Bool: raw == "true", Valid: true}
	}
	var admissionID pgtype.UUID
	if raw := c.Query("admission_id"); raw != "" {
		id, ok := parseUUID(raw)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid admission_id"})
			return
		}
		admissionID = id
	}
	narcoticArchive := c.Query("narcotic_archive") == "true"

	limit := 20
	if raw := c.Query("limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 && v <= 200 {
			limit = v
		}
	}
	offset := 0
	if raw := c.Query("offset"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			offset = v
		}
	}
	var qText pgtype.Text
	if raw := c.Query("q"); raw != "" {
		qText = pgtype.Text{String: raw, Valid: true}
	}

	params := sqlcgen.ListPrescriptionWorklistParams{
		MerchantID: merchantID, Statuses: statuses,
		DateFrom: dateFrom, DateTo: dateTo, Q: qText,
		Cito: cito, AdmissionID: admissionID, NarcoticArchive: narcoticArchive,
		RowLimit: int32(limit), RowOffset: int32(offset),
	}
	rows, err := q.ListPrescriptionWorklist(ctx, params)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountPrescriptionWorklist(ctx, sqlcgen.CountPrescriptionWorklistParams{
		MerchantID: merchantID, Statuses: statuses,
		DateFrom: dateFrom, DateTo: dateTo, Q: qText,
		Cito: cito, AdmissionID: admissionID, NarcoticArchive: narcoticArchive,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// now = waktu transaksi (satuan hari txDayStart zona merchant — Global #4).
	txTime, err := q.TransactionTime(ctx)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	now := txTime.Time

	data := make([]gin.H, 0, len(rows))
	entries := make([]worklistEntry, 0, len(rows))
	for _, r := range rows {
		waiting := 0.0
		if r.CreatedAt.Valid {
			waiting = now.Sub(r.CreatedAt.Time).Minutes()
		}
		escalationDue := r.Status == "on_hold" && r.EscalateAt.Valid && now.After(r.EscalateAt.Time)

		totals, err := q.SumAdmissionSplitTotals(ctx, r.AdmissionID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		paidRaw, _, err := paymentStatusForAdmission(ctx, q, r.AdmissionID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		patientCents, err := numericToCents(totals.PatientTotal)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		payerCents, err := numericToCents(totals.PayerTotal)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		// kind komposisi split (KEPUTUSAN: none|plan|patient|mixed).
		kind := "none"
		if totals.SplitCount > 0 {
			switch {
			case patientCents == 0:
				kind = "plan"
			case payerCents == 0:
				kind = "patient"
			default:
				kind = "mixed"
			}
		}

		item := gin.H{
			"id":                uuidJSON(r.ID),
			"prescription_no":   r.PrescriptionNo,
			"status":            r.Status,
			"kind":              r.Kind,
			"is_cito":           r.IsCito,
			"contains_narcotic": r.ContainsNarcotic,
			"iter_requested":    r.IterRequested,
			"is_chronic":        r.IsChronic,
			"is_prb":            r.IsPrb,
			"has_compounded":    r.HasCompounded,
			"escalation_due":    escalationDue,
			"patient":           gin.H{"name": r.PatientName, "rm": textPtr(r.PatientMrn)},
			"prescriber_name":   textPtr(r.PrescriberName),
			"item_count":        r.ItemCount,
			"ordered_at":        tsJSON(r.CreatedAt),
			"waiting_minutes":   int(waiting),
			"problem_flag":      r.ProblemFlag,
			"billing_summary": gin.H{
				"kind":          kind,
				"total_patient": formatCents(patientCents),
				"totally_paid":  paidRaw,
			},
		}
		entries = append(entries, worklistEntry{item: item, problem: r.ProblemFlag, isCito: r.IsCito, waitingMin: waiting})
	}

	// Urutan kontrak: problem_flag DESC, is_cito DESC, waiting_minutes DESC —
	// dihitung/re-sort FIFO di handler (CATATAN HOP Task 1; SQL row_limit/offset).
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			a, b := entries[j-1], entries[j]
			ai, bi := a, b
			better := func(x, y worklistEntry) bool {
				if x.problem != y.problem {
					return x.problem
				}
				if x.isCito != y.isCito {
					return x.isCito
				}
				return x.waitingMin > y.waitingMin
			}
			// better(x,y) bermakna "x lebih dulu" → tukar hanya bila b
			// lebih dulu dari a (urutan CITO dulu, waiting desc).
			if better(bi, ai) {
				entries[j-1], entries[j] = bi, ai
			} else {
				break
			}
		}
	}
	for _, e := range entries {
		data = append(data, e.item)
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{"total": total}})
}

// ---- detail (GET /pharmacy/prescriptions/:id) ----

// ratToJSONNumber renders an exact money ratio as a JSON number (rupiah).
func ratToJSONNumber(r *big.Rat) any {
	if r == nil {
		return nil
	}
	f, _ := r.Float64()
	return f
}

// chargeMoney is the dispense-charge money of one service item (AC-50):
// amount = Σ split amount, quantity = charge quantity (unit_price = amount ÷ quantity).
type chargeMoney struct {
	amount   *big.Rat
	quantity pgtype.Numeric
}

// chargeAmountsByServiceItem sums the split amounts of the ACTIVE charges with
// source_ref = rx (AC-50: sumber harga = charge aktif, bukan query baru) keyed
// by service_item_id, plus the grand total across those charges. Split rows
// without a matching active charge of this rx are ignored.
func chargeAmountsByServiceItem(ctx context.Context, q *sqlcgen.Queries, rx sqlcgen.PharmacyPrescription) (map[string]*chargeMoney, *big.Rat, error) {
	charges, err := q.ListActiveChargesBySourceRef(ctx, rx.ID)
	if err != nil {
		return nil, nil, err
	}
	money := make(map[string]*chargeMoney, len(charges))
	svcByCharge := make(map[string]string, len(charges)) // charge_id → service_item_id
	total := new(big.Rat)
	for _, ch := range charges {
		money[ch.ServiceItemID.String()] = &chargeMoney{amount: new(big.Rat), quantity: ch.Quantity}
		svcByCharge[ch.ID.String()] = ch.ServiceItemID.String()
	}
	if len(charges) == 0 {
		return money, total, nil
	}
	splits, err := q.ListSplitsForAdmission(ctx, rx.AdmissionID)
	if err != nil {
		return nil, nil, err
	}
	for _, cs := range splits {
		svcID, ok := svcByCharge[cs.ChargeID.String()]
		if !ok {
			continue
		}
		cm := money[svcID]
		if a := numericToRat(cs.Amount); a != nil {
			cm.amount.Add(cm.amount, a)
			total.Add(total, a)
		}
	}
	return money, total, nil
}

// GetPrescriptionHandler godoc
// @Summary Detail gabungan resep (header + items + reviews + events + warnings + release)
// @Tags pharmacy
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id} [get]
func GetPrescriptionHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	companyID := AuthCompanyID(c)
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionView, merchantID) {
		return
	}
	rxID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	rx, err := q.GetPrescriptionByID(ctx, rxID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "prescription not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionView, rx.MerchantID) {
		return
	}

	// Setting lazy-create (kontrak: kedua GET dibungkus tx yang sama).
	if _, err := requireSetting(ctx, q, companyID, rx.MerchantID); err != nil {
		respondInternalError(c, err)
		return
	}

	items, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	reviews, err := q.ListPrescriptionReviews(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	events, err := q.ListPrescriptionEvents(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	admission, err := q.GetAdmissionByID(ctx, rx.AdmissionID)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// Warnings (kontrak plan baris 333): alergi exact/partial, stok, duplikasi.
	allergyWarnings := []gin.H{}
	allergies, err := q.ListPatientAllergiesByPerson(ctx, admission.PersonID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	normalize := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	for _, item := range items {
		var snap map[string]any
		_ = json.Unmarshal(item.ItemSnapshot, &snap)
		itemName, _ := snap["name"].(string)
		if itemName == "" {
			continue
		}
		name := normalize(itemName)
		for _, al := range allergies {
			substance := normalize(al.SubstanceName)
			if substance == "" {
				continue
			}
			match := ""
			switch {
			case substance == name:
				match = "exact"
			case strings.Contains(name, substance) || strings.Contains(substance, name):
				match = "partial"
			}
			if match != "" {
				allergyWarnings = append(allergyWarnings, gin.H{"substance": al.SubstanceName, "match": match})
			}
		}
	}

	itemIDs := make([]pgtype.UUID, 0, len(items))
	itemIDSet := map[string]bool{}
	for _, item := range items {
		itemIDs = append(itemIDs, item.ItemID)
		itemIDSet[item.ItemID.String()] = true
	}
	stockWarnings := []gin.H{}
	if len(itemIDs) > 0 {
		balances, err := q.SumStockAvailableByLocation(ctx, sqlcgen.SumStockAvailableByLocationParams{
			MerchantID: rx.MerchantID, LocationID: rx.ApotekLocationID, Items: itemIDs,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, b := range balances {
			stockWarnings = append(stockWarnings, gin.H{
				"item_id": uuidJSON(b.ItemID), "qty_available": numericJSON(b.QtyAvailable),
			})
		}
	}

	// Duplikasi: resep aktif lain pada kunjungan sama yang memuat item yang sama.
	duplicateWarnings := []gin.H{}
	activeSameVisit, err := q.ListActiveAdmissionPrescriptions(ctx, sqlcgen.ListActiveAdmissionPrescriptionsParams{
		PersonID: admission.PersonID, MerchantID: rx.MerchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, other := range activeSameVisit {
		if other.ID == rx.ID || other.AdmissionID != rx.AdmissionID {
			continue
		}
		otherItems, err := q.ListPrescriptionItems(ctx, other.ID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, oi := range otherItems {
			if itemIDSet[oi.ItemID.String()] {
				duplicateWarnings = append(duplicateWarnings, gin.H{
					"prescription_no": other.PrescriptionNo, "item_id": uuidJSON(oi.ItemID),
				})
			}
		}
	}

	release, err := releaseInfo(ctx, q, rowToPrescription(rx), rx.CompanyID, rx.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	header := prescriptionJSON(*rowToPrescription(rx))
	header["visit_no"] = rx.VisitNo
	header["patient"] = gin.H{
		"name": rx.PatientName, "rm": textPtr(rx.PatientMrn),
		"phone": textPtr(rx.PatientPhone), "address": textPtr(rx.PatientAddress),
	}
	header["prescriber_name"] = textPtr(rx.PrescriberName)

	// Harga item + tuslah + total dari charge aktif source_ref = rx (AC-50).
	// Resep luar (external_out) / billing_blocked_c6 → null/0 (FE menampilkan
	// strip C6/salinan) — tanpa query charge.
	tuslahFee := any(0)
	prescriptionTotal := any(0)
	chargeBySvc := map[string]*chargeMoney{}
	rxEnt := rowToPrescription(rx)
	if rxEnt.Kind != "external_out" && !rxEnt.BillingBlockedC6 {
		money, total, err := chargeAmountsByServiceItem(ctx, q, *rxEnt)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		chargeBySvc = money
		prescriptionTotal = ratToJSONNumber(total)
		if svcFee, err := q.GetMerchantServiceItemByType(ctx, sqlcgen.GetMerchantServiceItemByTypeParams{
			MerchantID: rx.MerchantID, ItemType: "pharmacy_fee",
		}); err == nil {
			if fee, ok := chargeBySvc[svcFee.ID.String()]; ok && fee.amount.Sign() != 0 {
				tuslahFee = ratToJSONNumber(fee.amount)
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			respondInternalError(c, err)
			return
		}
	}
	header["tuslah_fee"] = tuslahFee
	header["prescription_total"] = prescriptionTotal

	itemsJSON := make([]gin.H, 0, len(items))
	for _, it := range items {
		var unitPrice, priceTotal any
		if rxEnt.Kind != "external_out" && !rxEnt.BillingBlockedC6 {
			// Harga dari charge item terkait (service_item_id via merchant_item);
			// item tanpa referensi service item / tanpa charge → null (kontrak).
			if svc, err := q.GetMerchantItemServiceItem(ctx, sqlcgen.GetMerchantItemServiceItemParams{
				MerchantID: rx.MerchantID, ItemID: it.ItemID,
			}); err == nil {
				if cm, ok := chargeBySvc[svc.ID.String()]; ok && cm.amount.Sign() != 0 {
					priceTotal = ratToJSONNumber(cm.amount)
					if qty := numericToRat(cm.quantity); qty != nil && qty.Sign() != 0 {
						unitPrice = ratToJSONNumber(new(big.Rat).Quo(cm.amount, qty))
					}
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				respondInternalError(c, err)
				return
			}
		}
		itemsJSON = append(itemsJSON, gin.H{
			"id": uuidJSON(it.ID), "block_no": it.BlockNo, "block_kind": it.BlockKind,
			"racikan_name": textJSON(it.RacikanName), "racikan_form": textJSON(it.RacikanForm), "racikan_note": textJSON(it.RacikanNote),
			"item_id": uuidJSON(it.ItemID), "item_snapshot": rawJSON(it.ItemSnapshot),
			"dose": it.Dose, "route": it.Route, "frequency": it.Frequency,
			"days": it.Days, "quantity": numericJSON(it.Quantity), "instruction": textJSON(it.Instruction),
			"is_high_alert": it.IsHighAlert, "is_lasa": it.IsLasa, "line_status": it.LineStatus,
			"substituted_from_item_id": uuidJSON(it.SubstitutedFromItemID), "substitution_reason": textJSON(it.SubstitutionReason),
			"unit_price": unitPrice, "price_total": priceTotal,
			"row_version": it.RowVersion,
		})
	}
	reviewsJSON := make([]gin.H, 0, len(reviews))
	for _, rv := range reviews {
		reviewsJSON = append(reviewsJSON, gin.H{
			"id": uuidJSON(rv.ID), "group_name": rv.GroupName, "item_key": rv.ItemKey,
			"result": rv.Result, "note": textJSON(rv.Note), "resolved": boolPtrJSON(rv.Resolved),
			"assessed_by": uuidJSON(rv.AssessedBy), "assessed_at": tsJSON(rv.AssessedAt),
		})
	}
	eventsJSON := make([]gin.H, 0, len(events))
	for _, ev := range events {
		eventsJSON = append(eventsJSON, gin.H{
			"id": uuidJSON(ev.ID), "kind": ev.Kind, "actor_user_id": uuidJSON(ev.ActorUserID),
			"payload": rawJSON(ev.Payload), "created_at": tsJSON(ev.CreatedAt),
		})
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"prescription": header,
		"items":        itemsJSON,
		"reviews":      reviewsJSON,
		"events":       eventsJSON,
		"warnings": gin.H{
			"allergy":    allergyWarnings,
			"stock":      stockWarnings,
			"duplicates": duplicateWarnings,
		},
		"release": release,
	}})
}

// ---- iterate (POST /pharmacy/prescriptions/:id/iterate) ----

// IteratePrescriptionHandler godoc
// @Summary Iterasi resep → resep baru pada kunjungan aktif pasien
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body iteratePrescriptionRequest true "Kunjungan target"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/iterate [post]
func IteratePrescriptionHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionManage, merchantID) {
		return
	}
	rxID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req iteratePrescriptionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	targetID, okT := parseUUID(req.AdmissionID)
	if !okT {
		c.JSON(http.StatusBadRequest, gin.H{"error": "admission required"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	rx, err := q.GetPrescriptionByID(ctx, rxID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "prescription not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionManage, rx.MerchantID) {
		return
	}
	if rx.Kind == "external_out" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external out not allowed"})
		return
	}
	if rx.Status != "dispensed" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status transition"})
		return
	}
	if !rx.IterRequested || rx.ContainsNarcotic {
		c.JSON(http.StatusBadRequest, gin.H{"error": "iter not allowed for narcotics"})
		return
	}
	iterNo := 0
	if rx.IterNo.Valid {
		iterNo = int(rx.IterNo.Int32)
	}
	quota := 0
	if rx.IterQuota.Valid {
		quota = int(rx.IterQuota.Int32)
	}
	if iterNo >= quota {
		c.JSON(http.StatusBadRequest, gin.H{"error": "iter not available"})
		return
	}

	sourceAdmission, err := q.GetAdmissionByID(ctx, rx.AdmissionID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	target, err := q.GetAdmissionByID(ctx, targetID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "admission required"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if target.PersonID != sourceAdmission.PersonID ||
		target.Status == "discharged" || target.Status == "cancelled" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "admission required"})
		return
	}

	loc, err := merchantLocation(ctx, q, rx.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	dayStart, err := txDayStart(ctx, q, loc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	no, err := nextPrescriptionNo(ctx, q, rx.MerchantID, dayStart)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	sourceItems, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	newRx, err := q.CreatePrescription(ctx, sqlcgen.CreatePrescriptionParams{
		CompanyID: companyID, MerchantID: rx.MerchantID, AdmissionID: targetID,
		PrescriptionNo: no, Status: "ordered", Kind: "internal",
		IsCito: rx.IsCito, IterRequested: true, IterQuota: rx.IterQuota,
		IsChronic: rx.IsChronic, IsPrb: rx.IsPrb, IsDischargeMed: rx.IsDischargeMed,
		ContainsNarcotic: false, PrescriberUserID: rx.PrescriberUserID,
		PrescriberSnapshot: rx.PrescriberSnapshot,
		ApotekLocationID:   rx.ApotekLocationID, PharmacyNote: rx.PharmacyNote,
		PatientWeightKg: rx.PatientWeightKg,
		CopiedFromID:    rx.ID, IterNo: pgtype.Int4{Int32: int32(iterNo + 1), Valid: true},
		CreatedBy: userID, UpdatedBy: userID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, it := range sourceItems {
		if _, err := q.CreatePrescriptionItem(ctx, sqlcgen.CreatePrescriptionItemParams{
			CompanyID: companyID, PrescriptionID: newRx.ID,
			BlockNo: it.BlockNo, BlockKind: it.BlockKind,
			RacikanName: it.RacikanName, RacikanForm: it.RacikanForm, RacikanNote: it.RacikanNote,
			ItemID: it.ItemID, ItemSnapshot: it.ItemSnapshot,
			Dose: it.Dose, Route: it.Route, Frequency: it.Frequency,
			Days: it.Days, Quantity: it.Quantity, Instruction: it.Instruction,
			IsHighAlert: it.IsHighAlert, IsLasa: it.IsLasa,
			CreatedBy: userID, UpdatedBy: userID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, newRx.ID, userID, "iter_created",
		mustJSON(map[string]any{"copied_from_id": uuidJSON(rx.ID), "iter_no": iterNo + 1})); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": prescriptionJSON(newRx)})
}

// ---- template resep (AC-45) ----

// ListPrescriptionTemplatesHandler godoc
// @Summary Template resep pribadi (owner_user_id = user aktif)
// @Tags pharmacy
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Router /pharmacy/templates [get]
func ListPrescriptionTemplatesHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionCreate, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListPrescriptionTemplates(c.Request.Context(), sqlcgen.ListPrescriptionTemplatesParams{
		CompanyID: AuthCompanyID(c), OwnerUserID: AuthUserID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, t := range rows {
		data = append(data, gin.H{
			"id": uuidJSON(t.ID), "name": t.Name, "note": textJSON(t.Note),
			"item_count": t.ItemCount, "created_at": tsJSON(t.CreatedAt), "updated_at": tsJSON(t.UpdatedAt),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// CreatePrescriptionTemplateHandler godoc
// @Summary Simpan blok resep sebagai template pribadi
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body templateRequest true "Template"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/templates [post]
func CreatePrescriptionTemplateHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionCreate, merchantID) {
		return
	}
	var req templateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()

	// Validasi prescribable yang sama dengan order (kontrak AC-45); hasilnya
	// langsung dipakai untuk snapshot item template.
	templateItems, _, literal, err := validatePrescriptionBlocks(ctx, q, merchantID, req.Blocks, false)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if literal != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": literal})
		return
	}

	t, err := q.CreatePrescriptionTemplate(ctx, sqlcgen.CreatePrescriptionTemplateParams{
		CompanyID: companyID, OwnerUserID: userID, Name: req.Name, Note: optText(req.Note),
		CreatedBy: userID, UpdatedBy: userID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, v := range templateItems {
		if _, err := q.CreatePrescriptionTemplateItem(ctx, sqlcgen.CreatePrescriptionTemplateItemParams{
			CompanyID: companyID, TemplateID: t.ID,
			BlockNo: int32(v.block.BlockNo), BlockKind: v.block.BlockKind,
			RacikanName: optText(v.block.RacikanName), RacikanForm: optText(v.block.RacikanForm), RacikanNote: optText(v.block.RacikanNote),
			ItemID: v.info.ItemID, ItemSnapshot: itemSnapshotJSON(v.info),
			Dose: v.item.Dose, Route: v.item.Route, Frequency: v.item.Frequency,
			Days: int32(v.item.Days), Quantity: floatToNumeric(*v.item.Quantity),
			Instruction: optText(v.item.Instruction),
			CreatedBy:   userID, UpdatedBy: userID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"id": uuidJSON(t.ID), "name": t.Name, "note": textJSON(t.Note),
	}})
}

// DeletePrescriptionTemplateHandler godoc
// @Summary Soft delete template resep (pemilik saja)
// @Tags pharmacy
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /pharmacy/templates/{id} [delete]
func DeletePrescriptionTemplateHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionCreate, merchantID) {
		return
	}
	tID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	_, err := q.SoftDeletePrescriptionTemplate(c.Request.Context(), sqlcgen.SoftDeletePrescriptionTemplateParams{
		ID: tID, OwnerUserID: AuthUserID(c), DeletedBy: AuthUserID(c),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": true}})
}
