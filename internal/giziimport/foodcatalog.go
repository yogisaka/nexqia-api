// Package giziimport holds the shared core of the gizi master-data
// importers (TKPI 2017 food catalog, AKG Permenkes 28/2019): CSV fixture
// parsing, DB loading, edition bookkeeping (ref.food_catalog_edition)
// and activation. The CLI commands cmd/import-food-catalog,
// cmd/import-akg and cmd/import-masterdata are thin wrappers around it.
package giziimport

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Konstanta edisi TKPI 2017 (harus konsisten seed migration 000112).
const (
	SourceName   = "Tabel Komposisi Pangan Indonesia 2017"
	SourceURL    = "http://www.panganku.org/id-ID/beranda"
	SourceAttrib = "Tabel Komposisi Pangan Indonesia 2017. Kementerian Kesehatan RI. ISBN 978-602-416-407-2"
	// DefSourceVer = edisi default (source_version ref.food_catalog_edition).
	DefSourceVer = "tkpi-2017"
	ItemsHeader  = "code,nama,kelompok,kind,bdd,source_ref,name_latin,name_en,glossary,mpasi_group"
	NutrHeader   = "code_item,nutrient_code,value,value_type"
	// CaroteneLimit mcg/100 g: ambang sayur_a vs buah_lain (spec §5.4).
	CaroteneLimit = 1000.0
)

// Enum CHECK migration 000112 (ref.food_item.group_code / kind /
// mpasi_group, ref.food_nutrient_value.value_type).
var (
	validGroups = map[string]bool{"serealia": true, "umbi_berpati": true, "kacang_biji": true,
		"sayuran": true, "buah": true, "daging_unggas": true, "ikan_kerang": true,
		"telur": true, "susu": true, "lemak_minyak": true, "gula_sirup": true,
		"bumbu": true, "minuman": true}
	validKinds      = map[string]bool{"R": true, "P": true}
	validMPASIGroup = map[string]bool{"pokok": true, "nabati": true, "dairy": true,
		"hewani": true, "telur": true, "sayur_a": true, "buah_lain": true}
	validValueTypes = map[string]bool{"analytical": true, "imputed": true,
		"borrowed": true, "presumed": true}
)

// groupToMPASI — mapping deterministik TKPI→KIA untuk mpasi_group otomatis
// (spec §5.4); sayuran/buah memakai ambang karoten (MPASIFromCarotene).
var groupToMPASI = map[string]*string{
	"serealia":      strPtr("pokok"),
	"umbi_berpati":  strPtr("pokok"),
	"gula_sirup":    strPtr("pokok"),
	"daging_unggas": strPtr("hewani"),
	"ikan_kerang":   strPtr("hewani"),
	"telur":         strPtr("telur"),
	"susu":          strPtr("dairy"),
	"kacang_biji":   strPtr("nabati"),
	"lemak_minyak":  nil,
	"bumbu":         nil,
	"minuman":       nil,
	// sayuran/buah ditangani MPASIFromCarotene (β-karoten+karoten_total ≥ 1000).
}

func strPtr(s string) *string { return &s }

// MPASIFromCarotene menyelesaikan kelompok sayuran/buah: karoten
// (beta_karoten + karoten_total, mcg/100 g) ≥ 1000 → sayur_a,
// selain itu → buah_lain.
func MPASIFromCarotene(group string, carotene float64) string {
	if group != "sayuran" && group != "buah" {
		return ""
	}
	if carotene >= CaroteneLimit {
		return "sayur_a"
	}
	return "buah_lain"
}

// ResolveMPASI menggabungkan aturan: kolom CSV non-kosong menang
// (divalidasi), selain itu mapping kelompok, sayuran/buah via karoten.
func ResolveMPASI(group, csvVal string, carotene float64) (string, error) {
	if csvVal != "" {
		if !validMPASIGroup[csvVal] {
			return "", fmt.Errorf("mpasi_group %q di luar enum", csvVal)
		}
		return csvVal, nil
	}
	if g, ok := groupToMPASI[group]; ok {
		if g == nil {
			return "", nil
		}
		return *g, nil
	}
	return MPASIFromCarotene(group, carotene), nil
}

const InsertItemSQL = `INSERT INTO ref.food_item ` +
	`(code, source_version, name, group_code, kind, bdd_pct, source_ref, name_latin, name_en, glossary, mpasi_group) ` +
	`VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ` +
	`ON CONFLICT (code, source_version) DO NOTHING`

const InsertValueSQL = `INSERT INTO ref.food_nutrient_value ` +
	`(food_item_id, nutrient_code, value, value_type, source_version) ` +
	`VALUES ($1,$2,$3,$4,$5) ` +
	`ON CONFLICT (food_item_id, nutrient_code, source_version) DO NOTHING`

const selectItemIDSQL = `SELECT id FROM ref.food_item WHERE code = $1 AND source_version = $2`

const insertEditionSQL = `INSERT INTO ref.food_catalog_edition ` +
	`(source_version, source_name, source_url, attribution, downloaded_at) ` +
	`VALUES ($1,$2,$3,$4,$5) ON CONFLICT (source_version) DO NOTHING`

const ActivateEditionSQL = `UPDATE ref.food_catalog_edition SET is_active = true WHERE source_version = $1`

const DeactivateEditionSQL = `UPDATE ref.food_catalog_edition SET is_active = false WHERE is_active`

// ItemRow = satu baris items.csv.
type ItemRow struct {
	Code      string
	Name      string
	Group     string
	Kind      string
	BDD       string
	SourceRef string
	Latin     string
	English   string
	Glossary  string
	MPASI     string // nilai kolom CSV; final dihitung ResolveMPASI saat insert
}

// NutrientRow = satu baris nutrients.csv.
type NutrientRow struct {
	CodeItem     string
	NutrientCode string
	Value        *string // nil = kosong → NULL (tidak dianalisa)
	ValueType    string
}

// LoadFoodCatalogDryRun mem-parsing kedua CSV di dir + mencetak laporan
// tanpa menyentuh database (dry-run murni parser).
func LoadFoodCatalogDryRun(dir string) error {
	nutrients, err := ParseNutrientsFile(filepath.Join(dir, "nutrients.csv"))
	if err != nil {
		return err
	}
	items, err := ParseItemsFile(filepath.Join(dir, "items.csv"))
	if err != nil {
		return err
	}
	carotene := CaroteneByItem(nutrients)
	ReportFoodCatalog(items, nutrients, carotene)
	fmt.Println("dry-run: tidak ada data yang ditulis")
	return nil
}

// FoodCatalogOpts = parameter load katalog pangan.
type FoodCatalogOpts struct {
	SourceVersion string
	DownloadedAt  time.Time
	Activate      bool
}

// LoadFoodCatalog mem-parse kedua CSV di dir lalu menulis edisi, item,
// nilai zat gizi, dan (opsional) mengaktifkan edisi dalam transaksi.
func LoadFoodCatalog(ctx context.Context, pool *pgxpool.Pool, dir string, opts FoodCatalogOpts) error {
	nutrients, err := ParseNutrientsFile(filepath.Join(dir, "nutrients.csv"))
	if err != nil {
		return err
	}
	items, err := ParseItemsFile(filepath.Join(dir, "items.csv"))
	if err != nil {
		return err
	}
	carotene := CaroteneByItem(nutrients)
	ReportFoodCatalog(items, nutrients, carotene)

	if err := insertAll(ctx, pool, items, nutrients, carotene, opts.SourceVersion, opts.DownloadedAt); err != nil {
		return err
	}
	if opts.Activate {
		if err := ActivateEdition(ctx, pool, opts.SourceVersion); err != nil {
			return err
		}
		fmt.Printf("edisi %s diaktifkan\n", opts.SourceVersion)
	}
	return nil
}

// ParseItemsFile mem-parsing items.csv dengan header literal; baris
// invalid dikumpulkan (daftar) lalu gagal keras dengan nomor baris CSV.
func ParseItemsFile(path string) ([]ItemRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	var rows []ItemRow
	var bad []string
	line := 0
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("items.csv: baris %d: %w", line+1, err)
		}
		line++
		if line == 1 {
			if strings.Join(rec, ",") != ItemsHeader {
				return nil, fmt.Errorf("items.csv: baris 1: header harus %q, dapat %q", ItemsHeader, strings.Join(rec, ","))
			}
			continue
		}
		row, rowErr := parseItemRecord(rec)
		if rowErr != nil {
			bad = append(bad, fmt.Sprintf("items.csv: baris %d: %v", line, rowErr))
			continue
		}
		rows = append(rows, row)
	}
	if line == 0 {
		return nil, errors.New("items.csv: kosong (tanpa header)")
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%d baris invalid:\n%s", len(bad), strings.Join(bad, "\n"))
	}
	return rows, nil
}

func parseItemRecord(rec []string) (ItemRow, error) {
	if len(rec) != 10 {
		return ItemRow{}, fmt.Errorf("butuh 10 kolom, dapat %d", len(rec))
	}
	it := ItemRow{Code: rec[0], Name: rec[1], Group: rec[2], Kind: rec[3],
		BDD: rec[4], SourceRef: rec[5], Latin: rec[6], English: rec[7],
		Glossary: rec[8], MPASI: rec[9]}
	if it.Code == "" {
		return ItemRow{}, errors.New("code kosong")
	}
	if it.Name == "" {
		return ItemRow{}, fmt.Errorf("code %s: nama kosong", it.Code)
	}
	if !validGroups[it.Group] {
		return ItemRow{}, fmt.Errorf("code %s: kelompok %q di luar enum 13 kelompok", it.Code, it.Group)
	}
	if !validKinds[it.Kind] {
		return ItemRow{}, fmt.Errorf("code %s: kind %q di luar enum (R,P)", it.Code, it.Kind)
	}
	bdd, err := strconv.ParseFloat(it.BDD, 64)
	if err != nil {
		return ItemRow{}, fmt.Errorf("code %s: kolom bdd: bukan angka: %q", it.Code, it.BDD)
	}
	if bdd < 0 || bdd > 100 {
		return ItemRow{}, fmt.Errorf("code %s: bdd harus 0..100, dapat %s", it.Code, it.BDD)
	}
	if it.MPASI != "" && !validMPASIGroup[it.MPASI] {
		return ItemRow{}, fmt.Errorf("code %s: mpasi_group %q di luar enum", it.Code, it.MPASI)
	}
	return it, nil
}

// ParseNutrientsFile mem-parsing nutrients.csv (long-form); value kosong
// → nil (NULL "tidak dianalisa"). Baris invalid dikumpulkan lalu gagal keras.
func ParseNutrientsFile(path string) ([]NutrientRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	var rows []NutrientRow
	var bad []string
	line := 0
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("nutrients.csv: baris %d: %w", line+1, err)
		}
		line++
		if line == 1 {
			if strings.Join(rec, ",") != NutrHeader {
				return nil, fmt.Errorf("nutrients.csv: baris 1: header harus %q, dapat %q", NutrHeader, strings.Join(rec, ","))
			}
			continue
		}
		row, rowErr := parseNutrientRecord(rec)
		if rowErr != nil {
			bad = append(bad, fmt.Sprintf("nutrients.csv: baris %d: %v", line, rowErr))
			continue
		}
		rows = append(rows, row)
	}
	if line == 0 {
		return nil, errors.New("nutrients.csv: kosong (tanpa header)")
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%d baris invalid:\n%s", len(bad), strings.Join(bad, "\n"))
	}
	return rows, nil
}

func parseNutrientRecord(rec []string) (NutrientRow, error) {
	if len(rec) != 4 {
		return NutrientRow{}, fmt.Errorf("butuh 4 kolom, dapat %d", len(rec))
	}
	nr := NutrientRow{CodeItem: rec[0], NutrientCode: rec[1], ValueType: rec[3]}
	if nr.CodeItem == "" {
		return NutrientRow{}, errors.New("code_item kosong")
	}
	if nr.NutrientCode == "" {
		return NutrientRow{}, fmt.Errorf("code_item %s: nutrient_code kosong", nr.CodeItem)
	}
	if nr.ValueType == "" || !validValueTypes[nr.ValueType] {
		return NutrientRow{}, fmt.Errorf("code_item %s/%s: value_type %q di luar enum (analytical,imputed,borrowed,presumed)",
			nr.CodeItem, nr.NutrientCode, nr.ValueType)
	}
	if rec[2] != "" {
		if _, err := strconv.ParseFloat(rec[2], 64); err != nil {
			return NutrientRow{}, fmt.Errorf("code_item %s/%s: kolom value: bukan angka: %q",
				nr.CodeItem, nr.NutrientCode, rec[2])
		}
		v := rec[2]
		nr.Value = &v
	}
	return nr, nil
}

// CaroteneByItem menjumlahkan beta_karoten + karoten_total per item
// (mcg/100 g) — bahan rule mpasi sayur_a/buah_lain (spec §5.4).
func CaroteneByItem(rows []NutrientRow) map[string]float64 {
	car := map[string]float64{}
	for _, r := range rows {
		if r.Value == nil || (r.NutrientCode != "beta_karoten" && r.NutrientCode != "karoten_total") {
			continue
		}
		v, err := strconv.ParseFloat(*r.Value, 64)
		if err != nil {
			continue // sudah divalidasi parser
		}
		car[r.CodeItem] += v
	}
	return car
}

// ReportFoodCatalog prints per-file counts before any database access.
func ReportFoodCatalog(items []ItemRow, nutrients []NutrientRow, carotene map[string]float64) {
	fmt.Printf("item=%d nilai=%d\n", len(items), len(nutrients))
	for _, it := range items {
		if it.MPASI == "" && (it.Group == "sayuran" || it.Group == "buah") {
			fmt.Printf("  %s (%s): karoten=%.0f → %s\n", it.Code, it.Group, carotene[it.Code], MPASIFromCarotene(it.Group, carotene[it.Code]))
		}
	}
}

// insertAll menulis edisi, item (mpasi_group final), lalu nilai zat gizi
// (lookup id item per code); konflik natural key = skip (idempoten).
func insertAll(ctx context.Context, pool *pgxpool.Pool, items []ItemRow, nutrients []NutrientRow,
	carotene map[string]float64, sourceVersion string, dl time.Time) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, insertEditionSQL, sourceVersion, SourceName, SourceURL, SourceAttrib, dl.Format("2006-01-02")); err != nil {
		return err
	}

	inserted, skipped := 0, 0
	for _, it := range items {
		mpasi, err := ResolveMPASI(it.Group, it.MPASI, carotene[it.Code])
		if err != nil {
			return fmt.Errorf("code %s: %w", it.Code, err)
		}
		ct, err := tx.Exec(ctx, InsertItemSQL,
			it.Code, sourceVersion, it.Name, it.Group, it.Kind, it.BDD,
			nullable(it.SourceRef), nullable(it.Latin), nullable(it.English),
			nullable(it.Glossary), nullable(mpasi))
		if err != nil {
			return err
		}
		if ct.RowsAffected() == 0 {
			skipped++
		} else {
			inserted++
		}
	}

	vInserted, vSkipped := 0, 0
	for _, nr := range nutrients {
		var id string
		if err := tx.QueryRow(ctx, selectItemIDSQL, nr.CodeItem, sourceVersion).Scan(&id); err != nil {
			return fmt.Errorf("nilai %s/%s: item tidak ditemukan: %w", nr.CodeItem, nr.NutrientCode, err)
		}
		var val any
		if nr.Value != nil {
			val = *nr.Value
		}
		ct, err := tx.Exec(ctx, InsertValueSQL, id, nr.NutrientCode, val, nr.ValueType, sourceVersion)
		if err != nil {
			return err
		}
		if ct.RowsAffected() == 0 {
			vSkipped++
		} else {
			vInserted++
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	fmt.Printf("item insert=%d skip(conflict)=%d; nilai insert=%d skip(conflict)=%d\n",
		inserted, skipped, vInserted, vSkipped)
	return nil
}

// ActivateEdition menyetel edisi aktif global dalam transaksi: matikan
// semua edisi aktif, lalu nyalakan target (partial unique index aman
// karena keduanya dalam satu tx).
func ActivateEdition(ctx context.Context, pool *pgxpool.Pool, sourceVersion string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, DeactivateEditionSQL); err != nil {
		return err
	}
	ct, err := tx.Exec(ctx, ActivateEditionSQL, sourceVersion)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return fmt.Errorf("edisi %s tidak ditemukan", sourceVersion)
	}
	return tx.Commit(ctx)
}

// nullable mengubah string kosong CSV menjadi NULL.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
