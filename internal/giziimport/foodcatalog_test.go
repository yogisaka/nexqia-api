package giziimport

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Fixture testdata: 5 item + 12 nilai (1 NULL, 1 imputed). Hitungan
// ekspektasi dihitung dari isi file testdata (kontrak Task 7), bukan
// dari perilaku parser.
const fixtureItems = 5
const fixtureNutrients = 12

// TestFoodCatalogImportParsesFixtures mem-parsing kedua CSV testdata via
// path file nyata dan memastikan baris terparse benar (kontrak: parser
// CSV fixture testdata → baris terparse benar).
func TestFoodCatalogImportParsesFixtures(t *testing.T) {
	dir := filepath.Join("testdata")
	items, err := ParseItemsFile(filepath.Join(dir, "items.csv"))
	if err != nil {
		t.Fatalf("ParseItemsFile: %v", err)
	}
	if len(items) != fixtureItems {
		t.Fatalf("items: dapat %d baris, mau %d", len(items), fixtureItems)
	}
	if items[0].Code != "AR001" || items[0].Name != "Beras giling mentah" ||
		items[0].Group != "serealia" || items[0].Kind != "R" || items[0].BDD != "100.0" ||
		items[0].SourceRef != "KZGMI-2001" || items[0].MPASI != "pokok" {
		t.Errorf("item 1 salah: %+v", items[0])
	}
	// Kangkung & pisang: kolom mpasi_group kosong → rule otomatis nanti.
	if items[2].MPASI != "" || items[3].MPASI != "" {
		t.Errorf("baris auto-rule harus mpasi_group kosong: %+v %+v", items[2], items[3])
	}
	if items[4].Code != "D1001" || items[4].Group != "telur" || items[4].Kind != "P" {
		t.Errorf("item 5 salah: %+v", items[4])
	}

	nutrients, err := ParseNutrientsFile(filepath.Join(dir, "nutrients.csv"))
	if err != nil {
		t.Fatalf("ParseNutrientsFile: %v", err)
	}
	if len(nutrients) != fixtureNutrients {
		t.Fatalf("nutrients: dapat %d baris, mau %d", len(nutrients), fixtureNutrients)
	}
	// Cari baris NULL (B1011/vitamin_c, value kosong) dan imputed (AR002/besi).
	var nullRow, imputedRow *NutrientRow
	for i := range nutrients {
		if nutrients[i].CodeItem == "B1011" && nutrients[i].NutrientCode == "vitamin_c" {
			nullRow = &nutrients[i]
		}
		if nutrients[i].CodeItem == "AR002" && nutrients[i].NutrientCode == "besi" {
			imputedRow = &nutrients[i]
		}
	}
	if nullRow == nil || nullRow.Value != nil {
		t.Errorf("vitamin_c harus terparse value=NULL (kosong), dapat %+v", nullRow)
	}
	if imputedRow == nil || imputedRow.ValueType != "imputed" || imputedRow.Value == nil || *imputedRow.Value != "2.9" {
		t.Errorf("besi harus imputed 2.9, dapat %+v", imputedRow)
	}
}

// TestFoodCatalogImportRejectsInvalidRow memastikan baris invalid
// menghasilkan error yang menyebut nomor baris CSV.
func TestFoodCatalogImportRejectsInvalidRow(t *testing.T) {
	dir := t.TempDir()
	bad := "code,nama,kelompok,kind,bdd,source_ref,name_latin,name_en,glossary,mpasi_group\n" +
		"AR001,Beras,gandum_bukan_enum,R,100.0,X,,,,pokok\n"
	if err := os.WriteFile(filepath.Join(dir, "items.csv"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ParseItemsFile(filepath.Join(dir, "items.csv"))
	if err == nil || !strings.Contains(err.Error(), "baris 2") || !strings.Contains(err.Error(), "gandum_bukan_enum") {
		t.Fatalf("mau error menyebut baris 2 + kelompok invalid, dapat %v", err)
	}

	badNutr := "code_item,nutrient_code,value,value_type\nAR001,energi,1.0,terunduh\n"
	if err := os.WriteFile(filepath.Join(dir, "nutrients.csv"), []byte(badNutr), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ParseNutrientsFile(filepath.Join(dir, "nutrients.csv"))
	if err == nil || !strings.Contains(err.Error(), "baris 2") || !strings.Contains(err.Error(), "value_type") {
		t.Fatalf("mau error value_type baris 2, dapat %v", err)
	}
}

// TestFoodCatalogImportMPASIRule unit rule mpasi mapping (spec §5.4):
// sayuran + karoten ≥1000 → sayur_a; <1000 → buah_lain; mapping kelompok
// lain deterministik; kolom CSV non-kosong menang.
func TestFoodCatalogImportMPASIRule(t *testing.T) {
	cases := []struct {
		group    string
		carotene float64
		want     string
	}{
		{"sayuran", 7880.0, "sayur_a"},  // beta+total ≥ 1000
		{"sayuran", 1000.0, "sayur_a"},  // tepat ambang
		{"sayuran", 999.9, "buah_lain"}, // di bawah ambang
		{"sayuran", 0, "buah_lain"},     // tanpa nilai karoten
		{"buah", 1500.0, "sayur_a"},
		{"buah", 0, "buah_lain"},
	}
	for _, c := range cases {
		got := MPASIFromCarotene(c.group, c.carotene)
		if got != c.want {
			t.Errorf("MPASIFromCarotene(%s, %v) = %q, mau %q", c.group, c.carotene, got, c.want)
		}
	}
	// Mapping kelompok non-karoten lewat ResolveMPASI (kolom CSV kosong).
	for _, c := range []struct{ group, want string }{
		{"serealia", "pokok"},
		{"umbi_berpati", "pokok"},
		{"gula_sirup", "pokok"},
		{"daging_unggas", "hewani"},
		{"ikan_kerang", "hewani"},
		{"telur", "telur"},
		{"susu", "dairy"},
		{"kacang_biji", "nabati"},
		{"lemak_minyak", ""}, // NULL
		{"bumbu", ""},
		{"minuman", ""},
	} {
		got, err := ResolveMPASI(c.group, "", 0)
		if err != nil || got != c.want {
			t.Errorf("ResolveMPASI(%s) = %q (err %v), mau %q", c.group, got, err, c.want)
		}
	}
	// Kolom CSV eksplisit menang atas rule otomatis.
	got, err := ResolveMPASI("sayuran", "buah_lain", 9999)
	if err != nil || got != "buah_lain" {
		t.Errorf("ResolveMPASI eksplisit = %q (err %v), mau buah_lain", got, err)
	}
	// mpasi_group di luar enum ditolak.
	if _, err := ResolveMPASI("sayuran", "salad", 0); err == nil {
		t.Errorf("ResolveMPASI mpasi_group di luar enum harus error")
	}
	// Karoten dihitung dari gabungan dua kode (3800 + 4080 = 7880).
	car := CaroteneByItem([]NutrientRow{
		{CodeItem: "B1011", NutrientCode: "beta_karoten", Value: csvVal("3800.0")},
		{CodeItem: "B1011", NutrientCode: "karoten_total", Value: csvVal("80.0")},
		{CodeItem: "B1011", NutrientCode: "vitamin_c"}, // NULL diabaikan
	})
	if car["B1011"] != 3880.0 {
		t.Errorf("CaroteneByItem B1011 = %v, mau 3880", car["B1011"])
	}
}

// TestFoodCatalogImportDryRunPureParser: dry-run = murni parser tanpa DB —
// jalankan alur parse+rule penuh pada fixture testdata tanpa DSN apa pun.
func TestFoodCatalogImportDryRunPureParser(t *testing.T) {
	nutrients, err := ParseNutrientsFile(filepath.Join("testdata", "nutrients.csv"))
	if err != nil {
		t.Fatalf("ParseNutrientsFile: %v", err)
	}
	items, err := ParseItemsFile(filepath.Join("testdata", "items.csv"))
	if err != nil {
		t.Fatalf("ParseItemsFile: %v", err)
	}
	carotene := CaroteneByItem(nutrients)
	for _, it := range items {
		mpasi, err := ResolveMPASI(it.Group, it.MPASI, carotene[it.Code])
		if err != nil {
			t.Fatalf("ResolveMPASI %s: %v", it.Code, err)
		}
		if it.MPASI != "" && mpasi != it.MPASI {
			t.Errorf("kolom eksplisit harus dipertahankan: %s = %q, mau %q", it.Code, mpasi, it.MPASI)
		}
	}
	// Kangkung (B1011, karoten 7880) otomatis → sayur_a; pisang → buah_lain.
	if got := MPASIFromCarotene("sayuran", carotene["B1011"]); got != "sayur_a" {
		t.Errorf("kangkung mpasi = %q, mau sayur_a", got)
	}
	if got := MPASIFromCarotene("buah", carotene["F1012"]); got != "buah_lain" {
		t.Errorf("pisang mpasi = %q, mau buah_lain", got)
	}
}

// csvVal membuat pointer nilai CSV untuk fixture test (bukan strPtr milik
// foodcatalog.go — nama itu dipakai mapping kelompok).
func csvVal(s string) *string { return &s }

// TestFoodCatalogImportSQLContract memin SQL insert: placeholder $1..$N,
// urutan kolom kontrak, dan target ON CONFLICT idempoten.
func TestFoodCatalogImportSQLContract(t *testing.T) {
	if !strings.Contains(InsertItemSQL, "ON CONFLICT (code, source_version) DO NOTHING") {
		t.Errorf("InsertItemSQL harus ON CONFLICT (code, source_version) DO NOTHING:\n%s", InsertItemSQL)
	}
	if !strings.Contains(InsertValueSQL, "ON CONFLICT (food_item_id, nutrient_code, source_version) DO NOTHING") {
		t.Errorf("InsertValueSQL harus ON CONFLICT (food_item_id, nutrient_code, source_version) DO NOTHING:\n%s", InsertValueSQL)
	}
	for i := 1; i <= 11; i++ {
		if !strings.Contains(InsertItemSQL, "$"+strconv.Itoa(i)) {
			t.Errorf("InsertItemSQL tidak memuat $%d", i)
		}
	}
	if strings.Contains(InsertItemSQL, "$12") {
		t.Errorf("InsertItemSQL tidak boleh memuat $12")
	}
	for i := 1; i <= 5; i++ {
		if !strings.Contains(InsertValueSQL, "$"+strconv.Itoa(i)) {
			t.Errorf("InsertValueSQL tidak memuat $%d", i)
		}
	}
	if strings.Contains(InsertValueSQL, "$6") {
		t.Errorf("InsertValueSQL tidak boleh memuat $6")
	}
	// Header literal = kontrak lintas batas.
	if ItemsHeader != "code,nama,kelompok,kind,bdd,source_ref,name_latin,name_en,glossary,mpasi_group" {
		t.Errorf("ItemsHeader literal salah: %q", ItemsHeader)
	}
	if NutrHeader != "code_item,nutrient_code,value,value_type" {
		t.Errorf("NutrHeader literal salah: %q", NutrHeader)
	}
}

// TestFoodCatalogImportDryRunFixture menjalankan alur dry-run penuh
// (parse + report, tanpa DB) atas fixture testdata (kontrak Task 6:
// dry-run dataset baru dengan fixture testdata yang sudah ada).
func TestFoodCatalogImportDryRunFixture(t *testing.T) {
	if err := LoadFoodCatalogDryRun(filepath.Join("testdata")); err != nil {
		t.Fatalf("LoadFoodCatalogDryRun: %v", err)
	}
}
