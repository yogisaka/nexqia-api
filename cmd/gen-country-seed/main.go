// Command gen-country-seed menghasilkan migrasi seed negara ISO 3166-1 untuk
// inventory.country dari berkas sumber lokal data-import/iso3166-1.json
// (docs/31-master-data-register.md #2 — turunan tabel resmi ISO 3166
// Maintenance Agency; 249 negara). Alat manual untuk operator (`go run`);
// migrasi 000136 dijaga drift oleh test golden di main_test.go.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

type rawCountry struct {
	Name        string `json:"name"`
	Alpha2      string `json:"alpha-2"`
	Alpha3      string `json:"alpha-3"`
	CountryCode string `json:"country-code"`
	Region      string `json:"region"`
	SubRegion   string `json:"sub-region"`
}

type country struct {
	Code string
	Name string
}

// generate membaca JSON sumber dan menghasilkan isi file SQL seed lengkap.
// want = jumlah entri wajib (249 untuk dataset penuh; fixture test memakai
// nilai kecil). Gagal validasi → error, tanpa output.
func generate(src io.Reader, want int) ([]byte, error) {
	data, err := io.ReadAll(src)
	if err != nil {
		return nil, fmt.Errorf("baca sumber: %w", err)
	}
	var raws []rawCountry
	if err := json.Unmarshal(data, &raws); err != nil {
		return nil, fmt.Errorf("parse JSON: %w", err)
	}

	seen := make(map[string]bool, len(raws))
	countries := make([]country, 0, len(raws))
	for _, r := range raws {
		code := strings.TrimSpace(r.Alpha2)
		if code == "" {
			continue // entri tanpa alpha-2 dibuang
		}
		if len(code) != 2 {
			return nil, fmt.Errorf("alpha-2 %q bukan 2 huruf", code)
		}
		if seen[code] {
			return nil, fmt.Errorf("alpha-2 duplikat: %s", code)
		}
		seen[code] = true
		name := strings.TrimSpace(r.Name)
		if name == "" {
			return nil, fmt.Errorf("name kosong untuk %s", code)
		}
		countries = append(countries, country{Code: code, Name: name})
	}
	if len(countries) != want {
		return nil, fmt.Errorf("jumlah entri = %d, harapan %d", len(countries), want)
	}
	hasID := false
	for _, c := range countries {
		if c.Code == "ID" {
			hasID = true
			break
		}
	}
	if !hasID {
		return nil, fmt.Errorf("entri ID (Indonesia) tidak ada")
	}

	// ID paling atas (sort_order 0); sisanya alfabetis per name, sort_order 10, 20, …
	var rest []country
	var idEntry country
	for _, c := range countries {
		if c.Code == "ID" {
			idEntry = c
			continue
		}
		rest = append(rest, c)
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].Name < rest[j].Name })

	var b strings.Builder
	b.WriteString("BEGIN;\n\n")
	b.WriteString("-- Dibangkitkan oleh cmd/gen-country-seed — JANGAN edit manual.\n")
	b.WriteString("-- Sumber: nexqia-api/data-import/iso3166-1.json (docs/31-master-data-register.md #2 —\n")
	b.WriteString("-- turunan tabel resmi ISO 3166 Maintenance Agency; 249 negara).\n")
	b.WriteString("-- Nama = nama resmi Inggris; tampilan bahasa Indonesia dirender FE (Intl.DisplayNames).\n\n")
	b.WriteString("INSERT INTO inventory.country (code, name, sort_order) VALUES\n")
	order := append([]country{idEntry}, rest...)
	for i, c := range order {
		name := strings.ReplaceAll(c.Name, "'", "''")
		sep := ",\n"
		if i == len(order)-1 {
			sep = ";\n"
		}
		fmt.Fprintf(&b, "('%s', '%s', %d)%s", c.Code, name, i*10, sep)
	}
	b.WriteString("\nCOMMIT;\n")
	return []byte(b.String()), nil
}

// Generate = generate dengan jumlah entri wajib dataset penuh (249).
func Generate(src io.Reader) ([]byte, error) {
	return generate(src, 249)
}

func main() {
	src := flag.String("src", "data-import/iso3166-1.json", "path berkas JSON sumber ISO 3166-1")
	out := flag.String("out", "", "path file .sql keluaran (kosong = stdout)")
	flag.Parse()

	f, err := os.Open(*src)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open -src:", err)
		os.Exit(1)
	}
	defer f.Close()

	sqlBytes, err := Generate(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "generate:", err)
		os.Exit(1)
	}

	if *out == "" {
		os.Stdout.Write(sqlBytes)
		return
	}
	if err := os.WriteFile(*out, sqlBytes, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "tulis -out:", err)
		os.Exit(1)
	}
}
