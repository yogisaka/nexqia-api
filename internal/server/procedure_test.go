//go:build integration

package server_test

// CPPT Tab Tindakan — integration suite (plan 2026-12-03-cppt-tindakan-consent-api
// Task 5, spec 2026-12-03-cppt-tindakan-consent-design §5.2–§5.5, §6):
// permission routes, consent template seed (migration 000116 §G), lifecycle
// transitions (requested → in_progress → performed / cancelled), consent gate +
// emergency override, result_note revisions, BHP FEFO issue + reversal, SOAP
// merge list row, and the clinical-timeline procedure item.
//
// Fixtures reuse cfSeedEnv/cfSeedAdmission/cfSeedUserWithPerms/cfDo
// (clinical_form_test.go), cfSignEntry (clinical_summary_test.go) and follow the
// direct-SQL lot/balance seeding pattern of stock_ledger_test.go (seedStockWorld /
// stockSeedLot / stockSeedBalance). Assertion numbers are RELATIVE to the
// fixtures seeded here (rate 150000 → tarif_snapshot "150000.00" via numStr2 on
// numeric(15,2); lots each 10.000 milli-units).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

// procEnv is one seeded tenant world: owner token + outpatient admission.
type procEnv struct {
	companyID   string
	merchantID  string
	userID      string
	token       string
	admissionID string
	locationID  string
	label       string
}

func procEnvSeed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, label string) procEnv {
	t.Helper()
	companyID, merchantID, _, ownerToken := cfSeedEnv(t, ctx, pool, router, label)
	personID, admissionID := cfSeedAdmission(t, ctx, pool, router, ownerToken, companyID, merchantID, label)
	_ = personID
	// Dedicated actor holds exactly the clinical + procedure permissions this
	// suite exercises (pattern cfSeedUserWithPerms; tenant Owner roles are
	// created at registration, post-migration, so the 000116 §F matrix grant
	// to the system 'Owner' never reaches them).
	username := "proc_actor_" + label
	token := cfSeedUserWithPerms(t, ctx, pool, router, companyID, merchantID, username,
		"clinical.record.view", "clinical.record.write",
		"clinical.procedure.view", "clinical.procedure.request", "clinical.procedure.perform")
	var userID string
	if err := pool.QueryRow(ctx,
		"SELECT id::text FROM core.app_user WHERE username = $1", username).Scan(&userID); err != nil {
		t.Fatalf("lookup actor user: %v", err)
	}
	// One merchant location carrying BOTH functions: create validates
	// location_id ownership (Task 3) and kit material requests need a
	// pharmacy origin (drug) and a warehouse origin (material).
	var locID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room',$3,$3, ARRAY['warehouse','pharmacy']::text[]) RETURNING id::text`,
		companyID, merchantID, "LOC-"+label).Scan(&locID); err != nil {
		t.Fatalf("insert location: %v", err)
	}
	return procEnv{companyID, merchantID, userID, token, admissionID, locID, label}
}

// procSeedItem inserts a procedure service_item (requires_consent flag).
func procSeedItem(t *testing.T, ctx context.Context, pool *pgxpool.Pool, e procEnv, code string, requiresConsent bool) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.service_item (company_id, merchant_id, code, name, item_type, requires_consent)
		VALUES ($1,$2,$3,$4,'procedure',$5) RETURNING id::text`,
		e.companyID, e.merchantID, code, "Tindakan Uji "+code, requiresConsent).Scan(&id); err != nil {
		t.Fatalf("insert service_item %s: %v", code, err)
	}
	return id
}

// procSeedRate gives the service item one rate of 150000 (numeric(15,2) →
// tarif_snapshot "150000.00" after numStr2 in the create handler).
func procSeedRate(t *testing.T, ctx context.Context, pool *pgxpool.Pool, e procEnv, itemID string) {
	t.Helper()
	var rcID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.rate_component (company_id, merchant_id, code, name)
		VALUES ($1,$2,$3,$3) RETURNING id::text`,
		e.companyID, e.merchantID, "RC-"+e.label).Scan(&rcID); err != nil {
		t.Fatalf("insert rate_component: %v", err)
	}
	var plID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.price_list (company_id, merchant_id, code, name)
		VALUES ($1,$2,$3,$3) RETURNING id::text`,
		e.companyID, e.merchantID, "PL-"+e.label).Scan(&plID); err != nil {
		t.Fatalf("insert price_list: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO core.service_rate (company_id, merchant_id, service_item_id, rate_component_id, price_list_id, amount, effective_from)
		VALUES ($1,$2,$3,$4,$5,150000, current_date)`,
		e.companyID, e.merchantID, itemID, rcID, plID); err != nil {
		t.Fatalf("insert service_rate: %v", err)
	}
}

// procCreate POSTs a procedure request and returns the created id (201).
func procCreate(t *testing.T, router *gin.Engine, token string, e procEnv, itemID string, cito bool) string {
	t.Helper()
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", token, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID,
		"requested_at":    "2026-12-03T08:00:00+07:00",
		"cito":            cito,
		"location_id":     e.locationID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create procedure = %d: %s", rec.Code, rec.Body.String())
	}
	return resp["data"].(map[string]any)["id"].(string)
}

func procStart(t *testing.T, router *gin.Engine, token string, e procEnv, id string) (*httptest.ResponseRecorder, map[string]any) {
	return cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+id+"/start", token, e.companyID, e.merchantID, map[string]any{
		"started_at": "2026-12-03T09:00:00+07:00",
	})
}

// procStartOK starts and asserts 200 in_progress.
func procStartOK(t *testing.T, router *gin.Engine, token string, e procEnv, id string) {
	t.Helper()
	rec, resp := procStart(t, router, token, e, id)
	if rec.Code != http.StatusOK || resp["data"].(map[string]any)["status"] != "in_progress" {
		t.Fatalf("start %s = %d: %s", id, rec.Code, rec.Body.String())
	}
}

// procConsentSign creates + signs a consent_tindakan_prosedur form linked to
// the procedure with complete witness data (flat top-level form_data keys,
// spec §5.5): saksi_nama, saksi_user_id, ttd_pasien/ttd_saksi with ≥1 stroke.
func procConsentSign(t *testing.T, router *gin.Engine, e procEnv, procID string) string {
	t.Helper()
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/forms", e.token, e.companyID, e.merchantID, map[string]any{
		"admission_id":       e.admissionID,
		"form_type":          "consent_tindakan_prosedur",
		"procedure_taken_id": procID,
		"form_data": cfRawJSON(t, fmt.Sprintf(`{"sections":{},"saksi_nama":"Saksi Satu","saksi_user_id":%q,`+
			`"ttd_pasien":{"strokes":[{"x":1}]},"ttd_saksi":{"strokes":[{"x":1}]}}`, e.userID)),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create consent draft = %d: %s", rec.Code, rec.Body.String())
	}
	id := resp["data"].(map[string]any)["entry"].(map[string]any)["id"].(string)
	cfSignEntry(t, router, e.token, e.companyID, e.merchantID, id)
	return id
}

// procStockWorld seeds one warehouse location + one inventory item (base unit
// = the seeded 'tablet' unit, migration 000067) for BHP material tests.
type procStock struct {
	locationID string
	itemID     string
}

func procSeedStock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, e procEnv) procStock {
	t.Helper()
	var unitID string
	if err := pool.QueryRow(ctx, "SELECT id::text FROM inventory.unit WHERE code = 'tablet' LIMIT 1").Scan(&unitID); err != nil {
		t.Fatalf("lookup unit tablet: %v", err)
	}
	var locID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.location (company_id, merchant_id, kind, code, name, functions)
		VALUES ($1,$2,'room',$3,$3, ARRAY['warehouse']::text[]) RETURNING id::text`,
		e.companyID, e.merchantID, "STK-"+e.label).Scan(&locID); err != nil {
		t.Fatalf("insert location: %v", err)
	}
	var itemID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.item (company_id, code, name, item_kind, pricing_category, base_unit_id, kfa_code, drug_class)
		VALUES ($1,$2,'BHP Uji','drug','generic',$3,'93100090','keras') RETURNING id::text`,
		e.companyID, "ITM-"+e.label, unitID).Scan(&itemID); err != nil {
		t.Fatalf("insert inventory item: %v", err)
	}
	return procStock{locID, itemID}
}

func procSeedLot(t *testing.T, ctx context.Context, pool *pgxpool.Pool, e procEnv, s procStock, batch string, expiry time.Time) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.lot (company_id, item_id, batch_no, expiry_date)
		VALUES ($1,$2,$3,$4) RETURNING id::text`,
		e.companyID, s.itemID, batch, expiry.Format("2006-01-02")).Scan(&id); err != nil {
		t.Fatalf("insert lot %s: %v", batch, err)
	}
	return id
}

// procSeedBalance inserts qtyMilli of available 'purchase' stock directly
// (pattern stock_ledger_test.go stockSeedBalance; unit cost comes from
// inventory.item_cost, left at 0 here).
func procSeedBalance(t *testing.T, ctx context.Context, pool *pgxpool.Pool, e procEnv, s procStock, lotID string, qtyMilli int64) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO inventory.stock_balance (company_id, merchant_id, location_id, item_id, lot_id, source, status, quantity)
		VALUES ($1,$2,$3,$4,$5,'purchase','available',$6)`,
		e.companyID, e.merchantID, s.locationID, s.itemID, lotID,
		fmt.Sprintf("%d.%03d", qtyMilli/1000, qtyMilli%1000)); err != nil {
		t.Fatalf("insert stock_balance lot %s: %v", lotID, err)
	}
}

func procBalanceQty(t *testing.T, ctx context.Context, pool *pgxpool.Pool, lotID string) string {
	t.Helper()
	var qty string
	if err := pool.QueryRow(ctx,
		"SELECT quantity::text FROM inventory.stock_balance WHERE lot_id::text = $1", lotID).Scan(&qty); err != nil {
		t.Fatalf("read balance lot %s: %v", lotID, err)
	}
	return qty
}

func procAddMaterial(t *testing.T, router *gin.Engine, e procEnv, procID string, s procStock, qty string) (*httptest.ResponseRecorder, map[string]any) {
	return cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/materials", e.token, e.companyID, e.merchantID, map[string]any{
		"item_id": s.itemID, "qty": qty, "location_id": s.locationID,
	})
}

// ── Tests ─────────────────────────────────────────────────────────────────

// TestProcedure_RoutesRequirePermission — matrix spec §5.1 (fix guard create
// 2026-12-03: create = clinical.procedure.request ONLY; start/complete =
// perform). No permission → 403 on list/create/start; .request only → start
// 403; .perform only → create 403.
func TestProcedure_RoutesRequirePermission(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procperm")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-PERM", false)

	noPerm := cfSeedUserWithPerms(t, ctx, pool, router, e.companyID, e.merchantID, "proc_noperm_"+e.label)
	reqOnly := cfSeedUserWithPerms(t, ctx, pool, router, e.companyID, e.merchantID, "proc_req_"+e.label, "clinical.procedure.request")
	perfOnly := cfSeedUserWithPerms(t, ctx, pool, router, e.companyID, e.merchantID, "proc_perf_"+e.label, "clinical.procedure.perform")

	// no-permission user: list, create, start all 403.
	procID := procCreate(t, router, e.token, e, itemID, false)
	for _, tc := range []struct {
		name, method, path, token string
		body                      map[string]any
	}{
		{"list", http.MethodGet, "/api/v1/admissions/" + e.admissionID + "/procedures", noPerm, nil},
		{"create", http.MethodPost, "/api/v1/admissions/" + e.admissionID + "/procedures", noPerm, map[string]any{
			"service_item_id": itemID, "requested_at": "2026-12-03T08:00:00+07:00", "location_id": e.locationID}},
		{"start", http.MethodPost, "/api/v1/procedures/" + procID + "/start", noPerm, map[string]any{
			"started_at": "2026-12-03T09:00:00+07:00"}},
	} {
		if rec, _ := cfDo(t, router, tc.method, tc.path, tc.token, e.companyID, e.merchantID, tc.body); rec.Code != http.StatusForbidden {
			t.Fatalf("%s without permission = %d, want 403: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// request-only user may create (201) but not start (403).
	reqID := procCreate(t, router, reqOnly, e, itemID, false)
	if rec, _ := procStart(t, router, reqOnly, e, reqID); rec.Code != http.StatusForbidden {
		t.Fatalf("start with .request only = %d, want 403", rec.Code)
	}

	// perform-only user must NOT create (guard fixed to .request only).
	if rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", perfOnly, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID, "requested_at": "2026-12-03T08:00:00+07:00", "location_id": e.locationID}); rec.Code != http.StatusForbidden {
		t.Fatalf("create with .perform only = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

// TestClinicalForm_ConsentTemplatesSeeded — migration 000116 §G: 23 consent
// templates, form_type unique, every sections carries a ttd_pasien signature.
func TestClinicalForm_ConsentTemplatesSeeded(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)

	var n, nDistinct, nTTD int
	if err := pool.QueryRow(ctx,
		"SELECT count(*), count(DISTINCT form_type), count(*) FILTER (WHERE sections::text LIKE '%ttd_pasien%' AND sections::text LIKE '%signature%') FROM core.template_clinical_form WHERE category='consent'").Scan(&n, &nDistinct, &nTTD); err != nil {
		t.Fatalf("count consent templates: %v", err)
	}
	if n != 23 {
		t.Fatalf("consent templates = %d, want 23", n)
	}
	if nDistinct != n {
		t.Fatalf("form_type distinct = %d, want %d (semua unik)", nDistinct, n)
	}
	if nTTD != 23 {
		t.Fatalf("sections with ttd_pasien signature = %d, want 23", nTTD)
	}
}

// TestProcedure_RequestCreatesRequested — POST create → 201 status requested,
// tarif_snapshot from the rate fixture ("150000.00"), cito persisted.
func TestProcedure_RequestCreatesRequested(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "proccreate")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-CREATE", false)
	procSeedRate(t, ctx, pool, e, itemID)

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", e.token, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID,
		"requested_at":    "2026-12-03T08:00:00+07:00",
		"cito":            true,
		"note":            "segera",
		"location_id":     e.locationID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].(map[string]any)
	if data["status"] != "requested" {
		t.Fatalf("status = %v, want requested", data["status"])
	}
	if data["cito"] != true {
		t.Fatalf("cito = %v, want true", data["cito"])
	}
	if data["tarif_snapshot"] != "150000.00" {
		t.Fatalf("tarif_snapshot = %v, want 150000.00", data["tarif_snapshot"])
	}
}

// TestProcedure_ConsentGateBlocksStart — requires_consent item without a
// signed consent → start 409 consent_required; after signing the linked
// consent form → start 200 in_progress.
func TestProcedure_ConsentGateBlocksStart(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procgate")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-CONSENT", true)
	procID := procCreate(t, router, e.token, e, itemID, false)

	if rec, resp := procStart(t, router, e.token, e, procID); rec.Code != http.StatusConflict || resp["error"] != "consent_required" {
		t.Fatalf("start without consent = %d %v, want 409 consent_required: %s", rec.Code, resp["error"], rec.Body.String())
	}

	procConsentSign(t, router, e, procID)
	procStartOK(t, router, e.token, e, procID)
}

// TestProcedure_EmergencyOverrideRequiresPostInfo — override without
// post_info_at → 400 emergency_fields_required; complete fields → 200
// in_progress with emergency_override=true.
func TestProcedure_EmergencyOverrideRequiresPostInfo(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procemerg")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-EMERG", true)
	procID := procCreate(t, router, e.token, e, itemID, false)

	// Missing post_info_at/post_info_by → 400.
	if rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/emergency-override", e.token, e.companyID, e.merchantID, map[string]any{
		"reason":     "keadaan darurat",
		"started_at": "2026-12-03T09:00:00+07:00",
	}); rec.Code != http.StatusBadRequest || resp["error"] != "emergency_fields_required" {
		t.Fatalf("override incomplete = %d %v, want 400 emergency_fields_required: %s", rec.Code, resp["error"], rec.Body.String())
	}

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/emergency-override", e.token, e.companyID, e.merchantID, map[string]any{
		"reason":       "keadaan darurat",
		"post_info_at": "2026-12-03T10:00:00+07:00",
		"post_info_by": e.userID,
		"started_at":   "2026-12-03T09:00:00+07:00",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("override full = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].(map[string]any)
	if data["status"] != "in_progress" || data["emergency_override"] != true {
		t.Fatalf("override result status=%v override=%v, want in_progress/true", data["status"], data["emergency_override"])
	}
}

// TestProcedure_CompleteRequiresResultNote — complete without result_note →
// 400; with note → performed.
func TestProcedure_CompleteRequiresResultNote(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "proccmpl")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-CMPL", false)
	procID := procCreate(t, router, e.token, e, itemID, false)
	procStartOK(t, router, e.token, e, procID)

	if rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/complete", e.token, e.companyID, e.merchantID, map[string]any{
		"completed_at": "2026-12-03T10:00:00+07:00", "result_note": "   ",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("complete empty note = %d %v, want 400: %s", rec.Code, resp["error"], rec.Body.String())
	}

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/complete", e.token, e.companyID, e.merchantID, map[string]any{
		"completed_at": "2026-12-03T10:00:00+07:00", "result_note": "tindakan sukses",
	})
	if rec.Code != http.StatusOK || resp["data"].(map[string]any)["status"] != "performed" {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}
}

// TestProcedure_CancelRequiresReason — cancel without reason → 400; with
// reason → cancelled.
func TestProcedure_CancelRequiresReason(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "proccancel")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-CANCEL", false)
	procID := procCreate(t, router, e.token, e, itemID, false)

	if rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/cancel", e.token, e.companyID, e.merchantID, map[string]any{"reason": ""}); rec.Code != http.StatusBadRequest {
		t.Fatalf("cancel empty reason = %d %v, want 400", rec.Code, resp["error"])
	}
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/cancel", e.token, e.companyID, e.merchantID, map[string]any{"reason": "pasien menolak"})
	if rec.Code != http.StatusOK || resp["data"].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body.String())
	}
}

// TestProcedure_InvalidTransition — start on a performed procedure → 409
// invalid_transition.
func TestProcedure_InvalidTransition(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procinv")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-INV", false)
	procID := procCreate(t, router, e.token, e, itemID, false)
	procStartOK(t, router, e.token, e, procID)
	if rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/complete", e.token, e.companyID, e.merchantID, map[string]any{
		"completed_at": "2026-12-03T10:00:00+07:00", "result_note": "ok",
	}); rec.Code != http.StatusOK {
		t.Fatalf("complete = %d: %s", rec.Code, rec.Body.String())
	}

	if rec, resp := procStart(t, router, e.token, e, procID); rec.Code != http.StatusConflict || resp["error"] != "invalid_transition" {
		t.Fatalf("start performed = %d %v, want 409 invalid_transition", rec.Code, resp["error"])
	}
}

// TestProcedure_PatchResultNoteAppendsRevision — PATCH result_note appends
// {prev,next} to result_note_revisions (length 1, FR-TC-09).
func TestProcedure_PatchResultNoteAppendsRevision(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procrev")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-REV", false)
	procID := procCreate(t, router, e.token, e, itemID, false)
	procStartOK(t, router, e.token, e, procID)
	if rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/complete", e.token, e.companyID, e.merchantID, map[string]any{
		"completed_at": "2026-12-03T10:00:00+07:00", "result_note": "catatan awal",
	}); rec.Code != http.StatusOK {
		t.Fatalf("complete = %d: %s", rec.Code, rec.Body.String())
	}

	if rec, _ := cfDo(t, router, http.MethodPatch, "/api/v1/procedures/"+procID, e.token, e.companyID, e.merchantID, map[string]any{
		"result_note": "catatan revisi",
	}); rec.Code != http.StatusOK {
		t.Fatalf("patch = %d: %s", rec.Code, rec.Body.String())
	}

	var n int
	var prev, next string
	if err := pool.QueryRow(ctx, `
		SELECT jsonb_array_length(result_note_revisions),
		       result_note_revisions->0->>'prev', result_note_revisions->0->>'next'
		FROM clinical.procedure_taken WHERE id::text = $1`, procID).Scan(&n, &prev, &next); err != nil {
		t.Fatalf("read revisions: %v", err)
	}
	if n != 1 {
		t.Fatalf("revisions = %d, want 1", n)
	}
	if prev != "catatan awal" || next != "catatan revisi" {
		t.Fatalf("revision prev=%q next=%q, want catatan awal/catatan revisi", prev, next)
	}
}

// TestProcedure_MaterialIssuesStockFEFO — two lots (ED 2027-01 vs 2027-06),
// 10 each at the location; issuing qty 10 drains the ED-2027-01 lot first
// (FEFO, ED ASC), allocations filled, balances reduced, move ref_type
// material_used.
func TestProcedure_MaterialIssuesStockFEFO(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procfefo")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-FEFO", false)
	st := procSeedStock(t, ctx, pool, e)
	lotA := procSeedLot(t, ctx, pool, e, st, "LOT-A", time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC))
	lotB := procSeedLot(t, ctx, pool, e, st, "LOT-B", time.Date(2027, 6, 15, 0, 0, 0, 0, time.UTC))
	procSeedBalance(t, ctx, pool, e, st, lotA, 10000) // 10.000
	procSeedBalance(t, ctx, pool, e, st, lotB, 10000)

	procID := procCreate(t, router, e.token, e, itemID, false)
	procStartOK(t, router, e.token, e, procID)

	rec, _ := procAddMaterial(t, router, e, procID, st, "10")
	if rec.Code != http.StatusCreated {
		t.Fatalf("add material = %d: %s", rec.Code, rec.Body.String())
	}
	// Allocations snapshot lives in clinical.material_used.allocations (the
	// material DTO does not render it — not in the plan contract).
	var rawAlloc []byte
	if err := pool.QueryRow(ctx,
		"SELECT allocations FROM clinical.material_used WHERE procedure_taken_id::text = $1", procID).Scan(&rawAlloc); err != nil {
		t.Fatalf("read material_used: %v", err)
	}
	var allocs []map[string]any
	if err := json.Unmarshal(rawAlloc, &allocs); err != nil {
		t.Fatalf("decode allocations: %v", err)
	}
	if len(allocs) != 1 {
		t.Fatalf("allocations = %d, want 1 (lot ED-2027-01 penuh dulu)", len(allocs))
	}
	if allocs[0]["lot_id"] != lotA {
		t.Fatalf("allocation lot = %v, want FEFO lot A %s", allocs[0]["lot_id"], lotA)
	}
	if allocs[0]["qty"] != "10.000" {
		t.Fatalf("allocation qty = %v, want 10.000", allocs[0]["qty"])
	}
	if got := procBalanceQty(t, ctx, pool, lotA); got != "0.000" {
		t.Fatalf("balance A after issue = %s, want 0.000", got)
	}
	if got := procBalanceQty(t, ctx, pool, lotB); got != "10.000" {
		t.Fatalf("balance B after issue = %s, want 10.000", got)
	}
	var moves int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM inventory.stock_move WHERE ref_type='material_used' AND move_type='issue'").Scan(&moves); err != nil {
		t.Fatalf("count moves: %v", err)
	}
	if moves != 1 {
		t.Fatalf("material_used issue moves = %d, want 1", moves)
	}
}

// TestProcedure_MaterialInsufficient — qty above stock → 409
// insufficient_stock and NO material_used row/move is written.
func TestProcedure_MaterialInsufficient(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procshort")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-SHORT", false)
	st := procSeedStock(t, ctx, pool, e)
	lotA := procSeedLot(t, ctx, pool, e, st, "LOT-S", time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC))
	procSeedBalance(t, ctx, pool, e, st, lotA, 10000)

	procID := procCreate(t, router, e.token, e, itemID, false)
	procStartOK(t, router, e.token, e, procID)

	if rec, resp := procAddMaterial(t, router, e, procID, st, "100"); rec.Code != http.StatusConflict || resp["error"] != "insufficient_stock" {
		t.Fatalf("over-issue = %d %v, want 409 insufficient_stock: %s", rec.Code, resp["error"], rec.Body.String())
	}
	var used, moves int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM clinical.material_used WHERE procedure_taken_id::text=$1", procID).Scan(&used); err != nil {
		t.Fatalf("count material_used: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM inventory.stock_move WHERE ref_type='material_used'").Scan(&moves); err != nil {
		t.Fatalf("count moves: %v", err)
	}
	if used != 0 || moves != 0 {
		t.Fatalf("material_used=%d moves=%d, want 0/0 (tidak ada baris tertulis)", used, moves)
	}
}

// TestProcedure_MaterialDeleteReverses — DELETE reverses the issue (balance
// restored, stock_move type reversal with reversal_of set).
func TestProcedure_MaterialDeleteReverses(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procrevstk")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-RVSTK", false)
	st := procSeedStock(t, ctx, pool, e)
	lotA := procSeedLot(t, ctx, pool, e, st, "LOT-RA", time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC))
	procSeedBalance(t, ctx, pool, e, st, lotA, 10000)

	procID := procCreate(t, router, e.token, e, itemID, false)
	procStartOK(t, router, e.token, e, procID)
	rec, resp := procAddMaterial(t, router, e, procID, st, "10")
	if rec.Code != http.StatusCreated {
		t.Fatalf("add material = %d: %s", rec.Code, rec.Body.String())
	}
	materialID := resp["data"].(map[string]any)["id"].(string)

	if rec, _ := cfDo(t, router, http.MethodDelete, "/api/v1/procedures/"+procID+"/materials/"+materialID, e.token, e.companyID, e.merchantID, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete material = %d: %s", rec.Code, rec.Body.String())
	}
	if got := procBalanceQty(t, ctx, pool, lotA); got != "10.000" {
		t.Fatalf("balance after reversal = %s, want 10.000 (saldo kembali)", got)
	}
	var reversals int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM inventory.stock_move WHERE move_type='reversal' AND reversal_of IS NOT NULL AND ref_type='material_used'").Scan(&reversals); err != nil {
		t.Fatalf("count reversals: %v", err)
	}
	if reversals != 1 {
		t.Fatalf("reversal moves = %d, want 1", reversals)
	}
}

// TestProcedure_ListMergesSoapRows — a soap_dokter form with a tindakan row
// surfaces in the admission procedure list as source:'soap' next to the exec
// row.
func TestProcedure_ListMergesSoapRows(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procsoap")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-SOAP", false)
	procID := procCreate(t, router, e.token, e, itemID, false)

	// SOAP merge reads form_data top-level "tindakan" (list handler); sections
	// stay empty so the validator passes (soft warnings only).
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/forms", e.token, e.companyID, e.merchantID, map[string]any{
		"admission_id": e.admissionID,
		"form_type":    "soap_dokter",
		"form_data": cfRawJSON(t, `{"sections":{},"tindakan":[{`+
			`"kode":"86.22","nama":"Insisi Abses","cito":false,`+
			`"catatan_hasil":"harian","waktu":"2026-12-03T09:00:00+07:00","dokter":"dr Uji"}]}`),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create soap draft = %d: %s", rec.Code, rec.Body.String())
	}

	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/admissions/"+e.admissionID+"/procedures", e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
	}
	items, _ := resp["data"].(map[string]any)["items"].([]any)
	var execFound, soapFound bool
	for _, it := range items {
		item := it.(map[string]any)
		switch item["source"] {
		case "exec":
			if item["id"] == procID {
				execFound = true
			}
		case "soap":
			si := item["service_item"].(map[string]any)
			if si["display"] == "Insisi Abses" && strings.HasSuffix(item["id"].(string), "#0") {
				soapFound = true
			}
		}
	}
	if !execFound {
		t.Fatalf("exec procedure %s missing from list", procID)
	}
	if !soapFound {
		t.Fatalf("soap tindakan row (source:'soap') missing from list")
	}
}

// TestClinicalTimeline_IncludesProcedure — the admission clinical timeline
// carries kind:'procedure_taken' for the created procedure.
func TestClinicalTimeline_IncludesProcedure(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "proctl")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-TL", false)
	procID := procCreate(t, router, e.token, e, itemID, false)

	rec, resp := cfDo(t, router, http.MethodGet, "/api/v1/admissions/"+e.admissionID+"/clinical-timeline", e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("timeline = %d: %s", rec.Code, rec.Body.String())
	}
	items, _ := resp["data"].(map[string]any)["items"].([]any)
	for _, it := range items {
		item := it.(map[string]any)
		if item["kind"] == "procedure_taken" && item["procedure_id"] == procID {
			return
		}
	}
	t.Fatalf("timeline has no procedure_taken item for %s", procID)
}

// TestClinicalForm_ConsentSignRequiresWitness — signing a consent form
// without witness data (nama/id/ttd) → 400 consent_witness_required.
func TestClinicalForm_ConsentSignRequiresWitness(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procwit")

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/forms", e.token, e.companyID, e.merchantID, map[string]any{
		"admission_id": e.admissionID,
		"form_type":    "consent_tindakan_prosedur",
		"form_data":    cfRawJSON(t, `{"sections":{}}`),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create consent draft = %d: %s", rec.Code, rec.Body.String())
	}
	id := resp["data"].(map[string]any)["entry"].(map[string]any)["id"].(string)

	if rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/forms/"+id+"/sign", e.token, e.companyID, e.merchantID, map[string]any{"password": ownerPassword}); rec.Code != http.StatusBadRequest || resp["error"] != "consent_witness_required" {
		t.Fatalf("sign without witness = %d %v, want 400 consent_witness_required: %s", rec.Code, resp["error"], rec.Body.String())
	}
}

// ── Task 3 v3 (plan 2026-12-04-cppt-tindakan-revisi): batch atomik, ───────
// penugasan wajib, claim, re-assign, aktor akhir, cancel cascade, consent.

// procSeedActor seeds one extra user with permission codes and returns
// (token, userID) — typically the assigned PJ.
func procSeedActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, router *gin.Engine, e procEnv, name string, codes ...string) (string, string) {
	t.Helper()
	token := cfSeedUserWithPerms(t, ctx, pool, router, e.companyID, e.merchantID, name, codes...)
	var id string
	if err := pool.QueryRow(ctx,
		"SELECT id::text FROM core.app_user WHERE username = $1", name).Scan(&id); err != nil {
		t.Fatalf("lookup %s: %v", name, err)
	}
	return token, id
}

// procProcCount counts the admission's procedure rows (atomicity assertion).
func procProcCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, e procEnv) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM clinical.procedure_taken WHERE admission_id::text = $1", e.admissionID).Scan(&n); err != nil {
		t.Fatalf("count procedures: %v", err)
	}
	return n
}

// TestProcedure_BatchAtomic — 2 valid items → 2 orders (PJ + lokasi terisi);
// batch with 1 invalid item → 400 and NO new order (satu tx, rollback semua).
func TestProcedure_BatchAtomic(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procbatch")
	itemA := procSeedItem(t, ctx, pool, e, "PRC-BA", false)
	itemB := procSeedItem(t, ctx, pool, e, "PRC-BB", false)

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures/batch", e.token, e.companyID, e.merchantID, map[string]any{
		"location_id": e.locationID,
		"cito":        true,
		"items": []map[string]any{
			{"service_item_id": itemA, "requested_at": "2026-12-03T08:00:00+07:00"},
			{"service_item_id": itemB},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("batch create = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].(map[string]any)
	created, _ := data["created"].([]any)
	if len(created) != 2 {
		t.Fatalf("created = %d, want 2", len(created))
	}
	for _, o := range created {
		order := o.(map[string]any)
		if order["status"] != "requested" {
			t.Fatalf("order status = %v, want requested", order["status"])
		}
		if order["assigned_to"] != e.userID {
			t.Fatalf("order assigned_to = %v, want %s (default AuthUserID)", order["assigned_to"], e.userID)
		}
		loc := order["location"].(map[string]any)
		if loc["id"] != e.locationID {
			t.Fatalf("order location = %v, want %s", loc["id"], e.locationID)
		}
	}
	if ids, _ := data["material_request_ids"].([]any); len(ids) != 0 {
		t.Fatalf("material_request_ids = %v, want empty (tanpa kit)", data["material_request_ids"])
	}
	if n := procProcCount(t, ctx, pool, e); n != 2 {
		t.Fatalf("procedures = %d, want 2", n)
	}

	// 1 item invalid → seluruh batch rollback (tetap 2 order lama).
	rec, resp = cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures/batch", e.token, e.companyID, e.merchantID, map[string]any{
		"location_id": e.locationID,
		"items": []map[string]any{
			{"service_item_id": itemA, "requested_at": "2026-12-03T08:00:00+07:00"},
			{"service_item_id": "bukan-uuid"},
		},
	})
	if rec.Code != http.StatusBadRequest || resp["error"] != "invalid_service_item" {
		t.Fatalf("invalid batch = %d %v, want 400 invalid_service_item: %s", rec.Code, resp["error"], rec.Body.String())
	}
	if n := procProcCount(t, ctx, pool, e); n != 2 {
		t.Fatalf("procedures after failed batch = %d, want 2 (rollback semua)", n)
	}
}

// TestProcedure_CreateRequiresLocationAndAssignee — tanpa location_id → 400
// location_required; assigned_to bukan anggota merchant → 400
// invalid_assignee; assigned_to anggota aktif → 201.
func TestProcedure_CreateRequiresLocationAndAssignee(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procloc")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-LOC", false)

	if rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", e.token, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID, "requested_at": "2026-12-03T08:00:00+07:00",
	}); rec.Code != http.StatusBadRequest || resp["error"] != "location_required" {
		t.Fatalf("create tanpa lokasi = %d %v, want 400 location_required: %s", rec.Code, resp["error"], rec.Body.String())
	}
	if rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", e.token, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID, "requested_at": "2026-12-03T08:00:00+07:00",
		"location_id": e.locationID,
		// Valid UUID, tapi bukan anggota merchant ini.
		"assigned_to": "00000000-0000-0000-0000-0000000000de",
	}); rec.Code != http.StatusBadRequest || resp["error"] != "invalid_assignee" {
		t.Fatalf("create assignee asing = %d %v, want 400 invalid_assignee: %s", rec.Code, resp["error"], rec.Body.String())
	}
	pjToken, pjID := procSeedActor(t, ctx, pool, router, e, "proc_pj_"+e.label, "clinical.procedure.request", "clinical.procedure.perform")
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", pjToken, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID, "requested_at": "2026-12-03T08:00:00+07:00",
		"location_id": e.locationID, "assigned_to": pjID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with member assignee = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].(map[string]any)
	if data["assigned_to"] != pjID {
		t.Fatalf("assigned_to = %v, want %s", data["assigned_to"], pjID)
	}
}

// TestProcedure_StartRequiresAssignee — non-PJ start → 409 not_assignee;
// PJ start → 200 in_progress (payload performed_by diabaikan).
func TestProcedure_StartRequiresAssignee(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procclaim")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-CLAIM", false)
	pjToken, pjID := procSeedActor(t, ctx, pool, router, e, "proc_claim_pj_"+e.label, "clinical.procedure.perform")

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", e.token, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID, "requested_at": "2026-12-03T08:00:00+07:00",
		"location_id": e.locationID, "assigned_to": pjID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	procID := resp["data"].(map[string]any)["id"].(string)

	if rec, resp := procStart(t, router, e.token, e, procID); rec.Code != http.StatusConflict || resp["error"] != "not_assignee" {
		t.Fatalf("non-PJ start = %d %v, want 409 not_assignee: %s", rec.Code, resp["error"], rec.Body.String())
	}
	if rec, resp := procStart(t, router, pjToken, e, procID); rec.Code != http.StatusOK || resp["data"].(map[string]any)["status"] != "in_progress" {
		t.Fatalf("PJ start = %d: %s", rec.Code, rec.Body.String())
	}
	var performedBy string
	if err := pool.QueryRow(ctx,
		"SELECT performed_by::text FROM clinical.procedure_taken WHERE id::text = $1", procID).Scan(&performedBy); err != nil {
		t.Fatalf("read performed_by: %v", err)
	}
	if performedBy != pjID {
		t.Fatalf("performed_by = %s, want %s (payload diabaikan)", performedBy, pjID)
	}
}

// TestProcedure_ReassignOnlyRequested — re-assign requested → 200 +
// reassign_log 1 entri + timeline kind procedure_reassigned; re-assign
// in_progress → 409 not_requested.
func TestProcedure_ReassignOnlyRequested(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procreasg")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-REASG", false)
	_, pjID := procSeedActor(t, ctx, pool, router, e, "proc_re_pj_"+e.label, "clinical.procedure.perform")

	procID := procCreate(t, router, e.token, e, itemID, false)
	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/reassign", e.token, e.companyID, e.merchantID, map[string]any{
		"assigned_to": pjID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("reassign requested = %d: %s", rec.Code, rec.Body.String())
	}
	if logs, _ := resp["data"].(map[string]any)["reassign_log"].([]any); len(logs) != 1 {
		t.Fatalf("reassign_log = %v, want 1 entri", resp["data"].(map[string]any)["reassign_log"])
	}
	var n int
	var from, to string
	if err := pool.QueryRow(ctx, `
		SELECT jsonb_array_length(reassign_log),
		       reassign_log->0->>'from', reassign_log->0->>'to'
		FROM clinical.procedure_taken WHERE id::text = $1`, procID).Scan(&n, &from, &to); err != nil {
		t.Fatalf("read reassign_log: %v", err)
	}
	if n != 1 || from != e.userID || to != pjID {
		t.Fatalf("reassign_log n=%d from=%s to=%s, want 1/%s/%s", n, from, to, e.userID, pjID)
	}

	// Timeline memuat kind procedure_reassigned untuk prosedur ini.
	rec, resp = cfDo(t, router, http.MethodGet, "/api/v1/admissions/"+e.admissionID+"/clinical-timeline", e.token, e.companyID, e.merchantID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("timeline = %d: %s", rec.Code, rec.Body.String())
	}
	items, _ := resp["data"].(map[string]any)["items"].([]any)
	found := false
	for _, it := range items {
		item := it.(map[string]any)
		if item["kind"] == "procedure_reassigned" && item["procedure_id"] == procID {
			found = true
		}
	}
	if !found {
		t.Fatalf("timeline has no procedure_reassigned item for %s", procID)
	}

	// in_progress → 409 not_requested.
	procID2 := procCreate(t, router, e.token, e, itemID, false)
	procStartOK(t, router, e.token, e, procID2)
	if rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID2+"/reassign", e.token, e.companyID, e.merchantID, map[string]any{
		"assigned_to": pjID,
	}); rec.Code != http.StatusConflict || resp["error"] != "not_requested" {
		t.Fatalf("reassign in_progress = %d %v, want 409 not_requested: %s", rec.Code, resp["error"], rec.Body.String())
	}
}

// TestProcedure_CompleteRecordsActor — PJ memulai, user lain (perm perform)
// menyelesaikan: completed_by = penyelesai ≠ performed_by (K7).
func TestProcedure_CompleteRecordsActor(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procactor")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-ACTOR", false)
	pjToken, pjID := procSeedActor(t, ctx, pool, router, e, "proc_act_pj_"+e.label, "clinical.procedure.perform")

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", e.token, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID, "requested_at": "2026-12-03T08:00:00+07:00",
		"location_id": e.locationID, "assigned_to": pjID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	procID := resp["data"].(map[string]any)["id"].(string)
	procStartOK(t, router, pjToken, e, procID)

	if rec, _ := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procID+"/complete", e.token, e.companyID, e.merchantID, map[string]any{
		"completed_at": "2026-12-03T10:00:00+07:00", "result_note": "selesai oleh user lain",
	}); rec.Code != http.StatusOK {
		t.Fatalf("complete = %d", rec.Code)
	}
	var completedBy, performedBy string
	if err := pool.QueryRow(ctx, `
		SELECT completed_by::text, performed_by::text
		FROM clinical.procedure_taken WHERE id::text = $1`, procID).Scan(&completedBy, &performedBy); err != nil {
		t.Fatalf("read actors: %v", err)
	}
	if completedBy != e.userID {
		t.Fatalf("completed_by = %s, want %s (penyelesai)", completedBy, e.userID)
	}
	if performedBy != pjID || performedBy == completedBy {
		t.Fatalf("performed_by = %s, want %s dan ≠ completed_by", performedBy, pjID)
	}
}

// TestProcedure_CancelCascadesMaterialRequests — order ber-kit: create
// membuat material_request 'requested' + notif gudang; cancel order →
// request ikut 'cancelled' (alasan = alasan order) dan notif terbaca.
func TestProcedure_CancelCascadesMaterialRequests(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "proccasc")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-CASC", false)
	st := procSeedStock(t, ctx, pool, e) // inventory item 'drug' + lokasi stok
	// Kit lines reference inventory.item_unit (NOT inventory.unit): insert the
	// base-unit purchase item_unit for the seeded item, then use its id.
	var unitID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO inventory.item_unit (company_id, item_id, unit_id, factor, is_default_purchase, is_default_issue)
		VALUES ($1,$2,(SELECT id FROM inventory.unit WHERE code = 'tablet' LIMIT 1),1.000,true,true)
		RETURNING id::text`, e.companyID, st.itemID).Scan(&unitID); err != nil {
		t.Fatalf("insert item_unit: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO core.service_item_material (company_id, merchant_id, service_item_id, item_id, quantity, unit_id)
		VALUES ($1,$2,$3,$4,1.000,$5)`,
		e.companyID, e.merchantID, itemID, st.itemID, unitID); err != nil {
		t.Fatalf("insert kit line: %v", err)
	}

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/admissions/"+e.admissionID+"/procedures", e.token, e.companyID, e.merchantID, map[string]any{
		"service_item_id": itemID, "requested_at": "2026-12-03T08:00:00+07:00",
		"location_id": e.locationID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	data := resp["data"].(map[string]any)
	reqIDs, _ := data["material_request_ids"].([]any)
	if len(reqIDs) != 1 {
		t.Fatalf("material_request_ids = %v, want 1 (kit → 1 lokasi asal farmasi)", data["material_request_ids"])
	}
	reqID := reqIDs[0].(string)
	var status string
	if err := pool.QueryRow(ctx,
		"SELECT status FROM inventory.material_request WHERE id::text = $1", reqID).Scan(&status); err != nil {
		t.Fatalf("read material_request: %v", err)
	}
	if status != "requested" {
		t.Fatalf("request status = %s, want requested", status)
	}

	if rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/procedures/"+procIDOf(t, resp)+"/cancel", e.token, e.companyID, e.merchantID, map[string]any{
		"reason": "pasien batal",
	}); rec.Code != http.StatusOK || resp["data"].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("cancel = %d: %s", rec.Code, rec.Body.String())
	}
	var cancelledBy, reason string
	if err := pool.QueryRow(ctx, `
		SELECT status, cancelled_by::text, cancelled_reason
		FROM inventory.material_request WHERE id::text = $1`, reqID).Scan(&status, &cancelledBy, &reason); err != nil {
		t.Fatalf("read cancelled request: %v", err)
	}
	if status != "cancelled" || cancelledBy != e.userID || reason != "pasien batal" {
		t.Fatalf("cascade status=%s by=%s reason=%s, want cancelled/%s/pasien batal", status, cancelledBy, e.userID, reason)
	}
	var unread int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM core.notification
		WHERE reference_table = 'inventory.material_request'
		  AND reference_id::text = $1 AND NOT is_read`, reqID).Scan(&unread); err != nil {
		t.Fatalf("read notifications: %v", err)
	}
	if unread != 0 {
		t.Fatalf("unread gudang notifications = %d, want 0 (is_read)", unread)
	}
}

// procIDOf extracts the created procedure id from a create response.
func procIDOf(t *testing.T, resp map[string]any) string {
	t.Helper()
	id, ok := resp["data"].(map[string]any)["id"].(string)
	if !ok || id == "" {
		t.Fatalf("create response has no data.id")
	}
	return id
}

// TestProcedure_RefusedConsentKeepsGate — consent signed dengan keputusan
// 'tidak_setuju' → start 409 consent_refused (K6).
func TestProcedure_RefusedConsentKeepsGate(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	router := newTestRouter(t, ctx, pool)
	e := procEnvSeed(t, ctx, pool, router, "procrefus")
	itemID := procSeedItem(t, ctx, pool, e, "PRC-REFUS", true)
	procID := procCreate(t, router, e.token, e, itemID, false)

	rec, resp := cfDo(t, router, http.MethodPost, "/api/v1/clinical/forms", e.token, e.companyID, e.merchantID, map[string]any{
		"admission_id":       e.admissionID,
		"form_type":          "consent_tindakan_prosedur",
		"procedure_taken_id": procID,
		"form_data": cfRawJSON(t, fmt.Sprintf(`{"sections":{},"keputusan":"tidak_setuju",`+
			`"saksi_nama":"Saksi Satu","saksi_user_id":%q,`+
			`"ttd_pasien":{"strokes":[{"x":1}]},"ttd_saksi":{"strokes":[{"x":1}]}}`, e.userID)),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create consent draft = %d: %s", rec.Code, rec.Body.String())
	}
	id := resp["data"].(map[string]any)["entry"].(map[string]any)["id"].(string)
	cfSignEntry(t, router, e.token, e.companyID, e.merchantID, id)

	if rec, resp := procStart(t, router, e.token, e, procID); rec.Code != http.StatusConflict || resp["error"] != "consent_refused" {
		t.Fatalf("start refused consent = %d %v, want 409 consent_refused: %s", rec.Code, resp["error"], rec.Body.String())
	}
}
