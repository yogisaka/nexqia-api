// Command import-food-catalog loads local TKPI 2017 CSV dumps
// (data-import/food-catalog/items.csv + nutrients.csv) into
// ref.food_item / ref.food_nutrient_value without any network access.
// Inti parsing/load ada di internal/giziimport; command ini wrapper CLI.
// CSV preparation is an operator task: digitize the TKPI book and save
// two deterministic CSV files with the literal headers
// code,nama,kelompok,kind,bdd,source_ref,name_latin,name_en,glossary,mpasi_group
// and code_item,nutrient_code,value,value_type (value kosong = tidak
// dianalisa → NULL).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yogisaka/nexqia-api/internal/giziimport"
)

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
	sourceVersion := fs.String("source-version", giziimport.DefSourceVer, "edition source_version (must exist in ref.food_catalog_edition)")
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

	if *dryRun {
		return giziimport.LoadFoodCatalogDryRun(*dir)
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

	return giziimport.LoadFoodCatalog(ctx, pool, *dir, giziimport.FoodCatalogOpts{
		SourceVersion: *sourceVersion,
		DownloadedAt:  dl,
		Activate:      *activate,
	})
}
