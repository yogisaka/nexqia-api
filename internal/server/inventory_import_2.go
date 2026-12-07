// internal/server/inventory_import_2.go
// Impor CSV gudang kelas min/max, lemari/ruang, komposisi troli emergensi
// dan item sentral (plan 2026-12-05-gudang-p2-api-ekspor-impor Task 5,
// spec §5.2/§5.3 r4). Kerangka parse/validate/apply/batch mengikuti pola
// impor saldo awal Task 4 (inventory_import.go): template PERSIS header
// ekspor, idempoten via inventory.import_batch kind 'stock_level'/'fridge'/
// 'kit' (UNIQUE merchant+kind+batch_key), apply ≥1 baris gagal → 422
// VALIDATION_FAILED tanpa tulis, batch applied → replay 200 applied:0.
// Item sentral company-level TIDAK mencatat import_batch (tabel
// merchant-scoped, company-level tidak punya merchant) — idempotensi
// dijamin UNIQUE (company_id, item_id); baris sudah ada → skipped_existing.
package server

import (
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// Template headers — PERSIS header ekspor kelas yang sama (T3):
// stockLevelsExportCSVHeader / fridge (name,location_code,kind,temp_min,
// temp_max) / emergencyKitsExportCSVHeader / procurementCentralItems-
// ExportCSVHeader. kit_code membawa NAMA troli (pola ekspor kotak-darurat:
// kolom kit_code diisi k.Name).
var (
	stockLevelImportCSVHeader  = []string{"item_code", "location_code", "min_qty", "max_qty"}
	fridgeImportCSVHeader      = []string{"name", "location_code", "kind", "temp_min", "temp_max"}
	kitImportCSVHeader         = []string{"kit_code", "item_code", "standard_qty"}
	centralItemImportCSVHeader = []string{"item_code"}
)

// parseTemplateCSV parses an uploaded CSV against an exact template header
// (order free, duplicates rejected): ≤ csvMaxBytes, BOM dibuang, pemisah
// terdeteksi, ≤ csvMaxRows baris data. Struktur salah → 400 error kode
// HEADER_MISMATCH / TOO_MANY_ROWS (literal kontrak D2).
func parseTemplateCSV(fh *multipart.FileHeader, header []string) ([]openingBalanceCSVRow, error) {
	records, err := readCSVRecords(fh)
	if err != nil {
		var fe *csvFileError
		if errors.As(err, &fe) && fe.code == "invalid_template" {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
		return nil, err
	}
	if len(records) == 0 {
		return nil, &csvFileError{"HEADER_MISMATCH", ""}
	}
	fileHeader := records[0]
	idx := make(map[string]int, len(fileHeader))
	for i, col := range fileHeader {
		if _, dup := idx[col]; dup {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
		idx[col] = i
	}
	for _, col := range header {
		if _, ok := idx[col]; !ok {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
	}
	data := records[1:]
	if len(data) > csvMaxRows {
		return nil, &csvFileError{"TOO_MANY_ROWS", ""}
	}
	rows := make([]openingBalanceCSVRow, 0, len(data))
	for i, rec := range data {
		if len(rec) != len(fileHeader) {
			return nil, &csvFileError{"HEADER_MISMATCH", ""}
		}
		cells := make(map[string]string, len(fileHeader))
		for col, j := range idx {
			cells[col] = strings.TrimSpace(rec[j])
		}
		rows = append(rows, openingBalanceCSVRow{num: i + 2, cells: cells})
	}
	return rows, nil
}

// importTemplateError answers a structural CSV failure with the same shape
// as respondOpeningFileError: HEADER_MISMATCH / TOO_MANY_ROWS verbatim,
// shared codes with the human message.
func importTemplateError(c *gin.Context, err error) {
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

// importFormFile returns the uploaded multipart file ("file" wajib).
func importFormFile(c *gin.Context) (*multipart.FileHeader, bool) {
	fh, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file wajib"})
		return nil, false
	}
	return fh, true
}

// respondImportValidate answers a dry-run: {"data":{"valid","failed",
// "total"},"meta":{}} (pola impor saldo awal T4).
func respondImportValidate(c *gin.Context, total int, failed []gin.H) {
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"valid": total - len(failed), "failed": failed, "total": total,
	}, "meta": gin.H{}})
}

// importValidationFailed answers the ≥1-failed apply path: 422
// VALIDATION_FAILED + data, batch 'failed' tetap tersimpan (KeepTxOnError).
func importValidationFailed(c *gin.Context, q *sqlcgen.Queries, upsert sqlcgen.UpsertImportBatchResultParams, total int, failed []gin.H) {
	upsert.Status = "failed"
	upsert.FailedRows = int32(len(failed))
	if _, err := q.UpsertImportBatchResult(c.Request.Context(), upsert); err != nil {
		respondInternalError(c, err)
		return
	}
	KeepTxOnError(c)
	c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "VALIDATION_FAILED", "data": gin.H{
		"valid": total - len(failed), "failed": failed, "total": total,
	}, "meta": gin.H{}})
}

// importApplied answers the success path: batch 'applied' + hitungan.
func importApplied(c *gin.Context, batch sqlcgen.InventoryImportBatch, applied, skipped int) {
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"applied": applied, "batch_id": batch.ID.String(), "skipped_existing": skipped,
	}, "meta": gin.H{}})
}

// importReplay handles idempotent replay: batch sudah applied → 200
// applied:0 skipped_existing:<total> batch_id lama, tanpa validasi ulang
// (kontrak D2). Return handled=true bila respons sudah ditulis.
func importReplay(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, kind, batchKey string, total int) bool {
	existing, err := q.GetImportBatchByKey(c.Request.Context(), sqlcgen.GetImportBatchByKeyParams{
		MerchantID: merchantID, Kind: kind, BatchKey: batchKey,
	})
	if err == nil && existing.Status == "applied" {
		importApplied(c, existing, 0, total)
		return true
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return true
	}
	return false
}

// importBatchUpsert builds the batch-trail params for a merchant-scoped
// import class.
func importBatchUpsert(c *gin.Context, merchantID pgtype.UUID, kind, batchKey, fileName string, total int) sqlcgen.UpsertImportBatchResultParams {
	return sqlcgen.UpsertImportBatchResultParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
		Kind: kind, BatchKey: batchKey, FileName: fileName,
		TotalRows: int32(total), CreatedBy: AuthUserID(c),
	}
}

// merchantLocationByCode loads the merchant's live locations once and maps
// them by code (impor min/max & lemari menerima SEMUA ruang merchant, bukan
// hanya ber-fungsi warehouse — pola ListAllLocationsByMerchant).
func merchantLocationByCode(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (map[string]sqlcgen.CoreLocation, error) {
	locs, err := q.ListAllLocationsByMerchant(c.Request.Context(), merchantID)
	if err != nil {
		return nil, err
	}
	byCode := make(map[string]sqlcgen.CoreLocation, len(locs))
	for _, l := range locs {
		byCode[l.Code] = l
	}
	return byCode, nil
}

// requireItemByCode resolves an active item by code; unknown OR inactive →
// (pgtype.UUID{}, false). An internal failure returns an error.
func requireItemByCode(c *gin.Context, q *sqlcgen.Queries, code string) (sqlcgen.InventoryItem, bool, error) {
	item, err := q.GetInventoryItemByCode(c.Request.Context(), sqlcgen.GetInventoryItemByCodeParams{
		CompanyID: AuthCompanyID(c), Code: code,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.InventoryItem{}, false, nil
	}
	if err != nil {
		return sqlcgen.InventoryItem{}, false, err
	}
	if !item.IsActive {
		return sqlcgen.InventoryItem{}, false, nil
	}
	return item, true, nil
}

// ── Impor min/max stok (stock_level) ─────────────────────────────────────

type stockLevelResolvedRow struct {
	num    int
	itemID pgtype.UUID
	locID  pgtype.UUID
	minQty pgtype.Numeric
	maxQty pgtype.Numeric
}

// resolveStockLevelRows validates min/max rows (NO writes): item aktif by
// code, lokasi merchant by code, min_qty ≥ 0, max_qty ≥ min_qty (angka
// desimal titik), tanpa duplikasi item+lokasi di dalam file.
func resolveStockLevelRows(c *gin.Context, q *sqlcgen.Queries, rows []openingBalanceCSVRow, merchantID pgtype.UUID) ([]stockLevelResolvedRow, []gin.H, error) {
	byCode, err := merchantLocationByCode(c, q, merchantID)
	if err != nil {
		return nil, nil, err
	}
	resolved := make([]stockLevelResolvedRow, 0, len(rows))
	failed := make([]gin.H, 0)
	rowKeyFirst := make(map[string]int, len(rows))
	for _, row := range rows {
		fail := func(e openingRowError) { failed = append(failed, e.h()) }
		item, ok, err := requireItemByCode(c, q, row.get("item_code"))
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			fail(openingRowError{row.num, "item_code", "UNKNOWN_ITEM",
				fmt.Sprintf("Barang '%s' tidak ditemukan.", row.get("item_code"))})
			continue
		}
		loc, okLoc := byCode[row.get("location_code")]
		if !okLoc {
			fail(openingRowError{row.num, "location_code", "UNKNOWN_LOCATION",
				fmt.Sprintf("Lokasi '%s' tidak ditemukan.", row.get("location_code"))})
			continue
		}
		minMilli, okMin := parseScaled(row.get("min_qty"), 3)
		if !okMin || minMilli < 0 {
			fail(openingRowError{row.num, "min_qty", "INVALID_VALUE",
				fmt.Sprintf("Nilai '%s' tidak sah untuk min_qty — angka desimal dengan titik, ≥ 0.", row.get("min_qty"))})
			continue
		}
		maxMilli, okMax := parseScaled(row.get("max_qty"), 3)
		if !okMax || maxMilli < minMilli {
			fail(openingRowError{row.num, "max_qty", "INVALID_VALUE",
				fmt.Sprintf("Nilai '%s' tidak sah untuk max_qty — harus angka desimal ≥ min_qty.", row.get("max_qty"))})
			continue
		}
		key := row.get("item_code") + "|" + row.get("location_code")
		if first, dup := rowKeyFirst[key]; dup {
			fail(openingRowError{row.num, "item_code", "DUPLICATE_IN_FILE",
				fmt.Sprintf("Baris duplikat dengan baris %d pada file yang sama.", first)})
			continue
		}
		rowKeyFirst[key] = row.num
		resolved = append(resolved, stockLevelResolvedRow{
			num: row.num, itemID: item.ID, locID: loc.ID,
			minQty: scaledToNumeric(minMilli, 3), maxQty: scaledToNumeric(maxMilli, 3),
		})
	}
	return resolved, failed, nil
}

// ImportStockLevelValidateHandler godoc
// @Summary Dry-run validate a min/max stock level import CSV
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (stock-level template)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock-levels/import-validate [post]
func ImportStockLevelValidateHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockImport, merchantID) {
		return
	}
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, stockLevelImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	_, failed, ierr := resolveStockLevelRows(c, q, rows, merchantID)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	respondImportValidate(c, len(rows), failed)
}

// ImportStockLevelApplyHandler godoc
// @Summary Apply a min/max stock level import (replace per-location sets)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (stock-level template)"
// @Param batch_key formData string true "Idempotency key"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 422 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/stock-levels/import-apply [post]
func ImportStockLevelApplyHandler(c *gin.Context) {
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
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, stockLevelImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if importReplay(c, q, merchantID, "stock_level", batchKey, len(rows)) {
		return
	}
	resolved, failed, ierr := resolveStockLevelRows(c, q, rows, merchantID)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	upsert := importBatchUpsert(c, merchantID, "stock_level", batchKey, fh.Filename, len(rows))
	if len(failed) > 0 {
		importValidationFailed(c, q, upsert, len(rows), failed)
		return
	}
	// Semua valid → batch 'applied' + tulis dalam transaksi request sama.
	upsert.Status = "applied"
	upsert.FailedRows = 0
	batch, err := q.UpsertImportBatchResult(c.Request.Context(), upsert)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Jalur tulis PutStockLevelsHandler (stock_ops.go): per lokasi yang
	// dikirim, SET min/max lokasi itu DIGANTI — hapus lama lalu insert.
	perLoc := make(map[pgtype.UUID][]stockLevelResolvedRow, len(resolved))
	order := make([]pgtype.UUID, 0, len(resolved))
	for _, r := range resolved {
		if _, seen := perLoc[r.locID]; !seen {
			order = append(order, r.locID)
		}
		perLoc[r.locID] = append(perLoc[r.locID], r)
	}
	applied := 0
	for _, locID := range order {
		if err := q.DeleteStockLevelsByLocation(c.Request.Context(), sqlcgen.DeleteStockLevelsByLocationParams{
			MerchantID: merchantID, LocationID: locID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		for _, r := range perLoc[locID] {
			if _, err := q.InsertStockLevel(c.Request.Context(), sqlcgen.InsertStockLevelParams{
				CompanyID: AuthCompanyID(c), MerchantID: merchantID,
				LocationID: r.locID, ItemID: r.itemID, MinQty: r.minQty, MaxQty: r.maxQty,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
			applied++
		}
	}
	importApplied(c, batch, applied, 0)
}

// ── Impor lemari/ruang (fridges) ─────────────────────────────────────────

type fridgeResolvedRow struct {
	num     int
	name    string
	kind    string
	locID   pgtype.UUID
	tempMin pgtype.Numeric
	tempMax pgtype.Numeric
}

// resolveFridgeRows validates fridge rows (NO writes): nama wajib, kind
// fridge|room (kosong = fridge), temp_min < temp_max (kosong = default
// per kind, pola CreateFridgeHandler T4a), lokasi merchant by code
// (kosong = NULL), tanpa duplikasi nama di dalam file.
func resolveFridgeRows(c *gin.Context, q *sqlcgen.Queries, rows []openingBalanceCSVRow, merchantID pgtype.UUID) ([]fridgeResolvedRow, []gin.H, error) {
	byCode, err := merchantLocationByCode(c, q, merchantID)
	if err != nil {
		return nil, nil, err
	}
	resolved := make([]fridgeResolvedRow, 0, len(rows))
	failed := make([]gin.H, 0)
	nameFirst := make(map[string]int, len(rows))
	for _, row := range rows {
		fail := func(e openingRowError) { failed = append(failed, e.h()) }
		name := row.get("name")
		if name == "" {
			fail(openingRowError{row.num, "name", "INVALID_VALUE", "Nama wajib diisi."})
			continue
		}
		kind := row.get("kind")
		if kind == "" {
			kind = "fridge"
		}
		if kind != "fridge" && kind != "room" {
			fail(openingRowError{row.num, "kind", "INVALID_VALUE",
				fmt.Sprintf("Nilai '%s' tidak sah untuk kind — gunakan fridge atau room.", kind)})
			continue
		}
		defMin, defMax := defaultFridgeLimits(kind)
		var tempMin pgtype.Numeric
		if raw := row.get("temp_min"); raw != "" {
			var errN error
			tempMin, errN = parseNumeric(raw)
			if errN != nil || !tempMin.Valid {
				fail(openingRowError{row.num, "temp_min", "INVALID_VALUE",
					fmt.Sprintf("Nilai '%s' tidak sah untuk temp_min — angka desimal dengan titik.", raw)})
				continue
			}
		} else {
			var errN error
			if tempMin, errN = parseNumeric(strconv.FormatFloat(defMin, 'f', -1, 64)); errN != nil {
				return nil, nil, errN
			}
		}
		var tempMax pgtype.Numeric
		if raw := row.get("temp_max"); raw != "" {
			var errN error
			tempMax, errN = parseNumeric(raw)
			if errN != nil || !tempMax.Valid {
				fail(openingRowError{row.num, "temp_max", "INVALID_VALUE",
					fmt.Sprintf("Nilai '%s' tidak sah untuk temp_max — angka desimal dengan titik.", raw)})
				continue
			}
		} else {
			var errN error
			if tempMax, errN = parseNumeric(strconv.FormatFloat(defMax, 'f', -1, 64)); errN != nil {
				return nil, nil, errN
			}
		}
		if numericFloat(tempMin) >= numericFloat(tempMax) {
			fail(openingRowError{row.num, "temp_max", "INVALID_VALUE",
				"temp_max harus lebih besar dari temp_min."})
			continue
		}
		var locID pgtype.UUID
		if code := row.get("location_code"); code != "" {
			loc, okLoc := byCode[code]
			if !okLoc {
				fail(openingRowError{row.num, "location_code", "UNKNOWN_LOCATION",
					fmt.Sprintf("Lokasi '%s' tidak ditemukan.", code)})
				continue
			}
			locID = loc.ID
		}
		if first, dup := nameFirst[name]; dup {
			fail(openingRowError{row.num, "name", "DUPLICATE_IN_FILE",
				fmt.Sprintf("Nama '%s' duplikat dengan baris %d pada file yang sama.", name, first)})
			continue
		}
		nameFirst[name] = row.num
		resolved = append(resolved, fridgeResolvedRow{
			num: row.num, name: name, kind: kind, locID: locID,
			tempMin: tempMin, tempMax: tempMax,
		})
	}
	return resolved, failed, nil
}

// ImportFridgeValidateHandler godoc
// @Summary Dry-run validate a fridge/room import CSV
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (fridge template)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/fridges/import-validate [post]
func ImportFridgeValidateHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, fridgeImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	_, failed, ierr := resolveFridgeRows(c, q, rows, merchantID)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	respondImportValidate(c, len(rows), failed)
}

// ImportFridgeApplyHandler godoc
// @Summary Apply a fridge/room import
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (fridge template)"
// @Param batch_key formData string true "Idempotency key"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 422 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/fridges/import-apply [post]
func ImportFridgeApplyHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	batchKey := strings.TrimSpace(c.PostForm("batch_key"))
	if batchKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "batch_key wajib"})
		return
	}
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, fridgeImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if importReplay(c, q, merchantID, "fridge", batchKey, len(rows)) {
		return
	}
	resolved, failed, ierr := resolveFridgeRows(c, q, rows, merchantID)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	upsert := importBatchUpsert(c, merchantID, "fridge", batchKey, fh.Filename, len(rows))
	if len(failed) > 0 {
		importValidationFailed(c, q, upsert, len(rows), failed)
		return
	}
	upsert.Status = "applied"
	upsert.FailedRows = 0
	batch, err := q.UpsertImportBatchResult(c.Request.Context(), upsert)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	applied := 0
	for _, r := range resolved {
		// Jalur tulis CreateFridgeHandler (coldchain.go): InsertFridge,
		// is_active NULL → default aktif; validated_at NULL.
		if _, err := q.InsertFridge(c.Request.Context(), sqlcgen.InsertFridgeParams{
			CompanyID: AuthCompanyID(c), MerchantID: merchantID,
			Name: r.name, LocationID: r.locID, Note: pgtype.Text{},
			IsActive: pgtype.Bool{}, CreatedBy: AuthUserID(c),
			Kind: r.kind, TempMin: r.tempMin, TempMax: r.tempMax,
			ValidatedAt: pgtype.Date{},
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		applied++
	}
	importApplied(c, batch, applied, 0)
}

// ── Impor komposisi troli emergensi (emergency_kit_item) ─────────────────

type kitResolvedRow struct {
	num     int
	kitID   pgtype.UUID
	itemID  pgtype.UUID
	baseQty pgtype.Numeric
}

// resolveKitRows validates kit composition rows (NO writes): kit by NAMA
// (kolom kit_code, pola ekspor kotak-darurat) wajib ada & aktif, item
// aktif by code, standard_qty > 0, tanpa duplikasi kit+item di file.
func resolveKitRows(c *gin.Context, q *sqlcgen.Queries, rows []openingBalanceCSVRow, merchantID pgtype.UUID) ([]kitResolvedRow, []gin.H, error) {
	kits, err := q.ListEmergencyKitsPaged(c.Request.Context(), sqlcgen.ListEmergencyKitsPagedParams{
		MerchantID: merchantID, Q: pgtype.Text{}, // tanpa filter nama
		Limit: pgtype.Int4{}, Offset: pgtype.Int4{}, // NULL → unbounded
	})
	if err != nil {
		return nil, nil, err
	}
	kitByName := make(map[string]sqlcgen.ListEmergencyKitsPagedRow, len(kits))
	for _, k := range kits {
		if k.IsActive {
			kitByName[k.Name] = k
		}
	}
	resolved := make([]kitResolvedRow, 0, len(rows))
	failed := make([]gin.H, 0)
	rowKeyFirst := make(map[string]int, len(rows))
	for _, row := range rows {
		fail := func(e openingRowError) { failed = append(failed, e.h()) }
		kit, okKit := kitByName[row.get("kit_code")]
		if !okKit {
			fail(openingRowError{row.num, "kit_code", "UNKNOWN_ITEM",
				fmt.Sprintf("Troli '%s' tidak ditemukan atau tidak aktif.", row.get("kit_code"))})
			continue
		}
		item, okItem, errItem := requireItemByCode(c, q, row.get("item_code"))
		if errItem != nil {
			return nil, nil, errItem
		}
		if !okItem {
			fail(openingRowError{row.num, "item_code", "UNKNOWN_ITEM",
				fmt.Sprintf("Barang '%s' tidak ditemukan.", row.get("item_code"))})
			continue
		}
		qtyMilli, okQty := parseScaled(row.get("standard_qty"), 3)
		if !okQty || qtyMilli <= 0 {
			fail(openingRowError{row.num, "standard_qty", "INVALID_VALUE",
				fmt.Sprintf("Nilai '%s' tidak sah untuk standard_qty — angka desimal dengan titik, > 0.", row.get("standard_qty"))})
			continue
		}
		key := row.get("kit_code") + "|" + row.get("item_code")
		if first, dup := rowKeyFirst[key]; dup {
			fail(openingRowError{row.num, "item_code", "DUPLICATE_IN_FILE",
				fmt.Sprintf("Baris duplikat dengan baris %d pada file yang sama.", first)})
			continue
		}
		rowKeyFirst[key] = row.num
		resolved = append(resolved, kitResolvedRow{
			num: row.num, kitID: kit.ID, itemID: item.ID,
			baseQty: scaledToNumeric(qtyMilli, 3),
		})
	}
	return resolved, failed, nil
}

// ImportKitValidateHandler godoc
// @Summary Dry-run validate an emergency kit composition import CSV
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (kit template)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/emergency-kits/import-validate [post]
func ImportKitValidateHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, kitImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	_, failed, ierr := resolveKitRows(c, q, rows, merchantID)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	respondImportValidate(c, len(rows), failed)
}

// ImportKitApplyHandler godoc
// @Summary Apply an emergency kit composition import (upsert per row)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (kit template)"
// @Param batch_key formData string true "Idempotency key"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 422 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/emergency-kits/import-apply [post]
func ImportKitApplyHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockManage, merchantID) {
		return
	}
	batchKey := strings.TrimSpace(c.PostForm("batch_key"))
	if batchKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "batch_key wajib"})
		return
	}
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, kitImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if importReplay(c, q, merchantID, "kit", batchKey, len(rows)) {
		return
	}
	resolved, failed, ierr := resolveKitRows(c, q, rows, merchantID)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	upsert := importBatchUpsert(c, merchantID, "kit", batchKey, fh.Filename, len(rows))
	if len(failed) > 0 {
		importValidationFailed(c, q, upsert, len(rows), failed)
		return
	}
	upsert.Status = "applied"
	upsert.FailedRows = 0
	batch, err := q.UpsertImportBatchResult(c.Request.Context(), upsert)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Upsert komposisi per baris: komposisi (kit,item) yang sudah ada
	// DIPERTAHANKAN (uq_emergency_kit_item; tidak ada query update/delete
	// satu komposisi di queries — skip, bukan timpa), baru di-insert.
	skipped := 0
	applied := 0
	existingByKit := make(map[pgtype.UUID]map[pgtype.UUID]bool, len(resolved))
	for _, r := range resolved {
		seen, loaded := existingByKit[r.kitID]
		if !loaded {
			seen = make(map[pgtype.UUID]bool)
			items, errList := q.ListEmergencyKitItems(c.Request.Context(), r.kitID)
			if errList != nil {
				respondInternalError(c, errList)
				return
			}
			for _, it := range items {
				seen[it.ItemID] = true
			}
			existingByKit[r.kitID] = seen
		}
		if seen[r.itemID] {
			skipped++
			continue
		}
		if _, err := q.InsertEmergencyKitItem(c.Request.Context(), sqlcgen.InsertEmergencyKitItemParams{
			CompanyID: AuthCompanyID(c), MerchantID: merchantID,
			KitID: r.kitID, ItemID: r.itemID, BaseQty: r.baseQty, CreatedBy: AuthUserID(c),
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		seen[r.itemID] = true
		applied++
	}
	importApplied(c, batch, applied, skipped)
}

// ── Impor item sentral pengadaan (procurement_central_item) ──────────────

// resolveCentralItemRows validates central-item rows (NO writes): item by
// code, tanpa duplikasi di dalam file.
func resolveCentralItemRows(c *gin.Context, q *sqlcgen.Queries, rows []openingBalanceCSVRow) ([]pgtype.UUID, []gin.H, error) {
	resolved := make([]pgtype.UUID, 0, len(rows))
	failed := make([]gin.H, 0)
	codeFirst := make(map[string]int, len(rows))
	for _, row := range rows {
		fail := func(e openingRowError) { failed = append(failed, e.h()) }
		item, ok, err := requireItemByCode(c, q, row.get("item_code"))
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			fail(openingRowError{row.num, "item_code", "UNKNOWN_ITEM",
				fmt.Sprintf("Barang '%s' tidak ditemukan.", row.get("item_code"))})
			continue
		}
		if first, dup := codeFirst[row.get("item_code")]; dup {
			fail(openingRowError{row.num, "item_code", "DUPLICATE_IN_FILE",
				fmt.Sprintf("Baris duplikat dengan baris %d pada file yang sama.", first)})
			continue
		}
		codeFirst[row.get("item_code")] = row.num
		resolved = append(resolved, item.ID)
	}
	return resolved, failed, nil
}

// ImportCentralItemValidateHandler godoc
// @Summary Dry-run validate a central procurement item import CSV
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Company UUID"
// @Param file formData file true "CSV file (central-item template)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /companies/{id}/procurement-central-items/import-validate [post]
func ImportCentralItemValidateHandler(c *gin.Context) {
	if _, ok := requireCompanyPathID(c); !ok {
		return
	}
	if !RequireCompanyLevelPermission(c, PermPurchaseManage) {
		return
	}
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, centralItemImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	_, failed, ierr := resolveCentralItemRows(c, q, rows)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	respondImportValidate(c, len(rows), failed)
}

// ImportCentralItemApplyHandler godoc
// @Summary Apply a central procurement item import (upsert per row)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Company UUID"
// @Param file formData file true "CSV file (central-item template)"
// @Param batch_key formData string true "Idempotency key"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 422 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /companies/{id}/procurement-central-items/import-apply [post]
func ImportCentralItemApplyHandler(c *gin.Context) {
	if _, ok := requireCompanyPathID(c); !ok {
		return
	}
	if !RequireCompanyLevelPermission(c, PermPurchaseManage) {
		return
	}
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, centralItemImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	resolved, failed, ierr := resolveCentralItemRows(c, q, rows)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	if len(failed) > 0 {
		KeepTxOnError(c)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "VALIDATION_FAILED", "data": gin.H{
			"valid": len(rows) - len(failed), "failed": failed, "total": len(rows),
		}, "meta": gin.H{}})
		return
	}
	// Upsert: UNIQUE (company_id, item_id) — baris yang sudah sentral di-
	// hitung skipped_existing, bukan error (idempoten tanpa import_batch:
	// tabel batch merchant-scoped, kelas ini company-level). Cek dulu via
	// IsProcurementCentralItem — pelanggaran unique tanpa savepoint akan
	// meng-abort transaksi request (25P02).
	applied := 0
	skipped := 0
	for _, itemID := range resolved {
		exists, errExists := q.IsProcurementCentralItem(c.Request.Context(), sqlcgen.IsProcurementCentralItemParams{
			CompanyID: AuthCompanyID(c), ItemID: itemID,
		})
		if errExists != nil {
			respondInternalError(c, errExists)
			return
		}
		if exists {
			skipped++
			continue
		}
		if _, err := q.InsertProcurementCentralItem(c.Request.Context(), sqlcgen.InsertProcurementCentralItemParams{
			CompanyID: AuthCompanyID(c), ItemID: itemID, CreatedBy: AuthUserID(c),
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		applied++
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"applied": applied, "skipped_existing": skipped,
	}, "meta": gin.H{}})
}
