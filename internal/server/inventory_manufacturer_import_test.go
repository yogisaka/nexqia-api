//go:build integration

package server_test

// TestInventoryManufacturerImport_* — impor/ekspor CSV master pabrik
// (plan-03 Task 2, spec §5.6): template, validate (dry-run tanpa tulis),
// apply per baris SAVEPOINT dengan mode skip/update, parser bersama
// (BOM + titik-koma, HEADER_MISMATCH, TOO_MANY_ROWS, file_too_large),
// pencocokan by code/name (D-MM-13), ekspor kanon Gudang, AccessLog.
// Router = NewRouter PENUH (pola person_merge_test.go:38-44).

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// mfrImportHeader = header template 14 kolom (urutan tetap, spec §5.6).
var mfrImportHeader = []string{
	"code", "name", "country", "city", "address", "phone", "email", "website",
	"npwp", "nib", "production_license_no", "license_valid_until", "note", "is_active",
}

// mfrImportExample = baris contoh template (literal spec §5.6).
var mfrImportExample = []string{
	"MFR-9001", "PT Contoh Farmasi", "ID", "Jakarta", "Jl. Contoh No. 1", "(021) 5550123",
	"info@contoh.co.id", "https://www.contoh.co.id", "012345678901000", "1220000123456",
	"CPOB PKB 0001", "2030-12-31", "Contoh baris - hapus sebelum unggah", "true",
}

// mfrImportRow builds one full valid 14-column row (country ID ter-seed di DB test).
func mfrImportRow(code, name string) []string {
	return []string{code, name, "ID", "Jakarta", "Jl. Contoh No. 1", "(021) 5550123",
		"info@contoh.co.id", "https://www.contoh.co.id", "012345678901000", "1220000123456",
		"CPOB PKB 0001", "2030-12-31", "", "true"}
}

// mfrImportUpload posts a multipart form (CSV file + optional mode) to a
// manufacturer import endpoint, returning status + decoded JSON body.
func mfrImportUpload(t *testing.T, router *gin.Engine, method, path, token, companyID, merchantID string, csvBytes []byte, mode string) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "manufacturers.csv")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(csvBytes); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if mode != "" {
		if err := mw.WriteField("mode", mode); err != nil {
			t.Fatalf("write mode: %v", err)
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

// mfrImportFailed extracts the failed array of an import response.
func mfrImportFailed(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	raw, _ := data["failed"].([]any)
	list := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		m, _ := item.(map[string]any)
		list = append(list, m)
	}
	return list
}

func mfrImportNum(v any) float64 {
	n, _ := v.(float64)
	return n
}

func mfrImportStr(v any) string {
	s, _ := v.(string)
	return s
}

// mfrImportSeed creates a manufacturer via the CRUD API and returns its id + code.
func mfrImportSeed(t *testing.T, router *gin.Engine, token, companyID, merchantID string, body map[string]any) (string, string) {
	t.Helper()
	status, out := mfrReq(t, router, http.MethodPost, "/api/v1/inventory/manufacturers", token, companyID, merchantID, body)
	data := mfrData(t, status, http.StatusCreated, out)
	return mfrStr(data["id"]), mfrStr(data["code"])
}

// @AC-5 TestInventoryManufacturerImport_Template — 200 text/csv; charset=utf-8,
// Content-Disposition template-pabrik.csv, header 14 kolom + baris contoh.
func TestInventoryManufacturerImport_Template(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp1", "081234630001")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/inventory/manufacturers/import/template", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("template expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		t.Fatalf("content-type = %q, want text/csv; charset=utf-8", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "template-pabrik.csv") {
		t.Fatalf("content-disposition = %q, want template-pabrik.csv", cd)
	}
	records, err := csv.NewReader(rec.Body).ReadAll()
	if err != nil {
		t.Fatalf("parse template csv: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("template rows = %d, want 2 (header + example)", len(records))
	}
	if strings.Join(records[0], ",") != strings.Join(mfrImportHeader, ",") {
		t.Fatalf("header = %v, want %v", records[0], mfrImportHeader)
	}
	if strings.Join(records[1], ",") != strings.Join(mfrImportExample, ",") {
		t.Fatalf("example = %v, want %v", records[1], mfrImportExample)
	}
}

// @AC-1 TestInventoryManufacturerImport_Validate_NoWrites — validate 2 baris
// valid → valid==2, existing==0, total==2, failed kosong; list total tidak
// berubah (dry-run tidak menulis).
func TestInventoryManufacturerImport_Validate_NoWrites(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp2", "081234630002")
	csvBytes := invCSV(t, [][]string{
		mfrImportHeader,
		mfrImportRow("MFR-7001", "PT Valid Satu"),
		mfrImportRow("MFR-7002", "PT Valid Dua"),
	})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-validate", token, companyID, merchantID, csvBytes, "")
	data, _ := out["data"].(map[string]any)
	if status != http.StatusOK || data == nil {
		t.Fatalf("validate expected 200 with data, got %d: %v", status, out)
	}
	if mfrImportNum(data["valid"]) != 2 || mfrImportNum(data["existing"]) != 0 || mfrImportNum(data["total"]) != 2 {
		t.Fatalf("validate = %v, want valid 2 existing 0 total 2", data)
	}
	if failed := mfrImportFailed(t, out); len(failed) != 0 {
		t.Fatalf("failed = %v, want empty", failed)
	}
	_, list := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers", token, companyID, merchantID, nil)
	meta, _ := list["meta"].(map[string]any)
	if mfrImportNum(meta["total"]) != 0 {
		t.Fatalf("list total after validate = %v, want 0 (no writes)", meta["total"])
	}
}

// @AC-2 TestInventoryManufacturerImport_Validate_ReportShape — baris tanpa
// name → NAME_REQUIRED / name; country XX → INVALID_COUNTRY; valid==0.
func TestInventoryManufacturerImport_Validate_ReportShape(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp3", "081234630003")
	rowNoName := mfrImportRow("MFR-7003", "")
	rowNoName[2] = "ID"
	rowBadCountry := mfrImportRow("MFR-7004", "PT Negara Salah")
	rowBadCountry[2] = "XX"
	csvBytes := invCSV(t, [][]string{mfrImportHeader, rowNoName, rowBadCountry})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-validate", token, companyID, merchantID, csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("validate expected 200, got %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if mfrImportNum(data["valid"]) != 0 {
		t.Fatalf("valid = %v, want 0", data["valid"])
	}
	failed := mfrImportFailed(t, out)
	if len(failed) != 2 {
		t.Fatalf("failed = %v, want 2 entries", failed)
	}
	f0 := failed[0]
	if mfrImportNum(f0["line"]) != 2 || mfrImportStr(f0["column"]) != "name" ||
		mfrImportStr(f0["code"]) != "NAME_REQUIRED" || mfrImportStr(f0["reason"]) != "Nama pabrik wajib diisi" {
		t.Fatalf("failed[0] = %v, want {line:2,name,NAME_REQUIRED,Nama pabrik wajib diisi}", f0)
	}
	f1 := failed[1]
	if mfrImportStr(f1["column"]) != "country" || !strings.HasPrefix(mfrImportStr(f1["code"]), "INVALID_") {
		t.Fatalf("failed[1] = %v, want column country + code INVALID_*", f1)
	}
}

// @AC-6 TestInventoryManufacturerImport_SemicolonAndBOM — berkas ber-pemisah
// ';' dengan BOM UTF-8 diterima parser bersama → valid == 2.
func TestInventoryManufacturerImport_SemicolonAndBOM(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp4", "081234630004")
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
	for _, row := range [][]string{mfrImportHeader, mfrImportRow("MFR-7005", "PT Titik Koma Satu"), mfrImportRow("MFR-7006", "PT Titik Koma Dua")} {
		buf.WriteString(strings.Join(row, ";"))
		buf.WriteString("\n")
	}
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-validate", token, companyID, merchantID, buf.Bytes(), "")
	data, _ := out["data"].(map[string]any)
	if status != http.StatusOK || mfrImportNum(data["valid"]) != 2 {
		t.Fatalf("semicolon+BOM validate expected 200 valid 2, got %d: %v", status, out)
	}
}

// @AC-4 TestInventoryManufacturerImport_PartialRows — apply 3 baris (2 valid,
// 1 tanpa name) → created==2, applied==2, len(failed)==1, failed[0].line benar;
// baris valid ada di DB.
func TestInventoryManufacturerImport_PartialRows(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp5", "081234630005")
	csvBytes := invCSV(t, [][]string{
		mfrImportHeader,
		mfrImportRow("MFR-7101", "PT Parsial Satu"),
		mfrImportRow("MFR-7102", ""), // gagal: NAME_REQUIRED
		mfrImportRow("MFR-7103", "PT Parsial Tiga"),
	})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "")
	data, _ := out["data"].(map[string]any)
	if status != http.StatusOK || data == nil {
		t.Fatalf("apply expected 200 with data, got %d: %v", status, out)
	}
	if mfrImportNum(data["created"]) != 2 || mfrImportNum(data["applied"]) != 2 {
		t.Fatalf("apply = %v, want created 2 applied 2", data)
	}
	failed := mfrImportFailed(t, out)
	if len(failed) != 1 || mfrImportNum(failed[0]["line"]) != 3 {
		t.Fatalf("failed = %v, want 1 entry with line 3", failed)
	}
	_, list := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers", token, companyID, merchantID, nil)
	meta, _ := list["meta"].(map[string]any)
	if mfrImportNum(meta["total"]) != 2 {
		t.Fatalf("list total = %v, want 2", meta["total"])
	}
}

// @AC-3 TestInventoryManufacturerImport_AutoCode — apply 2 baris tanpa code →
// kode MFR-\d{4} berbeda.
func TestInventoryManufacturerImport_AutoCode(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp6", "081234630006")
	csvBytes := invCSV(t, [][]string{
		mfrImportHeader,
		mfrImportRow("", "PT Otomatis Satu"),
		mfrImportRow("", "PT Otomatis Dua"),
	})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "")
	data, _ := out["data"].(map[string]any)
	if status != http.StatusOK || mfrImportNum(data["created"]) != 2 {
		t.Fatalf("apply expected 200 created 2, got %d: %v", status, out)
	}
	_, list := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers", token, companyID, merchantID, nil)
	rows, _ := list["data"].([]any)
	if len(rows) != 2 {
		t.Fatalf("list rows = %d, want 2", len(rows))
	}
	pattern := regexp.MustCompile(`^MFR-\d{4}$`)
	codes := map[string]bool{}
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		code := mfrImportStr(row["code"])
		if !pattern.MatchString(code) {
			t.Fatalf("auto code = %q, want MFR-\\d{4}", code)
		}
		codes[code] = true
	}
	if len(codes) != 2 {
		t.Fatalf("codes = %v, want 2 distinct", codes)
	}
}

// @AC Review focus 3 — TestInventoryManufacturerImport_Skip_LeavesExisting:
// mode skip baris terdaftar → skipped_existing==1, applied==0, city "Lama" utuh.
func TestInventoryManufacturerImport_Skip_LeavesExisting(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp7", "081234630007")
	id, code := mfrImportSeed(t, router, token, companyID, merchantID,
		map[string]any{"code": "MFR-0100", "name": "PT Skip Lama", "city": "Lama"})
	row := mfrImportRow(code, "PT Skip Lama")
	row[3] = "Baru" // city
	csvBytes := invCSV(t, [][]string{mfrImportHeader, row})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "skip")
	data, _ := out["data"].(map[string]any)
	if status != http.StatusOK || data == nil {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	if mfrImportNum(data["skipped_existing"]) != 1 || mfrImportNum(data["applied"]) != 0 {
		t.Fatalf("apply = %v, want skipped_existing 1 applied 0", data)
	}
	_, detail := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID, nil)
	d := mfrData(t, http.StatusOK, http.StatusOK, detail)
	if mfrImportStr(d["city"]) != "Lama" {
		t.Fatalf("city after skip = %v, want Lama (untouched)", d["city"])
	}
}

// @AC Review focus 2 — TestInventoryManufacturerImport_Update_KeepsEmptyColumns:
// mode update, city kosong di CSV → city lama utuh; country berubah sesuai CSV.
func TestInventoryManufacturerImport_Update_KeepsEmptyColumns(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp8", "081234630008")
	id, code := mfrImportSeed(t, router, token, companyID, merchantID,
		map[string]any{"code": "MFR-0100", "name": "PT Update Lama", "city": "Lama"})
	row := mfrImportRow(code, "PT Update Lama")
	row[3] = "" // city kosong → nilai lama dipertahankan
	// country tetap "ID" (kolom terisi) — baris seed tidak punya country.
	csvBytes := invCSV(t, [][]string{mfrImportHeader, row})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "update")
	data, _ := out["data"].(map[string]any)
	if status != http.StatusOK || data == nil {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	if mfrImportNum(data["updated"]) != 1 || mfrImportNum(data["created"]) != 0 {
		t.Fatalf("apply = %v, want updated 1 created 0", data)
	}
	_, detail := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID, nil)
	d := mfrData(t, http.StatusOK, http.StatusOK, detail)
	if mfrImportStr(d["city"]) != "Lama" {
		t.Fatalf("city after update = %v, want Lama (kolom kosong tidak menghapus)", d["city"])
	}
	if mfrImportStr(d["country"]) != "ID" {
		t.Fatalf("country after update = %v, want ID (kolom terisi diterapkan)", d["country"])
	}
}

// @AC Review focus + spec §5.6 — TestInventoryManufacturerImport_Update_NameConflict:
// mode update mengubah name ke nama pabrik LAIN → gagal NAME_EXISTS.
func TestInventoryManufacturerImport_Update_NameConflict(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp9", "081234630009")
	mfrImportSeed(t, router, token, companyID, merchantID,
		map[string]any{"code": "MFR-0200", "name": "PT Konflik A"})
	_, codeB := mfrImportSeed(t, router, token, companyID, merchantID,
		map[string]any{"code": "MFR-0201", "name": "PT Konflik B"})
	row := mfrImportRow("MFR-0200", "PT Konflik B") // nama milik pabrik lain
	csvBytes := invCSV(t, [][]string{mfrImportHeader, row})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "update")
	if status != http.StatusOK {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	failed := mfrImportFailed(t, out)
	if len(failed) != 1 || mfrImportStr(failed[0]["code"]) != "NAME_EXISTS" {
		t.Fatalf("failed = %v, want 1 entry NAME_EXISTS", failed)
	}
	_ = codeB
}

// @AC-6 TestInventoryManufacturerImport_HeaderMismatch — CSV tanpa kolom npwp →
// 400 HEADER_MISMATCH; DB tidak berubah.
func TestInventoryManufacturerImport_HeaderMismatch(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp10", "081234630010")
	header := append([]string{}, mfrImportHeader[:8]...) // buang "npwp" (indeks 8)
	header = append(header, mfrImportHeader[9:]...)
	full := mfrImportRow("MFR-7201", "PT Header Salah")
	row := append([]string{}, full[:8]...)
	row = append(row, full[9:]...)
	csvBytes := invCSV(t, [][]string{header, row})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-validate", token, companyID, merchantID, csvBytes, "")
	if status != http.StatusBadRequest || mfrImportStr(out["error"]) != "HEADER_MISMATCH" {
		t.Fatalf("expected 400 HEADER_MISMATCH, got %d: %v", status, out)
	}
	_, list := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers", token, companyID, merchantID, nil)
	meta, _ := list["meta"].(map[string]any)
	if mfrImportNum(meta["total"]) != 0 {
		t.Fatalf("list total = %v, want 0 (DB tidak berubah)", meta["total"])
	}
}

// @AC-6 TestInventoryManufacturerImport_TooManyRows — 5001 baris data → 400
// TOO_MANY_ROWS.
func TestInventoryManufacturerImport_TooManyRows(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp11", "081234630011")
	rows := [][]string{mfrImportHeader}
	for i := 0; i < 5001; i++ {
		rows = append(rows, mfrImportRow(fmt.Sprintf("MFR-8%04d", i), fmt.Sprintf("PT Banyak %04d", i)))
	}
	csvBytes := invCSV(t, rows)
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-validate", token, companyID, merchantID, csvBytes, "")
	if status != http.StatusBadRequest || mfrImportStr(out["error"]) != "TOO_MANY_ROWS" {
		t.Fatalf("expected 400 TOO_MANY_ROWS, got %d: %v", status, out)
	}
}

// @AC-40 TestInventoryManufacturerImport_TooLarge — berkas 10 MB + 1 byte →
// 400 file_too_large (csvMaxBytes); DB tidak berubah.
func TestInventoryManufacturerImport_TooLarge(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp12", "081234630012")
	big := bytes.Repeat([]byte("x"), 10<<20+1) // csvMaxBytes + 1
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-validate", token, companyID, merchantID, big, "")
	if status != http.StatusBadRequest || mfrImportStr(out["error"]) != "file_too_large" {
		t.Fatalf("expected 400 file_too_large, got %d: %v", status, out)
	}
	_, list := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers", token, companyID, merchantID, nil)
	meta, _ := list["meta"].(map[string]any)
	if mfrImportNum(meta["total"]) != 0 {
		t.Fatalf("list total = %v, want 0 (DB tidak berubah)", meta["total"])
	}
}

// @AC-40 TestInventoryManufacturerImport_UnknownCodeExistingName — pabrik
// MFR-0100 "PT Lama" ada; baris MFR-9999,"PT Lama" → validate NAME_EXISTS,
// existing==0; apply update → created 0, updated 0, kode pabrik lama utuh.
func TestInventoryManufacturerImport_UnknownCodeExistingName(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp13", "081234630013")
	id, code := mfrImportSeed(t, router, token, companyID, merchantID,
		map[string]any{"code": "MFR-0100", "name": "PT Unknown Lama"})
	row := mfrImportRow("MFR-9999", "PT Unknown Lama")
	csvBytes := invCSV(t, [][]string{mfrImportHeader, row})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-validate", token, companyID, merchantID, csvBytes, "")
	data, _ := out["data"].(map[string]any)
	if status != http.StatusOK || data == nil {
		t.Fatalf("validate expected 200, got %d: %v", status, out)
	}
	if mfrImportNum(data["existing"]) != 0 {
		t.Fatalf("existing = %v, want 0 (kode tak dikenal ≠ pabrik lama)", data["existing"])
	}
	failed := mfrImportFailed(t, out)
	if len(failed) != 1 || mfrImportStr(failed[0]["code"]) != "NAME_EXISTS" {
		t.Fatalf("failed = %v, want 1 entry NAME_EXISTS", failed)
	}
	status, out = mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "update")
	data, _ = out["data"].(map[string]any)
	if status != http.StatusOK || data == nil {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	if mfrImportNum(data["created"]) != 0 || mfrImportNum(data["updated"]) != 0 {
		t.Fatalf("apply = %v, want created 0 updated 0", data)
	}
	_, detail := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID, nil)
	d := mfrData(t, http.StatusOK, http.StatusOK, detail)
	if mfrImportStr(d["code"]) != code || code != "MFR-0100" {
		t.Fatalf("code after apply = %v, want MFR-0100 (utuh)", d["code"])
	}
}

// @AC-40 TestInventoryManufacturerImport_NameMatchWhenCodeEmpty — baris tanpa
// code dengan nama pabrik lama → mode update memperbarui pabrik itu (city
// menjadi "Baru"), kode tetap MFR-0100.
func TestInventoryManufacturerImport_NameMatchWhenCodeEmpty(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp14", "081234630014")
	id, code := mfrImportSeed(t, router, token, companyID, merchantID,
		map[string]any{"code": "MFR-0100", "name": "PT Name Match", "city": "Lama"})
	row := mfrImportRow("", "PT Name Match")
	row[3] = "Baru" // city
	csvBytes := invCSV(t, [][]string{mfrImportHeader, row})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "update")
	data, _ := out["data"].(map[string]any)
	if status != http.StatusOK || data == nil {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	if mfrImportNum(data["updated"]) != 1 || mfrImportNum(data["created"]) != 0 {
		t.Fatalf("apply = %v, want updated 1 created 0", data)
	}
	_, detail := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers/"+id, token, companyID, merchantID, nil)
	d := mfrData(t, http.StatusOK, http.StatusOK, detail)
	if mfrImportStr(d["city"]) != "Baru" || mfrImportStr(d["code"]) != "MFR-0100" {
		t.Fatalf("after update = city %v code %v, want Baru / MFR-0100", d["city"], d["code"])
	}
	_ = code
}

// @AC-4 TestInventoryManufacturerImport_DuplicateInFile — dua baris dengan
// `code` sama → KEDUANYA di `failed` dengan code == "DUPLICATE_IN_FILE"
// (plan-03.md:173); tidak ada baris yang ditulis.
func TestInventoryManufacturerImport_DuplicateInFile(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp18", "081234630018")
	csvBytes := invCSV(t, [][]string{
		mfrImportHeader,
		mfrImportRow("MFR-7501", "PT Duplikat Satu"),
		mfrImportRow("MFR-7501", "PT Duplikat Dua"), // kode sama dengan baris 2
	})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "")
	if status != http.StatusOK {
		t.Fatalf("apply expected 200, got %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if mfrImportNum(data["created"]) != 0 {
		t.Fatalf("created = %v, want 0 (kedua baris duplikat tidak ditulis)", data["created"])
	}
	failed := mfrImportFailed(t, out)
	if len(failed) != 2 {
		t.Fatalf("failed = %v, want 2 entries (keduanya gagal)", failed)
	}
	for i, f := range failed {
		if mfrImportStr(f["code"]) != "DUPLICATE_IN_FILE" || mfrImportStr(f["column"]) != "code" {
			t.Fatalf("failed[%d] = %v, want code DUPLICATE_IN_FILE / column code", i, f)
		}
	}
	if mfrImportNum(failed[0]["line"]) != 2 || mfrImportNum(failed[1]["line"]) != 3 {
		t.Fatalf("failed lines = %v/%v, want 2/3", failed[0]["line"], failed[1]["line"])
	}
	_, list := mfrReq(t, router, http.MethodGet, "/api/v1/inventory/manufacturers", token, companyID, merchantID, nil)
	meta, _ := list["meta"].(map[string]any)
	if mfrImportNum(meta["total"]) != 0 {
		t.Fatalf("list total = %v, want 0 (DB tidak berubah)", meta["total"])
	}
}

// @AC-5 TestInventoryManufacturerImport_ExportMatchesTemplate — header identik
// template, kolom terakhir baris nonaktif = false, X-Rows-Count benar, nama
// file master-pabrik-<stamp>.csv.
func TestInventoryManufacturerImport_ExportMatchesTemplate(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp15", "081234630015")
	mfrImportSeed(t, router, token, companyID, merchantID,
		map[string]any{"name": "PT Ekspor Nonaktif", "is_active": false})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/inventory/manufacturers/export.csv", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rc := rec.Header().Get("X-Rows-Count"); rc != "1" {
		t.Fatalf("X-Rows-Count = %q, want 1", rc)
	}
	cd := rec.Header().Get("Content-Disposition")
	if !regexp.MustCompile(`master-pabrik-\d{8}T\d{4}\.csv`).MatchString(cd) {
		t.Fatalf("content-disposition = %q, want master-pabrik-\\d{8}T\\d{4}.csv", cd)
	}
	records, err := csv.NewReader(rec.Body).ReadAll()
	if err != nil {
		t.Fatalf("parse export csv: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("export rows = %d, want 2 (header + 1 pabrik)", len(records))
	}
	if strings.Join(records[0], ",") != strings.Join(mfrImportHeader, ",") {
		t.Fatalf("export header = %v, want %v (identik template)", records[0], mfrImportHeader)
	}
	if records[1][len(records[1])-1] != "false" {
		t.Fatalf("last column = %q, want false (pabrik nonaktif)", records[1][len(records[1])-1])
	}
}

// @AC-2 TestInventoryManufacturerImport_ModeInvalid — mode=bogus → 400
// validation_failed dengan pesan kontrak.
func TestInventoryManufacturerImport_ModeInvalid(t *testing.T) {
	_, _, router, companyID, merchantID, token := mfrEnv(t, "mfrimp16", "081234630016")
	csvBytes := invCSV(t, [][]string{mfrImportHeader, mfrImportRow("MFR-7301", "PT Mode Salah")})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-validate", token, companyID, merchantID, csvBytes, "bogus")
	if status != http.StatusBadRequest || mfrImportStr(out["error"]) != "validation_failed" {
		t.Fatalf("expected 400 validation_failed, got %d: %v", status, out)
	}
}

// @AC Review focus — TestInventoryManufacturerImport_AccessLog: satu apply +
// satu ekspor → 2 baris core.access_log (resource inventory_manufacturers,
// action import/export).
func TestInventoryManufacturerImport_AccessLog(t *testing.T) {
	ctx, pool, router, companyID, merchantID, token := mfrEnv(t, "mfrimp17", "081234630017")
	csvBytes := invCSV(t, [][]string{mfrImportHeader, mfrImportRow("MFR-7401", "PT Audit")})
	status, out := mfrImportUpload(t, router, http.MethodPost, "/api/v1/inventory/manufacturers/import-apply", token, companyID, merchantID, csvBytes, "")
	if status != http.StatusOK || mfrImportNum(out["data"].(map[string]any)["created"]) != 1 {
		t.Fatalf("apply expected 200 created 1, got %d: %v", status, out)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/inventory/manufacturers/export.csv", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export expected 200, got %d", rec.Code)
	}
	var n int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM core.access_log WHERE resource = 'inventory_manufacturers' AND action IN ('import','export')",
	).Scan(&n); err != nil {
		t.Fatalf("count access_log: %v", err)
	}
	if n != 2 {
		t.Fatalf("access_log rows = %d, want 2 (import + export)", n)
	}
}
