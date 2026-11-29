// Command import-akg loads local AKG Permenkes 28/2019 CSV dumps
// (data-import/akg/groups.csv + akg.csv) into ref.akg_group (UPDATE
// bb/tb reference) and ref.nutrient_requirement /
// ref.nutrient_requirement_increment without any network access.
// CSV preparation is an operator task: transcribe Permenkes 28/2019
// tables and save two deterministic CSV files with the literal headers
// group_key,bb_ref_kg,tb_ref_cm and
// group_key,nutrient_code,value,condition_key (condition_key kosong =
// baris dasar ref.nutrient_requirement; selain itu = inkremen kondisi).
// Idempoten: konflik natural key di-skip (DO NOTHING). group_key dan
// nutrient_code yang tidak dikenal gagal keras (FK di DDL + cek import).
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
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	groupsHeader = "group_key,bb_ref_kg,tb_ref_cm"
	akgHeader    = "group_key,nutrient_code,value,condition_key"
)

const updateGroupSQL = `UPDATE ref.akg_group ` +
	`SET bb_ref_kg = $2, tb_ref_cm = $3 WHERE group_key = $1`

const insertRequirementSQL = `INSERT INTO ref.nutrient_requirement ` +
	`(group_key, nutrient_code, value) VALUES ($1,$2,$3) ` +
	`ON CONFLICT (group_key, nutrient_code) DO NOTHING`

const insertIncrementSQL = `INSERT INTO ref.nutrient_requirement_increment ` +
	`(condition_key, nutrient_code, value) VALUES ($1,$2,$3) ` +
	`ON CONFLICT (condition_key, nutrient_code) DO NOTHING`

const selectGroupSQL = `SELECT group_key FROM ref.akg_group WHERE group_key = $1`

const selectNutrientSQL = `SELECT code FROM ref.nutrient WHERE code = $1`

// groupRow = satu baris groups.csv: referensi bb/tb untuk satu kelompok.
type groupRow struct {
	GroupKey string
	BBRef    string
	TBRef    string
}

// akgRow = satu baris akg.csv; condition kosong = baris dasar, selain
// itu inkremen kondisi (hamil_t1..menyusui_6_12).
type akgRow struct {
	GroupKey     string
	NutrientCode string
	Value        string
	Condition    string // "" = dasar
}

func usage(fs *flag.FlagSet) {
	fmt.Fprintln(os.Stderr, "usage: import-akg [--dir data-import/akg] [--dsn <DATABASE_URL>] [--dry-run]")
	fmt.Fprintln(os.Stderr, "persiapan CSV = operator: transkrip Permenkes 28/2019 → groups.csv + akg.csv (header literal; condition_key kosong = baris dasar)")
	if fs != nil {
		fs.PrintDefaults()
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "import-akg:", err)
		os.Exit(1)
	}
}

func run() error {
	fs := flag.NewFlagSet("import-akg", flag.ContinueOnError)
	dir := fs.String("dir", "data-import/akg", "directory containing groups.csv and akg.csv")
	dsn := fs.String("dsn", os.Getenv("DATABASE_URL"), "Postgres DSN (default: env DATABASE_URL)")
	dryRun := fs.Bool("dry-run", false, "parse the CSVs and report only, no database access")
	if err := fs.Parse(os.Args[1:]); err != nil {
		usage(fs)
		os.Exit(2)
	}

	groups, err := parseGroupsFile(filepath.Join(*dir, "groups.csv"))
	if err != nil {
		return err
	}
	rows, err := parseAkgFile(filepath.Join(*dir, "akg.csv"))
	if err != nil {
		return err
	}
	report(groups, rows)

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

	return applyAll(ctx, pool, groups, rows)
}

// parseGroupsFile mem-parsing groups.csv dengan header literal; baris
// invalid dikumpulkan lalu gagal keras dengan nomor baris CSV.
func parseGroupsFile(path string) ([]groupRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	var rows []groupRow
	var bad []string
	line := 0
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("groups.csv: baris %d: %w", line+1, err)
		}
		line++
		if line == 1 {
			if strings.Join(rec, ",") != groupsHeader {
				return nil, fmt.Errorf("groups.csv: baris 1: header harus %q, dapat %q", groupsHeader, strings.Join(rec, ","))
			}
			continue
		}
		row, rowErr := parseGroupRecord(rec)
		if rowErr != nil {
			bad = append(bad, fmt.Sprintf("groups.csv: baris %d: %v", line, rowErr))
			continue
		}
		rows = append(rows, row)
	}
	if line == 0 {
		return nil, errors.New("groups.csv: kosong (tanpa header)")
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%d baris invalid:\n%s", len(bad), strings.Join(bad, "\n"))
	}
	return rows, nil
}

func parseGroupRecord(rec []string) (groupRow, error) {
	if len(rec) != 3 {
		return groupRow{}, fmt.Errorf("butuh 3 kolom, dapat %d", len(rec))
	}
	gr := groupRow{GroupKey: rec[0], BBRef: rec[1], TBRef: rec[2]}
	if gr.GroupKey == "" {
		return groupRow{}, errors.New("group_key kosong")
	}
	if gr.BBRef == "" || gr.TBRef == "" {
		return groupRow{}, fmt.Errorf("group_key %s: bb_ref_kg/tb_ref_cm kosong", gr.GroupKey)
	}
	return gr, nil
}

// parseAkgFile mem-parsing akg.csv (long-form); condition_key kosong =
// baris dasar. Baris invalid dikumpulkan lalu gagal keras.
func parseAkgFile(path string) ([]akgRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	var rows []akgRow
	var bad []string
	line := 0
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("akg.csv: baris %d: %w", line+1, err)
		}
		line++
		if line == 1 {
			if strings.Join(rec, ",") != akgHeader {
				return nil, fmt.Errorf("akg.csv: baris 1: header harus %q, dapat %q", akgHeader, strings.Join(rec, ","))
			}
			continue
		}
		row, rowErr := parseAkgRecord(rec)
		if rowErr != nil {
			bad = append(bad, fmt.Sprintf("akg.csv: baris %d: %v", line, rowErr))
			continue
		}
		rows = append(rows, row)
	}
	if line == 0 {
		return nil, errors.New("akg.csv: kosong (tanpa header)")
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%d baris invalid:\n%s", len(bad), strings.Join(bad, "\n"))
	}
	return rows, nil
}

func parseAkgRecord(rec []string) (akgRow, error) {
	if len(rec) != 4 {
		return akgRow{}, fmt.Errorf("butuh 4 kolom, dapat %d", len(rec))
	}
	ar := akgRow{GroupKey: rec[0], NutrientCode: rec[1], Value: rec[2], Condition: rec[3]}
	if ar.GroupKey == "" {
		return akgRow{}, errors.New("group_key kosong")
	}
	if ar.NutrientCode == "" {
		return akgRow{}, fmt.Errorf("group_key %s: nutrient_code kosong", ar.GroupKey)
	}
	if ar.Value == "" {
		return akgRow{}, fmt.Errorf("%s/%s: value kosong", ar.GroupKey, ar.NutrientCode)
	}
	return ar, nil
}

// report prints per-file counts before any database access.
func report(groups []groupRow, rows []akgRow) {
	basic, incr := 0, 0
	for _, r := range rows {
		if r.Condition == "" {
			basic++
		} else {
			incr++
		}
	}
	fmt.Printf("kelompok=%d dasar=%d inkremen=%d\n", len(groups), basic, incr)
}

// applyAll meng-update referensi bb/tb (group_key wajib ada — gagal
// keras) lalu insert nilai dasar dan inkremen; konflik natural key =
// skip (idempoten). nutrient_code divalidasi ke ref.nutrient sebelum
// insert supaya error jelas, bukan violation FK mentah.
func applyAll(ctx context.Context, pool *pgxpool.Pool, groups []groupRow, rows []akgRow) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	updated, skipped := 0, 0
	for _, gr := range groups {
		ct, err := tx.Exec(ctx, updateGroupSQL, gr.GroupKey, gr.BBRef, gr.TBRef)
		if err != nil {
			return err
		}
		if ct.RowsAffected() == 0 {
			skipped++
		} else {
			updated++
		}
	}
	if skipped > 0 {
		tx.Rollback(ctx)
		return fmt.Errorf("%d group_key tidak ada di ref.akg_group — perbaiki groups.csv", skipped)
	}

	basicIns, basicSkip, incrIns, incrSkip := 0, 0, 0, 0
	for _, r := range rows {
		var known string
		if err := tx.QueryRow(ctx, selectNutrientSQL, r.NutrientCode).Scan(&known); err != nil {
			return fmt.Errorf("akg.csv %s/%s: nutrient_code tidak ada di ref.nutrient: %w", r.GroupKey, r.NutrientCode, err)
		}
		if r.Condition == "" {
			// group_key wajib ada: cek eksplisit supaya gagal keras jelas.
			if err := tx.QueryRow(ctx, selectGroupSQL, r.GroupKey).Scan(&known); err != nil {
				return fmt.Errorf("akg.csv %s/%s: group_key tidak ada di ref.akg_group: %w", r.GroupKey, r.NutrientCode, err)
			}
			ct, err := tx.Exec(ctx, insertRequirementSQL, r.GroupKey, r.NutrientCode, r.Value)
			if err != nil {
				return err
			}
			if ct.RowsAffected() == 0 {
				basicSkip++
			} else {
				basicIns++
			}
		} else {
			ct, err := tx.Exec(ctx, insertIncrementSQL, r.Condition, r.NutrientCode, r.Value)
			if err != nil {
				return err
			}
			if ct.RowsAffected() == 0 {
				incrSkip++
			} else {
				incrIns++
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	fmt.Printf("group update=%d; dasar insert=%d skip=%d; inkremen insert=%d skip=%d\n",
		updated, basicIns, basicSkip, incrIns, incrSkip)
	return nil
}
