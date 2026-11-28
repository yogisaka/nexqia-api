//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yogisaka/nexqia-api/internal/auth"
)

// TestExportPricesCsv, TestImportPricesPartial, TestImportPricesIdempotent and
// TestImportPricesValidation cover Task 5 of plan
// 2026-11-27-tariff-redesign-api (spec 2026-11-27-tariff-redesign-design
// §4.7/§4.8): the prices CSV export and the multipart CSV import.

// ioGet performs an authenticated GET and returns the raw recorder (CSV body).
func ioGet(t *testing.T, env *qeEnv, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+env.token)
	req.Header.Set("X-Company-ID", env.companyID)
	req.Header.Set("X-Merchant-ID", env.merchantID)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	return rec
}

// ioImport posts a multipart import request and returns (status, body map).
func ioImport(t *testing.T, env *qeEnv, token, companyID, merchantID, listID, effectiveFrom string, csv []byte) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "prices.csv")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(csv); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if effectiveFrom != "" {
		if err := mw.WriteField("effective_from", effectiveFrom); err != nil {
			t.Fatalf("write field: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/price-lists/"+listID+"/prices-import", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestExportPricesCsv — the export matches the §4.7 header, one row per live
// component (nominal as decimal string, berlaku_mulai of the live version)
// and the attachment filename prices-<kode>-<yyyymmdd>.csv.
func TestExportPricesCsv(t *testing.T) {
	env := plNewEnv(t, "exp")
	listID, _, _, _ := plSeedPricedBase(t, env, "exp")

	rec := ioGet(t, env, "/api/v1/price-lists/"+listID+"/prices-export.csv")
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		t.Fatalf("content-type = %q, want text/csv; charset=utf-8", ct)
	}
	y, m, d := time.Now().In(mustLoc(plTZ)).Date()
	wantDisp := `attachment; filename="prices-exp-` + time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Format("20060102") + `.csv"`
	if got := rec.Header().Get("Content-Disposition"); got != wantDisp {
		t.Fatalf("disposition = %q, want %q", got, wantDisp)
	}
	lines := strings.Split(strings.TrimRight(rec.Body.String(), "\n"), "\n")
	// Header exactly as §4.7, then 2 rows (SAR 60000.00, MED 40000.00).
	if lines[0] != "kode;nama;kategori;komponen;nominal;berlaku_mulai" {
		t.Fatalf("header = %q, want the §4.7 header", lines[0])
	}
	if len(lines) != 3 {
		t.Fatalf("rows = %d (%v), want 2", len(lines)-1, lines)
	}
	today := plToday(env, 0)
	sawSAR, sawMED := false, false
	for _, ln := range lines[1:] {
		parts := strings.Split(ln, ";")
		if len(parts) != 6 {
			t.Fatalf("row %q, want 6 columns", ln)
		}
		if parts[0] != "exp-item" || parts[2] != "procedure" || parts[5] != today {
			t.Fatalf("row = %q, want kode exp-item, procedure, %s", ln, today)
		}
		if parts[3] == "exp-SAR" && parts[4] == "60000.00" {
			sawSAR = true
		}
		if parts[3] == "exp-MED" && parts[4] == "40000.00" {
			sawMED = true
		}
	}
	if !sawSAR || !sawMED {
		t.Fatalf("missing SAR/MED rows in %v", lines)
	}
}

// TestImportPricesPartial — a valid line is applied while a bad line lands in
// failed with the exact §4.8 reason and is not written.
func TestImportPricesPartial(t *testing.T) {
	env := plNewEnv(t, "impp")
	listID, itemID, _, _ := plSeedPricedBase(t, env, "impp")
	tomorrow := plToday(env, 1)
	csv := []byte("kode;komponen;nominal\n" +
		"impp-item;impp-MED;45000.00\n" +
		"NOPE-9;impp-SAR;1000.00\n")
	status, out := ioImport(t, env, env.token, env.companyID, env.merchantID, listID, tomorrow, csv)
	if status != http.StatusOK {
		t.Fatalf("import = %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	if data["valid"] != float64(1) || data["applied"] != float64(1) || data["unchanged"] != float64(0) {
		t.Fatalf("counts = %v, want valid 1 applied 1 unchanged 0", data)
	}
	failed, _ := data["failed"].([]any)
	if len(failed) != 1 {
		t.Fatalf("failed = %v, want 1 entry", failed)
	}
	f := failed[0].(map[string]any)
	if f["line"] != float64(3) || f["code"] != "NOPE-9" ||
		f["reason"] != "3. Layanan NOPE-9 tidak ditemukan — buat dulu di tab Layanan" {
		t.Fatalf("failed entry = %v, want line 3 NOPE-9 exact §4.8 reason", f)
	}
	// The valid line was written: import replaces the item's version with the
	// target component map (only MED), so tomorrow resolves 45000.00 manual.
	res := plResolveData(t, env, listID, itemID, tomorrow)
	if res["source"] != "manual" || res["total"] != "45000.00" {
		t.Fatalf("resolve at %s = %v, want manual 45000.00", tomorrow, res)
	}
}

// TestImportPricesIdempotent — re-importing the same file marks the item
// unchanged and writes nothing.
func TestImportPricesIdempotent(t *testing.T) {
	env := plNewEnv(t, "impi")
	listID, _, _, _ := plSeedPricedBase(t, env, "impi")
	tomorrow := plToday(env, 1)
	// First import creates the version for a brand-new item code.
	itemID := plCreateItem(t, env, "impi-new", "procedure")
	csv := []byte("kode;komponen;nominal\nimpi-new;impi-SAR;61000.00\n")
	status, out := ioImport(t, env, env.token, env.companyID, env.merchantID, listID, tomorrow, csv)
	if status != http.StatusOK {
		t.Fatalf("import 1 = %d: %v", status, out)
	}
	data := out["data"].(map[string]any)
	if data["applied"] != float64(1) || data["unchanged"] != float64(0) {
		t.Fatalf("first import = %v, want applied 1 unchanged 0", data)
	}
	// Re-import: identical target → unchanged, zero writes.
	status, out = ioImport(t, env, env.token, env.companyID, env.merchantID, listID, tomorrow, csv)
	if status != http.StatusOK {
		t.Fatalf("import 2 = %d: %v", status, out)
	}
	data = out["data"].(map[string]any)
	if data["applied"] != float64(0) || data["unchanged"] != float64(1) {
		t.Fatalf("re-import = %v, want applied 0 unchanged 1", data)
	}
	res := plResolveData(t, env, listID, itemID, tomorrow)
	if res["total"] != "61000.00" {
		t.Fatalf("resolve = %v, want 61000.00", res)
	}
}

// TestImportPricesDuplicateRows — a repeated (kode, komponen) pair in-file:
// the first occurrence stays valid and is written once, later duplicates land
// in failed with the exact reason (spec §4.8, review temuan A6).
func TestImportPricesDuplicateRows(t *testing.T) {
	env := plNewEnv(t, "impd")
	listID, itemID, _, _ := plSeedPricedBase(t, env, "impd")
	tomorrow := plToday(env, 1)
	csv := []byte("kode;komponen;nominal\n" +
		"impd-item;impd-SAR;62000.00\n" +
		"impd-item;impd-SAR;62000.00\n" +
		"impd-item;impd-SAR;63000.00\n")
	status, out := ioImport(t, env, env.token, env.companyID, env.merchantID, listID, tomorrow, csv)
	if status != http.StatusOK {
		t.Fatalf("import = %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		t.Fatalf("missing data: %v", out)
	}
	// 3 data lines: line 2 unique → valid; lines 3 and 4 duplicate it → failed.
	if data["valid"] != float64(1) || data["applied"] != float64(1) {
		t.Fatalf("counts = %v, want valid 1 applied 1 (duplicate written once)", data)
	}
	failed, _ := data["failed"].([]any)
	if len(failed) != 2 {
		t.Fatalf("failed = %v, want 2 entries", failed)
	}
	for idx, wantLine := range []float64{3, 4} {
		f := failed[idx].(map[string]any)
		if f["line"] != wantLine || f["code"] != "impd-item" ||
			f["reason"] != "kode dan komponen duplikat di file" {
			t.Fatalf("failed[%d] = %v, want line %v impd-item exact duplicate reason", idx, f, wantLine)
		}
	}
	// Only the first occurrence was written: 62000.00, one write.
	res := plResolveData(t, env, listID, itemID, tomorrow)
	if res["source"] != "manual" || res["total"] != "62000.00" {
		t.Fatalf("resolve at %s = %v, want manual 62000.00", tomorrow, res)
	}
}

// TestImportPricesValidation — 2 MB cap, exact header, no past effective_from,
// and 403 without core.tariff.manage.
func TestImportPricesValidation(t *testing.T) {
	ctx := context.Background()
	env := plNewEnv(t, "impv")
	listID, _, _, _ := plSeedPricedBase(t, env, "impv")
	yesterday := plToday(env, -1)

	// 3 MB body → 400 "file melebihi 2 MB".
	big := bytes.Repeat([]byte("a;b;1\n"), 3<<20/6+1)
	status, out := ioImport(t, env, env.token, env.companyID, env.merchantID, listID, plToday(env, 0), big)
	if status != http.StatusBadRequest || plErrorMsg(out) != "file melebihi 2 MB" {
		t.Fatalf("oversize = %d %v, want 400 file melebihi 2 MB", status, out)
	}

	// Wrong header → 400 exact message.
	status, out = ioImport(t, env, env.token, env.companyID, env.merchantID, listID, plToday(env, 0),
		[]byte("kode;component;nominal\nimpv-item;impv-SAR;1.00\n"))
	if status != http.StatusBadRequest || plErrorMsg(out) != "header CSV harus: kode;komponen;nominal" {
		t.Fatalf("bad header = %d %v, want 400 exact message", status, out)
	}

	// effective_from in the past (merchant zone) → 400 exact message.
	status, out = ioImport(t, env, env.token, env.companyID, env.merchantID, listID, yesterday,
		[]byte("kode;komponen;nominal\nimpv-item;impv-SAR;1.00\n"))
	if status != http.StatusBadRequest || plErrorMsg(out) != "tanggal berlaku harus hari ini atau setelahnya" {
		t.Fatalf("past date = %d %v, want 400 exact message", status, out)
	}

	// 403 without core.tariff.manage (pola tariff_redesign_test.go).
	restrictedUserID := "7c7c7c7c-7c7c-7c7c-7c7c-7c7c7c7c7c7c"
	roleID := "7d7d7d7d-7d7d-7d7d-7d7d-7d7d7d7d7d7d"
	if _, err := env.pool.Exec(ctx, "INSERT INTO core.role (id, company_id, name) VALUES ($1, $2, 'No Impv')", roleID, env.companyID); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	passwordHash, err := testHasher().Hash(ctx, "correct-horse")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if _, err := env.pool.Exec(ctx, "INSERT INTO core.app_user (id, company_id, username, password_hash, is_active) VALUES ($1, $2, 'io.noperm', $3, true)", restrictedUserID, env.companyID, passwordHash); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := env.pool.Exec(ctx, "INSERT INTO core.user_merchant_role (user_id, merchant_id, role_id) VALUES ($1, $2, $3)", restrictedUserID, env.merchantID, roleID); err != nil {
		t.Fatalf("seed user_merchant_role: %v", err)
	}
	restrictedToken, err := auth.GenerateToken(testJWTSecret, restrictedUserID, env.companyID, env.merchantID, "", "io-noperm", "io-noperm-device", time.Hour)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	status, out = ioImport(t, env, restrictedToken, env.companyID, env.merchantID, listID, plToday(env, 0),
		[]byte("kode;komponen;nominal\nimpv-item;impv-SAR;1.00\n"))
	if status != http.StatusForbidden {
		t.Fatalf("import without permission = %d, want 403: %v", status, out)
	}
}
