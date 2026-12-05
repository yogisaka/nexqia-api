//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// TestInventoryItems_ExportTemplate / _ImportValidate / _ImportIdempotent
// cover the CSV export, import template and import endpoints (spec
// 2026-12-05-barang-obat-fondasi §5.6, §9.4); TestFormulary_FiltersTotal
// covers the formulary meta.total + filters (§5.7).

// invCSV renders rows as CSV bytes (header first).
func invCSV(t *testing.T, rows [][]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	for _, r := range rows {
		if err := w.Write(r); err != nil {
			t.Fatalf("write csv row: %v", err)
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		t.Fatalf("flush csv: %v", err)
	}
	return buf.Bytes()
}

// invUpload posts a multipart form with the CSV file (and optional
// skip_existing) to an import endpoint, returning the decoded JSON body.
func invUpload(t *testing.T, router *gin.Engine, method, path, token, companyID, merchantID string, csvBytes []byte, skipExisting string) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "items.csv")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(csvBytes); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if skipExisting != "" {
		if err := mw.WriteField("skip_existing", skipExisting); err != nil {
			t.Fatalf("write skip_existing: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// invDataMap extracts the data object of an import response.
func invDataMap(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	return data
}

// invCreateCategory posts a category (root when parentID is empty) and
// returns its id.
func invCreateCategory(t *testing.T, router *gin.Engine, token, companyID, merchantID, parentID, name string) string {
	t.Helper()
	body := map[string]any{"name": name}
	if parentID != "" {
		body["parent_id"] = parentID
	}
	raw, _ := json.Marshal(body)
	rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/categories", token, companyID, merchantID, raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create category %q expected 201, got %d: %s", name, rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	data := invDataMap(t, out)
	id, _ := data["id"].(string)
	if id == "" {
		t.Fatalf("missing category id: %v", out)
	}
	return id
}

// invCreateManufacturer posts a manufacturer and returns its id.
func invCreateManufacturer(t *testing.T, router *gin.Engine, token, companyID, merchantID, name string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"name": name})
	rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID, raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create manufacturer %q expected 201, got %d: %s", name, rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	data := invDataMap(t, out)
	id, _ := data["id"].(string)
	if id == "" {
		t.Fatalf("missing manufacturer id: %v", out)
	}
	return id
}

// invAddUnit adds a packaging unit to an item.
func invAddUnit(t *testing.T, router *gin.Engine, token, companyID, merchantID, itemID, unitID, factor string, defaultPurchase bool) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"unit_id": unitID, "factor": factor, "is_default_purchase": defaultPurchase,
	})
	rec := accountRequest(router, http.MethodPost, "/api/v1/inventory/items/"+itemID+"/units", token, companyID, merchantID, raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add unit expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestInventoryItems_ExportTemplate — the template download returns
// text/csv with the exact 16-column header and one sample row that passes
// the dry-run validation; a seeded item with category "Obat > Antibiotik"
// and tablet/strip/box packaging is exported with the expected CSV values
// (spec §9.4, §5.6).
func TestInventoryItems_ExportTemplate(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "exptpl", "081234620001")

	// 1. Template: 200 text/csv, header = 16 columns, one example row.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/inventory/items-import/template", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("template expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("template content-type = %q, want text/csv", ct)
	}
	records, err := csv.NewReader(bytes.NewReader(rec.Body.Bytes())).ReadAll()
	if err != nil {
		t.Fatalf("parse template csv: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("template rows = %d, want 2 (header + example)", len(records))
	}
	if got := records[0]; len(got) != 16 || strings.Join(got, ",") !=
		"code,name,item_kind,category_path,base_unit,packages,is_prescribable,is_consumable,manufacturer,kfa_code,kfa_pov_code,nie,drug_class,storage_temp,min_fraction,het_amount" {
		t.Fatalf("template header = %v", got)
	}
	example := records[1]
	if len(example) != 16 {
		t.Fatalf("example row cells = %d, want 16", len(example))
	}

	// Fixture: kategori root "Obat" + anak "Analgesik–Antipiretik" +
	// pabrik "Kalbe Farma" via API (the example row resolves against these).
	root := invCreateCategory(t, router, token, companyID, merchantID, "", "Obat")
	invCreateCategory(t, router, token, companyID, merchantID, root, "Analgesik–Antipiretik")
	invCreateManufacturer(t, router, token, companyID, merchantID, "Kalbe Farma")

	// 2. Dry-run: the untouched template (header + example) validates with
	// valid_count=1, errors=[] — the shipped example row is valid.
	status, out := invUpload(t, router, http.MethodPost, "/api/v1/inventory/items-import/validate",
		token, companyID, merchantID, rec.Body.Bytes(), "")
	if status != http.StatusOK {
		t.Fatalf("validate template expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["valid_count"] != float64(1) {
		t.Fatalf("valid_count = %v, want 1", data["valid_count"])
	}
	errs, _ := data["errors"].([]any)
	if len(errs) != 0 {
		t.Fatalf("errors = %v, want empty", errs)
	}

	// 3. Export: item with category "Obat > Antibiotik", packages
	// tablet:1;strip:10;box:100.
	antibiotik := invCreateCategory(t, router, token, companyID, merchantID, root, "Antibiotik")
	tablet := invUnitID(t, ctx, pool, "tablet")
	strip := invUnitID(t, ctx, pool, "strip")
	box := invUnitID(t, ctx, pool, "box")
	status, out, itemID := invCreateItem(t, router, token, companyID, merchantID, "INV-EXP-1", map[string]any{
		"base_unit_id": tablet, "category_id": antibiotik,
		"kfa_code": "930000021", "drug_class": "keras",
		"het_amount": "15000.00", "het_effective_from": "2026-01-01",
		"is_prescribable": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create item expected 201, got %d: %v", status, out)
	}
	invAddUnit(t, router, token, companyID, merchantID, itemID, strip, "10", false)
	invAddUnit(t, router, token, companyID, merchantID, itemID, box, "100", true)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/inventory/items-export.csv", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("export content-type = %q, want text/csv", ct)
	}
	records, err = csv.NewReader(bytes.NewReader(rec.Body.Bytes())).ReadAll()
	if err != nil {
		t.Fatalf("parse export csv: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("export rows = %d, want 2", len(records))
	}
	row := records[1]
	cells := map[string]string{}
	for i, col := range records[0] {
		cells[col] = row[i]
	}
	if cells["code"] != "INV-EXP-1" || cells["category_path"] != "Obat > Antibiotik" {
		t.Fatalf("export code/category = %q/%q", cells["code"], cells["category_path"])
	}
	if cells["packages"] != "tablet:1;strip:10;box:100" {
		t.Fatalf("export packages = %q", cells["packages"])
	}
	if cells["is_prescribable"] != "true" || cells["is_consumable"] != "false" {
		t.Fatalf("export booleans = %q/%q", cells["is_prescribable"], cells["is_consumable"])
	}
}

// TestInventoryItems_ImportValidate — a 3-row CSV fails dry-run with one
// error per row: unknown category path, unknown unit 'caps', duplicate
// code of an existing item (spec §5.6 pola a/b/c).
func TestInventoryItems_ImportValidate(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "impval", "081234620002")
	tablet := invUnitID(t, ctx, pool, "tablet")

	// Existing item whose code row 4 duplicates (valid category so the only
	// failure is the duplicate code).
	root := invCreateCategory(t, router, token, companyID, merchantID, "", "Obat")
	status, out, _ := invCreateItem(t, router, token, companyID, merchantID, "IMP-VAL-EXIST", map[string]any{
		"base_unit_id": tablet, "category_id": root, "kfa_code": "930000031",
	})
	if status != http.StatusCreated {
		t.Fatalf("seed item expected 201, got %d: %v", status, out)
	}

	csvBytes := invCSV(t, [][]string{
		{"code", "name", "item_kind", "category_path", "base_unit", "packages",
			"is_prescribable", "is_consumable", "manufacturer", "kfa_code",
			"kfa_pov_code", "nie", "drug_class", "storage_temp", "min_fraction", "het_amount"},
		// row 2 (a): kategori tidak terdaftar.
		{"IMP-VAL-1", "Obat A", "drug", "Tidak Ada > Salah", "tablet", "tablet:1",
			"true", "false", "", "930000032", "", "", "keras", "room", "1", "10000"},
		// row 3 (b): satuan 'caps' tidak ada di kamus.
		{"IMP-VAL-2", "Obat B", "drug", "Obat", "caps", "caps:1",
			"true", "false", "", "930000033", "", "", "keras", "room", "1", "10000"},
		// row 4 (c): kode duplikat item existing.
		{"IMP-VAL-EXIST", "Obat C", "drug", "Obat", "tablet", "tablet:1",
			"true", "false", "", "930000034", "", "", "keras", "room", "1", "10000"},
	})

	status, out = invUpload(t, router, http.MethodPost, "/api/v1/inventory/items-import/validate",
		token, companyID, merchantID, csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("validate expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["valid_count"] != float64(0) {
		t.Fatalf("valid_count = %v, want 0: %v", data["valid_count"], data["errors"])
	}
	errs, _ := data["errors"].([]any)
	if len(errs) != 3 {
		t.Fatalf("errors = %d, want 3: %v", len(errs), errs)
	}
	want := map[int]string{
		2: "Kategori path 'Tidak Ada > Salah' tidak ditemukan. Daftarkan kategori dahulu atau perbaiki penulisan.",
		3: "Satuan 'caps' tidak dikenal. Gunakan kode satuan dari kamus (mis. 'kapsul').",
		4: "Kode 'IMP-VAL-EXIST' sudah ada (duplikat).",
	}
	for _, e := range errs {
		er, _ := e.(map[string]any)
		rowNum, _ := er["row"].(float64)
		msg, _ := er["message"].(string)
		exp, ok := want[int(rowNum)]
		if !ok {
			t.Fatalf("unexpected error row %v: %v", rowNum, er)
		}
		if msg != exp {
			t.Fatalf("row %d message = %q, want %q", int(rowNum), msg, exp)
		}
	}
}

// TestInventoryItems_ImportIdempotent — a valid 2-item import lands both
// rows; re-import with skip_existing=true skips them; re-import without
// skip reports duplicate errors and writes nothing; imported items carry
// the resolved category, 3 packaging units and the CSV booleans (§5.6,
// FR-BO-14).
func TestInventoryItems_ImportIdempotent(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "impidem", "081234620003")
	// CSV rows resolve category_path "Obat" against this root.
	invCreateCategory(t, router, token, companyID, merchantID, "", "Obat")

	header := []string{"code", "name", "item_kind", "category_path", "base_unit", "packages",
		"is_prescribable", "is_consumable", "manufacturer", "kfa_code",
		"kfa_pov_code", "nie", "drug_class", "storage_temp", "min_fraction", "het_amount"}
	rows := [][]string{header,
		{"IMP-IDM-1", "Import A", "drug", "Obat", "tablet", "tablet:1;strip:10;box:100",
			"true", "false", "Kalbe Farma", "930000041", "", "", "keras", "room", "1", "15000"},
		{"IMP-IDM-2", "Import B", "drug", "Obat", "tablet", "tablet:1;strip:10;box:100",
			"false", "true", "Kalbe Farma", "930000042", "", "", "bebas", "room", "1", "5000"},
	}
	csvBytes := invCSV(t, rows)

	// 1st import: imported=2, skipped=0.
	status, out := invUpload(t, router, http.MethodPost, "/api/v1/inventory/items-import",
		token, companyID, merchantID, csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("import expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["imported"] != float64(2) || data["skipped"] != float64(0) {
		t.Fatalf("first import imported/skipped = %v/%v, want 2/0: %v", data["imported"], data["skipped"], data["errors"])
	}

	// 2nd import (skip_existing=true): imported=0, skipped=2.
	status, out = invUpload(t, router, http.MethodPost, "/api/v1/inventory/items-import",
		token, companyID, merchantID, csvBytes, "true")
	if status != http.StatusOK {
		t.Fatalf("skip import expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["imported"] != float64(0) || data["skipped"] != float64(2) {
		t.Fatalf("skip import imported/skipped = %v/%v, want 0/2", data["imported"], data["skipped"])
	}

	// 3rd import (skip_existing=false): rows land in errors, imported=0.
	status, out = invUpload(t, router, http.MethodPost, "/api/v1/inventory/items-import",
		token, companyID, merchantID, csvBytes, "false")
	if status != http.StatusOK {
		t.Fatalf("duplicate import expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["imported"] != float64(0) {
		t.Fatalf("duplicate import imported = %v, want 0", data["imported"])
	}
	errs, _ := data["errors"].([]any)
	if len(errs) != 2 {
		t.Fatalf("duplicate import errors = %d, want 2: %v", len(errs), errs)
	}
	for _, e := range errs {
		er, _ := e.(map[string]any)
		msg, _ := er["message"].(string)
		if msg != "Kode 'IMP-IDM-1' sudah ada (duplikat)." && msg != "Kode 'IMP-IDM-2' sudah ada (duplikat)." {
			t.Fatalf("unexpected duplicate error: %v", er)
		}
	}

	// Imported items carry category_id, 3 packaging units and the CSV
	// is_prescribable/is_consumable flags.
	wantFlags := map[string]bool{"IMP-IDM-1": true, "IMP-IDM-2": false}
	for code, wantRx := range wantFlags {
		status, out = invGet(t, router, token, companyID, merchantID, itemIDByCode(t, ctx, pool, code))
		detail := invDetail(t, status, out, http.StatusOK)
		if detail["category_id"] == nil || detail["category_id"] == "" {
			t.Fatalf("%s category_id = %v, want set", code, detail["category_id"])
		}
		if detail["is_prescribable"] != wantRx {
			t.Fatalf("%s is_prescribable = %v, want %v", code, detail["is_prescribable"], wantRx)
		}
		units, _ := detail["units"].([]any)
		if len(units) != 3 {
			t.Fatalf("%s units = %d, want 3", code, len(units))
		}
	}
}

// itemIDByCode resolves an item id by code directly in the DB.
func itemIDByCode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, code string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, "SELECT id FROM inventory.item WHERE code = $1", code).Scan(&id); err != nil {
		t.Fatalf("lookup item %q: %v", code, err)
	}
	return id
}

// TestInventoryItems_ImportValidateNewRules — dry-run rules beyond the
// pola a/b/c: (chk_item_kfa) drug row without kfa_code is a row error;
// duplicate code between rows in one file errors the later row mentioning
// the first row, so valid_count matches the actual import result.
func TestInventoryItems_ImportValidateNewRules(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "impnew", "081234620004")
	invCreateCategory(t, router, token, companyID, merchantID, "", "Obat")

	header := []string{"code", "name", "item_kind", "category_path", "base_unit", "packages",
		"is_prescribable", "is_consumable", "manufacturer", "kfa_code",
		"kfa_pov_code", "nie", "drug_class", "storage_temp", "min_fraction", "het_amount"}

	// Case 1 (chk_item_kfa): drug tanpa kfa_code → error baris.
	csvNoKfa := invCSV(t, [][]string{header,
		{"IMP-NEW-1", "Tanpa KFA", "drug", "Obat", "tablet", "tablet:1",
			"true", "false", "", "", "", "", "keras", "room", "1", "10000"}})
	status, out := invUpload(t, router, http.MethodPost, "/api/v1/inventory/items-import/validate",
		token, companyID, merchantID, csvNoKfa, "")
	if status != http.StatusOK {
		t.Fatalf("validate no-kfa expected 200, got %d: %v", status, out)
	}
	data := invDataMap(t, out)
	if data["valid_count"] != float64(0) {
		t.Fatalf("no-kfa valid_count = %v, want 0", data["valid_count"])
	}
	errs, _ := data["errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("no-kfa errors = %d, want 1: %v", len(errs), errs)
	}
	er, _ := errs[0].(map[string]any)
	if er["message"] != "Kode KFA wajib untuk obat, vaksin, dan alat kesehatan." {
		t.Fatalf("no-kfa message = %v", er["message"])
	}

	// Case 2: kode sama dua baris → baris kedua error, baris pertama valid.
	csvDupInFile := invCSV(t, [][]string{header,
		{"IMP-NEW-DUP", "Baris Pertama", "drug", "Obat", "tablet", "tablet:1",
			"true", "false", "", "930000051", "", "", "keras", "room", "1", "10000"},
		{"IMP-NEW-DUP", "Baris Kedua", "drug", "Obat", "tablet", "tablet:1",
			"true", "false", "", "930000052", "", "", "keras", "room", "1", "10000"}})
	status, out = invUpload(t, router, http.MethodPost, "/api/v1/inventory/items-import/validate",
		token, companyID, merchantID, csvDupInFile, "")
	if status != http.StatusOK {
		t.Fatalf("validate dup-in-file expected 200, got %d: %v", status, out)
	}
	data = invDataMap(t, out)
	if data["valid_count"] != float64(1) {
		t.Fatalf("dup-in-file valid_count = %v, want 1: %v", data["valid_count"], data["errors"])
	}
	errs, _ = data["errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("dup-in-file errors = %d, want 1: %v", len(errs), errs)
	}
	er, _ = errs[0].(map[string]any)
	if er["row"] != float64(3) {
		t.Fatalf("dup-in-file row = %v, want 3", er["row"])
	}
	if er["message"] != "Kode 'IMP-NEW-DUP' duplikat dengan baris 2 pada file yang sama." {
		t.Fatalf("dup-in-file message = %v", er["message"])
	}
}

// TestFormulary_FiltersTotal — three formulary entries (2 at location A
// active, 1 at location B inactive) with meta.total reflecting the
// q / default_location_id / is_active filters and rows carrying code and
// is_prescribable (spec §5.7, Plan E task 4).
func TestFormulary_FiltersTotal(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	router := server.NewRouter(pool, redisClient, testConfig())

	companyID, merchantID, token := invSeed(t, ctx, pool, router, "frmtot", "081234620004")
	tablet := invUnitID(t, ctx, pool, "tablet")
	// Item baru wajib kategori (gate plan A).
	catID := invCreateCategory(t, router, token, companyID, merchantID, "", "Obat")

	// Locations A and B for the default_location_id filter.
	raw, _ := json.Marshal(map[string]any{"merchant_id": merchantID, "kind": "building", "code": "FRM-LOKA", "name": "Lokasi A"})
	rec := accountRequest(router, http.MethodPost, "/api/v1/locations", token, companyID, merchantID, raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("location A expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	locA := invDataMap(t, out)["id"].(string)
	raw, _ = json.Marshal(map[string]any{"merchant_id": merchantID, "kind": "building", "code": "FRM-LOKB", "name": "Lokasi B"})
	rec = accountRequest(router, http.MethodPost, "/api/v1/locations", token, companyID, merchantID, raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("location B expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	out = map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	locB := invDataMap(t, out)["id"].(string)

	// 2 items at location A (active), 1 item at location B (deactivated).
	add := func(code, name, locID string) string {
		t.Helper()
		status, out, itemID := invCreateItem(t, router, token, companyID, merchantID, code, map[string]any{
			"base_unit_id": tablet, "category_id": catID, "kfa_code": "93000005" + code[len(code)-1:],
			"name": name, "is_prescribable": true,
		})
		if status != http.StatusCreated {
			t.Fatalf("create %s expected 201, got %d: %v", code, status, out)
		}
		body := map[string]any{"item_id": itemID}
		if locID != "" {
			body["default_location_id"] = locID
		}
		raw, _ = json.Marshal(body)
		rec := accountRequest(router, http.MethodPost, "/api/v1/merchants/"+merchantID+"/formulary", token, companyID, merchantID, raw)
		if rec.Code != http.StatusCreated {
			t.Fatalf("formulary add %s expected 201, got %d: %s", code, rec.Code, rec.Body.String())
		}
		m := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		entryID := invDataMap(t, m)["id"].(string)
		if locID == locB {
			rv := invDataMap(t, m)["row_version"].(float64)
			raw, _ = json.Marshal(map[string]any{"is_active": false, "row_version": rv})
			rec = accountRequest(router, http.MethodPatch, "/api/v1/formulary/"+entryID, token, companyID, merchantID, raw)
			if rec.Code != http.StatusOK {
				t.Fatalf("deactivate %s expected 200, got %d: %s", code, rec.Code, rec.Body.String())
			}
		}
		return entryID
	}
	_ = add("FRM-TOT-1", "Formularium Total Satu", locA)
	_ = add("FRM-TOT-2", "Formularium Total Dua", locA)
	_ = add("FRM-TOT-3", "Formularium Total Tiga", locB)

	list := func(query string) map[string]any {
		t.Helper()
		rec := accountRequest(router, http.MethodGet, "/api/v1/merchants/"+merchantID+"/formulary"+query, token, companyID, merchantID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("list formulary%s expected 200, got %d: %s", query, rec.Code, rec.Body.String())
		}
		m := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return m
	}

	// No filter: total 3.
	outList := list("")
	if meta := outList["meta"].(map[string]any); meta["total"] != float64(3) {
		t.Fatalf("total = %v, want 3", meta["total"])
	}
	// default_location_id=A → 2.
	outList = list("?default_location_id=" + locA)
	if meta := outList["meta"].(map[string]any); meta["total"] != float64(2) {
		t.Fatalf("location A total = %v, want 2", meta["total"])
	}
	// is_active=false → 1.
	outList = list("?is_active=false")
	if meta := outList["meta"].(map[string]any); meta["total"] != float64(1) {
		t.Fatalf("inactive total = %v, want 1", meta["total"])
	}
	// q by name → 1.
	outList = list("?q=Formularium%20Total%20Dua")
	if meta := outList["meta"].(map[string]any); meta["total"] != float64(1) {
		t.Fatalf("q total = %v, want 1", meta["total"])
	}
	rows, _ := outList["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("q rows = %d, want 1", len(rows))
	}
	row, _ := rows[0].(map[string]any)
	if row["code"] != "FRM-TOT-2" || row["is_prescribable"] != true {
		t.Fatalf("q row = %v, want code FRM-TOT-2 + is_prescribable", row)
	}
}
