//go:build integration

package server_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// receipt_compliance_test.go — Gudang P3b Task 2 (plan
// 2026-12-06-gudang-p3b-api-kepatuhan kontrak (f)): nomor dokumen penerimaan
// harian, kolom dokumen cetak di detail, Merge Patch draf, lampiran, dan
// hapus draf.

// rcmMultipart sends a multipart/form-data request with one file field.
func rcmMultipart(t *testing.T, e *grEnv, method, path, field, filename string, content []byte) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile(field, filename)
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
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("X-Company-ID", e.companyID)
	req.Header.Set("X-Merchant-ID", e.merchantID)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// rcmDraft creates a one-line draft via grDraftBody and fails when the API
// does not answer 201 with an id (receipt_no included since P3b (a)).
func rcmDraft(t *testing.T, e *grEnv, itemID, unitRowID, supplierID string, extra map[string]any) (string, map[string]any) {
	t.Helper()
	body := grDraftBody(e, supplierID, itemID, unitRowID, extra)
	status, out, id := grCreateDraft(t, e, body)
	if status != http.StatusCreated || id == "" {
		t.Fatalf("create draft expected 201, got %d: %v", status, out)
	}
	return id, out["data"].(map[string]any)
}

// TestGoodsReceiptReceiptNo — kontrak (f): dua GR pada hari yang sama pada
// satu merchant bernomor …-0001 lalu …-0002; format GR-YYYYMMDD-NNNN.
func TestGoodsReceiptReceiptNo(t *testing.T) {
	e := grSetup(t, "rcno", "081234620101")
	itemID, unitRowID := grItem(t, e, "RCM-ITEM-1", nil)
	supplierID := grCreateSupplier(t, e, "RCM-SUP-1")

	id1, data1 := rcmDraft(t, e, itemID, unitRowID, supplierID, nil)
	_, data2 := rcmDraft(t, e, itemID, unitRowID, supplierID, nil)

	// Expected value from the contract: 'GR-' || YYYYMMDD(hari ini) || '-' || %04d.
	want := regexp.MustCompile(`^GR-\d{8}-(\d{4})$`)
	no1, _ := data1["receipt_no"].(string)
	no2, _ := data2["receipt_no"].(string)
	if !want.MatchString(no1) || !want.MatchString(no2) {
		t.Fatalf("receipt_no format: %q / %q", no1, no2)
	}
	if no1 == no2 {
		t.Fatalf("duplicate receipt_no: %q", no1)
	}
	// Two receipts created today in a fresh merchant → seq 0001 then 0002.
	if no1[len(no1)-4:] != "0001" || no2[len(no2)-4:] != "0002" {
		t.Fatalf("daily sequence expected -0001/-0002, got %q / %q", no1, no2)
	}
	// GET detail also reports receipt_no.
	status, out := grRequest(t, e, http.MethodGet, "/api/v1/goods-receipts/"+id1, nil)
	if status != http.StatusOK {
		t.Fatalf("get detail expected 200, got %d: %v", status, out)
	}
	det := out["data"].(map[string]any)
	if det["receipt_no"] != no1 {
		t.Fatalf("detail receipt_no = %v, want %q", det["receipt_no"], no1)
	}
}

// TestGoodsReceiptDetailComplianceFields — kontrak (b)/(f): kunci JSON detail
// ⊇ daftar root + tiap lines[] (kunci JSON di-decode ke map[string]any).
func TestGoodsReceiptDetailComplianceFields(t *testing.T) {
	e := grSetup(t, "rcdoc", "081234620102")
	itemID, unitRowID := grItem(t, e, "RCM-ITEM-2", nil)
	supplierID := grCreateSupplier(t, e, "RCM-SUP-2")
	id, _ := rcmDraft(t, e, itemID, unitRowID, supplierID, map[string]any{
		"note": "cek fisik OK", "invoice_no": "INV-DOC-1",
	})

	status, out := grRequest(t, e, http.MethodGet, "/api/v1/goods-receipts/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get detail expected 200, got %d: %v", status, out)
	}
	data, _ := out["data"].(map[string]any)
	for _, k := range []string{"receipt_no", "location_name", "supplier_name",
		"created_by_name", "posted_by_name", "receiver_license", "po_no"} {
		if _, ok := data[k]; !ok {
			t.Fatalf("detail missing root key %q in %v", k, data)
		}
	}
	// Not from a PO → po_no null; no SIPA seeded → receiver_license null.
	if data["po_no"] != nil {
		t.Fatalf("po_no = %v, want null", data["po_no"])
	}
	if data["receiver_license"] != nil {
		t.Fatalf("receiver_license = %v, want null", data["receiver_license"])
	}
	if data["supplier_name"] != "Supplier RCM-SUP-2" {
		t.Fatalf("supplier_name = %v", data["supplier_name"])
	}
	lines, _ := data["lines"].([]any)
	if len(lines) == 0 {
		t.Fatalf("no lines: %v", data)
	}
	line := lines[0].(map[string]any)
	for _, k := range []string{"item_code", "item_name", "item_kind", "unit_label",
		"ordered_pack_qty", "ordered_pack_price", "price_diff",
		"inspection_note", "short_shelf_life_reason"} {
		if _, ok := line[k]; !ok {
			t.Fatalf("line missing key %q in %v", k, line)
		}
	}
	// Draft without PO linkage → ordered_* & price_diff null (kontrak (b)).
	for _, k := range []string{"ordered_pack_qty", "ordered_pack_price", "price_diff"} {
		if line[k] != nil {
			t.Fatalf("line %s = %v, want null without PO", k, line[k])
		}
	}
	// posted_by_name is populated after posting.
	if status, outPost := grPost(t, e, id); status != http.StatusOK {
		t.Fatalf("post expected 200, got %d: %v", status, outPost)
	}
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/goods-receipts/"+id, nil)
	data = out["data"].(map[string]any)
	if status != http.StatusOK {
		t.Fatalf("get posted detail expected 200, got %d: %v", status, out)
	}
	if data["posted_by_name"] == nil || data["posted_by_name"] == "" {
		t.Fatalf("posted_by_name empty: %v", data["posted_by_name"])
	}
}

// TestGoodsReceiptPatchMergePatch — kontrak (c)/(f): omit note = tidak
// berubah; note:null = NULL; invoice_no:null = NULL; supplier_id:null →
// 400 fields.supplier_id "Tidak dapat dikosongkan".
func TestGoodsReceiptPatchMergePatch(t *testing.T) {
	e := grSetup(t, "rcmp", "081234620103")
	itemID, unitRowID := grItem(t, e, "RCM-ITEM-3", nil)
	supplierID := grCreateSupplier(t, e, "RCM-SUP-3")
	id, data := rcmDraft(t, e, itemID, unitRowID, supplierID, map[string]any{
		"note": "alpha", "invoice_no": "INV-MP-1",
	})
	rv := int64(data["row_version"].(float64))

	patch := func(body map[string]any) (int, map[string]any) {
		body["row_version"] = rv
		body["location_id"] = e.locationID
		body["received_on"] = grToday(0)
		body["supplier_id"] = supplierID
		body["lines"] = []map[string]any{{
			"item_id": itemID, "item_unit_id": unitRowID,
			"pack_qty": "10", "pack_price": "10000",
			"batch_no": "B-MP", "expiry_date": grToday(700),
		}}
		return grRequest(t, e, http.MethodPatch, "/api/v1/goods-receipts/"+id, body)
	}

	// 1) note & invoice_no omitted → unchanged (Merge Patch).
	if status, out := patch(map[string]any{}); status != http.StatusOK {
		t.Fatalf("patch omit expected 200, got %d: %v", status, out)
	}
	status, out := grRequest(t, e, http.MethodGet, "/api/v1/goods-receipts/"+id, nil)
	data = out["data"].(map[string]any)
	rv = int64(data["row_version"].(float64))
	if data["note"] != "alpha" || data["invoice_no"] != "INV-MP-1" {
		t.Fatalf("omit changed values: note=%v invoice_no=%v", data["note"], data["invoice_no"])
	}

	// 2) note:null → NULL; invoice_no:null → NULL (both registered fields).
	if status, out := patch(map[string]any{"note": nil, "invoice_no": nil}); status != http.StatusOK {
		t.Fatalf("patch null expected 200, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/goods-receipts/"+id, nil)
	data = out["data"].(map[string]any)
	rv = int64(data["row_version"].(float64))
	if data["note"] != nil || data["invoice_no"] != nil {
		t.Fatalf("null did not clear: note=%v invoice_no=%v", data["note"], data["invoice_no"])
	}

	// 3) supplier_id:null → 400 fields.supplier_id (field tidak terdaftar).
	body := map[string]any{"supplier_id": nil, "row_version": rv,
		"location_id": e.locationID, "received_on": grToday(0),
		"lines": []map[string]any{{"item_id": itemID, "item_unit_id": unitRowID,
			"pack_qty": "10", "pack_price": "10000", "batch_no": "B-MP",
			"expiry_date": grToday(700)}}}
	status, out = grRequest(t, e, http.MethodPatch, "/api/v1/goods-receipts/"+id, body)
	if status != http.StatusBadRequest {
		t.Fatalf("patch null supplier expected 400, got %d: %v", status, out)
	}
	fields, _ := out["fields"].(map[string]any)
	if fields["supplier_id"] != "Tidak dapat dikosongkan" {
		t.Fatalf("fields.supplier_id = %v, want 'Tidak dapat dikosongkan'", fields["supplier_id"])
	}
}

// TestGoodsReceiptAttachments — kontrak (d)/(f): unggah PDF → list 1 →
// hapus → 0; file salah tipe → 400 INVALID_FILE.
func TestGoodsReceiptAttachments(t *testing.T) {
	server.SetGoodsReceiptAttachmentStore(newFakeObjectStorage(10 << 20))
	e := grSetup(t, "rcatt", "081234620104")
	itemID, unitRowID := grItem(t, e, "RCM-ITEM-4", nil)
	supplierID := grCreateSupplier(t, e, "RCM-SUP-4")
	id, _ := rcmDraft(t, e, itemID, unitRowID, supplierID, nil)
	base := "/api/v1/goods-receipts/" + id + "/attachments"

	// Minimal PDF: Go's content sniffer maps the "%PDF-" prefix to
	// application/pdf (whitelist kontrak (d)).
	pdf := []byte("%PDF-1.4\n%test receipt document\n")
	status, out := rcmMultipart(t, e, http.MethodPost, base, "file", "dok.pdf", pdf)
	if status != http.StatusCreated {
		t.Fatalf("upload expected 201, got %d: %v", status, out)
	}

	status, out = grRequest(t, e, http.MethodGet, base, nil)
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
	if att["mime"] != "application/pdf" || att["file_name"] != "dok.pdf" {
		t.Fatalf("attachment meta = %v", att)
	}
	mediaID, _ := att["media_id"].(string)

	// Wrong content type (plain text) → 400 INVALID_FILE.
	status, out = rcmMultipart(t, e, http.MethodPost, base, "file", "catatan.txt", []byte("plain text, bukan dokumen"))
	if status != http.StatusBadRequest {
		t.Fatalf("bad mime expected 400, got %d: %v", status, out)
	}
	if out["error"] != "INVALID_FILE" {
		t.Fatalf("error = %v, want INVALID_FILE", out["error"])
	}

	// Delete → list back to 0.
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

// TestGoodsReceiptAttachmentDownload — Lihat/Unduh lampiran (kontrak FE
// viewer): GET content mengembalikan byte asli dengan Content-Type asli +
// Content-Disposition nama file; media di luar penerimaan ini → 404.
func TestGoodsReceiptAttachmentDownload(t *testing.T) {
	server.SetGoodsReceiptAttachmentStore(newFakeObjectStorage(10 << 20))
	e := grSetup(t, "rcdl", "081234620105")
	itemID, unitRowID := grItem(t, e, "RCM-ITEM-5", nil)
	supplierID := grCreateSupplier(t, e, "RCM-SUP-5")
	id, _ := rcmDraft(t, e, itemID, unitRowID, supplierID, nil)
	base := "/api/v1/goods-receipts/" + id + "/attachments"

	pdf := []byte("%PDF-1.4\n%unduh uji lampiran\n")
	status, out := rcmMultipart(t, e, http.MethodPost, base, "file", "unduh.pdf", pdf)
	if status != http.StatusCreated {
		t.Fatalf("upload expected 201, got %d: %v", status, out)
	}
	att, _ := out["data"].(map[string]any)
	mediaID, _ := att["media_id"].(string)
	if mediaID == "" {
		t.Fatalf("upload response missing media_id: %v", out)
	}

	rec := accountRequest(e.router, http.MethodGet, base+"/"+mediaID+"/content",
		e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("download expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), pdf) {
		t.Fatalf("downloaded bytes differ: %d vs %d", rec.Body.Len(), len(pdf))
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("content-type = %q, want application/pdf", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "unduh.pdf") {
		t.Fatalf("content-disposition = %q, want filename unduh.pdf", cd)
	}

	// Media UUID acak (bukan link penerimaan ini) → 404.
	rec = accountRequest(e.router, http.MethodGet, base+"/00000000-0000-0000-0000-00000000000f/content",
		e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown media expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestGoodsReceiptDeleteDraftOnly — kontrak (e)/(f): draf → 200; posted →
// 409 INVALID_STATE.
func TestGoodsReceiptDeleteDraftOnly(t *testing.T) {
	e := grSetup(t, "rcdel", "081234620105")
	itemID, unitRowID := grItem(t, e, "RCM-ITEM-5", nil)
	supplierID := grCreateSupplier(t, e, "RCM-SUP-5")

	idDraft, _ := rcmDraft(t, e, itemID, unitRowID, supplierID, nil)
	status, out := grRequest(t, e, http.MethodDelete, "/api/v1/goods-receipts/"+idDraft, nil)
	if status != http.StatusOK {
		t.Fatalf("delete draft expected 200, got %d: %v", status, out)
	}
	// Deleted draft is gone.
	status, out = grRequest(t, e, http.MethodGet, "/api/v1/goods-receipts/"+idDraft, nil)
	if status != http.StatusNotFound {
		t.Fatalf("get deleted draft expected 404, got %d: %v", status, out)
	}

	idPosted, _ := rcmDraft(t, e, itemID, unitRowID, supplierID, nil)
	if status, out := grPost(t, e, idPosted); status != http.StatusOK {
		t.Fatalf("post expected 200, got %d: %v", status, out)
	}
	status, out = grRequest(t, e, http.MethodDelete, "/api/v1/goods-receipts/"+idPosted, nil)
	if status != http.StatusConflict {
		t.Fatalf("delete posted expected 409, got %d: %v", status, out)
	}
	if out["error"] != "INVALID_STATE" {
		t.Fatalf("error = %v, want INVALID_STATE", out["error"])
	}
}

// TestGoodsReceiptPostPriceMismatch — kontrak Task 3 (b): baris ber-PO
// dengan pack_price ≠ harga baris PO tanpa inspection_note → 409
// PRICE_MISMATCH + data.lines[0] {line:1, receipt:15200, order:14500};
// dengan catatan → 200 posted.
func TestGoodsReceiptPostPriceMismatch(t *testing.T) {
	e := grSetup(t, "rcpm", "081234620106")
	itemID, unitRowID := grItem(t, e, "RCM-ITEM-6", nil)
	supplierID := grCreateSupplier(t, e, "RCM-SUP-6")
	// PO line priced 14500 (data-setup override; poLineIn default is 10000).
	po := poCreateAndAssert(t, e, e.merchantID, e.token, poBody(supplierID, e.locationID,
		[]map[string]any{poLineIn(itemID, unitRowID, map[string]any{"pack_price": "14500"})}, nil), http.StatusCreated)
	poID := po["id"].(string)
	poLineID := po["lines"].([]any)[0].(map[string]any)["id"].(string)
	poSend(t, e, poID)

	rcpmLine := func(extra map[string]any) map[string]any {
		l := map[string]any{
			"item_id": itemID, "item_unit_id": unitRowID,
			"pack_qty": "5", "pack_content": "10", "pack_price": "15200",
			"purchase_order_line_id": poLineID,
			"batch_no":               "B-PM", "expiry_date": grToday(700),
		}
		for k, v := range extra {
			l[k] = v
		}
		return l
	}
	rcpmBody := func(extra map[string]any) map[string]any {
		return map[string]any{
			"supplier_id": supplierID, "location_id": e.locationID, "source": "purchase",
			"received_on": grToday(0), "purchase_order_id": poID,
			"lines": []map[string]any{rcpmLine(extra)},
		}
	}

	// Without a note → 409 PRICE_MISMATCH; 1-based line index and both
	// prices reported (expected values from the contract example).
	status, out, id := grCreateDraft(t, e, rcpmBody(nil))
	if status != http.StatusCreated || id == "" {
		t.Fatalf("create draft expected 201, got %d: %v", status, out)
	}
	status, out = grPost(t, e, id)
	if status != http.StatusConflict || out["error"] != "PRICE_MISMATCH" {
		t.Fatalf("post mismatch expected 409 PRICE_MISMATCH, got %d: %v", status, out)
	}
	rows, _ := out["data"].(map[string]any)["lines"].([]any)
	if len(rows) != 1 {
		t.Fatalf("mismatch lines expected 1, got %d: %v", len(rows), out)
	}
	row := rows[0].(map[string]any)
	if row["line"] != float64(1) || row["receipt"] != float64(15200) || row["order"] != float64(14500) {
		t.Fatalf("mismatch row = %v, want line 1 receipt 15200 order 14500", row)
	}

	// With an inspection note → posts (200, status posted).
	status, out, id = grCreateDraft(t, e, rcpmBody(map[string]any{
		"inspection_note": "Harga naik, disetujui purchaser via email",
	}))
	if status != http.StatusCreated || id == "" {
		t.Fatalf("create noted draft expected 201, got %d: %v", status, out)
	}
	status, out = grPost(t, e, id)
	if status != http.StatusOK {
		t.Fatalf("post with note expected 200, got %d: %v", status, out)
	}
	if out["data"].(map[string]any)["status"] != "posted" {
		t.Fatalf("posted status = %v", out["data"])
	}
}

// TestGoodsReceiptPostFieldErrors — kontrak Task 3 (c): baris item
// track_expiry tanpa ED saat post → 400 respondFieldErrors dengan kunci
// lines.1.expiry_date "Tanggal kedaluwarsa wajib diisi".
func TestGoodsReceiptPostFieldErrors(t *testing.T) {
	e := grSetup(t, "rcfe", "081234620107")
	itemID, unitRowID := grItem(t, e, "RCM-ITEM-7", nil)
	supplierID := grCreateSupplier(t, e, "RCM-SUP-7")

	// Items created via the API track batch+expiry by default (grDraftBody
	// fills both); clear the ED so posting must answer the per-line error.
	body := grDraftBody(e, supplierID, itemID, unitRowID, nil)
	body["lines"].([]map[string]any)[0]["expiry_date"] = ""
	status, out, id := grCreateDraft(t, e, body)
	if status != http.StatusCreated || id == "" {
		t.Fatalf("create draft expected 201, got %d: %v", status, out)
	}
	status, out = grPost(t, e, id)
	if status != http.StatusBadRequest {
		t.Fatalf("post without ED expected 400, got %d: %v", status, out)
	}
	fields, _ := out["fields"].(map[string]any)
	if fields["lines.1.expiry_date"] != "Tanggal kedaluwarsa wajib diisi" {
		t.Fatalf("fields.lines.1.expiry_date = %v, want 'Tanggal kedaluwarsa wajib diisi'", fields["lines.1.expiry_date"])
	}
}
