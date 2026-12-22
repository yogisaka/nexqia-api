// internal/server/pharmacy_settings.go
// Farmasi Rajal v1 (spec 2026-12-22-farmasi-rajal-rebaseline): setting
// farmasi merchant (lazy create — GET ikut dibungkus RunRequestTx karena
// INSERT … ON CONFLICT DO NOTHING menulis baris default).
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

// RegisterPharmacySettingsRoutes wires the settings endpoints (server.go).
func RegisterPharmacySettingsRoutes(rg *gin.RouterGroup) {
	rg.GET("/pharmacy/settings", GetPharmacySettingsHandler)
	rg.PUT("/pharmacy/settings", PutPharmacySettingsHandler)
}

// pharmacySettingJSON renders one pharmacy.merchant_setting row.
func pharmacySettingJSON(s sqlcgen.GetPharmacyMerchantSettingRow) gin.H {
	return gin.H{
		"merchant_id":              uuidJSON(s.MerchantID),
		"release_policy":           s.ReleasePolicy,
		"handover_mode":            s.HandoverMode,
		"external_rx_max_age_days": s.ExternalRxMaxAgeDays,
		"allow_external_narcotic":  s.AllowExternalNarcotic,
		"hold_sla_minutes":         s.HoldSlaMinutes,
		"row_version":              s.RowVersion,
	}
}

// GetPharmacySettingsHandler godoc
// @Summary Baca setting farmasi merchant (lazy create baris default)
// @Tags pharmacy
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Router /pharmacy/settings [get]
func GetPharmacySettingsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	companyID := AuthCompanyID(c)
	if !RequirePermissionForMerchant(c, PermPharmacySettingManage, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	setting, err := requireSetting(c.Request.Context(), q, companyID, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": pharmacySettingJSON(setting)})
}

type pharmacySettingsPatch struct {
	ReleasePolicy         *string `json:"release_policy"`
	HandoverMode          *string `json:"handover_mode"`
	ExternalRxMaxAgeDays  *int32  `json:"external_rx_max_age_days"`
	AllowExternalNarcotic *bool   `json:"allow_external_narcotic"`
	HoldSlaMinutes        *int32  `json:"hold_sla_minutes"`
	RowVersion            int32   `json:"row_version" binding:"required"`
}

// PutPharmacySettingsHandler godoc
// @Summary Ubah sebagian setting farmasi merchant (patch COALESCE + row_version)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body pharmacySettingsPatch true "Setting"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /pharmacy/settings [put]
func PutPharmacySettingsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	if !RequirePermissionForMerchant(c, PermPharmacySettingManage, merchantID) {
		return
	}
	var req pharmacySettingsPatch
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Validasi domain mengikuti CHECK kolom (pelanggaran CHECK = 500 →
	// dijaga di sini sebagai 400).
	if req.ReleasePolicy != nil {
		if v := strings.TrimSpace(*req.ReleasePolicy); v != "pay_first" && v != "trust" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid release_policy"})
			return
		}
	}
	if req.HandoverMode != nil {
		if v := strings.TrimSpace(*req.HandoverMode); v != "internal" && v != "external" && v != "both" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid handover_mode"})
			return
		}
	}
	if req.ExternalRxMaxAgeDays != nil && (*req.ExternalRxMaxAgeDays < 0 || *req.ExternalRxMaxAgeDays > 7) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid external_rx_max_age_days"})
		return
	}
	if req.HoldSlaMinutes != nil && *req.HoldSlaMinutes < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid hold_sla_minutes"})
		return
	}

	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	current, err := requireSetting(ctx, q, companyID, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var policy, handover pgtype.Text
	if req.ReleasePolicy != nil {
		policy = pgtype.Text{String: strings.TrimSpace(*req.ReleasePolicy), Valid: true}
	}
	if req.HandoverMode != nil {
		handover = pgtype.Text{String: strings.TrimSpace(*req.HandoverMode), Valid: true}
	}
	var maxAge pgtype.Int4
	if req.ExternalRxMaxAgeDays != nil {
		maxAge = pgtype.Int4{Int32: *req.ExternalRxMaxAgeDays, Valid: true}
	}
	var sla pgtype.Int4
	if req.HoldSlaMinutes != nil {
		sla = pgtype.Int4{Int32: *req.HoldSlaMinutes, Valid: true}
	}
	updated, err := q.UpdatePharmacyMerchantSetting(ctx, sqlcgen.UpdatePharmacyMerchantSettingParams{
		MerchantID:            merchantID,
		ReleasePolicy:         policy,
		HandoverMode:          handover,
		ExternalRxMaxAgeDays:  maxAge,
		AllowExternalNarcotic: pgtype.Bool{Bool: req.AllowExternalNarcotic != nil && *req.AllowExternalNarcotic, Valid: req.AllowExternalNarcotic != nil},
		HoldSlaMinutes:        sla,
		UpdatedBy:             userID,
		RowVersion:            current.RowVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "setting changed concurrently"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": pharmacySettingJSON(sqlcgen.GetPharmacyMerchantSettingRow(updated))})
}
