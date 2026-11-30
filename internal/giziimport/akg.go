package giziimport

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	GroupsHeader = "group_key,bb_ref_kg,tb_ref_cm"
	AkgHeader    = "group_key,nutrient_code,value,condition_key"
)

const UpdateGroupSQL = `UPDATE ref.akg_group ` +
	`SET bb_ref_kg = $2, tb_ref_cm = $3 WHERE group_key = $1`

const InsertRequirementSQL = `INSERT INTO ref.nutrient_requirement ` +
	`(group_key, nutrient_code, value) VALUES ($1,$2,$3) ` +
	`ON CONFLICT (group_key, nutrient_code) DO NOTHING`

const InsertIncrementSQL = `INSERT INTO ref.nutrient_requirement_increment ` +
	`(condition_key, nutrient_code, value) VALUES ($1,$2,$3) ` +
	`ON CONFLICT (condition_key, nutrient_code) DO NOTHING`

const selectGroupSQL = `SELECT group_key FROM ref.akg_group WHERE group_key = $1`

const selectNutrientSQL = `SELECT code FROM ref.nutrient WHERE code = $1`

// GroupRow = satu baris groups.csv: referensi bb/tb untuk satu kelompok.
type GroupRow struct {
	GroupKey string
	BBRef    string
	TBRef    string
}

// AkgRow = satu baris akg.csv; condition kosong = baris dasar, selain
// itu inkremen kondisi (hamil_t1..menyusui_6_12).
type AkgRow struct {
	GroupKey     string
	NutrientCode string
	Value        string
	Condition    string // "" = dasar
}

// LoadAkgDryRun mem-parsing kedua CSV di dir + mencetak laporan tanpa
// menyentuh database (dry-run murni parser).
func LoadAkgDryRun(dir string) error {
	groups, err := ParseGroupsFile(filepath.Join(dir, "groups.csv"))
	if err != nil {
		return err
	}
	rows, err := ParseAkgFile(filepath.Join(dir, "akg.csv"))
	if err != nil {
		return err
	}
	ReportAkg(groups, rows)
	fmt.Println("dry-run: tidak ada data yang ditulis")
	return nil
}

// LoadAkg mem-parse kedua CSV di dir lalu meng-update referensi bb/tb
// dan insert nilai dasar + inkremen. Parameter activate diabaikan:
// Permenkes 28/2019 adalah edisi tunggal — tidak ada tabel edisi AKG,
// baris yang dimuat langsung jadi acuan aktif.
func LoadAkg(ctx context.Context, pool *pgxpool.Pool, dir string, activate bool) error {
	groups, err := ParseGroupsFile(filepath.Join(dir, "groups.csv"))
	if err != nil {
		return err
	}
	rows, err := ParseAkgFile(filepath.Join(dir, "akg.csv"))
	if err != nil {
		return err
	}
	ReportAkg(groups, rows)
	if activate {
		fmt.Println("akg: permenkes-28-2019 edisi tunggal — data dimuat langsung sebagai acuan aktif")
	}
	return applyAll(ctx, pool, groups, rows)
}

// ParseGroupsFile mem-parsing groups.csv dengan header literal; baris
// invalid dikumpulkan lalu gagal keras dengan nomor baris CSV.
func ParseGroupsFile(path string) ([]GroupRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	var rows []GroupRow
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
			if strings.Join(rec, ",") != GroupsHeader {
				return nil, fmt.Errorf("groups.csv: baris 1: header harus %q, dapat %q", GroupsHeader, strings.Join(rec, ","))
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

func parseGroupRecord(rec []string) (GroupRow, error) {
	if len(rec) != 3 {
		return GroupRow{}, fmt.Errorf("butuh 3 kolom, dapat %d", len(rec))
	}
	gr := GroupRow{GroupKey: rec[0], BBRef: rec[1], TBRef: rec[2]}
	if gr.GroupKey == "" {
		return GroupRow{}, errors.New("group_key kosong")
	}
	if gr.BBRef == "" || gr.TBRef == "" {
		return GroupRow{}, fmt.Errorf("group_key %s: bb_ref_kg/tb_ref_cm kosong", gr.GroupKey)
	}
	return gr, nil
}

// ParseAkgFile mem-parsing akg.csv (long-form); condition_key kosong =
// baris dasar. Baris invalid dikumpulkan lalu gagal keras.
func ParseAkgFile(path string) ([]AkgRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	var rows []AkgRow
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
			if strings.Join(rec, ",") != AkgHeader {
				return nil, fmt.Errorf("akg.csv: baris 1: header harus %q, dapat %q", AkgHeader, strings.Join(rec, ","))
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

func parseAkgRecord(rec []string) (AkgRow, error) {
	if len(rec) != 4 {
		return AkgRow{}, fmt.Errorf("butuh 4 kolom, dapat %d", len(rec))
	}
	ar := AkgRow{GroupKey: rec[0], NutrientCode: rec[1], Value: rec[2], Condition: rec[3]}
	if ar.GroupKey == "" {
		return AkgRow{}, errors.New("group_key kosong")
	}
	if ar.NutrientCode == "" {
		return AkgRow{}, fmt.Errorf("group_key %s: nutrient_code kosong", ar.GroupKey)
	}
	if ar.Value == "" {
		return AkgRow{}, fmt.Errorf("%s/%s: value kosong", ar.GroupKey, ar.NutrientCode)
	}
	return ar, nil
}

// ReportAkg prints per-file counts before any database access.
func ReportAkg(groups []GroupRow, rows []AkgRow) {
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
func applyAll(ctx context.Context, pool *pgxpool.Pool, groups []GroupRow, rows []AkgRow) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	updated, skipped := 0, 0
	for _, gr := range groups {
		ct, err := tx.Exec(ctx, UpdateGroupSQL, gr.GroupKey, gr.BBRef, gr.TBRef)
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
			ct, err := tx.Exec(ctx, InsertRequirementSQL, r.GroupKey, r.NutrientCode, r.Value)
			if err != nil {
				return err
			}
			if ct.RowsAffected() == 0 {
				basicSkip++
			} else {
				basicIns++
			}
		} else {
			ct, err := tx.Exec(ctx, InsertIncrementSQL, r.Condition, r.NutrientCode, r.Value)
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
