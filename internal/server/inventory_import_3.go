// internal/server/inventory_import_3.go
// Impor CSV master barcode item (plan 2026-12-05-gudang-p2-api-ekspor-impor
// Task 6, spec §5.4). Kerangka parse/validate/apply/batch mengikuti pola
// impor saldo awal T4 (inventory_import.go) + helper T5
// (inventory_import_2.go): template header barcode,item_code,kind,
// idempoten via inventory.import_batch kind 'barcode' (UNIQUE
// merchant+kind+batch_key), apply ≥1 baris gagal → 422 VALIDATION_FAILED
// tanpa tulis, batch applied → replay 200 applied:0. Baris yang sudah ada
// di DB (dup-check yang sama dengan CreateItemBarcodeHandler:
// merchant_id IS NOT DISTINCT FROM) tidak ditulis ulang → skipped_existing.
// Izin: inventory.barcode.manage (PermBarcodeManage, item_barcode.go —
// migrasi 000123), tabel inventory.item_barcode (migrasi 000125).
package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// barcodeImportCSVHeader is the exact barcode import template.
var barcodeImportCSVHeader = []string{"barcode", "item_code", "kind"}

type barcodeResolvedRow struct {
	num     int
	barcode string
	kind    string
	itemID  pgtype.UUID
}

// resolveBarcodeRows validates barcode rows (NO writes): item aktif by
// code, barcode wajib, kind ∈ gs1|internal, tanpa duplikasi barcode aktif
// di dalam file (DUPLICATE_IN_FILE).
func resolveBarcodeRows(c *gin.Context, q *sqlcgen.Queries, rows []openingBalanceCSVRow) ([]barcodeResolvedRow, []gin.H, error) {
	resolved := make([]barcodeResolvedRow, 0, len(rows))
	failed := make([]gin.H, 0)
	barcodeFirst := make(map[string]int, len(rows))
	for _, row := range rows {
		fail := func(e openingRowError) { failed = append(failed, e.h()) }
		barcode := row.get("barcode")
		if barcode == "" {
			fail(openingRowError{row.num, "barcode", "INVALID_VALUE", "Barcode wajib diisi."})
			continue
		}
		kind := row.get("kind")
		if kind != "gs1" && kind != "internal" {
			fail(openingRowError{row.num, "kind", "INVALID_VALUE",
				fmt.Sprintf("Nilai '%s' tidak sah untuk kind — gunakan gs1 atau internal.", kind)})
			continue
		}
		item, ok, err := requireItemByCode(c, q, row.get("item_code"))
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			fail(openingRowError{row.num, "item_code", "UNKNOWN_ITEM",
				fmt.Sprintf("Barang '%s' tidak ditemukan.", row.get("item_code"))})
			continue
		}
		if first, dup := barcodeFirst[barcode]; dup {
			fail(openingRowError{row.num, "barcode", "DUPLICATE_IN_FILE",
				fmt.Sprintf("Barcode '%s' duplikat dengan baris %d pada file yang sama.", barcode, first)})
			continue
		}
		barcodeFirst[barcode] = row.num
		resolved = append(resolved, barcodeResolvedRow{
			num: row.num, barcode: barcode, kind: kind, itemID: item.ID,
		})
	}
	return resolved, failed, nil
}

// ImportBarcodeValidateHandler godoc
// @Summary Dry-run validate an item barcode import CSV
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (barcode template)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/item-barcodes/import-validate [post]
func ImportBarcodeValidateHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermBarcodeManage, merchantID) {
		return
	}
	fh, okF := importFormFile(c)
	if !okF {
		return
	}
	rows, err := parseTemplateCSV(fh, barcodeImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	_, failed, ierr := resolveBarcodeRows(c, q, rows)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	respondImportValidate(c, len(rows), failed)
}

// ImportBarcodeApplyHandler godoc
// @Summary Apply an item barcode import (rows already present are skipped)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param file formData file true "CSV file (barcode template)"
// @Param batch_key formData string true "Idempotency key"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 422 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Router /merchants/{id}/item-barcodes/import-apply [post]
func ImportBarcodeApplyHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermBarcodeManage, merchantID) {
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
	rows, err := parseTemplateCSV(fh, barcodeImportCSVHeader)
	if err != nil {
		importTemplateError(c, err)
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if importReplay(c, q, merchantID, "barcode", batchKey, len(rows)) {
		return
	}
	resolved, failed, ierr := resolveBarcodeRows(c, q, rows)
	if ierr != nil {
		respondInternalError(c, ierr)
		return
	}
	upsert := importBatchUpsert(c, merchantID, "barcode", batchKey, fh.Filename, len(rows))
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
	// Insert per baris: barcode yang sudah ada di DB (dup-check sama dengan
	// CreateItemBarcodeHandler — merchant_id IS NOT DISTINCT FROM; soft-
	// deleted tetap mengikat unique index 000125) → skipped_existing, bukan
	// error; baru di-insert via jalur CreateItemBarcodeHandler yang sama.
	applied := 0
	skipped := 0
	for _, r := range resolved {
		dup, errDup := q.ExistsItemBarcodeDuplicate(c.Request.Context(), sqlcgen.ExistsItemBarcodeDuplicateParams{
			Barcode: r.barcode, MerchantID: merchantID,
		})
		if errDup != nil {
			respondInternalError(c, errDup)
			return
		}
		if dup {
			skipped++
			continue
		}
		if _, err := q.InsertItemBarcode(c.Request.Context(), sqlcgen.InsertItemBarcodeParams{
			ItemID: r.itemID, MerchantID: merchantID, Barcode: r.barcode, Kind: r.kind,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		applied++
	}
	importApplied(c, batch, applied, skipped)
}
