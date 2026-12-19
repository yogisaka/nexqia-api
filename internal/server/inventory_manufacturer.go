package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// apiFieldError — kesalahan validasi satu field master pabrik: kode error
// (validation_failed / invalid_country) + pesan user; dirender {error, message}.
type apiFieldError struct {
	Code    string
	Message string
}

// manufacturerJSON renders the manufacturer entity (spec §5.1): snake_case,
// urutan tetap; text nullable → string atau null; license_valid_until
// YYYY-MM-DD atau null. ListInventoryManufacturersRow memiliki field identik
// sehingga dikonversi dulu ke GetInventoryManufacturerByIDRow.
func manufacturerJSON(row sqlcgen.GetInventoryManufacturerByIDRow) gin.H {
	var countryName any
	if row.CountryName.Valid {
		countryName = row.CountryName.String
	}
	var licenseValidUntil any
	if row.LicenseValidUntil.Valid {
		licenseValidUntil = row.LicenseValidUntil.Time.Format("2006-01-02")
	}
	return gin.H{
		"id":                    row.ID.String(),
		"code":                  row.Code,
		"name":                  row.Name,
		"country":               textOrNil(row.Country),
		"country_name":          countryName,
		"city":                  textOrNil(row.City),
		"address":               textOrNil(row.Address),
		"phone":                 textOrNil(row.Phone),
		"email":                 textOrNil(row.Email),
		"website":               textOrNil(row.Website),
		"npwp":                  textOrNil(row.Npwp),
		"nib":                   textOrNil(row.Nib),
		"production_license_no": textOrNil(row.ProductionLicenseNo),
		"license_valid_until":   licenseValidUntil,
		"note":                  textOrNil(row.Note),
		"is_active":             row.IsActive,
		"item_count":            row.ItemCount,
		"row_version":           row.RowVersion,
		"created_at":            tsOrNil(row.CreatedAt),
		"updated_at":            tsOrNil(row.UpdatedAt),
	}
}

// ListInventoryManufacturersHandler godoc
// @Summary List inventory manufacturers (paginated, q/status filter)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param q query string false "Filter by name or code (ILIKE)"
// @Param status query string false "all | active | inactive (default all)"
// @Param offset query integer false "Offset (default 0)"
// @Param limit query integer false "Limit (default 50, max 200)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /inventory/manufacturers [get]
func ListInventoryManufacturersHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	var qFilter pgtype.Text
	if v := strings.TrimSpace(c.Query("q")); v != "" {
		qFilter = pgtype.Text{String: v, Valid: true}
	}
	var statusFilter pgtype.Text
	switch c.Query("status") {
	case "", "all":
	case "active", "inactive":
		statusFilter = pgtype.Text{String: c.Query("status"), Valid: true}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "status harus all, active, atau inactive"})
		return
	}
	offset := 0
	if v := c.Query("offset"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "offset tidak valid"})
			return
		}
		offset = parsed
	}
	limit := 50
	if v := c.Query("limit"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "limit tidak valid"})
			return
		}
		if parsed < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "limit minimal 1"})
			return
		}
		if parsed > 200 {
			parsed = 200
		}
		limit = parsed
	}
	q := sqlcgen.New(TxFromContext(c))
	filter := sqlcgen.CountInventoryManufacturersParams{
		CompanyID: AuthCompanyID(c), Q: qFilter, Status: statusFilter,
	}
	rows, err := q.ListInventoryManufacturers(c.Request.Context(), sqlcgen.ListInventoryManufacturersParams{
		CompanyID: AuthCompanyID(c), Q: qFilter, Status: statusFilter,
		RowOffset: int32(offset), RowLimit: int32(limit),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountInventoryManufacturers(c.Request.Context(), filter)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		data = append(data, manufacturerJSON(sqlcgen.GetInventoryManufacturerByIDRow(row)))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{
		"limit": limit, "offset": offset, "total": total,
	}})
}

type createInventoryManufacturerRequest struct {
	Code                *string `json:"code"`
	Name                *string `json:"name"`
	Country             *string `json:"country"`
	City                *string `json:"city"`
	Address             *string `json:"address"`
	Phone               *string `json:"phone"`
	Email               *string `json:"email"`
	Website             *string `json:"website"`
	Npwp                *string `json:"npwp"`
	Nib                 *string `json:"nib"`
	ProductionLicenseNo *string `json:"production_license_no"`
	LicenseValidUntil   *string `json:"license_valid_until"`
	Note                *string `json:"note"`
	IsActive            *bool   `json:"is_active"`
}

var manufacturerCodePattern = regexp.MustCompile(`^[A-Z0-9_-]{1,32}$`)

// manufacturerTrimmed extracts the trimmed request string; empty = NULL.
func manufacturerTrimmed(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

// validateManufacturerFields validates a (possibly merged) manufacturer
// request (spec §5.2; dipakai create, patch, dan impor Plan C). Mengembalikan
// kode + nama hasil trim, atau *apiFieldError dengan kode + pesan kontrak.
func validateManufacturerFields(ctx context.Context, q *sqlcgen.Queries, companyID pgtype.UUID, req createInventoryManufacturerRequest) (string, string, *apiFieldError) {
	name := manufacturerTrimmed(req.Name)
	if name == "" {
		return "", "", &apiFieldError{Code: "validation_failed", Message: "Nama pabrik wajib diisi"}
	}
	if len(name) > 200 {
		return "", "", &apiFieldError{Code: "validation_failed", Message: "Nama pabrik maksimal 200 karakter"}
	}
	code := manufacturerTrimmed(req.Code)
	if code != "" && !manufacturerCodePattern.MatchString(code) {
		return "", "", &apiFieldError{Code: "validation_failed", Message: "Kode hanya boleh huruf besar, angka, tanda hubung, garis bawah (maks. 32)"}
	}
	if country := manufacturerTrimmed(req.Country); country != "" {
		upper := strings.ToUpper(country)
		if _, err := q.GetInventoryCountryByCode(ctx, upper); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return "", "", &apiFieldError{Code: "invalid_country", Message: "Kode negara tidak dikenal — pakai kode ISO 2 huruf, mis. ID"}
			}
			return "", "", &apiFieldError{Code: "internal_error", Message: err.Error()}
		}
	}
	if lvu := manufacturerTrimmed(req.LicenseValidUntil); lvu != "" {
		if _, err := time.Parse("2006-01-02", lvu); err != nil {
			return "", "", &apiFieldError{Code: "validation_failed", Message: "Tanggal izin tidak valid — pakai format YYYY-MM-DD"}
		}
	}
	if npwp := manufacturerTrimmed(req.Npwp); npwp != "" {
		digits := strings.NewReplacer(".", "", "-", "").Replace(npwp)
		if len(digits) != 15 {
			return "", "", &apiFieldError{Code: "validation_failed", Message: "NPWP harus 15 digit"}
		}
		for _, r := range digits {
			if r < '0' || r > '9' {
				return "", "", &apiFieldError{Code: "validation_failed", Message: "NPWP harus 15 digit"}
			}
		}
	}
	if nib := manufacturerTrimmed(req.Nib); nib != "" {
		if len(nib) != 13 {
			return "", "", &apiFieldError{Code: "validation_failed", Message: "NIB harus 13 digit"}
		}
		for _, r := range nib {
			if r < '0' || r > '9' {
				return "", "", &apiFieldError{Code: "validation_failed", Message: "NIB harus 13 digit"}
			}
		}
	}
	if email := manufacturerTrimmed(req.Email); email != "" {
		at := strings.Count(email, "@")
		afterAt := email[strings.LastIndex(email, "@")+1:]
		if at != 1 || afterAt == "" || !strings.Contains(afterAt, ".") {
			return "", "", &apiFieldError{Code: "validation_failed", Message: "Format email tidak valid"}
		}
	}
	if website := manufacturerTrimmed(req.Website); website != "" && !regexp.MustCompile(`^https?://.+`).MatchString(website) {
		return "", "", &apiFieldError{Code: "validation_failed", Message: "Situs web harus diawali http:// atau https://"}
	}
	if phone := manufacturerTrimmed(req.Phone); len(phone) > 32 {
		return "", "", &apiFieldError{Code: "validation_failed", Message: "Telepon maksimal 32 karakter"}
	}
	return code, name, nil
}

// manufacturerDate parses a YYYY-MM-DD request string into pgtype.Date.
func manufacturerDate(s string) pgtype.Date {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return pgtype.Date{}
	}
	return pgtype.Date{Time: t, Valid: true}
}

// manufacturerNarg converts an optional string pointer into pgtype.Text:
// pointer nil ATAU string kosong setelah trim = NULL (kontrak spec §5.2).
func manufacturerNarg(s *string) pgtype.Text {
	if s == nil || strings.TrimSpace(*s) == "" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: strings.TrimSpace(*s), Valid: true}
}

// dateOrNilString renders a pgtype.Date as YYYY-MM-DD or "" when invalid.
func dateOrNilString(d pgtype.Date) string {
	if !d.Valid {
		return ""
	}
	return d.Time.Format("2006-01-02")
}

// manufacturerPatchText merges one patch field (raw body = sumber kehadiran
// key): key tidak hadir → nilai lama; null (pointer nil) ATAU string kosong
// setelah trim → "" (NULL downstream); selain itu nilai baru.
func manufacturerPatchText(raw map[string]json.RawMessage, key, old string, next *string) string {
	if _, ok := raw[key]; !ok {
		return old
	}
	if next == nil {
		return ""
	}
	return *next
}

// strPtrOr wraps a string into a pointer ("" = NULL downstream).
func strPtrOr(s string) *string {
	return &s
}

// CreateInventoryManufacturerHandler godoc
// @Summary Create an inventory manufacturer (auto-code MFR-#### when omitted)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body createInventoryManufacturerRequest true "Manufacturer data"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inventory/manufacturers [post]
func CreateInventoryManufacturerHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	var req createInventoryManufacturerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	code, name, fieldErr := validateManufacturerFields(c.Request.Context(), q, AuthCompanyID(c), req)
	if fieldErr != nil {
		if fieldErr.Code == "internal_error" {
			respondInternalError(c, errors.New(fieldErr.Message))
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": fieldErr.Code, "message": fieldErr.Message})
		return
	}
	// Cek bentrok eksplisit sebelum insert (repo hanya punya isUniqueViolation
	// tanpa pembeda index — tenancy.go:39-42).
	if _, err := q.GetInventoryManufacturerByName(c.Request.Context(), sqlcgen.GetInventoryManufacturerByNameParams{
		CompanyID: AuthCompanyID(c), Name: name,
	}); err == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "manufacturer_exists"})
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	if code != "" {
		if _, err := q.GetInventoryManufacturerByCode(c.Request.Context(), sqlcgen.GetInventoryManufacturerByCodeParams{
			CompanyID: AuthCompanyID(c), Code: code,
		}); err == nil {
			c.JSON(http.StatusConflict, gin.H{"error": "manufacturer_code_exists"})
			return
		} else if !errors.Is(err, pgx.ErrNoRows) {
			respondInternalError(c, err)
			return
		}
	}
	params := sqlcgen.CreateInventoryManufacturerParams{
		CompanyID:           AuthCompanyID(c),
		Code:                code,
		Name:                name,
		Country:             textPtrNarg(req.Country),
		City:                manufacturerNarg(req.City),
		Address:             manufacturerNarg(req.Address),
		Phone:               manufacturerNarg(req.Phone),
		Email:               manufacturerNarg(req.Email),
		Website:             manufacturerNarg(req.Website),
		Npwp:                manufacturerNarg(req.Npwp),
		Nib:                 manufacturerNarg(req.Nib),
		ProductionLicenseNo: manufacturerNarg(req.ProductionLicenseNo),
		Note:                manufacturerNarg(req.Note),
		IsActive:            true,
		CreatedBy:           AuthUserID(c),
	}
	if req.IsActive != nil {
		params.IsActive = *req.IsActive
	}
	if lvu := manufacturerTrimmed(req.LicenseValidUntil); lvu != "" {
		params.LicenseValidUntil = manufacturerDate(lvu)
	}
	if country := manufacturerTrimmed(req.Country); country != "" {
		params.Country = pgtype.Text{String: strings.ToUpper(country), Valid: true}
	}
	var row sqlcgen.InventoryManufacturer
	if code == "" {
		// Auto-code: nomor terbesar = max suffix kode berprefix MFR- milik
		// company ini; naikkan dan cegah tabrakan dengan retry max 5x pada
		// unique violation (setiap kandidat dalam savepoint tersendiri —
		// pola inventory_item.go:748-781).
		maxSeq, err := q.MaxManufacturerCodeSeq(c.Request.Context(), AuthCompanyID(c))
		if err != nil {
			respondInternalError(c, err)
			return
		}
		seq := maxSeq + 1
		tx := TxFromContext(c)
		inserted := false
		for attempt := 0; attempt < 5 && !inserted; attempt, seq = attempt+1, seq+1 {
			params.Code = fmt.Sprintf("MFR-%04d", seq)
			sp, err := tx.Begin(c.Request.Context())
			if err != nil {
				respondInternalError(c, err)
				return
			}
			row, err = sqlcgen.New(sp).CreateInventoryManufacturer(c.Request.Context(), params)
			if isUniqueViolation(err) {
				_ = sp.Rollback(c.Request.Context())
				continue
			}
			if err != nil {
				_ = sp.Rollback(c.Request.Context())
				respondInternalError(c, err)
				return
			}
			if err := sp.Commit(c.Request.Context()); err != nil {
				respondInternalError(c, err)
				return
			}
			inserted = true
		}
		if !inserted {
			c.JSON(http.StatusConflict, gin.H{"error": "manufacturer_code_exists"})
			return
		}
	} else {
		var err error
		row, err = q.CreateInventoryManufacturer(c.Request.Context(), params)
		if err != nil {
			if isUniqueViolation(err) {
				c.JSON(http.StatusConflict, gin.H{"error": "manufacturer_exists"})
				return
			}
			respondInternalError(c, err)
			return
		}
	}
	detail, err := q.GetInventoryManufacturerByID(c.Request.Context(), row.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": manufacturerJSON(detail), "meta": gin.H{}})
}

// GetInventoryManufacturerHandler godoc
// @Summary Get an inventory manufacturer by id
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Manufacturer UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /inventory/manufacturers/{id} [get]
func GetInventoryManufacturerHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "id tidak valid"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	row, err := q.GetInventoryManufacturerByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": manufacturerJSON(row), "meta": gin.H{}})
}

type updateInventoryManufacturerRequest struct {
	Code                *string `json:"code"`
	Name                *string `json:"name"`
	Country             *string `json:"country"`
	City                *string `json:"city"`
	Address             *string `json:"address"`
	Phone               *string `json:"phone"`
	Email               *string `json:"email"`
	Website             *string `json:"website"`
	Npwp                *string `json:"npwp"`
	Nib                 *string `json:"nib"`
	ProductionLicenseNo *string `json:"production_license_no"`
	LicenseValidUntil   *string `json:"license_valid_until"`
	Note                *string `json:"note"`
	IsActive            *bool   `json:"is_active"`
	RowVersion          *int64  `json:"row_version"`
}

// UpdateInventoryManufacturerHandler godoc
// @Summary Patch an inventory manufacturer (null clears the field)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Manufacturer UUID"
// @Param request body updateInventoryManufacturerRequest true "Patch data + row_version"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inventory/manufacturers/{id} [patch]
func UpdateInventoryManufacturerHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	var req updateInventoryManufacturerRequest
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
	if v, ok := raw["is_active"]; ok && strings.TrimSpace(string(v)) == "null" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "is_active tidak boleh kosong"})
		return
	}
	// Guard field wajib (spec §5.2): code & name tidak boleh dikosongkan via
	// patch — key hadir dengan null / string kosong setelah trim → 400
	// validation_failed SEBELUM sentuh DB atau naikkan row_version.
	for _, req_field := range []struct{ key, label string }{
		{"code", "code"},
		{"name", "name"},
	} {
		if v, ok := raw[req_field.key]; ok {
			var s *string
			if err := json.Unmarshal(v, &s); err == nil && (s == nil || strings.TrimSpace(*s) == "") {
				c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": req_field.label + " tidak boleh kosong"})
				return
			}
		}
	}
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "id tidak valid"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	row, err := q.GetInventoryManufacturerByID(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Merge null-eksplisit (pembeda lewat raw body): key TIDAK hadir = nilai
	// lama; key hadir dengan null ATAU string kosong setelah trim = NULL
	// (pgtype.Text{Valid:false}); is_active tidak hadir = nilai lama.
	merged := createInventoryManufacturerRequest{
		Code:                strPtrOr(manufacturerPatchText(raw, "code", row.Code, req.Code)),
		Name:                strPtrOr(manufacturerPatchText(raw, "name", row.Name, req.Name)),
		Country:             strPtrOr(manufacturerPatchText(raw, "country", textOrNilString(row.Country), req.Country)),
		City:                strPtrOr(manufacturerPatchText(raw, "city", textOrNilString(row.City), req.City)),
		Address:             strPtrOr(manufacturerPatchText(raw, "address", textOrNilString(row.Address), req.Address)),
		Phone:               strPtrOr(manufacturerPatchText(raw, "phone", textOrNilString(row.Phone), req.Phone)),
		Email:               strPtrOr(manufacturerPatchText(raw, "email", textOrNilString(row.Email), req.Email)),
		Website:             strPtrOr(manufacturerPatchText(raw, "website", textOrNilString(row.Website), req.Website)),
		Npwp:                strPtrOr(manufacturerPatchText(raw, "npwp", textOrNilString(row.Npwp), req.Npwp)),
		Nib:                 strPtrOr(manufacturerPatchText(raw, "nib", textOrNilString(row.Nib), req.Nib)),
		ProductionLicenseNo: strPtrOr(manufacturerPatchText(raw, "production_license_no", textOrNilString(row.ProductionLicenseNo), req.ProductionLicenseNo)),
		LicenseValidUntil:   strPtrOr(manufacturerPatchText(raw, "license_valid_until", dateOrNilString(row.LicenseValidUntil), req.LicenseValidUntil)),
		Note:                strPtrOr(manufacturerPatchText(raw, "note", textOrNilString(row.Note), req.Note)),
	}
	code, name, fieldErr := validateManufacturerFields(c.Request.Context(), q, AuthCompanyID(c), merged)
	if fieldErr != nil {
		if fieldErr.Code == "internal_error" {
			respondInternalError(c, errors.New(fieldErr.Message))
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": fieldErr.Code, "message": fieldErr.Message})
		return
	}
	if name != row.Name {
		if conflict, err := q.GetInventoryManufacturerByName(c.Request.Context(), sqlcgen.GetInventoryManufacturerByNameParams{
			CompanyID: AuthCompanyID(c), Name: name,
		}); err == nil && conflict.ID != id {
			c.JSON(http.StatusConflict, gin.H{"error": "manufacturer_exists"})
			return
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			respondInternalError(c, err)
			return
		}
	}
	if code != row.Code {
		if conflict, err := q.GetInventoryManufacturerByCode(c.Request.Context(), sqlcgen.GetInventoryManufacturerByCodeParams{
			CompanyID: AuthCompanyID(c), Code: code,
		}); err == nil && conflict.ID != id {
			c.JSON(http.StatusConflict, gin.H{"error": "manufacturer_code_exists"})
			return
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			respondInternalError(c, err)
			return
		}
	}
	isActive := row.IsActive
	if req.IsActive != nil {
		isActive = *req.IsActive
	}
	var licenseValidUntil pgtype.Date
	if lvu := manufacturerTrimmed(merged.LicenseValidUntil); lvu != "" {
		licenseValidUntil = manufacturerDate(lvu)
	}
	var country pgtype.Text
	if ctry := manufacturerTrimmed(merged.Country); ctry != "" {
		country = pgtype.Text{String: strings.ToUpper(ctry), Valid: true}
	}
	if _, err = q.UpdateInventoryManufacturer(c.Request.Context(), sqlcgen.UpdateInventoryManufacturerParams{
		UpdatedBy:           AuthUserID(c),
		Code:                code,
		Name:                name,
		Country:             country,
		City:                manufacturerNarg(merged.City),
		Address:             manufacturerNarg(merged.Address),
		Phone:               manufacturerNarg(merged.Phone),
		Email:               manufacturerNarg(merged.Email),
		Website:             manufacturerNarg(merged.Website),
		Npwp:                manufacturerNarg(merged.Npwp),
		Nib:                 manufacturerNarg(merged.Nib),
		ProductionLicenseNo: manufacturerNarg(merged.ProductionLicenseNo),
		LicenseValidUntil:   licenseValidUntil,
		Note:                manufacturerNarg(merged.Note),
		IsActive:            isActive,
		ManufacturerID:      id,
		ExpectedRowVersion:  int32(*req.RowVersion),
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "stale_version", "message": "Data sudah berubah — muat ulang lalu coba lagi"})
			return
		}
		if isUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "manufacturer_exists"})
			return
		}
		respondInternalError(c, err)
		return
	}
	detail, err := q.GetInventoryManufacturerByID(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": manufacturerJSON(detail), "meta": gin.H{}})
}

// DeleteInventoryManufacturerHandler godoc
// @Summary Soft-delete an inventory manufacturer (blocked when in use)
// @Tags inventory
// @Security BearerAuth
// @Param id path string true "Manufacturer UUID"
// @Success 204
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /inventory/manufacturers/{id} [delete]
func DeleteInventoryManufacturerHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "id tidak valid"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if _, err := q.GetInventoryManufacturerByID(c.Request.Context(), id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		respondInternalError(c, err)
		return
	}
	items, err := q.CountItemsUsingManufacturer(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if items > 0 {
		c.JSON(http.StatusConflict, gin.H{
			"error":      "manufacturer_in_use",
			"message":    fmt.Sprintf("Pabrik masih dipakai %d item", items),
			"item_count": items,
		})
		return
	}
	n, err := q.SoftDeleteInventoryManufacturer(c.Request.Context(), sqlcgen.SoftDeleteInventoryManufacturerParams{
		DeletedBy: AuthUserID(c), ManufacturerID: id,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	c.Status(http.StatusNoContent)
}
