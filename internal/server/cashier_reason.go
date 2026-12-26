// internal/server/cashier_reason.go
// Kasir Rajal v1 (spec 2026-12-23-kasir-rajal-v1 §T.3): master alasan
// berkategori (lazy-seed 37 sistem) + bank (lazy-seed 20) + setting guard hapus.
// Baca: salah satu cashier.payment.create / cashier.session.manage /
// cashier.method.manage; tulis: cashier.method.manage.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// registerCashierReasonRoutes — alasan + bank (plan-01 Task 4).
func registerCashierReasonRoutes(rg *gin.RouterGroup) {
	rg.GET("/cashier/reasons", ListCashierReasonsHandler)
	rg.POST("/cashier/reasons", CreateCashierReasonHandler)
	rg.PATCH("/cashier/reasons/:id", UpdateCashierReasonHandler)
	rg.DELETE("/cashier/reasons/:id", DeleteCashierReasonHandler)
	rg.GET("/cashier/banks", ListCashierBanksHandler)
	rg.POST("/cashier/banks", CreateCashierBankHandler)
	rg.PATCH("/cashier/banks/:id", UpdateCashierBankHandler)
	rg.DELETE("/cashier/banks/:id", DeleteCashierBankHandler)
}

// cashierReasonCategories — nilai CHECK kolom category (000142).
var cashierReasonCategories = map[string]bool{
	"discount": true, "receipt_void": true, "refund_request": true, "refund_reject": true,
	"shift_variance": true, "shift_force_close": true, "shift_verify_reject": true,
	"line_void": true, "movement_void": true,
}

// reasonCodeFromName builds the optional reason code from the name: lowercase,
// non-[a-z0-9] → '_', edge underscores trimmed, max 32 chars.
func reasonCodeFromName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	code := strings.Trim(b.String(), "_")
	if len(code) > 32 {
		code = code[:32]
	}
	return strings.Trim(code, "_")
}

// cashierReasonJSON renders one cashier.reason row (spec §T.4a snake_case).
func cashierReasonJSON(row sqlcgen.ListReasonsRow, inUse bool) gin.H {
	return gin.H{
		"id":          row.ID.String(),
		"category":    row.Category,
		"code":        row.Code,
		"name":        row.Name,
		"is_active":   row.IsActive,
		"sort_order":  row.SortOrder,
		"is_system":   row.IsSystem,
		"in_use":      inUse,
		"row_version": row.RowVersion,
	}
}

// cashierBankJSON renders one cashier.bank row (spec §T.4a snake_case).
func cashierBankJSON(row sqlcgen.ListBanksRow, inUse bool) gin.H {
	return gin.H{
		"id":          row.ID.String(),
		"code":        row.Code,
		"name":        row.Name,
		"is_active":   row.IsActive,
		"sort_order":  row.SortOrder,
		"is_system":   row.IsSystem,
		"in_use":      inUse,
		"row_version": row.RowVersion,
	}
}

// validateCashierReasonFields pre-validates the CHECK constraints of
// cashier.reason (pola validateManufacturerFields: pelanggaran CHECK → 400
// validation_failed, bukan 500).
func validateCashierReasonFields(category, code, name string) (string, bool) {
	if !cashierReasonCategories[category] {
		return "Kategori tidak valid", false
	}
	if code != "" && !isReasonCode(code, 32) {
		return "Kode hanya boleh huruf kecil, angka, tanda hubung, garis bawah (maks. 32)", false
	}
	if len(name) < 1 || len(name) > 120 {
		return "Nama wajib 1-120 karakter", false
	}
	return "", true
}

// isReasonCode reports whether code matches ^[a-z0-9_-]{1,max}$.
func isReasonCode(code string, max int) bool {
	if len(code) < 1 || len(code) > max {
		return false
	}
	for _, r := range code {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// validateCashierBankFields pre-validates the CHECK constraints of
// cashier.bank (pola manufacturer).
func validateCashierBankFields(code, name string) (string, bool) {
	if !isReasonCode(code, 16) {
		return "Kode hanya boleh huruf kecil, angka, tanda hubung, garis bawah (maks. 16)", false
	}
	if len(name) < 1 || len(name) > 80 {
		return "Nama wajib 1-80 karakter", false
	}
	return "", true
}

// ListCashierReasonsHandler godoc
// @Summary List cashier reasons (lazy-seed 37 system rows)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Router /cashier/reasons [get]
func ListCashierReasonsHandler(c *gin.Context) {
	merchantID, ok := cashierReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Lazy seed dua statement (KOREKSI main 26 Des): seed lalu list dalam
	// transaksi yang sama — tx melihat tulisannya sendiri.
	if _, err := q.SeedReasons(c.Request.Context(), sqlcgen.SeedReasonsParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	rows, err := q.ListReasons(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		inUse, err := q.ReasonInUse(c.Request.Context(), row.ID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data = append(data, cashierReasonJSON(row, inUse.Bool))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

type createCashierReasonRequest struct {
	Category  *string `json:"category"`
	Code      *string `json:"code"`
	Name      *string `json:"name"`
	IsActive  *bool   `json:"is_active"`
	SortOrder *int32  `json:"sort_order"`
}

// CreateCashierReasonHandler godoc
// @Summary Create a cashier reason (code optional — derived from name)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body createCashierReasonRequest true "Reason"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/reasons [post]
func CreateCashierReasonHandler(c *gin.Context) {
	merchantID, ok := cashierManageGate(c)
	if !ok {
		return
	}
	var req createCashierReasonRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if req.Category == nil || req.Name == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	code := ""
	if req.Code != nil {
		code = strings.TrimSpace(*req.Code)
	}
	if msg, ok := validateCashierReasonFields(*req.Category, code, *req.Name); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": msg})
		return
	}
	if code == "" {
		// Kode opsional: dibuat dari nama (lowercase, non-[a-z0-9] → '_',
		// potong 32); bentrok dalam kategori → akhiran _2, _3, …
		base := reasonCodeFromName(*req.Name)
		if base == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "Nama tidak dapat menjadi kode — isi kode manual"})
			return
		}
		existing, err := qSeedAndListReasons(c, merchantID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		taken := map[string]bool{}
		for _, row := range existing {
			if row.Category == *req.Category {
				taken[row.Code] = true
			}
		}
		code = base
		for suffix := 2; taken[code]; suffix++ {
			s := fmt.Sprintf("_%d", suffix)
			code = base
			if len(code)+len(s) > 32 {
				code = code[:32-len(s)]
			}
			code += s
		}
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
	row, err := q.InsertReason(c.Request.Context(), sqlcgen.InsertReasonParams{
		CompanyID:  AuthCompanyID(c),
		MerchantID: merchantID,
		Category:   *req.Category,
		Code:       code,
		Name:       *req.Name,
		IsActive:   isActive,
		SortOrder:  sortOrder,
		CreatedBy:  AuthUserID(c),
	})
	if err != nil {
		if isCashierUnique(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "reason already exists"})
			return
		}
		respondInternalError(c, err)
		return
	}
	inUse, err := q.ReasonInUse(c.Request.Context(), row.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": cashierReasonJSON(sqlcgen.ListReasonsRow{
		ID: row.ID, Category: row.Category, Code: row.Code, Name: row.Name,
		IsActive: row.IsActive, SortOrder: row.SortOrder, IsSystem: row.IsSystem,
		RowVersion: row.RowVersion,
	}, inUse.Bool), "meta": gin.H{}})
}

// qSeedAndListReasons seeds then lists reasons (dedupe set for generated codes).
func qSeedAndListReasons(c *gin.Context, merchantID pgtype.UUID) ([]sqlcgen.ListReasonsRow, error) {
	q := sqlcgen.New(TxFromContext(c))
	if _, err := q.SeedReasons(c.Request.Context(), sqlcgen.SeedReasonsParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
	}); err != nil {
		return nil, err
	}
	return q.ListReasons(c.Request.Context(), merchantID)
}

// isCashierUnique reports whether err is a 23505 unique violation (reason/bank).
func isCashierUnique(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

type updateCashierReasonRequest struct {
	Category   *string `json:"category"`
	Code       *string `json:"code"`
	Name       *string `json:"name"`
	IsActive   *bool   `json:"is_active"`
	SortOrder  *int32  `json:"sort_order"`
	RowVersion *int32  `json:"row_version"`
}

// UpdateCashierReasonHandler godoc
// @Summary Patch a cashier reason (optimistic row_version; sistem tak boleh pindah kategori)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Reason UUID"
// @Param request body updateCashierReasonRequest true "Patch data + row_version"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/reasons/{id} [patch]
func UpdateCashierReasonHandler(c *gin.Context) {
	merchantID, ok := cashierManageGate(c)
	if !ok {
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	var req updateCashierReasonRequest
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
	old, err := q.GetReason(c.Request.Context(), sqlcgen.GetReasonParams{ID: id, MerchantID: merchantID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "reason not found"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// Baris sistem DILARANG pindah kategori (plan §T.3); nonaktifkan boleh.
	if old.IsSystem && rawHasCategoryChange(raw, req.Category, old.Category) {
		c.JSON(http.StatusConflict, gin.H{"error": "system reason cannot be moved"})
		return
	}
	category := old.Category
	if _, ok := raw["category"]; ok && req.Category != nil {
		category = *req.Category
	}
	code := old.Code
	if _, ok := raw["code"]; ok && req.Code != nil {
		code = *req.Code
	}
	name := old.Name
	if _, ok := raw["name"]; ok && req.Name != nil {
		name = *req.Name
	}
	if msg, ok := validateCashierReasonFields(category, code, name); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": msg})
		return
	}
	params := sqlcgen.UpdateReasonParams{
		UpdatedBy:  AuthUserID(c),
		ID:         id,
		MerchantID: merchantID,
		RowVersion: *req.RowVersion,
	}
	if _, ok := raw["category"]; ok && req.Category != nil {
		params.Category = textPtrNarg(req.Category)
	}
	if _, ok := raw["code"]; ok && req.Code != nil {
		params.Code = textPtrNarg(req.Code)
	}
	if _, ok := raw["name"]; ok && req.Name != nil {
		params.Name = textPtrNarg(req.Name)
	}
	if _, ok := raw["is_active"]; ok && req.IsActive != nil {
		params.IsActive = pgtype.Bool{Bool: *req.IsActive, Valid: true}
	}
	if _, ok := raw["sort_order"]; ok && req.SortOrder != nil {
		params.SortOrder = pgtype.Int4{Int32: *req.SortOrder, Valid: true}
	}
	if _, err := q.UpdateReason(c.Request.Context(), params); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "stale_version", "message": "Data sudah berubah — muat ulang lalu coba lagi"})
			return
		}
		if isCashierUnique(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "reason already exists"})
			return
		}
		respondInternalError(c, err)
		return
	}
	row, err := q.GetReason(c.Request.Context(), sqlcgen.GetReasonParams{ID: id, MerchantID: merchantID})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	inUse, err := q.ReasonInUse(c.Request.Context(), row.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": cashierReasonJSON(sqlcgen.ListReasonsRow{
		ID: row.ID, Category: row.Category, Code: row.Code, Name: row.Name,
		IsActive: row.IsActive, SortOrder: row.SortOrder, IsSystem: row.IsSystem,
		RowVersion: row.RowVersion,
	}, inUse.Bool), "meta": gin.H{}})
}

// rawHasCategoryChange reports whether the patch moves the row to another
// category.
func rawHasCategoryChange(raw map[string]json.RawMessage, newCategory *string, old string) bool {
	if _, ok := raw["category"]; !ok || newCategory == nil {
		return false
	}
	return *newCategory != old
}

// DeleteCashierReasonHandler godoc
// @Summary Delete a cashier reason (sistem tidak dapat dihapus; dipakai → 409)
// @Tags cashier
// @Security BearerAuth
// @Param id path string true "Reason UUID"
// @Success 204
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/reasons/{id} [delete]
func DeleteCashierReasonHandler(c *gin.Context) {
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
	old, err := q.GetReason(c.Request.Context(), sqlcgen.GetReasonParams{ID: id, MerchantID: merchantID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "reason not found"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// Urutan cek DELETE sama dengan bank: baris sistem yang DIPAKAI →
	// "reason in use"; baris sistem bebas → "system reason cannot be deleted".
	inUse, err := q.ReasonInUse(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if inUse.Bool {
		c.JSON(http.StatusConflict, gin.H{"error": "reason in use"})
		return
	}
	if old.IsSystem {
		c.JSON(http.StatusConflict, gin.H{"error": "system reason cannot be deleted"})
		return
	}
	n, err := q.DeleteReason(c.Request.Context(), sqlcgen.DeleteReasonParams{ID: id, MerchantID: merchantID})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "reason not found"})
		return
	}
	c.Status(http.StatusNoContent)
}

// ListCashierBanksHandler godoc
// @Summary List cashier banks (lazy-seed 20 defaults)
// @Tags cashier
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Router /cashier/banks [get]
func ListCashierBanksHandler(c *gin.Context) {
	merchantID, ok := cashierReadGate(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Lazy seed dua statement — seed lalu list dalam transaksi yang sama.
	if _, err := q.SeedBanks(c.Request.Context(), sqlcgen.SeedBanksParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	rows, err := q.ListBanks(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		inUse, err := q.BankInUse(c.Request.Context(), row.ID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		data = append(data, cashierBankJSON(row, inUse.Bool))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

type createCashierBankRequest struct {
	Code      *string `json:"code"`
	Name      *string `json:"name"`
	IsActive  *bool   `json:"is_active"`
	SortOrder *int32  `json:"sort_order"`
}

// CreateCashierBankHandler godoc
// @Summary Create a cashier bank
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body createCashierBankRequest true "Bank"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/banks [post]
func CreateCashierBankHandler(c *gin.Context) {
	merchantID, ok := cashierManageGate(c)
	if !ok {
		return
	}
	var req createCashierBankRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if req.Code == nil || req.Name == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if msg, ok := validateCashierBankFields(*req.Code, *req.Name); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": msg})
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
	row, err := q.InsertBank(c.Request.Context(), sqlcgen.InsertBankParams{
		CompanyID:  AuthCompanyID(c),
		MerchantID: merchantID,
		Code:       *req.Code,
		Name:       *req.Name,
		IsActive:   isActive,
		SortOrder:  sortOrder,
	})
	if err != nil {
		if isCashierUnique(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "bank already exists"})
			return
		}
		respondInternalError(c, err)
		return
	}
	inUse, err := q.BankInUse(c.Request.Context(), row.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": cashierBankJSON(sqlcgen.ListBanksRow{
		ID: row.ID, Code: row.Code, Name: row.Name, IsActive: row.IsActive,
		SortOrder: row.SortOrder, IsSystem: row.IsSystem, RowVersion: row.RowVersion,
	}, inUse.Bool), "meta": gin.H{}})
}

type updateCashierBankRequest struct {
	Code       *string `json:"code"`
	Name       *string `json:"name"`
	IsActive   *bool   `json:"is_active"`
	SortOrder  *int32  `json:"sort_order"`
	RowVersion *int32  `json:"row_version"`
}

// UpdateCashierBankHandler godoc
// @Summary Patch a cashier bank (optimistic row_version)
// @Tags cashier
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Bank UUID"
// @Param request body updateCashierBankRequest true "Patch data + row_version"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/banks/{id} [patch]
func UpdateCashierBankHandler(c *gin.Context) {
	merchantID, ok := cashierManageGate(c)
	if !ok {
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	var req updateCashierBankRequest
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
	old, err := q.GetBank(c.Request.Context(), sqlcgen.GetBankParams{ID: id, MerchantID: merchantID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "bank not found"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// Validasi hanya field yang dikirim (merged dengan nilai lama — pola
	// validateManufacturerFields pada PATCH).
	code := old.Code
	if _, ok := raw["code"]; ok && req.Code != nil {
		code = *req.Code
	}
	name := old.Name
	if _, ok := raw["name"]; ok && req.Name != nil {
		name = *req.Name
	}
	if msg, ok := validateCashierBankFields(code, name); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": msg})
		return
	}
	params := sqlcgen.UpdateBankParams{
		UpdatedBy: AuthUserID(c),
		ID:        id, MerchantID: merchantID, RowVersion: *req.RowVersion,
	}
	if _, ok := raw["code"]; ok && req.Code != nil {
		params.Code = textPtrNarg(req.Code)
	}
	if _, ok := raw["name"]; ok && req.Name != nil {
		params.Name = textPtrNarg(req.Name)
	}
	if _, ok := raw["is_active"]; ok && req.IsActive != nil {
		params.IsActive = pgtype.Bool{Bool: *req.IsActive, Valid: true}
	}
	if _, ok := raw["sort_order"]; ok && req.SortOrder != nil {
		params.SortOrder = pgtype.Int4{Int32: *req.SortOrder, Valid: true}
	}
	if _, err := q.UpdateBank(c.Request.Context(), params); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "stale_version", "message": "Data sudah berubah — muat ulang lalu coba lagi"})
			return
		}
		if isCashierUnique(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "bank already exists"})
			return
		}
		respondInternalError(c, err)
		return
	}
	row, err := q.GetBank(c.Request.Context(), sqlcgen.GetBankParams{ID: id, MerchantID: merchantID})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	inUse, err := q.BankInUse(c.Request.Context(), row.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": cashierBankJSON(sqlcgen.ListBanksRow{
		ID: row.ID, Code: row.Code, Name: row.Name, IsActive: row.IsActive,
		SortOrder: row.SortOrder, IsSystem: row.IsSystem, RowVersion: row.RowVersion,
	}, inUse.Bool), "meta": gin.H{}})
}

// DeleteCashierBankHandler godoc
// @Summary Delete a cashier bank (sistem tidak dapat dihapus; dipakai → 409)
// @Tags cashier
// @Security BearerAuth
// @Param id path string true "Bank UUID"
// @Success 204
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /cashier/banks/{id} [delete]
func DeleteCashierBankHandler(c *gin.Context) {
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
	old, err := q.GetBank(c.Request.Context(), sqlcgen.GetBankParams{ID: id, MerchantID: merchantID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "bank not found"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// Urutan cek DELETE (kontrak test plan 843: BCA sistem yang DIPAKAI →
	// "bank in use"; baris sistem yang bebas → "system bank cannot be deleted").
	inUse, err := q.BankInUse(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if inUse.Bool {
		c.JSON(http.StatusConflict, gin.H{"error": "bank in use"})
		return
	}
	if old.IsSystem {
		c.JSON(http.StatusConflict, gin.H{"error": "system bank cannot be deleted"})
		return
	}
	n, err := q.DeleteBank(c.Request.Context(), sqlcgen.DeleteBankParams{ID: id, MerchantID: merchantID})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "bank not found"})
		return
	}
	c.Status(http.StatusNoContent)
}
