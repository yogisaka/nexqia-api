package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fixture testdata: 3 kelompok + 6 baris akg.csv (3 dasar, 3 inkremen).
// Hitungan ekspektasi dihitung dari isi file testdata (kontrak Task 8),
// bukan dari perilaku parser.
const fixtureGroups = 3
const fixtureAkg = 6

// TestAkgImportParsesFixtures mem-parsing kedua CSV testdata via path
// file nyata dan memastikan baris terparse benar, termasuk baris dasar
// (condition kosong) dan baris inkremen (kontrak Task 8).
func TestAkgImportParsesFixtures(t *testing.T) {
	dir := "testdata"
	groups, err := parseGroupsFile(filepath.Join(dir, "groups.csv"))
	if err != nil {
		t.Fatalf("parseGroupsFile: %v", err)
	}
	if len(groups) != fixtureGroups {
		t.Fatalf("groups: dapat %d baris, mau %d", len(groups), fixtureGroups)
	}
	if groups[0].GroupKey != "p_19_29" || groups[0].BBRef != "55.3" || groups[0].TBRef != "160.0" {
		t.Errorf("group 1 salah: %+v", groups[0])
	}

	rows, err := parseAkgFile(filepath.Join(dir, "akg.csv"))
	if err != nil {
		t.Fatalf("parseAkgFile: %v", err)
	}
	if len(rows) != fixtureAkg {
		t.Fatalf("akg: dapat %d baris, mau %d", len(rows), fixtureAkg)
	}
	// Baris dasar kontrak: condition kosong → baris dasar.
	if rows[0].GroupKey != "p_19_29" || rows[0].NutrientCode != "energi" ||
		rows[0].Value != "2250" || rows[0].Condition != "" {
		t.Errorf("baris dasar salah: %+v", rows[0])
	}
	// Baris inkremen kontrak: `,energi,300,hamil_t2`.
	var incr *akgRow
	for i := range rows {
		if rows[i].Condition == "hamil_t2" {
			incr = &rows[i]
		}
	}
	if incr == nil || incr.GroupKey != "p_19_29" || incr.NutrientCode != "energi" || incr.Value != "300" {
		t.Errorf("inkremen hamil_t2 salah, dapat %+v", incr)
	}
	basic, in := 0, 0
	for _, r := range rows {
		if r.Condition == "" {
			basic++
		} else {
			in++
		}
	}
	if basic != 3 || in != 3 {
		t.Errorf("dasar/inkremen = %d/%d, mau 3/3", basic, in)
	}
}

// TestAkgImportRejectsInvalidRow memastikan baris invalid menghasilkan
// error yang menyebut nomor baris CSV.
func TestAkgImportRejectsInvalidRow(t *testing.T) {
	dir := t.TempDir()
	bad := "group_key,bb_ref_kg,tb_ref_cm\ngroup_tidak_ada__enum,55.3,\n"
	if err := writeFixture(dir, "groups.csv", bad); err != nil {
		t.Fatal(err)
	}
	_, err := parseGroupsFile(filepath.Join(dir, "groups.csv"))
	if err == nil || !strings.Contains(err.Error(), "baris 2") {
		t.Fatalf("mau error baris 2 groups.csv (tb kosong), dapat %v", err)
	}

	badAkg := "group_key,nutrient_code,value,condition_key\np_19_29,energi,,hamil_t2\n"
	if err := writeFixture(dir, "akg.csv", badAkg); err != nil {
		t.Fatal(err)
	}
	_, err = parseAkgFile(filepath.Join(dir, "akg.csv"))
	if err == nil || !strings.Contains(err.Error(), "baris 2") || !strings.Contains(err.Error(), "value kosong") {
		t.Fatalf("mau error value kosong baris 2, dapat %v", err)
	}

	badHeader := "gk,bb,tb\np_19_29,55.3,160.0\n"
	if err := writeFixture(dir, "groups.csv", badHeader); err != nil {
		t.Fatal(err)
	}
	_, err = parseGroupsFile(filepath.Join(dir, "groups.csv"))
	if err == nil || !strings.Contains(err.Error(), "header harus") {
		t.Fatalf("mau error header literal, dapat %v", err)
	}
}

// TestAkgImportSQLContract memin SQL: placeholder, urutan kontrak, dan
// target ON CONFLICT idempoten persis DDL migration 000112 (PK
// ref.nutrient_requirement (group_key, nutrient_code); PK increment
// (condition_key, nutrient_code)); groups.csv = UPDATE bukan INSERT.
func TestAkgImportSQLContract(t *testing.T) {
	if !strings.HasPrefix(updateGroupSQL, "UPDATE ref.akg_group") {
		t.Errorf("updateGroupSQL harus UPDATE ref.akg_group:\n%s", updateGroupSQL)
	}
	if !strings.Contains(insertRequirementSQL, "ON CONFLICT (group_key, nutrient_code) DO NOTHING") {
		t.Errorf("insertRequirementSQL harus ON CONFLICT (group_key, nutrient_code) DO NOTHING:\n%s", insertRequirementSQL)
	}
	if !strings.Contains(insertIncrementSQL, "ON CONFLICT (condition_key, nutrient_code) DO NOTHING") {
		t.Errorf("insertIncrementSQL harus ON CONFLICT (condition_key, nutrient_code) DO NOTHING:\n%s", insertIncrementSQL)
	}
	for i := 1; i <= 3; i++ {
		if !strings.Contains(updateGroupSQL, "$"+string(rune('0'+i))) {
			t.Errorf("updateGroupSQL tidak memuat $%d", i)
		}
		if !strings.Contains(insertRequirementSQL, "$"+string(rune('0'+i))) {
			t.Errorf("insertRequirementSQL tidak memuat $%d", i)
		}
		if !strings.Contains(insertIncrementSQL, "$"+string(rune('0'+i))) {
			t.Errorf("insertIncrementSQL tidak memuat $%d", i)
		}
	}
	for _, sql := range []string{updateGroupSQL, insertRequirementSQL, insertIncrementSQL} {
		if strings.Contains(sql, "$4") {
			t.Errorf("SQL tidak boleh memuat $4:\n%s", sql)
		}
	}
	// Header literal = kontrak lintas batas.
	if groupsHeader != "group_key,bb_ref_kg,tb_ref_cm" {
		t.Errorf("groupsHeader literal salah: %q", groupsHeader)
	}
	if akgHeader != "group_key,nutrient_code,value,condition_key" {
		t.Errorf("akgHeader literal salah: %q", akgHeader)
	}
}

// writeFixture menulis file CSV ke direktori test sementara.
func writeFixture(dir, name, content string) error {
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}
