//go:build integration

package server_test

// document_attachments_test.go — lampiran dokumen generik (plan
// 2026-12-10-inventory-dokumen-bukti plan-02 Task 6, spec §T D-B + tabel izin
// D-E, E6–E8): unggah/daftar/unduh/hapus pada IMT, retur supplier, dan aturan
// izin/hapusnya.

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/yogisaka/nexqia-api/internal/auth"
	"github.com/yogisaka/nexqia-api/internal/server"
)

// daMultipart sends a multipart/form-data request with an explicit token and
// active merchant (untuk konteks penerima IMT — merchant B).
func daMultipart(t *testing.T, router *gin.Engine, method, path, token, companyID, merchantID, filename string, content []byte) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("multipart form file: %v", err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatalf("multipart write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Company-ID", companyID)
	req.Header.Set("X-Merchant-ID", merchantID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

// daRequest sends a plain (JSON-less) request with an explicit token and
// active merchant; decodes the response body.
func daRequest(t *testing.T, router *gin.Engine, method, path, token, companyID, merchantID string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec := accountRequest(router, method, path, token, companyID, merchantID, nil)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

// daPermToken seeds one user with a fresh role holding exactly perms at the
// env's merchant and returns a bearer token (pola inventory_pricing_test.go).
func daPermToken(t *testing.T, e *grEnv, label string, perms ...string) string {
	t.Helper()
	roleID := uuid.NewString()
	userID := uuid.NewString()
	if _, err := e.pool.Exec(e.ctx, "INSERT INTO core.role (id, company_id, name) VALUES ($1, $2, $3)",
		roleID, e.companyID, "DocAttach "+label); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	for _, code := range perms {
		if _, err := e.pool.Exec(e.ctx, `INSERT INTO core.role_permission (role_id, permission_id)
			SELECT $1, id FROM core.permission WHERE code = $2`, roleID, code); err != nil {
			t.Fatalf("seed role_permission %s: %v", code, err)
		}
	}
	passwordHash, err := testHasher().Hash(e.ctx, "correct-horse")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO core.app_user (id, company_id, username, password_hash, is_active)
		VALUES ($1, $2, $3, $4, true)`, userID, e.companyID, "da."+label, passwordHash); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := e.pool.Exec(e.ctx, "INSERT INTO core.user_merchant_role (user_id, merchant_id, role_id) VALUES ($1, $2, $3)",
		userID, e.merchantID, roleID); err != nil {
		t.Fatalf("seed user_merchant_role: %v", err)
	}
	token, err := auth.GenerateToken(testJWTSecret, userID, e.companyID, e.merchantID, "", "da."+label, "da-"+label+"-device", time.Hour)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	return token
}

// docLiftRateLimit replaces the env router with one whose per-user API rate
// limit is lifted — these tests chain >20 requests with one token
// (pola stock_out_test.go / dnNewEnv).
func docLiftRateLimit(t *testing.T, e *grEnv) {
	t.Helper()
	cfg := testConfig()
	cfg.RateLimitAPITokensPerMinute = 6000
	cfg.RateLimitAPIBurst = 1000
	e.router = server.NewRouter(e.pool, newTestRedisClient(t, context.Background()), cfg)
}

// daCreateIMTDraft creates a draft inter-merchant transfer (tanpa /send) and
// returns its id.
func daCreateIMTDraft(t *testing.T, e *grEnv, merchantB, locB, itemID, lotID string) string {
	t.Helper()
	status, out := grRequest(t, e, http.MethodPost, "/api/v1/merchants/"+e.merchantID+"/inter-merchant-transfers",
		map[string]any{
			"to_merchant_id": merchantB, "from_location_id": e.locationID, "to_location_id": locB,
			"lines": []map[string]any{{
				"item_id": itemID, "lot_id": lotID, "source": "purchase",
				"status": "available", "base_qty": "2",
			}},
		})
	if status != http.StatusCreated {
		t.Fatalf("create draft IMT expected 201, got %d: %v", status, out)
	}
	doc := out["data"].(map[string]any)
	if doc["status"] != "draft" {
		t.Fatalf("expected draft, got %v", doc)
	}
	return doc["id"].(string)
}

// daReturnFixture seeds supplier + one received lot + a supplier-return draft;
// returns the return id.
func daReturnFixture(t *testing.T, e *grEnv, label string) string {
	t.Helper()
	supplierID := grCreateSupplier(t, e, "SUP-DA-"+label)
	itemID, unitRowID := grItem(t, e, "DA-"+label, nil)
	receipt := grPostAndAssert(t, e, grDraftBody(e, supplierID, itemID, unitRowID, nil))
	lotID := receipt["lines"].([]any)[0].(map[string]any)["lot_id"].(string)
	status, out, id := soCreateReturn(t, e, supplierID, itemID, lotID, "1", nil)
	if status != http.StatusCreated || id == "" {
		t.Fatalf("create return expected 201, got %d: %v", status, out)
	}
	return id
}

// docAttachmentBase is the generic attachment URL prefix for one owner doc.
func docAttachmentBase(merchantID, ownerType, ownerID string) string {
	return "/api/v1/merchants/" + merchantID + "/document-attachments/" + ownerType + "/" + ownerID
}

var docTestPDF = []byte("%PDF-1.4\n%dokumen bukti fisik\n")

// TestDocumentAttachments — (a) unggah PDF pada IMT draft → list 1, unduh 200
// + isi sama, hapus → list 0; (b) 6 MB → 400 INVALID_FILE, text/plain → 400;
// (c) ownerType tidak dikenal → 404; (h) list + attachment_count konsisten
// bagi pengirim dan penerima.
func TestDocumentAttachments(t *testing.T) {
	server.SetGoodsReceiptAttachmentStore(newFakeObjectStorage(10 << 20))
	e, merchantB, locB, itemID, lotID, cookie := soIMTSeed(t, "docatt", "081234620120")
	docLiftRateLimit(t, e)
	tokenB := soTokenFor(t, e, cookie, merchantB)
	id := daCreateIMTDraft(t, e, merchantB, locB, itemID, lotID)
	base := docAttachmentBase(e.merchantID, "inter_merchant_transfer", id)

	// (a) unggah PDF (pengirim, merchant from, status draft).
	rec, out := daMultipart(t, e.router, http.MethodPost, base, e.token, e.companyID, e.merchantID, "bukti.pdf", docTestPDF)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload expected 201, got %d: %v", rec.Code, out)
	}
	status, out := grRequest(t, e, http.MethodGet, base, nil)
	if status != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %v", status, out)
	}
	data, _ := out["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("list expected 1 attachment, got %d: %v", len(data), out)
	}
	att := data[0].(map[string]any)
	for _, k := range []string{"media_id", "file_name", "mime", "size", "uploaded_by_name", "created_at"} {
		if _, ok := att[k]; !ok {
			t.Fatalf("attachment missing key %q: %v", k, att)
		}
	}
	if att["mime"] != "application/pdf" || att["file_name"] != "bukti.pdf" {
		t.Fatalf("attachment meta = %v", att)
	}
	mediaID, _ := att["media_id"].(string)

	rec = accountRequest(e.router, http.MethodGet, base+"/"+mediaID+"/content",
		e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), docTestPDF) {
		t.Fatalf("download expected 200 + isi sama, got %d", rec.Code)
	}

	// (c) ownerType di luar whitelist → 404.
	status, _ = grRequest(t, e, http.MethodGet,
		docAttachmentBase(e.merchantID, "tidak_ada", id), nil)
	if status != http.StatusNotFound {
		t.Fatalf("unknown ownerType expected 404, got %d", status)
	}

	// (b) 6 MB → 400 INVALID_FILE; text/plain → 400 INVALID_FILE.
	big := make([]byte, 6<<20)
	rec, out = daMultipart(t, e.router, http.MethodPost, base, e.token, e.companyID, e.merchantID, "gede.bin", big)
	if rec.Code != http.StatusBadRequest || out["error"] != "INVALID_FILE" {
		t.Fatalf("6 MB expected 400 INVALID_FILE, got %d: %v", rec.Code, out)
	}
	rec, out = daMultipart(t, e.router, http.MethodPost, base, e.token, e.companyID, e.merchantID, "catatan.txt", []byte("plain text"))
	if rec.Code != http.StatusBadRequest || out["error"] != "INVALID_FILE" {
		t.Fatalf("text/plain expected 400 INVALID_FILE, got %d: %v", rec.Code, out)
	}

	// (h) list terlihat KEDUA pihak: unggah pada IMT sent (manage di from),
	// lalu list sebagai penerima memuat baris yang sama.
	sent, outSent, sentID := soSendIMT(t, e, merchantB, locB, itemID, lotID, "1")
	if sent != http.StatusOK {
		t.Fatalf("send expected 200, got %d: %v", sent, outSent)
	}
	sentBase := docAttachmentBase(e.merchantID, "inter_merchant_transfer", sentID)
	rec, out = daMultipart(t, e.router, http.MethodPost, sentBase, e.token, e.companyID, e.merchantID, "kiriman.pdf", docTestPDF)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload as sender expected 201, got %d: %v", rec.Code, out)
	}
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodGet, sentBase, nil)
	if status != http.StatusOK {
		t.Fatalf("list as receiver expected 200, got %d: %v", status, out)
	}
	dataB, _ := out["data"].([]any)
	if len(dataB) != 1 || dataB[0].(map[string]any)["media_id"] != mediaID {
		t.Fatalf("receiver list = %v, want 1 row media_id %s", dataB, mediaID)
	}
	status, out = soRequestAs(t, e, tokenB, merchantB, http.MethodGet, "/api/v1/inter-merchant-transfers/"+sentID, nil)
	if status != http.StatusOK {
		t.Fatalf("detail as receiver expected 200, got %d: %v", status, out)
	}
	countB := out["data"].(map[string]any)["attachment_count"]
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/inter-merchant-transfers/"+sentID, nil)
	if status != http.StatusOK {
		t.Fatalf("detail as sender expected 200, got %d: %v", status, out)
	}
	countA := out["data"].(map[string]any)["attachment_count"]
	if countA != countB {
		t.Fatalf("attachment_count mismatch: sender %v vs receiver %v", countA, countB)
	}

	// (a lanjutan) hapus → list 0 (pengunggah boleh menghapus miliknya).
	status, out = grRequest(t, e, http.MethodDelete, base+"/"+mediaID, nil)
	if status != http.StatusOK {
		t.Fatalf("delete expected 200, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodGet, base, nil)
	data, _ = out["data"].([]any)
	if len(data) != 0 {
		t.Fatalf("list after delete expected 0, got %d: %v", len(data), out)
	}
}

// TestDocumentAttachmentsRules — aturan izin D-E: (d) IMT received — pengirim
// 403, penerima 200; (e) pengguna lain hapus lampiran pengunggah pada retur
// posted → 409 INVALID_STATE; (f) tanpa izin baca → 403; (i) user hanya view
// menghapus lampiran pada IMT draft → 403.
func TestDocumentAttachmentsRules(t *testing.T) {
	server.SetGoodsReceiptAttachmentStore(newFakeObjectStorage(10 << 20))

	// (d) IMT received: pengirim (manage di from) ditolak, penerima boleh.
	e, merchantB, locB, itemID, lotID, cookie := soIMTSeed(t, "docrule", "081234620121")
	docLiftRateLimit(t, e)
	tokenB := soTokenFor(t, e, cookie, merchantB)
	// Pengirim khusus: peran dengan manage HANYA di merchant from — user
	// owner punya peran di kedua merchant, jadi 403-nya tidak terlihat.
	sender := daPermToken(t, e, "docrule-sender", "inventory.stock.manage", "inventory.stock.view")
	sent, outSent, sentID := soSendIMT(t, e, merchantB, locB, itemID, lotID, "2")
	if sent != http.StatusOK {
		t.Fatalf("send expected 200, got %d: %v", sent, outSent)
	}
	status, out := soRequestAs(t, e, tokenB, merchantB, http.MethodPost,
		"/api/v1/inter-merchant-transfers/"+sentID+"/receive",
		map[string]any{"signature": json.RawMessage(sigJSON)})
	if status != http.StatusOK {
		t.Fatalf("receive expected 200, got %d: %v", status, out)
	}
	receivedBase := docAttachmentBase(e.merchantID, "inter_merchant_transfer", sentID)
	rec, out := daMultipart(t, e.router, http.MethodPost, receivedBase, sender, e.companyID, e.merchantID, "terima.pdf", docTestPDF)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("sender upload on received expected 403, got %d: %v", rec.Code, out)
	}
	rec, out = daMultipart(t, e.router, http.MethodPost, receivedBase, tokenB, e.companyID, merchantB, "terima.pdf", docTestPDF)
	if rec.Code != http.StatusCreated {
		t.Fatalf("receiver upload on received expected 201, got %d: %v", rec.Code, out)
	}

	// (e) retur posted: pengguna lain (berizin return) hapus → 409;
	// pengunggah tetap boleh menghapus.
	e2 := grSetup(t, "docret", "081234620122")
	docLiftRateLimit(t, e2)
	retID := daReturnFixture(t, e2, "ret")
	retBase := docAttachmentBase(e2.merchantID, "supplier_return", retID)
	rec, out = daMultipart(t, e2.router, http.MethodPost, retBase, e2.token, e2.companyID, e2.merchantID, "faktur.pdf", docTestPDF)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload on return expected 201, got %d: %v", rec.Code, out)
	}
	mediaID := out["data"].(map[string]any)["media_id"].(string)
	status, out = grRequest(t, e2, http.MethodPost, "/api/v1/supplier-returns/"+retID+"/post", nil)
	if status != http.StatusOK {
		t.Fatalf("post return expected 200, got %d: %v", status, out)
	}
	other := daPermToken(t, e2, "ret-other", "inventory.stock.return")
	rec, out = daRequest(t, e2.router, http.MethodDelete, retBase+"/"+mediaID, other, e2.companyID, e2.merchantID)
	if rec.Code != http.StatusConflict || out["error"] != "INVALID_STATE" {
		t.Fatalf("other-user delete on posted expected 409 INVALID_STATE, got %d: %v", rec.Code, out)
	}
	status, out = grRequest(t, e2, http.MethodDelete, retBase+"/"+mediaID, nil)
	if status != http.StatusOK {
		t.Fatalf("uploader delete expected 200, got %d: %v", status, out)
	}

	// (f) tanpa izin baca → 403 pada list.
	e3 := grSetup(t, "docview", "081234620123")
	docLiftRateLimit(t, e3)
	ret3 := daReturnFixture(t, e3, "view")
	base3 := docAttachmentBase(e3.merchantID, "supplier_return", ret3)
	nobody := daPermToken(t, e3, "view-none")
	rec, _ = daRequest(t, e3.router, http.MethodGet, base3, nobody, e3.companyID, e3.merchantID)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("list without view expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// (i) user hanya view menghapus lampiran pada IMT draft → 403.
	e4, merchantB4, locB4, itemID4, lotID4, _ := soIMTSeed(t, "docviewimt", "081234620124")
	docLiftRateLimit(t, e4)
	draftID := daCreateIMTDraft(t, e4, merchantB4, locB4, itemID4, lotID4)
	draftBase := docAttachmentBase(e4.merchantID, "inter_merchant_transfer", draftID)
	rec, out = daMultipart(t, e4.router, http.MethodPost, draftBase, e4.token, e4.companyID, e4.merchantID, "draf.pdf", docTestPDF)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload on draft expected 201, got %d: %v", rec.Code, out)
	}
	draftMedia := out["data"].(map[string]any)["media_id"].(string)
	viewer := daPermToken(t, e4, "imt-viewer", "inventory.stock.view")
	rec, out = daRequest(t, e4.router, http.MethodDelete, draftBase+"/"+draftMedia, viewer, e4.companyID, e4.merchantID)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("view-only delete expected 403, got %d: %v", rec.Code, out)
	}
}
