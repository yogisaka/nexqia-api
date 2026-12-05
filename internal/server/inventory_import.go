// internal/server/inventory_import.go
// Impor CSV master barang: validasi dry-run per baris + impor idempoten
// (spec 2026-12-05-barang-obat-fondasi §5.6, requirement FR-BO-14, §11 V6).
// Kolom 16 sesuai template ekspor (inventoryCSVHeader, §9.4); kategori
// path dipisah literal " > " dan WAJIB sudah terdaftar (tidak auto-buat);
// pabrik auto-create (GetOrCreateInventoryManufacturer). Impor memakai
// jalur tulis yang sama dengan CreateInventoryItemHandler (trg_item_guard +
// CHECK tetap jalan) dengan TRANSAKSI PER BARIS via SAVEPOINT di dalam
// transaksi request — GUC tenant transaction-scoped hanya hidup di tx
// request (tenant.go), pool.Begin per baris akan kehilangan RLS context.
package server

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

const (
	// maxItemsImportBytes caps the uploaded CSV at 10 MB (§11 V6).
	maxItemsImportBytes = 10 << 20
	// maxItemsImportRows caps one import file at 5000 data rows (§5.6).
	maxItemsImportRows = 5000
)

// itemKindValues mirrors the inventory.item item_kind CHECK (000067:58).
var itemKindValues = []string{"drug", "vaccine", "medical_device", "material", "reagent", "general"}

// drugClassValues mirrors the drug_class CHECK (000067:68).
var drugClassValues = []string{"bebas", "bebas_terbatas", "keras", "narkotika", "psikotropika", "prekursor"}

// storageTempValues mirrors the storage_temp CHECK (000067:83).
var storageTempValues = []string{"room", "cool", "cold", "frozen"}

// csvFileError is a parse-stage failure answered as 400 {error: code,
// message: human text} — the whole file is rejected (§11 V6).
type csvFileError struct {
	code    string
	message string
}

func (e *csvFileError) Error() string { return e.message }

const invalidTemplateMsg = "Header CSV tidak sesuai template — unduh template terbaru."

// itemsCSVRow is one parsed data row; cells are looked up by header name
// so column order in the file does not matter (§5.6).
type itemsCSVRow struct {
	num   int // 1-based FILE row number reported to the user (row 1 = header)
	cells map[string]string
}

func (r itemsCSVRow) get(col string) string {
	return strings.TrimSpace(r.cells[col])
}

// parseItemsCSV reads the uploaded multipart file, enforces the 10 MB /
// 5000-row caps and the exact 16-column template header, and returns the
// data rows. Structural failures return *csvFileError (400).
func parseItemsCSV(fh *multipart.FileHeader) ([]itemsCSVRow, error) {
	f, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Buffered read capped at 10 MB + 1: over-limit uploads are rejected
	// before parsing (pattern price_list_io.go).
	buf, err := io.ReadAll(io.LimitReader(f, maxItemsImportBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > maxItemsImportBytes {
		return nil, &csvFileError{"file_too_large", "File melebihi 10 MB — pecah file atau kurangi baris."}
	}
	if !utf8.Valid(buf) {
		return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
	}
	records, err := csv.NewReader(strings.NewReader(string(buf))).ReadAll()
	if err != nil {
		return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
	}
	if len(records) == 0 {
		return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
	}
	// Header: exactly the 16 template columns, order free (header map).
	header := records[0]
	if len(header) != len(inventoryCSVHeader) {
		return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
	}
	idx := make(map[string]int, len(header))
	for i, col := range header {
		if _, dup := idx[col]; dup {
			return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
		}
		idx[col] = i
	}
	for _, col := range inventoryCSVHeader {
		if _, ok := idx[col]; !ok {
			return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
		}
	}
	data := records[1:]
	if len(data) > maxItemsImportRows {
		return nil, &csvFileError{"too_many_rows", "File melebihi 5000 baris — pecah file atau kurangi baris."}
	}
	rows := make([]itemsCSVRow, 0, len(data))
	for i, rec := range data {
		if len(rec) != len(header) {
			return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
		}
		cells := make(map[string]string, len(header))
		for col, j := range idx {
			cells[col] = strings.TrimSpace(rec[j])
		}
		rows = append(rows, itemsCSVRow{num: i + 2, cells: cells})
	}
	return rows, nil
}

// itemImportPackage is one resolved `unit:factor` entry; unitID comes from
// the units dictionary and defaultPurchase marks the largest factor.
type itemImportPackage struct {
	unitID          pgtype.UUID
	factor          int64
	defaultPurchase bool
}

// itemImportRow is a fully resolved CSV row: everything CreateInventoryItem
// needs plus the packages already mapped to unit IDs.
type itemImportRow struct {
	num          int
	code         string
	manufacturer string
	params       sqlcgen.CreateInventoryItemParams
	packages     []itemImportPackage
}

// rowError is a per-row validation failure reported to the user verbatim
// (pattern imp-fail-* mockup V6 — bahasa manusia).
type rowError struct {
	row     int
	message string
}

func inSet(s string, set []string) bool {
	for _, v := range set {
		if v == s {
			return true
		}
	}
	return false
}

// textOrNilParam maps an optional CSV cell to pgtype.Text (kosong = NULL).
func textOrNilParam(s string) pgtype.Text {
	if s == "" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: s, Valid: true}
}

// validateItemRow resolves and validates one CSV row: enum CHECK values,
// units dictionary lookup by KODE (lowercase, fallback nama), category
// path " > " resolution (no auto-create), packages syntax and boolean
// columns. It performs NO writes. A human error (rowError) or an internal
// failure (error) is returned; both nil means the row is valid.
func validateItemRow(c *gin.Context, q *sqlcgen.Queries, row itemsCSVRow) (*itemImportRow, *rowError, error) {
	res := &itemImportRow{num: row.num, code: row.get("code"), manufacturer: row.get("manufacturer")}
	res.params.Code = res.code
	res.params.Name = row.get("name")
	res.params.ItemKind = row.get("item_kind")
	// Template CSV 16 kolom tidak membawa pricing_category (§9.4) — kolom
	// NOT NULL tanpa default (000067:59) → default netral "other".
	res.params.PricingCategory = "other"
	// Kolom identitas opsional dari CSV: kfa_code wajib ter-wire agar
	// chk_item_kfa lolos untuk drug/vaccine/medical_device; kfa_pov_code dan
	// nie nullable (000067:62/:65) — kosong = NULL.
	res.params.KfaCode = textOrNilParam(row.get("kfa_code"))
	res.params.KfaPovCode = textOrNilParam(row.get("kfa_pov_code"))
	res.params.Nie = textOrNilParam(row.get("nie"))
	if res.params.Code == "" {
		return nil, &rowError{row.num, "Kode wajib diisi."}, nil
	}
	if res.params.Name == "" {
		return nil, &rowError{row.num, "Nama wajib diisi."}, nil
	}
	// (d) enum kolom tak sah.
	if !inSet(res.params.ItemKind, itemKindValues) {
		return nil, &rowError{row.num, fmt.Sprintf("Nilai '%s' tidak sah untuk item_kind.", res.params.ItemKind)}, nil
	}
	// chk_item_kfa (000067:94): drug/vaccine/medical_device tanpa kfa_code
	// gagal di DB — cek lebih awal agar dry-run melaporkannya sebagai error
	// baris (CSV tidak membawa jalur non_kfa + reason).
	if inSet(res.params.ItemKind, []string{"drug", "vaccine", "medical_device"}) && row.get("kfa_code") == "" {
		return nil, &rowError{row.num, "Kode KFA wajib untuk obat, vaksin, dan alat kesehatan."}, nil
	}
	if v := row.get("drug_class"); v != "" {
		if !inSet(v, drugClassValues) {
			return nil, &rowError{row.num, fmt.Sprintf("Nilai '%s' tidak sah untuk drug_class.", v)}, nil
		}
		res.params.DrugClass = pgtype.Text{String: v, Valid: true}
	}
	storageTemp := row.get("storage_temp")
	if storageTemp == "" {
		storageTemp = "room" // NOT NULL default (000067:83)
	}
	if !inSet(storageTemp, storageTempValues) {
		return nil, &rowError{row.num, fmt.Sprintf("Nilai '%s' tidak sah untuk storage_temp.", storageTemp)}, nil
	}
	res.params.StorageTemp = storageTemp
	minFraction := row.get("min_fraction")
	if minFraction == "" {
		minFraction = "1" // NOT NULL default (000067:78)
	}
	mf, ok := parseScaled(minFraction, 2)
	if !ok || (mf != 100 && mf != 50 && mf != 25) {
		return nil, &rowError{row.num, fmt.Sprintf("Nilai '%s' tidak sah untuk min_fraction.", minFraction)}, nil
	}
	res.params.MinFraction = scaledToNumeric(mf, 2)
	// (f) boolean tak sah / (d)(e) het_amount.
	for _, col := range []string{"is_prescribable", "is_consumable"} {
		switch row.get(col) {
		case "true":
			if col == "is_prescribable" {
				res.params.IsPrescribable = true
			} else {
				res.params.IsConsumable = true
			}
		case "false":
		default:
			return nil, &rowError{row.num, fmt.Sprintf("Nilai %s harus true atau false.", col)}, nil
		}
	}
	var hetAmount pgtype.Numeric
	if v := row.get("het_amount"); v != "" {
		if strings.HasPrefix(v, "-") {
			return nil, &rowError{row.num, "Nilai het_amount tidak boleh negatif."}, nil
		}
		cents, err := parseCents(v)
		if err != nil || cents <= 0 {
			return nil, &rowError{row.num, fmt.Sprintf("Nilai '%s' tidak sah untuk het_amount.", v)}, nil
		}
		hetAmount = centsToNumeric(cents)
	}
	res.params.HetAmount = hetAmount
	// het_effective_from = hari kalender impor, zona waktu default merchant
	// (impor company-level tanpa merchant → fallback Asia/Jakarta, pola
	// merchantLocation + localDayStart merchant_day.go — bukan CURRENT_DATE
	// mentah). chk_item_het_pair: het_amount tak pernah travel sendirian.
	if hetAmount.Valid {
		loc, errLoc := merchantLocation(c.Request.Context(), q, pgtype.UUID{})
		if errLoc != nil {
			return nil, nil, errLoc
		}
		res.params.HetEffectiveFrom = pgtype.Date{Time: localDayStart(time.Now(), loc), Valid: true}
	}
	// (b) satuan dasar dari kamus (lookup KODE lowercase, fallback nama).
	baseUnitID, err := lookupUnit(c, q, row.get("base_unit"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &rowError{row.num, fmt.Sprintf("Satuan '%s' tidak dikenal. Gunakan kode satuan dari kamus (mis. 'kapsul').", row.get("base_unit"))}, nil
		}
		return nil, nil, err
	}
	res.params.BaseUnitID = baseUnitID
	// (a) kategori path wajib terdaftar (dipecah literal " > ").
	path := strings.Split(row.get("category_path"), " > ")
	categoryID, err := q.ResolveCategoryPath(c.Request.Context(), sqlcgen.ResolveCategoryPathParams{
		PathNames: path, CompanyID: AuthCompanyID(c),
	})
	if err != nil {
		return nil, nil, err
	}
	if !categoryID.Valid {
		return nil, &rowError{row.num, fmt.Sprintf("Kategori path '%s' tidak ditemukan. Daftarkan kategori dahulu atau perbaiki penulisan.", row.get("category_path"))}, nil
	}
	res.params.CategoryID = categoryID
	// (g) kemasan wajib memuat satuan dasar; tiap unit dari kamus, faktor > 0.
	packagesRaw := row.get("packages")
	if packagesRaw == "" {
		return nil, &rowError{row.num, "Kemasan wajib memuat satuan dasar (contoh tablet:1)."}, nil
	}
	var packages []itemImportPackage
	maxFactor := int64(0)
	for _, entry := range strings.Split(packagesRaw, ";") {
		unitName, factorRaw, found := strings.Cut(strings.TrimSpace(entry), ":")
		if !found {
			return nil, &rowError{row.num, fmt.Sprintf("Nilai '%s' tidak sah untuk packages.", entry)}, nil
		}
		factor, ok := parseScaled(factorRaw, 3)
		if !ok || factor <= 0 {
			return nil, &rowError{row.num, fmt.Sprintf("Nilai '%s' tidak sah untuk packages.", factorRaw)}, nil
		}
		unitID, err := lookupUnit(c, q, unitName)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, &rowError{row.num, fmt.Sprintf("Satuan '%s' tidak dikenal. Gunakan kode satuan dari kamus (mis. 'kapsul').", unitName)}, nil
			}
			return nil, nil, err
		}
		packages = append(packages, itemImportPackage{unitID: unitID, factor: factor})
		if factor > maxFactor {
			maxFactor = factor
		}
	}
	// (g) satuan dasar harus hadir sebagai salah satu kemasan.
	hasBase := false
	for i := range packages {
		if packages[i].unitID == baseUnitID {
			hasBase = true
		}
	}
	if !hasBase {
		return nil, &rowError{row.num, "Kemasan wajib memuat satuan dasar (contoh tablet:1)."}, nil
	}
	// Default purchase hanya SATU baris: unit pertama yang mencapai factor
	// terbesar (uq_item_unit_default_purchase melarang lebih dari satu).
	defaultAssigned := false
	for i := range packages {
		if !defaultAssigned && packages[i].factor == maxFactor {
			packages[i].defaultPurchase = true
			defaultAssigned = true
		}
	}
	res.packages = packages
	return res, nil, nil
}

// lookupUnit resolves a unit by KODE lowercase (fallback nama) — the
// template/export carry unit CODES (tablet, kapsul), not display names.
func lookupUnit(c *gin.Context, q *sqlcgen.Queries, code string) (pgtype.UUID, error) {
	unit, err := q.GetInventoryUnitByCode(c.Request.Context(), code)
	if err != nil {
		return pgtype.UUID{}, err
	}
	return unit.ID, nil
}

// itemRowDBMessage maps an item-write Postgres failure to the same human
// messages respondItemError answers with, but as a row error instead of an
// HTTP response (baris gagal ≠ gagal request).
func itemRowDBMessage(err error, code string) (string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return "", false
	}
	switch pgErr.Code {
	case "23505":
		// Pelanggaran unique di item_unit bukan duplikasi kode item — jangan
		// dilaporkan sebagai "Kode '<code>' sudah ada".
		switch pgErr.ConstraintName {
		case "uq_item_unit_active":
			return "Satuan kemasan ganda pada baris ini.", true
		case "uq_item_unit_default_purchase", "uq_item_unit_default_issue":
			return "Lebih dari satu kemasan ditandai default pada baris ini.", true
		}
		return fmt.Sprintf("Kode '%s' sudah ada (duplikat).", code), true
	case "23514":
		if pgErr.ConstraintName == "" {
			// RAISE EXCEPTION ... USING ERRCODE = 'check_violation' (trg_item_guard).
			return pgErr.Message, true
		}
		switch pgErr.ConstraintName {
		case "chk_item_kfa":
			return "drugs, vaccines and medical devices need a KFA code or a non-KFA reason", true
		case "chk_item_drug_class":
			return "drug_class is required for drugs and vaccines only", true
		case "chk_item_het_pair":
			return "het_amount and het_effective_from go together", true
		case "chk_item_lasa":
			return "LASA items need a note", true
		default:
			return "invalid item field", true
		}
	}
	return "", false
}

// registerInventoryImportRoutes wires the import endpoints under the locked
// group; called once from RegisterInventoryRoutes (inventory_item.go).
func registerInventoryImportRoutes(rg *gin.RouterGroup) {
	rg.POST("/inventory/items-import/validate", ValidateItemsImportHandler)
	rg.POST("/inventory/items-import", ImportItemsImportHandler)
}

// ValidateItemsImportHandler godoc
// @Summary Dry-run validate an inventory item import CSV
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param file formData file true "CSV file (16-column template)"
// @Param skip_existing query boolean false "Do not report rows whose code already exists"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/items-import/validate [post]
func ValidateItemsImportHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	// skip_existing=true menyelaraskan dry-run dengan impor skip_existing:
	// kode yang sudah ada tidak dilaporkan sebagai duplikat (default false
	// tidak mengubah perilaku lama).
	var skipExisting bool
	switch c.Query("skip_existing") {
	case "true":
		skipExisting = true
	case "", "false":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "skip_existing harus true atau false"})
		return
	}
	fh, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file wajib"})
		return
	}
	rows, err := parseItemsCSV(fh)
	if err != nil {
		var fe *csvFileError
		if errors.As(err, &fe) {
			c.JSON(http.StatusBadRequest, gin.H{"error": fe.code, "message": fe.message})
			return
		}
		respondInternalError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	valid := 0
	errs := make([]gin.H, 0)
	// Kode duplikat ANTAR-BARIS dalam satu file: baris berikutnya tidak akan
	// bisa ditulis (23505) → dilaporkan sebagai error baris agar valid_count
	// dry-run = hasil impor aktual.
	firstRowByCode := make(map[string]int, len(rows))
	for _, row := range rows {
		res, rerr, ierr := validateItemRow(c, q, row)
		if ierr != nil {
			respondInternalError(c, ierr)
			return
		}
		if rerr != nil {
			errs = append(errs, gin.H{"row": rerr.row, "message": rerr.message})
			continue
		}
		if first, dup := firstRowByCode[res.code]; dup {
			errs = append(errs, gin.H{"row": row.num, "message": fmt.Sprintf("Kode '%s' duplikat dengan baris %d pada file yang sama.", res.code, first)})
			continue
		}
		firstRowByCode[res.code] = row.num
		// (c) dry-run juga mendeteksi kode duplikat — pesan sama dengan impor.
		if _, err := q.GetInventoryItemByCode(ctx, sqlcgen.GetInventoryItemByCodeParams{
			CompanyID: AuthCompanyID(c), Code: res.code,
		}); err == nil {
			if skipExisting {
				continue
			}
			errs = append(errs, gin.H{"row": row.num, "message": fmt.Sprintf("Kode '%s' sudah ada (duplikat).", res.code)})
			continue
		} else if !errors.Is(err, pgx.ErrNoRows) {
			respondInternalError(c, err)
			return
		}
		valid++
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"valid_count": valid, "errors": errs}, "meta": gin.H{}})
}

// ImportItemsImportHandler godoc
// @Summary Import inventory items from CSV (per-row transactions)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param file formData file true "CSV file (16-column template)"
// @Param skip_existing formData boolean false "Skip rows whose code already exists"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/items-import [post]
func ImportItemsImportHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	var skipExisting bool
	switch c.PostForm("skip_existing") {
	case "true":
		skipExisting = true
	case "", "false":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "skip_existing harus true atau false"})
		return
	}
	fh, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file wajib"})
		return
	}
	rows, err := parseItemsCSV(fh)
	if err != nil {
		var fe *csvFileError
		if errors.As(err, &fe) {
			c.JSON(http.StatusBadRequest, gin.H{"error": fe.code, "message": fe.message})
			return
		}
		respondInternalError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	imported, skipped := 0, 0
	errs := make([]gin.H, 0)
rowLoop:
	for _, row := range rows {
		res, rerr, ierr := validateItemRow(c, q, row)
		if ierr != nil {
			respondInternalError(c, ierr)
			return
		}
		if rerr != nil {
			// Baris gagal validasi TIDAK pernah ditulis.
			errs = append(errs, gin.H{"row": rerr.row, "message": rerr.message})
			continue
		}
		// (c) kode sudah ada: skip atau laporkan duplikat.
		_, err := q.GetInventoryItemByCode(ctx, sqlcgen.GetInventoryItemByCodeParams{
			CompanyID: AuthCompanyID(c), Code: res.code,
		})
		if err == nil {
			if skipExisting {
				skipped++
			} else {
				errs = append(errs, gin.H{"row": row.num, "message": fmt.Sprintf("Kode '%s' sudah ada (duplikat).", res.code)})
			}
			continue
		} else if !errors.Is(err, pgx.ErrNoRows) {
			respondInternalError(c, err)
			return
		}
		// SAVEPOINT item_import_<n>: baris valid yang gagal di DB di-rollback
		// sendiri dan impornya lanjut (FR-BO-14 "baris valid tetap masuk").
		sp, err := TxFromContext(c).Begin(ctx)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		sq := sqlcgen.New(sp)
		// Pabrik auto-create (desain baru disetujui spec §5.6 — tabel kecil,
		// company-scoped); konflik nama → ambil id yang sudah ada.
		manufacturerID := pgtype.UUID{}
		if res.manufacturer != "" {
			newID, err := uuid.NewV7()
			if err != nil {
				respondInternalError(c, err)
				return
			}
			manID := pgtype.UUID{Bytes: newID, Valid: true}
			row_, err := sq.GetOrCreateInventoryManufacturer(ctx, sqlcgen.GetOrCreateInventoryManufacturerParams{
				ID: manID, CompanyID: AuthCompanyID(c), Name: res.manufacturer, CreatedBy: AuthUserID(c),
			})
			if errors.Is(err, pgx.ErrNoRows) {
				existing, errName := sq.GetInventoryManufacturerByName(ctx, sqlcgen.GetInventoryManufacturerByNameParams{
					CompanyID: AuthCompanyID(c), Name: res.manufacturer,
				})
				if errName != nil {
					_ = sp.Rollback(ctx)
					errs = append(errs, gin.H{"row": row.num, "message": "Pabrik '" + res.manufacturer + "' gagal dicatat."})
					continue
				}
				manufacturerID = existing
			} else if err != nil {
				_ = sp.Rollback(ctx)
				errs = append(errs, gin.H{"row": row.num, "message": "Pabrik '" + res.manufacturer + "' gagal dicatat."})
				continue
			} else {
				manufacturerID = row_
			}
		}
		res.params.CompanyID = AuthCompanyID(c)
		res.params.ManufacturerID = manufacturerID
		res.params.CreatedBy = AuthUserID(c)
		item, err := sq.CreateInventoryItem(ctx, res.params)
		if err != nil {
			_ = sp.Rollback(ctx)
			if msg, ok := itemRowDBMessage(err, res.code); ok {
				errs = append(errs, gin.H{"row": row.num, "message": msg})
				continue
			}
			respondInternalError(c, err)
			return
		}
		// Baris unit: satuan dasar = factor 1 + default issue; kemasan lain
		// sesuai CSV; default purchase hanya di factor terbesar (kontrak).
		// Insert sekali per unit — dasar TIDAK di-insert terpisah agar tidak
		// menabrak uq_item_unit_active (item_id, unit_id).
		for _, pkg := range res.packages {
			if _, err := sq.InsertInventoryItemUnit(ctx, sqlcgen.InsertInventoryItemUnitParams{
				CompanyID: AuthCompanyID(c), ItemID: item.ID, UnitID: pkg.unitID,
				Factor: scaledToNumeric(pkg.factor, 3), CreatedBy: AuthUserID(c),
				IsDefaultPurchase: pkg.defaultPurchase, IsDefaultIssue: pkg.unitID == res.params.BaseUnitID,
			}); err != nil {
				_ = sp.Rollback(ctx)
				if msg, ok := itemRowDBMessage(err, res.code); ok {
					errs = append(errs, gin.H{"row": row.num, "message": msg})
					continue rowLoop
				}
				respondInternalError(c, err)
				return
			}
		}
		// RELEASE SAVEPOINT.
		if err := sp.Commit(ctx); err != nil {
			respondInternalError(c, err)
			return
		}
		imported++
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"imported": imported, "skipped": skipped, "errors": errs}, "meta": gin.H{}})
}
