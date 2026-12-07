//go:build integration

package server

// Integration tests for the shortage/ack/scan endpoints (plan
// 2026-12-05-gudang-p3-api-alur-baru Task 4, spec
// 2026-12-05-gudang-menu-review-design §4.2 D9, §5.4, §5.5-H). Fixture reuse:
// mreqEnv* helpers (material_request_test.go, package server). Route wiring
// per Task 6 belum ada di server.go, so the tests mount the new registrars on
// a dedicated engine (pattern: setupConsentEnv in person_consent_test.go) and
// seed via the real NewRouter endpoints.

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/yogisaka/nexqia-api/internal/auth"
)

type outageEnv struct {
	*mreqEnv
	router *gin.Engine
}

func setupOutageEnv(t *testing.T, ctx context.Context, label string) *outageEnv {
	t.Helper()
	e := mreqEnvSeed(t, ctx, label)
	router := gin.New()
	v1 := router.Group("/api/v1")
	protected := v1.Group("", TenantMiddleware(e.pool), AuthMiddleware(stockTestConfig().JWTSecret))
	RegisterStockOutageRoutes(protected)
	RegisterBarcodeScanRoutes(protected)
	return &outageEnv{mreqEnv: e, router: router}
}

// outageMakeConsumable flips is_consumable on the seeded items — the
// material-request create gate (requireConsumable) rejects non-BHP items.
func outageMakeConsumable(t *testing.T, ctx context.Context, e *mreqEnv, itemIDs ...string) {
	t.Helper()
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	for _, id := range itemIDs {
		if _, err := tx.Exec(ctx, `UPDATE inventory.item SET is_consumable = true WHERE id = $1::uuid`, id); err != nil {
			t.Fatalf("set is_consumable: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit consumable seed: %v", err)
	}
}

// outageSeedRequest seeds one material request and returns its id.
func outageSeedRequest(t *testing.T, ctx context.Context, e *mreqEnv, siID, itemID, unitID, visit string) string {
	t.Helper()
	outageMakeConsumable(t, ctx, e, itemID)
	_, procID := mreqSeedProcedure(t, ctx, e, siID, visit)
	code, out := mreqCreateRequest(t, e, procID, itemID, unitID, "2")
	if code != http.StatusCreated {
		t.Fatalf("create material request expected 201, got %d: %v", code, out)
	}
	return mreqFirstID(t, out)
}

// TestScanResolveParseGS1 — unit test of the exported GS1 parser (kontrak
// Task 4: nama persis; AI 01 GTIN 14, AI 10 lot sampai AI berikutnya,
// AI 17 YYMMDD → YYYY-MM-DD; non-GS1 → err).
func TestScanResolveParseGS1(t *testing.T) {
	cases := []struct {
		code string
		gtin string
		lot  string
		exp  string
		gs1  bool
	}{
		// "01" + GTIN "08801234567890" + stray "1" (unparsed) + AI 10 lot
		// "B2405" + AI 17 "280227" = 2028-02-27.
		{"0108801234567890110B240517280227", "08801234567890", "B2405", "2028-02-27", true},
		// Bukan GS1 → fallback internal barcode.
		{"ABC-123", "", "", "", false},
	}
	for _, tc := range cases {
		gtin, lot, exp, err := ParseGS1(tc.code)
		if tc.gs1 {
			if err != nil {
				t.Fatalf("ParseGS1(%s) unexpected error: %v", tc.code, err)
			}
			if gtin != tc.gtin || lot != tc.lot || exp != tc.exp {
				t.Fatalf("ParseGS1(%s) = (%s,%s,%s), want (%s,%s,%s)", tc.code, gtin, lot, exp, tc.gtin, tc.lot, tc.exp)
			}
		} else if err == nil {
			t.Fatalf("ParseGS1(%s) expected non-GS1 error, got gtin=%s lot=%s exp=%s", tc.code, gtin, lot, exp)
		}
	}
}

// TestStockOutageCreateAndList — shortage tercatat untuk request bahan milik
// merchant yang sama (cross-merchant → 404 NOT_FOUND via RLS) dan 403 tanpa
// izin prepare (Review focus 3); list = envelope paginasi.
func TestStockOutageCreateAndList(t *testing.T) {
	ctx := context.Background()
	e := setupOutageEnv(t, ctx, "outage")
	si, itemA, _, unitA, _ := mreqSeedKit(t, ctx, e.mreqEnv, "drug", "material")
	reqID := outageSeedRequest(t, ctx, e.mreqEnv, si, itemA, unitA, "OUT1")

	path := "/api/v1/merchants/" + e.merchantID + "/material-requests/" + reqID + "/shortage"
	rec, out := mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{
		"item_id": itemA, "requested_qty": "5", "available_qty": "0", "reason": "Stok kosong",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("shortage expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	data, _ := out["data"].(map[string]any)
	if id, _ := data["id"].(string); id == "" {
		t.Fatalf("missing outage id: %v", out)
	}

	// List envelope: satu baris open dengan kolom utama.
	listPath := "/api/v1/merchants/" + e.merchantID + "/stock/outages?status=open"
	rec, out = mreqDo(t, e.router, http.MethodGet, listPath, e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list outages expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("expected 1 outage row, got %d: %s", len(rows), rec.Body.String())
	}
	meta, _ := out["meta"].(map[string]any)
	if total, _ := meta["total"].(float64); total != 1 {
		t.Fatalf("expected meta.total 1, got %v", meta)
	}
	row, _ := rows[0].(map[string]any)
	if row["item_id"] != itemA || row["status"] != "open" || row["reason"] != "Stok kosong" {
		t.Fatalf("unexpected outage row: %v", row)
	}
	if name, _ := row["item_name"].(string); name == "" {
		t.Fatalf("missing item_name: %v", row)
	}

	// Tanpa izin prepare → 403 (role tanpa permission).
	restrictedUserID := mreqSeedNoPermUser(t, ctx, e.pool, e.companyID, e.merchantID, "outage.noperm")
	restrictedToken, err := auth.GenerateToken(stockTestConfig().JWTSecret, restrictedUserID, e.companyID, e.merchantID, "", "outage.noperm", "outage-device", time.Hour)
	if err != nil {
		t.Fatalf("generate restricted token: %v", err)
	}
	rec, _ = mreqDo(t, e.router, http.MethodPost, path, restrictedToken, e.companyID, e.merchantID, map[string]any{
		"item_id": itemA, "requested_qty": "1", "available_qty": "0", "reason": "x",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("shortage without inventory.stock.prepare expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Request milik merchant lain → 404 NOT_FOUND (RLS menyembunyikan).
	e2 := setupOutageEnv(t, ctx, "outage2")
	si2, item2, _, unit2, _ := mreqSeedKit(t, ctx, e2.mreqEnv, "drug", "material")
	reqID2 := outageSeedRequest(t, ctx, e2.mreqEnv, si2, item2, unit2, "OUT2")
	foreignPath := "/api/v1/merchants/" + e.merchantID + "/material-requests/" + reqID2 + "/shortage"
	rec, out = mreqDo(t, e.router, http.MethodPost, foreignPath, e.token, e.companyID, e.merchantID, map[string]any{
		"item_id": itemA, "requested_qty": "1", "available_qty": "0", "reason": "x",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-merchant shortage expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if errCode, _ := out["error"].(string); errCode != "NOT_FOUND" {
		t.Fatalf("expected error NOT_FOUND, got %v", out)
	}
}

// TestStockOutageFieldErrors — validasi per field (D9): alasan kosong dan
// requested_qty <= 0 memuat kunci fields yang sesuai.
func TestStockOutageFieldErrors(t *testing.T) {
	ctx := context.Background()
	e := setupOutageEnv(t, ctx, "outagef")
	si, itemA, _, unitA, _ := mreqSeedKit(t, ctx, e.mreqEnv, "drug", "material")
	reqID := outageSeedRequest(t, ctx, e.mreqEnv, si, itemA, unitA, "OUTF")

	path := "/api/v1/merchants/" + e.merchantID + "/material-requests/" + reqID + "/shortage"
	rec, out := mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{
		"item_id": itemA, "requested_qty": "1", "available_qty": "0", "reason": "",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty reason expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	fields, _ := out["fields"].(map[string]any)
	if fields["reason"] != "Alasan wajib diisi" {
		t.Fatalf("expected fields.reason 'Alasan wajib diisi', got %v", out)
	}

	rec, out = mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{
		"item_id": itemA, "requested_qty": "0", "available_qty": "0", "reason": "Ada",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("requested_qty 0 expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	fields, _ = out["fields"].(map[string]any)
	if fields["requested_qty"] != "Jumlah diminta harus lebih dari 0" {
		t.Fatalf("expected fields.requested_qty message, got %v", out)
	}
}

// TestFridgeTempLogAck — ack insert-only idempoten (Review focus 4): ack
// kedua 200 TANPA insert baru (fridge_temp_log_ack direvoke UPDATE/DELETE).
func TestFridgeTempLogAck(t *testing.T) {
	ctx := context.Background()
	e := setupOutageEnv(t, ctx, "ack")
	// Seed via endpoint existing (NewRouter): fridge + satu reading di luar
	// rentang +2..+8 (excursion).
	rec, out := mreqDo(t, e.mreqEnv.router, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/fridges", e.token, e.companyID, e.merchantID, map[string]any{
		"name": "Kulkas Uji Ack", "location_id": e.pharmacyID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create fridge expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	fridge, _ := out["data"].(map[string]any)
	fridgeID, _ := fridge["id"].(string)
	rec, out = mreqDo(t, e.mreqEnv.router, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/fridge-temp-logs", e.token, e.companyID, e.merchantID, map[string]any{
		"fridge_id": fridgeID, "temperature": "9.5",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create temp log expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	logData, _ := out["data"].(map[string]any)
	logID, _ := logData["id"].(string)

	ackPath := "/api/v1/merchants/" + e.merchantID + "/fridge-temp-logs/" + logID + "/ack"
	rec, out = mreqDo(t, e.router, http.MethodPost, ackPath, e.token, e.companyID, e.merchantID, map[string]any{"note": "Sudah dicek"})
	if rec.Code != http.StatusOK {
		t.Fatalf("ack expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	data, _ := out["data"].(map[string]any)
	if data["acknowledged"] != true {
		t.Fatalf("expected acknowledged true, got %v", out)
	}

	// Ack kedua → 200 tanpa insert baru (masih 1 baris, note pertama).
	rec, _ = mreqDo(t, e.router, http.MethodPost, ackPath, e.token, e.companyID, e.merchantID, map[string]any{"note": "Dobel"})
	if rec.Code != http.StatusOK {
		t.Fatalf("second ack expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	var count int
	var note *string
	if err := tx.QueryRow(ctx, `
		SELECT count(*), (SELECT note FROM inventory.fridge_temp_log_ack LIMIT 1)
		FROM inventory.fridge_temp_log_ack WHERE log_id = $1::uuid`, logID).Scan(&count, &note); err != nil {
		t.Fatalf("count ack rows: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit ack verify: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 ack row (insert-only idempotent), got %d", count)
	}
	if note == nil || *note != "Sudah dicek" {
		t.Fatalf("expected first ack note preserved, got %v", note)
	}

	// Log milik merchant lain / tidak ada → 404.
	rec, _ = mreqDo(t, e.router, http.MethodPost,
		"/api/v1/merchants/"+e.merchantID+"/fridge-temp-logs/00000000-0000-0000-0000-000000000000/ack",
		e.token, e.companyID, e.merchantID, map[string]any{"note": "x"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("ack unknown log expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestScanResolve — GS1 (Review focus 2): kode `0108…280227` → item dari
// barcode kind 'gs1', lot B2405, exp 2028-02-27; barcode internal cocok
// langsung; kode tak dikenal → 404 BARCODE_UNKNOWN; code kosong → 400.
func TestScanResolve(t *testing.T) {
	ctx := context.Background()
	e := setupOutageEnv(t, ctx, "scan")
	_, itemA, itemB, _, _ := mreqSeedKit(t, ctx, e.mreqEnv, "material", "material")

	tx := stockRuntimeTx(t, ctx, e.pool, e.companyID, e.merchantID)
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.item_barcode (company_id, merchant_id, item_id, barcode, kind)
		VALUES ($1,$2,$3,'08801234567890','gs1'), ($1,$2,$4,'INT-BARCODE-1','internal')`,
		e.companyID, e.merchantID, itemA, itemB); err != nil {
		t.Fatalf("seed barcodes: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit barcode seed: %v", err)
	}

	path := "/api/v1/merchants/" + e.merchantID + "/scan/resolve"
	rec, out := mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{
		"code": "0108801234567890110B240517280227",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("scan GS1 expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	data, _ := out["data"].(map[string]any)
	if data["match"] != true || data["item_id"] != itemA {
		t.Fatalf("unexpected GS1 resolve: %v", out)
	}
	if data["lot"] != "B2405" || data["exp_date"] != "2028-02-27" {
		t.Fatalf("unexpected GS1 lot/exp: %v", data)
	}
	if _, ok := data["unparsed"]; !ok {
		t.Fatalf("missing unparsed key: %v", data)
	}

	rec, out = mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{"code": "INT-BARCODE-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("scan internal expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	data, _ = out["data"].(map[string]any)
	if data["item_id"] != itemB || data["item_code"] == "" || data["item_name"] == "" {
		t.Fatalf("unexpected internal resolve: %v", out)
	}

	// Bare GTIN tanpa AI(01): parser gagal → jalur internal; row kind='gs1'
	// yang sama TIDAK boleh ter-resolve → 404 BARCODE_UNKNOWN.
	rec, out = mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{"code": "08801234567890"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bare GTIN expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if errCode, _ := out["error"].(string); errCode != "BARCODE_UNKNOWN" {
		t.Fatalf("bare GTIN expected BARCODE_UNKNOWN, got %v", out)
	}

	rec, out = mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{"code": "ZZZ-UNKNOWN"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown barcode expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if errCode, _ := out["error"].(string); errCode != "BARCODE_UNKNOWN" {
		t.Fatalf("expected BARCODE_UNKNOWN, got %v", out)
	}

	rec, _ = mreqDo(t, e.router, http.MethodPost, path, e.token, e.companyID, e.merchantID, map[string]any{"code": ""})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty code expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}
