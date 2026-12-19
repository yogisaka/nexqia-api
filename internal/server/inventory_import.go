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
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math/big"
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

// PermStockImport gates the gudang import endpoints (migrasi 000126 izin
// inventory.stock.import; plan 2026-12-05-gudang-p2-api-ekspor-impor —
// deklarasi mengikuti konvensi PermStockView di stock_report.go).
const PermStockImport = "inventory.stock.import"

// Batas impor item kini tinggal di modul CSV bersama (csvio.go): csvMaxBytes
// (10 MB) dan csvMaxRows (5000 baris data); saldo awal memakai
// csvMaxRowsOpening (50000).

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

// csvHeaderLine returns the first physical line of a CSV payload (the
// delimiter is detected on the header line only).
func csvHeaderLine(b []byte) []byte {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return bytes.TrimSuffix(b[:i], []byte("\r"))
	}
	return b
}

// readCSVRecords reads an uploaded CSV file: capped at csvMaxBytes, BOM
// stripped, delimiter detected from the header line (koma menang seri per
// RFC 4180), then fully parsed. Structural failures return *csvFileError.
// Berkas koma berperilaku identik dengan parser lama; berkas titik-koma
// ber-BOM kini juga diterima (plan gudang P2 Task 4 kontrak (a)).
func readCSVRecords(fh *multipart.FileHeader) ([][]string, error) {
	f, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, csvMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > csvMaxBytes {
		return nil, &csvFileError{"file_too_large", "File melebihi 10 MB — pecah file atau kurangi baris."}
	}
	buf = csvStripBOM(buf)
	if !utf8.Valid(buf) {
		return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
	}
	delim, errDelim := csvDetectDelimiter(csvHeaderLine(buf))
	if errDelim != nil {
		// Baris header TANPA koma/titik-koma sama sekali (template satu
		// kolom, mis. item sentral) tetap parseable dengan koma — csvDetect-
		//Delimiter hanya error untuk kasus ini; kolom tetap divalidasi
		// pemanggil (Task 5 gudang P2).
		hdr := csvHeaderLine(buf)
		if bytes.ContainsRune(hdr, ',') || bytes.ContainsRune(hdr, ';') {
			return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
		}
		delim = ','
	}
	reader := csv.NewReader(bytes.NewReader(buf))
	reader.Comma = delim
	records, err := reader.ReadAll()
	if err != nil {
		return nil, &csvFileError{"invalid_template", invalidTemplateMsg}
	}
	return records, nil
}

// parseItemsCSV reads the uploaded multipart file, enforces the 10 MB /
// 5000-row caps and the exact 16-column template header, and returns the
// data rows. Structural failures return *csvFileError (400).
func parseItemsCSV(fh *multipart.FileHeader) ([]itemsCSVRow, error) {
	records, err := readCSVRecords(fh)
	if err != nil {
		return nil, err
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
	if len(data) > csvMaxRows {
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
	rg.POST("/merchants/:id/stock/import-validate", ImportOpeningBalanceValidateHandler)
	rg.POST("/merchants/:id/stock/import-apply", ImportOpeningBalanceApplyHandler)
	rg.POST("/merchants/:id/stock-levels/import-validate", ImportStockLevelValidateHandler)
	rg.POST("/merchants/:id/stock-levels/import-apply", ImportStockLevelApplyHandler)
	rg.POST("/merchants/:id/fridges/import-validate", ImportFridgeValidateHandler)
	rg.POST("/merchants/:id/fridges/import-apply", ImportFridgeApplyHandler)
	rg.POST("/merchants/:id/emergency-kits/import-validate", ImportKitValidateHandler)
	rg.POST("/merchants/:id/emergency-kits/import-apply", ImportKitApplyHandler)
	rg.POST("/companies/:id/procurement-central-items/import-validate", ImportCentralItemValidateHandler)
	rg.POST("/companies/:id/procurement-central-items/import-apply", ImportCentralItemApplyHandler)
	rg.POST("/merchants/:id/item-barcodes/import-validate", ImportBarcodeValidateHandler)
	rg.POST("/merchants/:id/item-barcodes/import-apply", ImportBarcodeApplyHandler)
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
				if !existing.IsActive {
					_ = sp.Rollback(ctx)
					errs = append(errs, gin.H{"row": row.num, "message": "Pabrik '" + res.manufacturer + "' nonaktif — aktifkan dulu di menu Pabrik."})
					continue
				}
				manufacturerID = existing.ID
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

// ── Impor saldo awal (opening balance) ───────────────────────────────────
// Plan 2026-12-05-gudang-p2-api-ekspor-impor Task 4 (spec §5.3): dua
// langkah import-validate/import-apply atas template yang PERSIS sama dengan
// header ekspor saldo (stockExportCSVHeader, inventory_export.go). Apply
// membuat SATU goods_receipt status posted bernote 'IMPORT:<batch_id>' per
// kelompok `source` distinct (program|grant, constraint chk_goods_receipt_
// supplier 000071:132) lalu memakai jalur posting GR existing: lot
// (UpsertReceiptLot), HPP moving-average (ApplyReceiptMovingAverage) dan
// saldo (applyStockMove) di dalam SATU transaksi request. unit_code wajib
// satuan dasar item (stok selalu satuan dasar, spec §5.3). Idempoten via
// import_batch (migrasi 000126) UNIQUE (merchant_id, kind, batch_key).

// openingBalanceCSVRow is one parsed data row of the opening-balance
// template; cells are looked up by header name.
type openingBalanceCSVRow struct {
	num   int // 1-based FILE row number (row 1 = header)
	cells map[string]string
}

func (r openingBalanceCSVRow) get(col string) string {
	return strings.TrimSpace(r.cells[col])
}

// openingRowError is a per-row validation failure shaped exactly like the
// validate contract: {"line":17,"column":"exp_date","code":"INVALID_DATE",
// "reason":"Format tanggal harus YYYY-MM-DD"}.
type openingRowError struct {
	line   int
	column string
	code   string
	reason string
}

func (e openingRowError) h() gin.H {
	return gin.H{"line": e.line, "column": e.column, "code": e.code, "reason": e.reason}
}

// parseOpeningBalanceCSV parses the opening-balance template (9 kolom persis
// stockExportCSVHeader): ≤ csvMaxBytes, BOM dibuang, pemisah terdeteksi,
// baris data maks csvMaxRowsOpening. Struktur salah → 400 error kode
// HEADER_MISMATCH / TOO_MANY_ROWS / file_too_large (literal kontrak).
func parseOpeningBalanceCSV(fh *multipart.FileHeader) ([]openingBalanceCSVRow, error) {
	records, err := readCSVRecords(fh)
	if err != nil {
		var fe *csvFileError
		if errors.As(err, &fe) && fe.code == "invalid_template" {
			// Kesalahan struktural opening-balance dilaporkan sebagai
			// HEADER_MISMATCH (400 {"error":"HEADER_MISMATCH"}).
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
		return nil, err
	}
	if len(records) == 0 {
		return nil, &csvFileError{"HEADER_MISMATCH", ""}
	}
	header := records[0]
	idx := make(map[string]int, len(header))
	for i, col := range header {
		if _, dup := idx[col]; dup {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
		idx[col] = i
	}
	for _, col := range stockExportCSVHeader {
		if _, ok := idx[col]; !ok {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
	}
	data := records[1:]
	if len(data) > csvMaxRowsOpening {
		return nil, &csvFileError{"TOO_MANY_ROWS", ""}
	}
	rows := make([]openingBalanceCSVRow, 0, len(data))
	for i, rec := range data {
		if len(rec) != len(header) {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
		cells := make(map[string]string, len(header))
		for col, j := range idx {
			cells[col] = strings.TrimSpace(rec[j])
		}
		rows = append(rows, openingBalanceCSVRow{num: i + 2, cells: cells})
	}
	return rows, nil
}

// openingResolvedRow is a fully resolved, valid CSV row: everything the
// posting pass needs already looked up.
type openingResolvedRow struct {
	num      int
	itemID   pgtype.UUID
	item     sqlcgen.InventoryItem
	locID    pgtype.UUID
	source   string
	batchNo  string
	ed       pgtype.Date
	qty      pgtype.Numeric
	qtyMilli int64
	unitCost pgtype.Numeric
	serials  []string
}

// resolveOpeningRows validates and resolves every parsed row (NO writes):
// item aktif by code, lokasi ber-fungsi warehouse by code, source
// program|grant, unit_code = satuan dasar item, qty/unit_cost desimal
// titik, tanggal YYYY-MM-DD, jumlah nomor seri = qty dasar, plus duplikasi
// baris/seri di dalam file. Return: baris valid, daftar kegagalan (urut
// baris), atau error internal.
func resolveOpeningRows(c *gin.Context, q *sqlcgen.Queries, rows []openingBalanceCSVRow, merchantID pgtype.UUID) ([]openingResolvedRow, []gin.H, error) {
	ctx := c.Request.Context()
	resolved := make([]openingResolvedRow, 0, len(rows))
	failed := make([]gin.H, 0)
	rowKeyFirst := make(map[string]int, len(rows))
	serialFirst := make(map[string]int)
	for _, row := range rows {
		fail := func(e openingRowError) {
			failed = append(failed, e.h())
		}
		// Item aktif by code (kolom item_code).
		item, err := q.GetInventoryItemByCode(ctx, sqlcgen.GetInventoryItemByCodeParams{
			CompanyID: AuthCompanyID(c), Code: row.get("item_code"),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			fail(openingRowError{row.num, "item_code", "UNKNOWN_ITEM",
				fmt.Sprintf("Barang '%s' tidak ditemukan.", row.get("item_code"))})
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		// Lokasi ber-fungsi warehouse by code (kolom location_code).
		loc, err := q.GetWarehouseLocationByCode(ctx, sqlcgen.GetWarehouseLocationByCodeParams{
			MerchantID: merchantID, Code: row.get("location_code"), LocFunction: "warehouse",
		})
		if errors.Is(err, pgx.ErrNoRows) {
			fail(openingRowError{row.num, "location_code", "UNKNOWN_LOCATION",
				fmt.Sprintf("Lokasi '%s' tidak ditemukan atau bukan gudang.", row.get("location_code"))})
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		// (1) source HANYA program|grant (chk_goods_receipt_supplier).
		source := row.get("source")
		if source != "program" && source != "grant" {
			fail(openingRowError{row.num, "source", "INVALID_VALUE",
				fmt.Sprintf("Nilai '%s' tidak sah untuk source — gunakan program atau grant.", source)})
			continue
		}
		// (2) unit_code = satuan DASAR item (kolom unit_code).
		unit, err := q.GetInventoryUnitByCode(ctx, row.get("unit_code"))
		if errors.Is(err, pgx.ErrNoRows) {
			fail(openingRowError{row.num, "unit_code", "INVALID_VALUE",
				fmt.Sprintf("Satuan '%s' tidak dikenal.", row.get("unit_code"))})
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if unit.ID != item.BaseUnitID {
			fail(openingRowError{row.num, "unit_code", "NOT_BASE_UNIT", "Bukan satuan dasar item"})
			continue
		}
		// qty: desimal titik, > 0.
		qtyMilli, ok := parseScaled(row.get("qty"), 3)
		if !ok || qtyMilli <= 0 {
			fail(openingRowError{row.num, "qty", "INVALID_VALUE",
				fmt.Sprintf("Nilai '%s' tidak sah untuk qty — angka desimal dengan titik.", row.get("qty"))})
			continue
		}
		// unit_cost: desimal titik, ≥ 0; kosong = 0.
		unitCost := scaledToNumeric(0, 6)
		if v := row.get("unit_cost"); v != "" {
			uc, err := parseNumeric(v)
			if err != nil || numericToRat(uc).Sign() < 0 {
				fail(openingRowError{row.num, "unit_cost", "INVALID_VALUE",
					fmt.Sprintf("Nilai '%s' tidak sah untuk unit_cost — angka desimal dengan titik.", v)})
				continue
			}
			unitCost = uc
		}
		// exp_date: YYYY-MM-DD; wajib untuk barang ber-track expiry.
		var ed pgtype.Date
		if v := row.get("exp_date"); v != "" {
			d, ok := parseDateStr(v)
			if !ok {
				fail(openingRowError{row.num, "exp_date", "INVALID_DATE", "Format tanggal harus YYYY-MM-DD"})
				continue
			}
			ed = d
		} else if item.TrackExpiry {
			fail(openingRowError{row.num, "exp_date", "INVALID_DATE",
				"Tanggal kedaluwarsa wajib untuk barang ini."})
			continue
		}
		// batch_no: wajib untuk barang ber-track batch; selain itu lot '-'.
		batchNo := row.get("batch_no")
		if item.TrackBatch && batchNo == "" {
			fail(openingRowError{row.num, "batch_no", "INVALID_VALUE",
				"No. batch wajib untuk barang ini."})
			continue
		}
		// Nomor seri: split '|', jumlah = qty dasar, unik di dalam file.
		var serials []string
		if raw := row.get("serials"); raw != "" {
			snErr := collectOpeningSerials(serialFirst, raw, row.num, qtyMilli, &serials)
			if snErr != nil {
				fail(*snErr)
				continue
			}
		}
		// Baris duplikat (item+lokasi+source+batch+ED) di dalam file.
		key := row.get("item_code") + "|" + row.get("location_code") + "|" + source + "|" +
			batchNo + "|" + dateKey(ed)
		if first, dup := rowKeyFirst[key]; dup {
			fail(openingRowError{row.num, "item_code", "DUPLICATE_IN_FILE",
				fmt.Sprintf("Baris duplikat dengan baris %d pada file yang sama.", first)})
			continue
		}
		rowKeyFirst[key] = row.num
		resolved = append(resolved, openingResolvedRow{
			num: row.num, itemID: item.ID, item: item, locID: loc.ID, source: source,
			batchNo: batchNo, ed: ed, qty: scaledToNumeric(qtyMilli, 3),
			qtyMilli: qtyMilli, unitCost: unitCost, serials: serials,
		})
	}
	return resolved, failed, nil
}

// collectOpeningSerials splits the '|'-joined serial cell, enforcing
// uniqueness within the file and count == base qty (milli-units). A rule
// breach returns the row error; an empty list means no serials.
func collectOpeningSerials(serialFirst map[string]int, raw string, num int, qtyMilli int64, out *[]string) *openingRowError {
	var serials []string
	for _, sn := range strings.Split(raw, "|") {
		sn = strings.TrimSpace(sn)
		if sn == "" {
			continue
		}
		if first, dup := serialFirst[sn]; dup {
			return &openingRowError{num, "serials", "DUPLICATE_IN_FILE",
				fmt.Sprintf("Nomor seri '%s' duplikat dengan baris %d pada file yang sama.", sn, first)}
		}
		serialFirst[sn] = num
		serials = append(serials, sn)
	}
	if len(serials)*1000 != int(qtyMilli) {
		return &openingRowError{num, "serials", "INVALID_VALUE",
			fmt.Sprintf("Jumlah nomor seri (%d) harus sama dengan qty dasar (%s).",
				len(serials), formatTrimDecimal(qtyMilli, 3))}
	}
	*out = serials
	return nil
}

// dateKey renders a resolved date ("-" when NULL) for duplicate detection.
func dateKey(d pgtype.Date) string {
	if !d.Valid {
		return "-"
	}
	return d.Time.Format("2006-01-02")
}

// ImportOpeningBalanceValidateHandler godoc
// @Summary Dry-run validate an opening-balance import CSV
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (opening-balance template)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock/import-validate [post]
func ImportOpeningBalanceValidateHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockImport, merchantID) {
		return
	}
	fh, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file wajib"})
		return
	}
	rows, err := parseOpeningBalanceCSV(fh)
	if err != nil {
		respondOpeningFileError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	_, failed, ierr := resolveOpeningRows(c, q, rows, merchantID)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	total := len(rows)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"valid": total - len(failed), "failed": failed, "total": total,
	}, "meta": gin.H{}})
}

// respondOpeningFileError answers structural CSV failures: opening-balance
// codes verbatim (HEADER_MISMATCH / TOO_MANY_ROWS), shared codes with the
// human message.
func respondOpeningFileError(c *gin.Context, err error) {
	var fe *csvFileError
	if !errors.As(err, &fe) {
		respondInternalError(c, err)
		return
	}
	if fe.code == "HEADER_MISMATCH" || fe.code == "TOO_MANY_ROWS" {
		c.JSON(http.StatusBadRequest, gin.H{"error": fe.code})
		return
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": fe.code, "message": fe.message})
}

// ImportOpeningBalanceApplyHandler godoc
// @Summary Apply an opening-balance import (posted goods receipts)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (opening-balance template)"
// @Param batch_key formData string true "Idempotency key"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 422 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock/import-apply [post]
func ImportOpeningBalanceApplyHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockImport, merchantID) {
		return
	}
	batchKey := strings.TrimSpace(c.PostForm("batch_key"))
	if batchKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "batch_key wajib"})
		return
	}
	fh, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file wajib"})
		return
	}
	rows, err := parseOpeningBalanceCSV(fh)
	if err != nil {
		respondOpeningFileError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	// Idempoten: batch yang sudah applied → 200 applied:0 + skipped_existing
	// + batch_id lama (kontrak D2), tanpa validasi ulang.
	existing, err := q.GetImportBatchByKey(ctx, sqlcgen.GetImportBatchByKeyParams{
		MerchantID: merchantID, Kind: "opening_balance", BatchKey: batchKey,
	})
	if err == nil && existing.Status == "applied" {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{
			"applied": 0, "batch_id": existing.ID.String(),
			"skipped_existing": existing.TotalRows,
		}, "meta": gin.H{}})
		return
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	resolved, failed, ierr := resolveOpeningRows(c, q, rows, merchantID)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	total := len(rows)
	upsert := sqlcgen.UpsertImportBatchResultParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		Kind: "opening_balance", BatchKey: batchKey, FileName: fh.Filename,
		TotalRows: int32(total), CreatedBy: AuthUserID(c),
	}
	if len(failed) > 0 {
		// ≥1 baris gagal → 422 tanpa posting; jejak batch 'failed' tetap
		// tersimpan walau respons ≥400 (KeepTxOnError).
		upsert.Status = "failed"
		upsert.FailedRows = int32(len(failed))
		if _, err := q.UpsertImportBatchResult(ctx, upsert); err != nil {
			respondInternalError(c, err)
			return
		}
		KeepTxOnError(c)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "VALIDATION_FAILED", "data": gin.H{
			"valid": total - len(failed), "failed": failed, "total": total,
		}, "meta": gin.H{}})
		return
	}
	// Semua valid → SATU transaksi request: batch 'applied' + GR posted per
	// kelompok source (respons 200 → RunRequestTx commit).
	upsert.Status = "applied"
	upsert.FailedRows = 0
	batch, err := q.UpsertImportBatchResult(ctx, upsert)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	loc, errLoc := merchantLocation(ctx, q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	receivedOn := pgDate(localDayStart(time.Now(), loc))
	receivedAt := time.Now().UTC()
	applied := 0
	for _, src := range []string{"program", "grant"} {
		var group []openingResolvedRow
		for _, r := range resolved {
			if r.source == src {
				group = append(group, r)
			}
		}
		if len(group) == 0 {
			continue
		}
		// Nomor dokumen GR (pola CreateGoodsReceiptHandler): lock harian
		// per merchant lalu GR-YYYYMMDD-NNNN.
		receiptNo, _, err := nextProcurementNo(ctx, q, merchantID, "GR-", "gr:",
			func(dayStart time.Time) (int64, error) {
				return q.CountGoodsReceiptsSince(ctx, sqlcgen.CountGoodsReceiptsSinceParams{
					MerchantID: merchantID, CreatedAt: pgtype.Timestamptz{Time: dayStart, Valid: true},
				})
			})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		receipt, err := q.InsertGoodsReceipt(ctx, sqlcgen.InsertGoodsReceiptParams{
			CompanyID: AuthCompanyID(c), MerchantID: merchantID,
			SupplierID: pgtype.UUID{}, LocationID: group[0].locID, Source: src,
			ReceivedOn:      receivedOn,
			InvoiceDiscount: scaledToNumeric(0, 2), Freight: scaledToNumeric(0, 2),
			VatIncluded: true, VatPercent: scaledToNumeric(11, 2),
			Note: pgText("IMPORT:" + batch.ID.String()), CreatedBy: AuthUserID(c),
			ReceiptNo: receiptNo,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if _, err := q.MarkGoodsReceiptPosted(ctx, sqlcgen.MarkGoodsReceiptPostedParams{
			ReceiptID: receipt.ID, PostedBy: AuthUserID(c),
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		for _, r := range group {
			// Biaya baris via engine GR existing: qty dasar & unit cost
			// tanpa penyesuaian VAT (VatIncluded+VatCreditable).
			costs := computeReceiptLineCosts(receiptCostInput{
				VatIncluded: true, VatCreditable: true,
				Lines: []receiptLineInput{{
					PackQty:      numericToRat(r.qty),
					PackContent:  big.NewRat(1, 1),
					BonusPackQty: new(big.Rat),
					PackPrice:    numericToRat(r.unitCost),
				}},
			})
			baseQty, err := parseNumeric(costs[0].BaseQty)
			if err != nil {
				respondInternalError(c, err)
				return
			}
			unitCost, err := parseNumeric(costs[0].UnitCost)
			if err != nil {
				respondInternalError(c, err)
				return
			}
			// Lot: satu lot '-' tanpa ED untuk barang tanpa track batch.
			batchNo := r.batchNo
			if !r.item.TrackBatch {
				batchNo = "-"
			}
			ed := r.ed
			if !r.item.TrackExpiry {
				ed = pgtype.Date{}
			}
			lot, err := q.UpsertReceiptLot(ctx, sqlcgen.UpsertReceiptLotParams{
				CompanyID: AuthCompanyID(c), ItemID: r.itemID,
				BatchNo: batchNo, ExpiryDate: ed,
			})
			if err != nil {
				respondInternalError(c, err)
				return
			}
			// HPP moving-average (baseline saldo awal) sebelum move saldo.
			if _, err := q.ApplyReceiptMovingAverage(ctx, sqlcgen.ApplyReceiptMovingAverageParams{
				CompanyID: AuthCompanyID(c), MerchantID: merchantID, ItemID: r.itemID,
				UnitCost: unitCost, BaseQty: baseQty,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
			if _, err := applyStockMove(ctx, q, merchantID, AuthCompanyID(c), AuthUserID(c), stockMoveInput{
				Key: stockKey{
					LocationID: r.locID, LotID: lot.ID,
					Source: src, Status: "available",
					SupplierID: pgtype.UUID{},
				},
				ItemID: r.itemID, Qty: baseQty, UnitCost: unitCost,
				MoveType: "receipt", RefType: "goods_receipt", RefID: receipt.ID,
				MoveDate: receivedOn.Time, ReceivedAt: receivedAt,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
			for _, sn := range r.serials {
				if _, err := q.InsertSerial(ctx, sqlcgen.InsertSerialParams{
					CompanyID: AuthCompanyID(c), MerchantID: merchantID,
					ItemID: r.itemID, SerialNo: sn, LocationID: r.locID,
					CreatedBy: AuthUserID(c),
				}); err != nil {
					respondInternalError(c, err)
					return
				}
			}
			applied++
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"applied": applied, "batch_id": batch.ID.String(), "skipped_existing": 0,
	}, "meta": gin.H{}})
}
