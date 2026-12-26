// internal/server/cashier_method.go
// Kasir Rajal v1 (spec 2026-12-23-kasir-rajal-v1 §T.4a): master metode
// pembayaran (lazy-seed 5 default) + setting kasir per merchant.
// Baca: salah satu cashier.payment.create / cashier.session.manage /
// cashier.method.manage; tulis: cashier.method.manage.
package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// Izin kasir + laporan kas (migrasi 000142 blok L; UUID seri 0004 071-077).
const (
	PermCashierPaymentCreate  = "cashier.payment.create"
	PermCashierSessionManage  = "cashier.session.manage"
	PermCashierSessionVerify  = "cashier.session.verify"
	PermCashierMethodManage   = "cashier.method.manage"
	PermCashierDiscountManage = "cashier.discount.manage"
	PermCashierRefundApprove  = "cashier.refund.approve"
	PermReportingCashView     = "reporting.cash.view"
)

// RegisterCashierMasterRoutes — metode pembayaran, alasan, bank, setting kasir (plan-01 Task 3–4).
func RegisterCashierMasterRoutes(rg *gin.RouterGroup) {
	rg.GET("/cashier/payment-methods", ListCashierPaymentMethodsHandler)
	rg.POST("/cashier/payment-methods", CreateCashierPaymentMethodHandler)
	rg.PATCH("/cashier/payment-methods/:id", UpdateCashierPaymentMethodHandler)
	rg.DELETE("/cashier/payment-methods/:id", DeleteCashierPaymentMethodHandler)
	rg.GET("/cashier/settings", GetCashierSettingsHandler)
	rg.PUT("/cashier/settings", PutCashierSettingsHandler)
	registerCashierReasonRoutes(rg)
}

// cashierMerchant resolves the active merchant from the X-Merchant-ID header
// (pola requireMerchantHeader — AuthMerchantID membaca claim "mid" yang kosong
// pada token yang dicetak sebelum merchant dibuat).
func cashierMerchant(c *gin.Context) (pgtype.UUID, bool) {
	return requireMerchantHeader(c)
}

// cashierReadGate allows the read endpoints to any of the three cashier read
// permissions; writes 403 and returns the header merchant + false otherwise.
func cashierReadGate(c *gin.Context) (pgtype.UUID, bool) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return pgtype.UUID{}, false
	}
	if !RequireAnyPermissionForMerchant(c, merchantID,
		PermCashierPaymentCreate, PermCashierSessionManage, PermCashierMethodManage) {
		return pgtype.UUID{}, false
	}
	return merchantID, true
}

// cashierManageGate requires cashier.method.manage at the header merchant;
// writes 403 and returns false otherwise.
func cashierManageGate(c *gin.Context) (pgtype.UUID, bool) {
	merchantID, ok := cashierMerchant(c)
	if !ok {
		return pgtype.UUID{}, false
	}
	if !RequirePermissionForMerchant(c, PermCashierMethodManage, merchantID) {
		return pgtype.UUID{}, false
	}
	return merchantID, true
}

// cashierMethodJSON renders one payment method row (spec §T.4a snake_case).
func cashierMethodJSON(row sqlcgen.ListPaymentMethodsRow, inUse bool) gin.H {
	return gin.H{
		"id":          row.ID.String(),
		"code":        row.Code,
		"name":        row.Name,
		"kind":        row.Kind,
		"is_active":   row.IsActive,
		"sort_order":  row.SortOrder,
		"in_use":      inUse,
		"row_version": row.RowVersion,
	}
}

// cashierUniqueConflict maps a 23505 violation to the contract message by the
// PG constraint name (plan §T.4a POST).
func cashierUniqueConflict(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return "", false
	}
	switch pgErr.ConstraintName {
	case "uq_payment_method_code":
		return "payment method code already exists", true
	case "uq_payment_method_name":
		return "payment method name already exists", true
	case "uq_payment_method_cash":
		return "cash method already exists", true
	}
	return "", false
}

// ListCashierPaymentMethodsHandler godoc
// @Summary List cashier payment methods (lazy-seed 5 defaults)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Router /cashier/payment-methods [get]
func ListCashierPaymentMethodsHandler(c *gin.Context) {
	merchantID, ok := cashierReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	companyID := AuthCompanyID(c)
	// Lazy seed dua statement (KOREKSI main 26 Des): tx selalu melihat
	// tulisannya sendiri, jadi seed lalu list dalam tx yang sama.
	if _, err := q.SeedPaymentMethods(c.Request.Context(), sqlcgen.SeedPaymentMethodsParams{
		CompanyID: companyID, MerchantID: merchantID,
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	rows, err := q.ListPaymentMethods(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		inUse, err := q.PaymentMethodInUse(c.Request.Context(), row.ID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data = append(data, cashierMethodJSON(row, inUse.Bool))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

type createCashierPaymentMethodRequest struct {
	Code      *string `json:"code"`
	Name      *string `json:"name"`
	Kind      *string `json:"kind"`
	IsActive  *bool   `json:"is_active"`
	SortOrder *int32  `json:"sort_order"`
}

// CreateCashierPaymentMethodHandler godoc
// @Summary Create a cashier payment method
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body createCashierPaymentMethodRequest true "Payment method"
// @Success 201 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/payment-methods [post]
func CreateCashierPaymentMethodHandler(c *gin.Context) {
	merchantID, ok := cashierManageGate(c)
	if !ok {
		return
	}
	var req createCashierPaymentMethodRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if req.Code == nil || req.Name == nil || req.Kind == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}
	sortOrder := int32(100)
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}
	q := sqlcgen.New(TxFromContext(c))
	row, err := q.InsertPaymentMethod(c.Request.Context(), sqlcgen.InsertPaymentMethodParams{
		CompanyID:  AuthCompanyID(c),
		MerchantID: merchantID,
		Code:       *req.Code,
		Name:       *req.Name,
		Kind:       *req.Kind,
		IsActive:   isActive,
		SortOrder:  sortOrder,
		CreatedBy:  AuthUserID(c),
	})
	if err != nil {
		if msg, ok := cashierUniqueConflict(err); ok {
			c.JSON(http.StatusConflict, gin.H{"error": msg})
			return
		}
		respondInternalError(c, err)
		return
	}
	inUse, err := q.PaymentMethodInUse(c.Request.Context(), row.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": cashierMethodJSON(sqlcgen.ListPaymentMethodsRow{
		ID: row.ID, CompanyID: row.CompanyID, MerchantID: row.MerchantID,
		Code: row.Code, Name: row.Name, Kind: row.Kind, IsActive: row.IsActive,
		SortOrder: row.SortOrder, RowVersion: row.RowVersion,
	}, inUse.Bool), "meta": gin.H{}})
}

type updateCashierPaymentMethodRequest struct {
	Code       *string `json:"code"`
	Name       *string `json:"name"`
	Kind       *string `json:"kind"`
	IsActive   *bool   `json:"is_active"`
	SortOrder  *int32  `json:"sort_order"`
	RowVersion *int32  `json:"row_version"`
}

// UpdateCashierPaymentMethodHandler godoc
// @Summary Patch a cashier payment method (optimistic row_version)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Payment method UUID"
// @Param request body updateCashierPaymentMethodRequest true "Patch data + row_version"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/payment-methods/{id} [patch]
func UpdateCashierPaymentMethodHandler(c *gin.Context) {
	merchantID, ok := cashierManageGate(c)
	if !ok {
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	var req updateCashierPaymentMethodRequest
	if err := json.Unmarshal(body, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if req.RowVersion == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "row_version wajib dikirim"})
		return
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(body, &raw)
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "id tidak valid"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if _, err := q.GetPaymentMethod(c.Request.Context(), sqlcgen.GetPaymentMethodParams{
		ID: id, MerchantID: merchantID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "payment method not found"})
			return
		}
		respondInternalError(c, err)
		return
	}
	params := sqlcgen.UpdatePaymentMethodParams{
		UpdatedBy:  AuthUserID(c),
		ID:         id,
		MerchantID: merchantID,
		RowVersion: *req.RowVersion,
	}
	if _, ok := raw["code"]; ok {
		params.Code = textPtrNarg(req.Code)
	}
	if _, ok := raw["name"]; ok {
		params.Name = textPtrNarg(req.Name)
	}
	if _, ok := raw["kind"]; ok {
		params.Kind = textPtrNarg(req.Kind)
	}
	if _, ok := raw["is_active"]; ok && req.IsActive != nil {
		params.IsActive = pgtype.Bool{Bool: *req.IsActive, Valid: true}
	}
	if _, ok := raw["sort_order"]; ok && req.SortOrder != nil {
		params.SortOrder = pgtype.Int4{Int32: *req.SortOrder, Valid: true}
	}
	if _, err := q.UpdatePaymentMethod(c.Request.Context(), params); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "stale_version", "message": "Data sudah berubah — muat ulang lalu coba lagi"})
			return
		}
		if msg, ok := cashierUniqueConflict(err); ok {
			c.JSON(http.StatusConflict, gin.H{"error": msg})
			return
		}
		respondInternalError(c, err)
		return
	}
	row, err := q.GetPaymentMethod(c.Request.Context(), sqlcgen.GetPaymentMethodParams{
		ID: id, MerchantID: merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	inUse, err := q.PaymentMethodInUse(c.Request.Context(), row.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": cashierMethodJSON(sqlcgen.ListPaymentMethodsRow{
		ID: row.ID, CompanyID: row.CompanyID, MerchantID: row.MerchantID,
		Code: row.Code, Name: row.Name, Kind: row.Kind, IsActive: row.IsActive,
		SortOrder: row.SortOrder, RowVersion: row.RowVersion,
	}, inUse.Bool), "meta": gin.H{}})
}

// DeleteCashierPaymentMethodHandler godoc
// @Summary Delete a cashier payment method (blocked when in use)
// @Tags cashier
// @Security BearerAuth
// @Param id path string true "Payment method UUID"
// @Success 204
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/payment-methods/{id} [delete]
func DeleteCashierPaymentMethodHandler(c *gin.Context) {
	merchantID, ok := cashierManageGate(c)
	if !ok {
		return
	}
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "id tidak valid"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if _, err := q.GetPaymentMethod(c.Request.Context(), sqlcgen.GetPaymentMethodParams{
		ID: id, MerchantID: merchantID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "payment method not found"})
			return
		}
		respondInternalError(c, err)
		return
	}
	inUse, err := q.PaymentMethodInUse(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if inUse.Bool {
		c.JSON(http.StatusConflict, gin.H{"error": "payment method in use"})
		return
	}
	n, err := q.DeletePaymentMethod(c.Request.Context(), sqlcgen.DeletePaymentMethodParams{
		ID: id, MerchantID: merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "payment method not found"})
		return
	}
	c.Status(http.StatusNoContent)
}

// cashierSettingJSON renders one cashier.merchant_setting row (spec §T.4a —
// tanpa merchant_id).
func cashierSettingJSON(s sqlcgen.GetCashierSettingRow) gin.H {
	threshold, err := numericToCents(s.CloseThresholdAmount)
	if err != nil {
		threshold = 0
	}
	return gin.H{
		"close_mode":             s.CloseMode,
		"close_threshold_amount": formatCents(threshold),
		"receipt_layout":         s.ReceiptLayout,
		"row_version":            s.RowVersion,
	}
}

// GetCashierSettingsHandler godoc
// @Summary Baca setting kasir merchant (lazy create baris default)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Router /cashier/settings [get]
func GetCashierSettingsHandler(c *gin.Context) {
	merchantID, ok := cashierReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	setting, err := q.GetCashierSetting(c.Request.Context(), sqlcgen.GetCashierSettingParams{
		MerchantID: merchantID, CompanyID: AuthCompanyID(c),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// Dua GET pertama bersamaan: ins 0 baris + snapshot belum melihat
		// baris pemenang — ulangi query SEKALI (plan §T.4a).
		setting, err = q.GetCashierSetting(c.Request.Context(), sqlcgen.GetCashierSettingParams{
			MerchantID: merchantID, CompanyID: AuthCompanyID(c),
		})
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": cashierSettingJSON(setting), "meta": gin.H{}})
}

type cashierSettingsPatch struct {
	CloseMode            *string `json:"close_mode"`
	CloseThresholdAmount *string `json:"close_threshold_amount"`
	ReceiptLayout        *string `json:"receipt_layout"`
	RowVersion           *int32  `json:"row_version"`
}

// PutCashierSettingsHandler godoc
// @Summary Ubah sebagian setting kasir merchant (lazy create + patch COALESCE + row_version)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body cashierSettingsPatch true "Setting"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/settings [put]
func PutCashierSettingsHandler(c *gin.Context) {
	merchantID, ok := cashierManageGate(c)
	if !ok {
		return
	}
	var req cashierSettingsPatch
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if req.RowVersion == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "row_version wajib dikirim"})
		return
	}
	// Validasi domain mengikuti CHECK kolom (pelanggaran CHECK = 500 →
	// dijaga di sini sebagai 400, pola PutPharmacySettingsHandler).
	if req.CloseMode != nil {
		if v := *req.CloseMode; v != "self" && v != "supervisor" && v != "threshold" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid close mode"})
			return
		}
	}
	if req.ReceiptLayout != nil {
		if v := *req.ReceiptLayout; v != "full" && v != "thermal" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid receipt layout"})
			return
		}
	}
	var threshold pgtype.Numeric
	if req.CloseThresholdAmount != nil {
		cents, err := parseCents(*req.CloseThresholdAmount)
		if err != nil || cents < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "close threshold must be >= 0"})
			return
		}
		threshold = centsToNumeric(cents)
	}
	q := sqlcgen.New(TxFromContext(c))
	// Baris BELUM ada (belum pernah GET): lazy-create dulu (row_version=1)
	// lalu update dengan row_version klien.
	if _, err := q.GetCashierSetting(c.Request.Context(), sqlcgen.GetCashierSettingParams{
		MerchantID: merchantID, CompanyID: AuthCompanyID(c),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	row, err := q.UpdateCashierSetting(c.Request.Context(), sqlcgen.UpdateCashierSettingParams{
		CloseMode:            textPtrNarg(req.CloseMode),
		CloseThresholdAmount: threshold,
		ReceiptLayout:        textPtrNarg(req.ReceiptLayout),
		UpdatedBy:            AuthUserID(c),
		MerchantID:           merchantID,
		RowVersion:           *req.RowVersion,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "stale_version", "message": "Data sudah berubah — muat ulang lalu coba lagi"})
			return
		}
		respondInternalError(c, err)
		return
	}
	setting, err := q.GetCashierSetting(c.Request.Context(), sqlcgen.GetCashierSettingParams{
		MerchantID: merchantID, CompanyID: AuthCompanyID(c),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	_ = row
	c.JSON(http.StatusOK, gin.H{"data": cashierSettingJSON(setting), "meta": gin.H{}})
}
