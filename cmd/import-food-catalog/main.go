// Command import-food-catalog loads local TKPI 2017 CSV dumps
// (data-import/food-catalog/items.csv + nutrients.csv) into
// ref.food_item / ref.food_nutrient_value without any network access.
// CSV preparation is an operator task: digitize the TKPI book and save
// two deterministic CSV files with the literal headers
// code,nama,kelompok,kind,bdd,source_ref,name_latin,name_en,glossary,mpasi_group
// and code_item,nutrient_code,value,value_type (value kosong = tidak
// dianalisa → NULL). Rule mpasi_group otomatis (spec §5.4) diterapkan
// hanya bila kolom mpasi_group kosong; urutan proses: nutrients.csv
// diparse penuh dulu (rule karoten butuh nilainya) → items → values.
package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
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
	sourceName    = "Tabel Komposisi Pangan Indonesia 2017"
	sourceURL     = "http://www.panganku.org/id-ID/beranda"
	sourceAttrib  = "Tabel Komposisi Pangan Indonesia 2017. Kementerian Kesehatan RI. ISBN 978-602-416-407-2"
	defSourceVer  = "tkpi-2017"
	itemsHeader   = "code,nama,kelompok,kind,bdd,source_ref,name_latin,name_en,glossary,mpasi_group"
	nutrHeader    = "code_item,nutrient_code,value,value_type"
	caroteneLimit = 1000.0 // mcg/100 g: ambang sayur_a vs buah_lain (spec §5.4)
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
// (spec §5.4); sayuran/buah memakai ambang karoten (mpasiFromCarotene).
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
	// sayuran/buah ditangani mpasiFromCarotene (β-karoten+karoten_total ≥ 1000).
}

func strPtr(s string) *string { return &s }

// mpasiFromCarotene menyelesaikan kelompok sayuran/buah: karoten
// (beta_karoten + karoten_total, mcg/100 g) ≥ 1000 → sayur_a,
// selain itu → buah_lain.
func mpasiFromCarotene(group string, carotene float64) string {
	if group != "sayuran" && group != "buah" {
		return ""
	}
	if carotene >= caroteneLimit {
		return "sayur_a"
	}
	return "buah_lain"
}

// resolveMPASI menggabungkan aturan: kolom CSV non-kosong menang
// (divalidasi), selain itu mapping kelompok, sayuran/buah via karoten.
func resolveMPASI(group, csvVal string, carotene float64) (string, error) {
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
	return mpasiFromCarotene(group, carotene), nil
}

const insertItemSQL = `INSERT INTO ref.food_item ` +
	`(code, source_version, name, group_code, kind, bdd_pct, source_ref, name_latin, name_en, glossary, mpasi_group) ` +
	`VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ` +
	`ON CONFLICT (code, source_version) DO NOTHING`

const insertValueSQL = `INSERT INTO ref.food_nutrient_value ` +
	`(food_item_id, nutrient_code, value, value_type, source_version) ` +
	`VALUES ($1,$2,$3,$4,$5) ` +
	`ON CONFLICT (food_item_id, nutrient_code, source_version) DO NOTHING`

const selectItemIDSQL = `SELECT id FROM ref.food_item WHERE code = $1 AND source_version = $2`

const insertEditionSQL = `INSERT INTO ref.food_catalog_edition ` +
	`(source_version, source_name, source_url, attribution, downloaded_at) ` +
	`VALUES ($1,$2,$3,$4,$5) ON CONFLICT (source_version) DO NOTHING`

const activateSQL = `UPDATE ref.food_catalog_edition SET is_active = true WHERE source_version = $1`

const deactivateSQL = `UPDATE ref.food_catalog_edition SET is_active = false WHERE is_active`

type itemRow struct {
	Code      string
	Name      string
	Group     string
	Kind      string
	BDD       string
	SourceRef string
	Latin     string
	English   string
	Glossary  string
	MPASI     string // nilai kolom CSV; final dihitung resolveMPASI saat insert
}

type nutrientRow struct {
	CodeItem     string
	NutrientCode string
	Value        *string // nil = kosong → NULL (tidak dianalisa)
	ValueType    string
}

func usage(fs *flag.FlagSet) {
	fmt.Fprintln(os.Stderr, "usage: import-food-catalog [--dir data-import/food-catalog] [--dsn <DATABASE_URL>] [--source-version tkpi-2017] [--downloaded-at RFC3339] [--dry-run] [--activate]")
	fmt.Fprintln(os.Stderr, "persiapan CSV = operator: digitisasi TKPI 2017 → items.csv + nutrients.csv (header literal; value kosong = NULL)")
	if fs != nil {
		fs.PrintDefaults()
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "import-food-catalog:", err)
		os.Exit(1)
	}
}

func run() error {
	fs := flag.NewFlagSet("import-food-catalog", flag.ContinueOnError)
	dir := fs.String("dir", "data-import/food-catalog", "directory containing items.csv and nutrients.csv")
	dsn := fs.String("dsn", os.Getenv("DATABASE_URL"), "Postgres DSN (default: env DATABASE_URL)")
	sourceVersion := fs.String("source-version", defSourceVer, "edition source_version (must exist in ref.food_catalog_edition)")
	downloadedAt := fs.String("downloaded-at", "", "RFC3339 timestamp recorded as downloaded_at (default: time of run)")
	dryRun := fs.Bool("dry-run", false, "parse the CSVs and report only, no database access")
	activate := fs.Bool("activate", false, "set this edition as the single active one (transactional)")
	if err := fs.Parse(os.Args[1:]); err != nil {
		usage(fs)
		os.Exit(2)
	}

	var dl time.Time
	if *downloadedAt == "" {
		dl = time.Now()
	} else {
		t, err := time.Parse(time.RFC3339, *downloadedAt)
		if err != nil {
			return fmt.Errorf("--downloaded-at bukan RFC3339: %w", err)
		}
		dl = t
	}

	// Urutan kontrak: nutrients diparse PENUH dulu (karoten per item),
	// baru items (mpasi_group final), lalu nilai.
	nutrients, err := parseNutrientsFile(filepath.Join(*dir, "nutrients.csv"))
	if err != nil {
		return err
	}
	items, err := parseItemsFile(filepath.Join(*dir, "items.csv"))
	if err != nil {
		return err
	}
	carotene := caroteneByItem(nutrients)
	report(items, nutrients, carotene)

	if *dryRun {
		fmt.Println("dry-run: tidak ada data yang ditulis")
		return nil
	}

	if *dsn == "" {
		return errors.New("DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := insertAll(ctx, pool, items, nutrients, carotene, *sourceVersion, dl); err != nil {
		return err
	}
	if *activate {
		if err := activateEdition(ctx, pool, *sourceVersion); err != nil {
			return err
		}
		fmt.Printf("edisi %s diaktifkan\n", *sourceVersion)
	}
	return nil
}

// parseItemsFile mem-parsing items.csv dengan header literal; baris
// invalid dikumpulkan (daftar) lalu gagal keras dengan nomor baris CSV.
func parseItemsFile(path string) ([]itemRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	var rows []itemRow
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
			if strings.Join(rec, ",") != itemsHeader {
				return nil, fmt.Errorf("items.csv: baris 1: header harus %q, dapat %q", itemsHeader, strings.Join(rec, ","))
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

func parseItemRecord(rec []string) (itemRow, error) {
	if len(rec) != 10 {
		return itemRow{}, fmt.Errorf("butuh 10 kolom, dapat %d", len(rec))
	}
	it := itemRow{Code: rec[0], Name: rec[1], Group: rec[2], Kind: rec[3],
		BDD: rec[4], SourceRef: rec[5], Latin: rec[6], English: rec[7],
		Glossary: rec[8], MPASI: rec[9]}
	if it.Code == "" {
		return itemRow{}, errors.New("code kosong")
	}
	if it.Name == "" {
		return itemRow{}, fmt.Errorf("code %s: nama kosong", it.Code)
	}
	if !validGroups[it.Group] {
		return itemRow{}, fmt.Errorf("code %s: kelompok %q di luar enum 13 kelompok", it.Code, it.Group)
	}
	if !validKinds[it.Kind] {
		return itemRow{}, fmt.Errorf("code %s: kind %q di luar enum (R,P)", it.Code, it.Kind)
	}
	bdd, err := strconv.ParseFloat(it.BDD, 64)
	if err != nil {
		return itemRow{}, fmt.Errorf("code %s: kolom bdd: bukan angka: %q", it.Code, it.BDD)
	}
	if bdd < 0 || bdd > 100 {
		return itemRow{}, fmt.Errorf("code %s: bdd harus 0..100, dapat %s", it.Code, it.BDD)
	}
	if it.MPASI != "" && !validMPASIGroup[it.MPASI] {
		return itemRow{}, fmt.Errorf("code %s: mpasi_group %q di luar enum", it.Code, it.MPASI)
	}
	return it, nil
}

// parseNutrientsFile mem-parsing nutrients.csv (long-form); value kosong
// → nil (NULL "tidak dianalisa"). Baris invalid dikumpulkan lalu gagal keras.
func parseNutrientsFile(path string) ([]nutrientRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	var rows []nutrientRow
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
			if strings.Join(rec, ",") != nutrHeader {
				return nil, fmt.Errorf("nutrients.csv: baris 1: header harus %q, dapat %q", nutrHeader, strings.Join(rec, ","))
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

func parseNutrientRecord(rec []string) (nutrientRow, error) {
	if len(rec) != 4 {
		return nutrientRow{}, fmt.Errorf("butuh 4 kolom, dapat %d", len(rec))
	}
	nr := nutrientRow{CodeItem: rec[0], NutrientCode: rec[1], ValueType: rec[3]}
	if nr.CodeItem == "" {
		return nutrientRow{}, errors.New("code_item kosong")
	}
	if nr.NutrientCode == "" {
		return nutrientRow{}, fmt.Errorf("code_item %s: nutrient_code kosong", nr.CodeItem)
	}
	if nr.ValueType == "" || !validValueTypes[nr.ValueType] {
		return nutrientRow{}, fmt.Errorf("code_item %s/%s: value_type %q di luar enum (analytical,imputed,borrowed,presumed)",
			nr.CodeItem, nr.NutrientCode, nr.ValueType)
	}
	if rec[2] != "" {
		if _, err := strconv.ParseFloat(rec[2], 64); err != nil {
			return nutrientRow{}, fmt.Errorf("code_item %s/%s: kolom value: bukan angka: %q",
				nr.CodeItem, nr.NutrientCode, rec[2])
		}
		v := rec[2]
		nr.Value = &v
	}
	return nr, nil
}

// caroteneByItem menjumlahkan beta_karoten + karoten_total per item
// (mcg/100 g) — bahan rule mpasi sayur_a/buah_lain (spec §5.4).
func caroteneByItem(rows []nutrientRow) map[string]float64 {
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

// report prints per-file counts before any database access.
func report(items []itemRow, nutrients []nutrientRow, carotene map[string]float64) {
	fmt.Printf("item=%d nilai=%d\n", len(items), len(nutrients))
	for _, it := range items {
		if it.MPASI == "" && (it.Group == "sayuran" || it.Group == "buah") {
			fmt.Printf("  %s (%s): karoten=%.0f → %s\n", it.Code, it.Group, carotene[it.Code], mpasiFromCarotene(it.Group, carotene[it.Code]))
		}
	}
}

// insertAll menulis edisi, item (mpasi_group final), lalu nilai zat gizi
// (lookup id item per code); konflik natural key = skip (idempoten).
func insertAll(ctx context.Context, pool *pgxpool.Pool, items []itemRow, nutrients []nutrientRow,
	carotene map[string]float64, sourceVersion string, dl time.Time) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, insertEditionSQL, sourceVersion, sourceName, sourceURL, sourceAttrib, dl.Format("2006-01-02")); err != nil {
		return err
	}

	inserted, skipped := 0, 0
	for _, it := range items {
		mpasi, err := resolveMPASI(it.Group, it.MPASI, carotene[it.Code])
		if err != nil {
			return fmt.Errorf("code %s: %w", it.Code, err)
		}
		ct, err := tx.Exec(ctx, insertItemSQL,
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
		ct, err := tx.Exec(ctx, insertValueSQL, id, nr.NutrientCode, val, nr.ValueType, sourceVersion)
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

// activateEdition menyetel edisi aktif global dalam transaksi: matikan
// semua edisi aktif, lalu nyalakan target (partial unique index aman
// karena keduanya dalam satu tx).
func activateEdition(ctx context.Context, pool *pgxpool.Pool, sourceVersion string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, deactivateSQL); err != nil {
		return err
	}
	ct, err := tx.Exec(ctx, activateSQL, sourceVersion)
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
