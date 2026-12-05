// internal/server/inventory_export.go
// Ekspor CSV master barang + template impor (spec
// 2026-12-05-barang-obat-fondasi §5.2, §5.6, §9.4). Kolom 16 sesuai §9.4;
// `packages` = `unit:factor;…` urut factor ASC; `category_path` level
// dipisah " > "; boolean true/false; nilai kosong = string kosong.
package server

import (
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// inventoryCSVHeader is the exact 16-column template header (spec §9.4).
var inventoryCSVHeader = []string{
	"code", "name", "item_kind", "category_path", "base_unit", "packages",
	"is_prescribable", "is_consumable", "manufacturer", "kfa_code",
	"kfa_pov_code", "nie", "drug_class", "storage_temp", "min_fraction",
	"het_amount",
}

// inventoryImportTemplateExample is the single sample row shipped with the
// template. kfa_pov_code/nie dibiarkan kosong (kolom DDL nullable,
// 000067:62/:65); drug_class WAJIB terisi untuk item_kind drug
// (chk_item_drug_class 000067:96) dan storage_temp NOT NULL default 'room'
// (000067:83) → diisi nilai enum sah. Baris ini WAJIB lolos validasi
// dry-run impor (Task 3).
var inventoryImportTemplateExample = []string{
	"ITEM-CONTOH", "Paracetamol 500 mg Tablet", "drug",
	"Obat > Analgesik–Antipiretik", "tablet",
	"tablet:1;strip:10;box:100", "true", "false", "Kalbe Farma",
	"931502100011", "", "", "bebas_terbatas", "room", "1", "15000",
}

// writeInventoryCSV streams the header + rows as text/csv with an
// attachment filename and flushes the writer.
func writeInventoryCSV(c *gin.Context, filename string, rows [][]string) {
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w := csv.NewWriter(c.Writer)
	_ = w.Write(inventoryCSVHeader)
	for _, row := range rows {
		_ = w.Write(row)
	}
	w.Flush()
}

// textOrNilString renders an optional text as a plain CSV string
// (NULL → string kosong), unlike textOrNil which yields nil for JSON.
func textOrNilString(t pgtype.Text) string {
	if !t.Valid {
		return ""
	}
	return t.String
}

// formatCSVScaled renders a numeric as decimal string without trailing
// zeros ("1.00" → "1", "0.50" → "0.5", "0.25" → "0.25").
func formatCSVScaled(milli int64, frac int) string {
	s := formatScaled(milli, frac)
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = strings.TrimRight(s[:i+1]+s[i+1:], "0")
		s = strings.TrimSuffix(s, ".")
	}
	return s
}

// ExportInventoryItemsCSVHandler godoc
// @Summary Export active inventory items as CSV
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/items-export.csv [get]
func ExportInventoryItemsCSVHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListInventoryItemsExport(c.Request.Context(), AuthCompanyID(c))
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([][]string, 0, len(rows))
	for _, r := range rows {
		het := ""
		if r.HetAmount.Valid {
			cents, errC := numericToCents(r.HetAmount)
			if errC != nil {
				respondInternalError(c, errC)
				return
			}
			if cents%100 == 0 {
				het = strconv.FormatInt(cents/100, 10)
			} else {
				het = formatCents(cents)
			}
		}
		data = append(data, []string{
			r.Code, r.Name, r.ItemKind, string(r.CategoryPath), r.BaseUnitCode,
			string(r.Packages),
			strconv.FormatBool(r.IsPrescribable), strconv.FormatBool(r.IsConsumable),
			textOrNilString(r.ManufacturerName), textOrNilString(r.KfaCode),
			textOrNilString(r.KfaPovCode), textOrNilString(r.Nie), textOrNilString(r.DrugClass),
			r.StorageTemp, formatCSVScaled(mustNumericScaled(r.MinFraction, 2), 2),
			het,
		})
	}
	// Nama file memakai hari kalinder zona waktu default merchant (fallback
	// Asia/Jakarta) — pola het_effective_from inventory_import.go — bukan
	// zona waktu server.
	loc, errLoc := merchantLocation(c.Request.Context(), q, pgtype.UUID{})
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	day := localDayStart(time.Now(), loc)
	writeInventoryCSV(c, fmt.Sprintf("master-barang-%s.csv", day.Format("20060102")), data)
}

// DownloadItemsImportTemplateHandler godoc
// @Summary Download the inventory item import CSV template
// @Tags inventory
// @Produce text/csv
// @Security BearerAuth
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Router /inventory/items-import/template [get]
func DownloadItemsImportTemplateHandler(c *gin.Context) {
	if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
		return
	}
	writeInventoryCSV(c, "template-impor-barang.csv", [][]string{inventoryImportTemplateExample})
}
