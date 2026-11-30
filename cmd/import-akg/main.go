// Command import-akg loads local AKG Permenkes 28/2019 CSV dumps
// (data-import/akg/groups.csv + akg.csv) into ref.akg_group (UPDATE
// bb/tb reference) and ref.nutrient_requirement /
// ref.nutrient_requirement_increment without any network access.
// Inti parsing/load ada di internal/giziimport; command ini wrapper CLI.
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
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yogisaka/nexqia-api/internal/giziimport"
)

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

	if *dryRun {
		return giziimport.LoadAkgDryRun(*dir)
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

	return giziimport.LoadAkg(ctx, pool, *dir, false)
}
