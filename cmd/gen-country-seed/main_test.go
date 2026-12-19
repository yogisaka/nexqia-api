package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixture 3 entri: ID (Indonesia), Côte d'Ivoire (menguji escape '),
// Alpha (urutan alfabetis), plus 1 entri alpha-2 kosong yang harus dibuang.
const fixtureJSON = `[
  {"name": "Indonesia", "alpha-2": "ID"},
  {"name": "Côte d'Ivoire", "alpha-2": "CI"},
  {"name": "Alpha", "alpha-2": "AA"},
  {"name": "Tanpa Kode", "alpha-2": ""}
]`

func TestGenerateFixture(t *testing.T) {
	out, err := generate(strings.NewReader(fixtureJSON), 3)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	s := string(out)

	if !strings.HasPrefix(s, "BEGIN;\n") {
		t.Errorf("output tidak diawali BEGIN;")
	}
	if !strings.HasSuffix(s, "COMMIT;\n") {
		t.Errorf("output tidak diakhiri COMMIT;")
	}

	// ID pertama dengan sort_order 0.
	if !strings.Contains(s, "('ID', 'Indonesia', 0),\n") {
		t.Errorf("baris ID/Indonesia sort_order 0 tidak ditemukan")
	}
	// Escape apostrof: Côte d'Ivoire → Côte d''Ivoire, urutan alfabetis
	// berdasarkan name (Alpha < Côte d'Ivoire) dengan sort_order 10 lalu 20.
	if !strings.Contains(s, "('AA', 'Alpha', 10),\n") {
		t.Errorf("baris Alpha sort_order 10 tidak ditemukan")
	}
	if !strings.Contains(s, "('CI', 'Côte d''Ivoire', 20);\n") {
		t.Errorf("baris Côte d''Ivoire sort_order 20 (escape ') tidak ditemukan")
	}
	// Entri alpha-2 kosong dibuang.
	if strings.Contains(s, "Tanpa Kode") {
		t.Errorf("entri alpha-2 kosong tidak dibuang")
	}
}

func TestGenerateErrors(t *testing.T) {
	cases := []struct {
		name string
		json string
		want int
	}{
		{"jumlah kurang", `[{"name":"Indonesia","alpha-2":"ID"}]`, 2},
		{"alpha-2 duplikat", `[{"name":"Indonesia","alpha-2":"ID"},{"name":"Dup","alpha-2":"ID"}]`, 2},
		{"name kosong", `[{"name":"Indonesia","alpha-2":"ID"},{"name":"  ","alpha-2":"AA"}]`, 2},
		{"ID absen", `[{"name":"Alpha","alpha-2":"AA"},{"name":"Beta","alpha-2":"BB"}]`, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := generate(strings.NewReader(tc.json), tc.want)
			if err == nil {
				t.Fatalf("harusnya error, dapat nil")
			}
		})
	}
}

// TestGoldenMigration menjaga drift migrasi 000136: file belum ada → ditulis
// dari output Generate; sudah ada → wajib identik (kalau tidak, hapus file
// lalu ulangi test untuk regenerasi). Sumber absen → skip.
func TestGoldenMigration(t *testing.T) {
	src := filepath.Join("..", "..", "data-import", "iso3166-1.json")
	target := filepath.Join("..", "..", "migrations", "000136_country_seed.up.sql")

	if _, err := os.Stat(src); err != nil {
		t.Skipf("sumber %s tidak ada: %v", src, err)
	}

	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("baca sumber: %v", err)
	}
	want, err := Generate(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	existing, err := os.ReadFile(target)
	if os.IsNotExist(err) {
		if werr := os.WriteFile(target, want, 0o644); werr != nil {
			t.Fatalf("tulis migrasi golden: %v", werr)
		}
		return
	}
	if err != nil {
		t.Fatalf("baca target: %v", err)
	}
	if string(existing) != string(want) {
		t.Fatalf("migrasi %s tidak identik dengan hasil Generate — hapus file lalu ulangi test untuk regenerasi", target)
	}
}
