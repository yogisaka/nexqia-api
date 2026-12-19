// internal/server/inventory_manufacturer_import.go
// Impor/ekspor CSV master pabrik (plan-03 Task 2, spec §5.6): kanon impor/
// ekspor Gudang (csvio + readCSVRecords + parseTemplateCSV + importTemplateError
// + writeInventoryCSVWithHeader) dengan terapkan PER BARIS dalam SAVEPOINT
// (NFR-MM-04) dan mode skip/update (D-MM-13: kolom kosong CSV tidak menghapus
// data lama). TANPA import_batch/batch_key — tabel batch Gudang terikat
// merchant (inventory_import_2.go:9-11), jejak SIAPA/KAPAN dijamin AccessLog
// pada registrar (impor + ekspor).
package server

import (
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterInventoryManufacturerImportRoutes memasang endpoint impor/ekspor master
// pabrik. Semua path STATIS di bawah /inventory/manufacturers/ — HARUS dipanggil
// SEBELUM RegisterInventoryRoutes agar tidak tertelan /:id (preseden person_merge.go).
func RegisterInventoryManufacturerImportRoutes(rg *gin.RouterGroup) {
	rg.GET("/inventory/manufacturers/import/template", InventoryManufacturerImportTemplateHandler)
	rg.POST("/inventory/manufacturers/import-validate", ValidateInventoryManufacturerImportHandler)
	rg.POST("/inventory/manufacturers/import-apply",
		AccessLog("inventory_manufacturers", "import", ""), ApplyInventoryManufacturerImportHandler)
	rg.GET("/inventory/manufacturers/export.csv",
		AccessLog("inventory_manufacturers", "export", ""), ExportInventoryManufacturersCSVHandler)
}

var manufacturerCSVHeader = []string{
	"code", "name", "country", "city", "address", "phone", "email", "website",
	"npwp", "nib", "production_license_no", "license_valid_until", "note", "is_active",
}

var manufacturerCSVExample = []string{
	"MFR-9001", "PT Contoh Farmasi", "ID", "Jakarta", "Jl. Contoh No. 1", "(021) 5550123",
	"info@contoh.co.id", "https://www.contoh.co.id", "012345678901000", "1220000123456",
	"CPOB PKB 0001", "2030-12-31", "Contoh baris - hapus sebelum unggah", "true",
}

// parseManufacturersCSV reads the uploaded manufacturer CSV against the 14-column
// template (order free, read per header name): parser bersama Gudang
// (readCSVRecords) + pola parseTemplateCSV. Struktur salah → *csvFileError
// (HEADER_MISMATCH / TOO_MANY_ROWS / file_too_large), dijawab importTemplateError.
func parseManufacturersCSV(fh *multipart.FileHeader) ([]itemsCSVRow, error) {
	records, err := readCSVRecords(fh)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, &csvFileError{"HEADER_MISMATCH", ""}
	}
	fileHeader := make([]string, 0, len(records[0]))
	idx := make(map[string]int, len(records[0]))
	for i, col := range records[0] {
		col = strings.TrimSpace(col)
		if _, dup := idx[col]; dup {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
		idx[col] = i
		fileHeader = append(fileHeader, col)
	}
	for _, col := range manufacturerCSVHeader {
		if _, ok := idx[col]; !ok {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
	}
	data := records[1:]
	if len(data) > csvMaxRows {
		return nil, &csvFileError{"TOO_MANY_ROWS", ""}
	}
	rows := make([]itemsCSVRow, 0, len(data))
	for i, rec := range data {
		if len(rec) != len(fileHeader) {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
		cells := make(map[string]string, len(fileHeader))
		for col, j := range idx {
			cells[col] = strings.TrimSpace(rec[j])
		}
		rows = append(rows, itemsCSVRow{num: i + 2, cells: cells})
	}
	return rows, nil
}

// manufacturerImportFailed is one per-row failure report (bentuk kanon Gudang):
// Line = nomor baris berkas, Column = nama kolom CSV (kosong bila tingkat baris).
type manufacturerImportFailed struct {
	Line   int    `json:"line"`
	Column string `json:"column"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// manufacturerImportRow is one validated import row: existing ≠ nil = baris
// terdaftar (mode skip → dilewati; mode update → diperbarui), nil = baris baru.
// Kolom kode/nama/pgtype di sini sudah MERGED (kolom kosong CSV = nilai lama).
type manufacturerImportRow struct {
	row                 itemsCSVRow
	existing            *sqlcgen.InventoryManufacturer
	code                string
	name                string
	country             pgtype.Text
	city                pgtype.Text
	address             pgtype.Text
	phone               pgtype.Text
	email               pgtype.Text
	website             pgtype.Text
	npwp                pgtype.Text
	nib                 pgtype.Text
	productionLicenseNo pgtype.Text
	licenseValidUntil   pgtype.Date
	note                pgtype.Text
	isActive            bool
}

// validateManufacturerRowFields runs the shared validateManufacturerFields over
// the request incrementally (field demi field) so the first validator error is
// attributed to its CSV column: code = INVALID_<FIELD>, reason = pesan validator.
func validateManufacturerRowFields(ctx context.Context, q *sqlcgen.Queries, companyID pgtype.UUID, req createInventoryManufacturerRequest) (*manufacturerImportFailed, error) {
	probe := createInventoryManufacturerRequest{}
	// internal_error (mis. DB gagal) tidak boleh bocor sebagai alasan baris:
	// propagasi sebagai error → handler → respondInternalError.
	check := func(col string) (*manufacturerImportFailed, error) {
		if _, _, fe := validateManufacturerFields(ctx, q, companyID, probe); fe != nil {
			if fe.Code == "internal_error" {
				return nil, errors.New(fe.Message)
			}
			return &manufacturerImportFailed{Column: col, Code: "INVALID_" + strings.ToUpper(col), Reason: fe.Message}, nil
		}
		return nil, nil
	}
	probe.Name = req.Name
	if f, err := check("name"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.Code = req.Code
	if f, err := check("code"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.Country = req.Country
	if f, err := check("country"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.City = req.City
	if f, err := check("city"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.Address = req.Address
	if f, err := check("address"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.Phone = req.Phone
	if f, err := check("phone"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.Email = req.Email
	if f, err := check("email"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.Website = req.Website
	if f, err := check("website"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.Npwp = req.Npwp
	if f, err := check("npwp"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.Nib = req.Nib
	if f, err := check("nib"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.ProductionLicenseNo = req.ProductionLicenseNo
	if f, err := check("production_license_no"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	probe.LicenseValidUntil = req.LicenseValidUntil
	if f, err := check("license_valid_until"); err != nil {
		return nil, err
	} else if f != nil {
		return f, nil
	}
	return nil, nil
}

// validateManufacturerRow validates one CSV row WITHOUT writing (spec §5.6):
// pencocokan baris = by code bila terisi, by name bila kode kosong (D-MM-13);
// mode skip pada baris terdaftar → dilewati tanpa validasi lanjut; mode update
// → hanya kolom terisi divalidasi, nilai merged divalidasi validateManufacturerFields.
func validateManufacturerRow(ctx context.Context, q *sqlcgen.Queries, companyID pgtype.UUID, row itemsCSVRow, mode string) (*manufacturerImportRow, *manufacturerImportFailed, error) {
	codeCSV := row.get("code")
	nameCSV := row.get("name")

	// Butir 1: kode terisi → HANYA by code (kode tak dikenal ≠ pabrik lama);
	// kode kosong → by name (case-insensitive, baris hidup).
	var existing *sqlcgen.InventoryManufacturer
	if codeCSV != "" {
		found, err := q.GetInventoryManufacturerByCode(ctx, sqlcgen.GetInventoryManufacturerByCodeParams{
			CompanyID: companyID, Code: codeCSV,
		})
		if err == nil {
			existing = &found
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
	} else if nameCSV != "" {
		found, err := q.GetInventoryManufacturerByName(ctx, sqlcgen.GetInventoryManufacturerByNameParams{
			CompanyID: companyID, Name: nameCSV,
		})
		if err == nil {
			existing = &found
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
	}

	// Butir 3: baris terdaftar + mode skip → tidak divalidasi lebih lanjut.
	if existing != nil && mode == "skip" {
		return &manufacturerImportRow{
			row: row, existing: existing,
			code: existing.Code, name: existing.Name, isActive: existing.IsActive,
		}, nil, nil
	}

	// Merge: kolom kosong CSV = nilai lama (D-MM-13); baris baru = nilai CSV saja.
	merged := func(csv, old string) *string {
		if csv != "" {
			return &csv
		}
		if existing != nil {
			return &old
		}
		return nil
	}
	req := createInventoryManufacturerRequest{
		Code:                merged(codeCSV, oldCodeOf(existing)),
		Name:                merged(nameCSV, oldNameOf(existing)),
		Country:             merged(row.get("country"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.Country })),
		City:                merged(row.get("city"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.City })),
		Address:             merged(row.get("address"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.Address })),
		Phone:               merged(row.get("phone"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.Phone })),
		Email:               merged(row.get("email"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.Email })),
		Website:             merged(row.get("website"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.Website })),
		Npwp:                merged(row.get("npwp"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.Npwp })),
		Nib:                 merged(row.get("nib"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.Nib })),
		ProductionLicenseNo: merged(row.get("production_license_no"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.ProductionLicenseNo })),
		LicenseValidUntil:   merged(row.get("license_valid_until"), oldDateOf(existing)),
		Note:                merged(row.get("note"), oldTextOf(existing, func(m *sqlcgen.InventoryManufacturer) pgtype.Text { return m.Note })),
	}

	// Butir 2: baris baru wajib punya nama.
	if existing == nil && manufacturerTrimmed(req.Name) == "" {
		return nil, &manufacturerImportFailed{
			Line: row.num, Column: "name", Code: "NAME_REQUIRED", Reason: "Nama pabrik wajib diisi",
		}, nil
	}

	// is_active hanya true/false/kosong (kosong = true untuk baris baru,
	// nilai lama untuk baris terdaftar — butir 5).
	isActiveRaw := row.get("is_active")
	if isActiveRaw != "" && isActiveRaw != "true" && isActiveRaw != "false" {
		return nil, &manufacturerImportFailed{
			Line: row.num, Column: "is_active", Code: "IS_ACTIVE_INVALID", Reason: "Status harus true atau false",
		}, nil
	}
	isActive := existing != nil && existing.IsActive
	switch {
	case isActiveRaw != "":
		isActive = isActiveRaw == "true"
	case existing == nil:
		isActive = true
	}

	// Format lewat validator bersama Plan A (tidak duplikasi aturan).
	// internal_error → propagasi error (handler → respondInternalError),
	// BUKAN alasan baris (jangan bocorkan teks internal ke klien).
	if f, err := validateManufacturerRowFields(ctx, q, companyID, req); err != nil {
		return nil, nil, err
	} else if f != nil {
		f.Line = row.num
		return nil, f, nil
	}

	// Butir 2 (lanjutan): baris baru ber-kode dengan nama yang sudah dipakai
	// pabrik hidup lain → kemungkinan salah ketik kode.
	if existing == nil && manufacturerTrimmed(req.Code) != "" {
		if _, err := q.GetInventoryManufacturerByName(ctx, sqlcgen.GetInventoryManufacturerByNameParams{
			CompanyID: companyID, Name: manufacturerTrimmed(req.Name),
		}); err == nil {
			return nil, &manufacturerImportFailed{
				Line: row.num, Column: "name", Code: "NAME_EXISTS", Reason: "Nama sudah dipakai pabrik lain",
			}, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
	}

	// Butir 4: baris terdaftar mode update — kode/nama baru tidak boleh
	// dimiliki pabrik lain.
	if existing != nil {
		if newCode := manufacturerTrimmed(req.Code); newCode != "" && newCode != existing.Code {
			if conflict, err := q.GetInventoryManufacturerByCode(ctx, sqlcgen.GetInventoryManufacturerByCodeParams{
				CompanyID: companyID, Code: newCode,
			}); err == nil && conflict.ID != existing.ID {
				return nil, &manufacturerImportFailed{
					Line: row.num, Column: "code", Code: "CODE_EXISTS", Reason: "Kode sudah dipakai pabrik lain",
				}, nil
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, err
			}
		}
		if newName := manufacturerTrimmed(req.Name); newName != "" && !strings.EqualFold(newName, existing.Name) {
			if conflict, err := q.GetInventoryManufacturerByName(ctx, sqlcgen.GetInventoryManufacturerByNameParams{
				CompanyID: companyID, Name: newName,
			}); err == nil && conflict.ID != existing.ID {
				return nil, &manufacturerImportFailed{
					Line: row.num, Column: "name", Code: "NAME_EXISTS", Reason: "Nama sudah dipakai pabrik lain",
				}, nil
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, err
			}
		}
	}

	final := &manufacturerImportRow{
		row: row, existing: existing,
		code: manufacturerTrimmed(req.Code), name: manufacturerTrimmed(req.Name),
		isActive: isActive,
	}
	if c := manufacturerTrimmed(req.Country); c != "" {
		final.country = pgtype.Text{String: strings.ToUpper(c), Valid: true}
	}
	final.city = manufacturerNarg(req.City)
	final.address = manufacturerNarg(req.Address)
	final.phone = manufacturerNarg(req.Phone)
	final.email = manufacturerNarg(req.Email)
	final.website = manufacturerNarg(req.Website)
	final.npwp = manufacturerNarg(req.Npwp)
	final.nib = manufacturerNarg(req.Nib)
	final.productionLicenseNo = manufacturerNarg(req.ProductionLicenseNo)
	if lvu := manufacturerTrimmed(req.LicenseValidUntil); lvu != "" {
		final.licenseValidUntil = manufacturerDate(lvu)
	}
	final.note = manufacturerNarg(req.Note)
	return final, nil, nil
}

// old*Of helpers read old values of a registered row ("" bila NULL / tidak ada).
func oldCodeOf(m *sqlcgen.InventoryManufacturer) string {
	if m == nil {
		return ""
	}
	return m.Code
}

func oldNameOf(m *sqlcgen.InventoryManufacturer) string {
	if m == nil {
		return ""
	}
	return m.Name
}

func oldTextOf(m *sqlcgen.InventoryManufacturer, get func(*sqlcgen.InventoryManufacturer) pgtype.Text) string {
	if m == nil {
		return ""
	}
	t := get(m)
	if !t.Valid {
		return ""
	}
	return t.String
}

func oldDateOf(m *sqlcgen.InventoryManufacturer) string {
	if m == nil || !m.LicenseValidUntil.Valid {
		return ""
	}
	return m.LicenseValidUntil.Time.Format("2006-01-02")
}

// manufacturerRowResult is one ordered validation result: rerr ≠ nil = baris
// gagal (laporan; tidak pernah ditulis), selain itu row siap ditulis.
type manufacturerRowResult struct {
	row  *manufacturerImportRow
	rerr *manufacturerImportFailed
}

// validateManufacturerRows validates every row (validate & apply memakai fungsi
// yang SAMA — berkas bisa berubah sejak validate), lalu menandai bentrok kode
// ANTAR-BARIS dalam berkas: kedua baris gagal DUPLICATE_IN_FILE. Hasil = urutan
// baris berkas (valid + gagal), menjaga urutan laporan.
func validateManufacturerRows(ctx context.Context, q *sqlcgen.Queries, companyID pgtype.UUID, rows []itemsCSVRow, mode string) ([]manufacturerRowResult, error) {
	results := make([]manufacturerRowResult, 0, len(rows))
	for _, r := range rows {
		row, rerr, ierr := validateManufacturerRow(ctx, q, companyID, r, mode)
		if ierr != nil {
			return nil, ierr
		}
		results = append(results, manufacturerRowResult{row: row, rerr: rerr})
	}
	// Bentrok dalam berkas (pola firstRowByCode): semua baris pemakai kode
	// yang sama gagal; pesan menunjuk baris pemakai pertama.
	byCode := make(map[string][]int, len(results))
	for i, res := range results {
		if res.rerr == nil && res.row.code != "" {
			byCode[res.row.code] = append(byCode[res.row.code], i)
		}
	}
	for _, idxs := range byCode {
		if len(idxs) < 2 {
			continue
		}
		for _, i := range idxs {
			other := results[idxs[0]].row.row.num
			if other == results[i].row.row.num {
				other = results[idxs[1]].row.row.num
			}
			results[i].rerr = &manufacturerImportFailed{
				Line: results[i].row.row.num, Column: "code", Code: "DUPLICATE_IN_FILE",
				Reason: fmt.Sprintf("Kode '%s' duplikat dengan baris %d pada file yang sama", results[i].row.code, other),
			}
		}
	}
	return results, nil
}

// manufacturerImportPayload reads mode + multipart file for both import steps.
// mode: skip|update|kosong(=skip); lainnya → 400 validation_failed.
func manufacturerImportPayload(c *gin.Context) ([]itemsCSVRow, string, bool) {
	mode := c.PostForm("mode")
	switch mode {
	case "skip", "update":
	case "":
		mode = "skip"
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "mode harus skip atau update"})
		return nil, "", false
	}
	fh, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file wajib"})
		return nil, "", false
	}
	rows, err := parseManufacturersCSV(fh)
	if err != nil {
		importTemplateError(c, err)
		return nil, "", false
	}
	return rows, mode, true
}

// InventoryManufacturerImportTemplateHandler godoc
// @Summary Download the manufacturer import CSV template
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/manufacturers/import/template [get]
func InventoryManufacturerImportTemplateHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	writeInventoryCSVWithHeader(c, "template-pabrik.csv", manufacturerCSVHeader, [][]string{manufacturerCSVExample})
}

// ValidateInventoryManufacturerImportHandler godoc
// @Summary Dry-run validate a manufacturer import CSV
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param file formData file true "CSV file (14-column template)"
// @Param mode formData string false "skip|update"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/manufacturers/import-validate [post]
func ValidateInventoryManufacturerImportHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	rows, mode, ok := manufacturerImportPayload(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	results, err := validateManufacturerRows(c.Request.Context(), q, AuthCompanyID(c), rows, mode)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	existing := 0
	failed := make([]manufacturerImportFailed, 0)
	for _, res := range results {
		if res.rerr != nil {
			failed = append(failed, *res.rerr)
			continue
		}
		if res.row.existing != nil {
			// Baris terdaftar: akan dilewati (skip) atau diperbarui (update).
			existing++
		}
	}
	// Dry-run TIDAK menulis apa pun.
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"valid":    len(rows) - len(failed),
		"existing": existing,
		"failed":   failed,
		"total":    len(rows),
	}, "meta": gin.H{}})
}

// ApplyInventoryManufacturerImportHandler godoc
// @Summary Apply a manufacturer import CSV (per-row SAVEPOINT)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param file formData file true "CSV file (14-column template)"
// @Param mode formData string false "skip|update"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/manufacturers/import-apply [post]
func ApplyInventoryManufacturerImportHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	rows, mode, ok := manufacturerImportPayload(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	results, err := validateManufacturerRows(ctx, q, AuthCompanyID(c), rows, mode)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	created, updated, skippedExisting := 0, 0, 0
	failed := make([]manufacturerImportFailed, 0)
	tx := TxFromContext(c)
	for _, res := range results {
		if res.rerr != nil {
			failed = append(failed, *res.rerr)
			continue
		}
		r := res.row
		if r.existing != nil {
			if mode == "skip" {
				// Mode skip: baris terdaftar tidak diubah.
				skippedExisting++
				continue
			}
			// SAVEPOINT per baris: gagal satu baris tidak menggugurkan lainnya.
			sp, err := tx.Begin(ctx)
			if err != nil {
				respondInternalError(c, err)
				return
			}
			sq := sqlcgen.New(sp)
			_, err = sq.UpdateInventoryManufacturerFromImport(ctx, sqlcgen.UpdateInventoryManufacturerFromImportParams{
				UpdatedBy:           AuthUserID(c),
				Code:                r.code,
				Name:                r.name,
				Country:             r.country,
				City:                r.city,
				Address:             r.address,
				Phone:               r.phone,
				Email:               r.email,
				Website:             r.website,
				Npwp:                r.npwp,
				Nib:                 r.nib,
				ProductionLicenseNo: r.productionLicenseNo,
				LicenseValidUntil:   r.licenseValidUntil,
				Note:                r.note,
				IsActive:            r.isActive,
				ManufacturerID:      r.existing.ID,
				CompanyID:           AuthCompanyID(c),
			})
			if isUniqueViolation(err) {
				_ = sp.Rollback(ctx)
				failed = append(failed, manufacturerImportFailed{
					Line: r.row.num, Column: "code", Code: "CODE_EXISTS", Reason: "Kode atau nama sudah dipakai pabrik lain",
				})
				continue
			}
			if err != nil {
				_ = sp.Rollback(ctx)
				failed = append(failed, manufacturerImportFailed{
					Line: r.row.num, Column: "", Code: "ROW_FAILED", Reason: "Baris gagal disimpan",
				})
				continue
			}
			if err := sp.Commit(ctx); err != nil {
				respondInternalError(c, err)
				return
			}
			updated++
			continue
		}
		// Baris baru: SAVEPOINT sendiri; kode otomatis dihitung DI DALAM sp.
		sp, err := tx.Begin(ctx)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		sq := sqlcgen.New(sp)
		code := r.code
		if code == "" {
			seq, errSeq := sq.MaxManufacturerCodeSeq(ctx, AuthCompanyID(c))
			if errSeq != nil {
				_ = sp.Rollback(ctx)
				respondInternalError(c, errSeq)
				return
			}
			code = fmt.Sprintf("MFR-%04d", seq+1)
		}
		_, err = sq.CreateInventoryManufacturer(ctx, sqlcgen.CreateInventoryManufacturerParams{
			CompanyID:           AuthCompanyID(c),
			Code:                code,
			Name:                r.name,
			Country:             r.country,
			City:                r.city,
			Address:             r.address,
			Phone:               r.phone,
			Email:               r.email,
			Website:             r.website,
			Npwp:                r.npwp,
			Nib:                 r.nib,
			ProductionLicenseNo: r.productionLicenseNo,
			LicenseValidUntil:   r.licenseValidUntil,
			Note:                r.note,
			IsActive:            r.isActive,
			CreatedBy:           AuthUserID(c),
		})
		if isUniqueViolation(err) {
			_ = sp.Rollback(ctx)
			// Bentrok nama sudah ditolak di validasi — ini hanya jalur race.
			code, column := "CODE_EXISTS", "code"
			if r.row.get("code") == "" {
				code, column = "NAME_EXISTS", "name"
			}
			failed = append(failed, manufacturerImportFailed{
				Line: r.row.num, Column: column, Code: code, Reason: "Kode atau nama sudah dipakai pabrik lain",
			})
			continue
		}
		if err != nil {
			_ = sp.Rollback(ctx)
			failed = append(failed, manufacturerImportFailed{
				Line: r.row.num, Column: "", Code: "ROW_FAILED", Reason: "Baris gagal disimpan",
			})
			continue
		}
		if err := sp.Commit(ctx); err != nil {
			respondInternalError(c, err)
			return
		}
		created++
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"applied":          created + updated,
		"created":          created,
		"updated":          updated,
		"skipped_existing": skippedExisting,
		"failed":           failed,
	}, "meta": gin.H{}})
}

// ExportInventoryManufacturersCSVHandler godoc
// @Summary Export all manufacturers as CSV (14 columns, template order)
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/manufacturers/export.csv [get]
func ExportInventoryManufacturersCSVHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListInventoryManufacturersExport(c.Request.Context(), AuthCompanyID(c))
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		data = append(data, []string{
			r.Code,
			r.Name,
			textOrNilString(r.Country),
			textOrNilString(r.City),
			textOrNilString(r.Address),
			textOrNilString(r.Phone),
			textOrNilString(r.Email),
			textOrNilString(r.Website),
			textOrNilString(r.Npwp),
			textOrNilString(r.Nib),
			textOrNilString(r.ProductionLicenseNo),
			csvDate(r.LicenseValidUntil),
			textOrNilString(r.Note),
			strconv.FormatBool(r.IsActive),
		})
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, pgtype.UUID{})
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	writeInventoryCSVWithHeader(c, csvFilename("master-pabrik", time.Now().In(loc)), manufacturerCSVHeader, data)
}
