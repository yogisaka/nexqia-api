//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/yogisaka/nexqia-api/internal/auth"
)

// TestPharmacyReview_* / TestPharmacyLadder_* cover farmasi rajal wave 2
// (spec 2026-12-22-farmasi-rajal-rebaseline §R2.3/§R2.3a, AC-5): pengkajian
// resep (72/2016) verify gates (assessment incomplete / PRB / alergi exact /
// skrining external_in), tangga penyelesaian resep bermasalah (revision,
// co-sign telepon, takeover, hold, cancel) dan guard transisi status.

// phDoctorUser is a prescriber that is BOTH an app_user (can log decision
// endpoints) and a core.physician with SIP (resolvable prescriber identity).
type phDoctorUser struct {
	userID  string
	physID  string
	token   string
	phone   string
	address string
}

// phSeedDoctorUser seeds person+physician (+app_user with create/manage perms
// at the merchant) and returns the user id, physician id and a bearer token —
// pattern: incident_test.go seedIncidentViewer.
func phSeedDoctorUser(t *testing.T, ctx context.Context, e *phEnv, label, sip string) phDoctorUser {
	t.Helper()
	phone := "0815000000" + label
	address := "Jl. Dokter " + label
	var personID, userID, roleID string
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.person (company_id, full_name, gender, phone, address) VALUES ($1,$2,'male',$3,$4) RETURNING id::text",
		e.companyID, "Dr. "+label, phone, address).Scan(&personID); err != nil {
		t.Fatalf("seed doctor person %s: %v", label, err)
	}
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.app_user (company_id, person_id, username, password_hash, is_active) VALUES ($1,$2,$3,'x-hash',true) RETURNING id::text",
		e.companyID, personID, "phdoc-"+label).Scan(&userID); err != nil {
		t.Fatalf("seed doctor user %s: %v", label, err)
	}
	// Tanpa SIP: sengaja TANPA baris physician — takeover guard
	// GetActivePhysicianIdentityByUser menuntut baris physician aktif.
	if sip != "" {
		if err := e.pool.QueryRow(ctx,
			"INSERT INTO core.physician (company_id, merchant_id, person_id, sip_number) VALUES ($1,$2,$3,$4) RETURNING id::text",
			e.companyID, e.merchantID, personID, sip).Scan(&roleID); err != nil {
			t.Fatalf("seed physician %s: %v", label, err)
		}
	}
	physID := roleID
	if err := e.pool.QueryRow(ctx,
		"INSERT INTO core.role (company_id, name, is_system, requires_physician_data) VALUES ($1,$2,false,false) RETURNING id::text",
		e.companyID, "Pharmacy Doctor "+label).Scan(&roleID); err != nil {
		t.Fatalf("seed doctor role: %v", err)
	}
	if _, err := e.pool.Exec(ctx,
		"INSERT INTO core.role_permission (role_id, permission_id) SELECT $1, p.id FROM core.permission p WHERE p.code IN ('pharmacy.prescription.create','pharmacy.prescription.manage')",
		roleID); err != nil {
		t.Fatalf("grant doctor perms: %v", err)
	}
	if _, err := e.pool.Exec(ctx,
		"INSERT INTO core.user_merchant_role (user_id, merchant_id, role_id) VALUES ($1,$2,$3)",
		userID, e.merchantID, roleID); err != nil {
		t.Fatalf("assign doctor role: %v", err)
	}
	token, err := auth.GenerateToken(testJWTSecret, userID, e.companyID, e.merchantID, roleID, "phdoc-"+label, "ph-doctor-device", time.Hour)
	if err != nil {
		t.Fatalf("generate doctor token: %v", err)
	}
	return phDoctorUser{userID: userID, physID: physID, token: token, phone: phone, address: address}
}

// phOrderAs posts an order with an explicit prescriber_user_id (a doctor user)
// and returns the created prescription map.
func phOrderAs(t *testing.T, e *phEnv, admissionID, prescriberUserID string, items []map[string]any) map[string]any {
	t.Helper()
	body := phOrderBody(admissionID, items)
	body["apotek_location_id"] = e.apotekID
	body["prescriber_user_id"] = prescriberUserID
	status, out := phOrder(t, e, body)
	return payMapData(t, status, out, http.StatusCreated)
}

// phExternalOrder posts a valid external_in order (scan + prescriber + origin
// + today date) and returns the created prescription map.
func phExternalOrder(t *testing.T, e *phEnv, admissionID, mediaID string, items []map[string]any) map[string]any {
	t.Helper()
	loc, _ := time.LoadLocation("Asia/Jakarta")
	today := time.Now().In(loc).Format("2006-01-02")
	body := phOrderBody(admissionID, items)
	body["apotek_location_id"] = e.apotekID
	body["external_scan_media_id"] = mediaID
	body["prescriber"] = map[string]any{"name": "Dr. Luar", "sip": "SIP-LUAR", "address": "Jl. Luar 2", "phone": "081300000001"}
	body["origin"] = map[string]any{"kind": "klinik", "name": "Klinik Sebelah", "address": "Jl. Sebelah 3", "license_no": "LIC-1"}
	body["external_rx_date"] = today
	status, out := qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/external", body)
	return payMapData(t, status, out, http.StatusCreated)
}

// phVerify posts verify and asserts the expected status code.
func phVerify(t *testing.T, e *phEnv, rxID string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/verify", body)
}

// phReviewOne submits a single assessment item.
func phReviewOne(t *testing.T, e *phEnv, rxID, group, key, result string, resolved bool) {
	t.Helper()
	status, out := qeRequest(t, e.qeEnv, http.MethodPost,
		"/api/v1/pharmacy/prescriptions/"+rxID+"/review", map[string]any{"reviews": []map[string]any{
			{"group_name": group, "item_key": key, "result": result, "resolved": resolved, "note": "catatan " + key},
		}})
	payMapData(t, status, out, http.StatusOK)
}

// phEvents fetches the prescription detail and returns its events list.
func phEvents(t *testing.T, e *phEnv, rxID string) []map[string]any {
	t.Helper()
	status, out := qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/prescriptions/"+rxID, nil)
	detail := payMapData(t, status, out, http.StatusOK)
	raw, _ := detail["events"].([]any)
	evs := make([]map[string]any, 0, len(raw))
	for _, ev := range raw {
		if m, ok := ev.(map[string]any); ok {
			evs = append(evs, m)
		}
	}
	return evs
}

// phHasEvent asserts an event kind exists.
func phHasEvent(t *testing.T, evs []map[string]any, kind string) {
	t.Helper()
	for _, ev := range evs {
		if ev["kind"] == kind {
			return
		}
	}
	t.Fatalf("event %q tidak ditemukan di %d events", kind, len(evs))
}

// phItemField reads one editable field of a prescription item straight from DB.
func phItemField(t *testing.T, e *phEnv, rxID, itemID, col string) string {
	t.Helper()
	var v string
	if err := e.pool.QueryRow(context.Background(),
		"SELECT "+col+"::text FROM pharmacy.prescription_item WHERE prescription_id = $1::uuid AND item_id = $2::uuid",
		rxID, itemID).Scan(&v); err != nil {
		t.Fatalf("read item %s: %v", col, err)
	}
	return v
}

// phItemLineStatus reads line_status of a prescription item.
func phItemLineStatus(t *testing.T, e *phEnv, rxID, itemID string) string {
	return phItemField(t, e, rxID, itemID, "line_status")
}

// phMedia seeds one ready media row and links it to the admission with the
// given purpose; returns the media id.
func phMedia(t *testing.T, e *phEnv, admissionID, purpose, key string) string {
	t.Helper()
	var mediaID string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO core.media (company_id, merchant_id, storage_provider, storage_key, original_filename, mime_type, size_bytes, checksum_sha256, status, uploaded_by)
		VALUES ($1,$2,'s3_cdn',$3,$3,'application/pdf',2048,$3,'ready',$4)
		RETURNING id::text`,
		e.companyID, e.merchantID, key, e.userID).Scan(&mediaID); err != nil {
		t.Fatalf("seed media %s: %v", key, err)
	}
	if _, err := e.pool.Exec(context.Background(),
		"INSERT INTO core.media_link (media_id, owner_table, owner_id, purpose, created_by) VALUES ($1,'admission',$2,$3,$4)",
		mediaID, admissionID, purpose, e.userID); err != nil {
		t.Fatalf("seed media_link %s: %v", purpose, err)
	}
	return mediaID
}

// ---- @AC-5 verify gates (pengkajian) ----

// TestPharmacyReview_VerifyGates — verify guards: assessment incomplete,
// PRB tanpa berkas (lalu sukses dengan berkas), alergi exact tanpa override
// (lalu sukses dengan override beralasan), external_in wajib 3 butir
// skrining (kelengkapan belum diisi → assessment incomplete), dan sukses →
// verified + charge dibuat + event charge_created.
func TestPharmacyReview_VerifyGates(t *testing.T) {
	e := phNewEnv(t, "gates")

	t.Run("assessment_incomplete", func(t *testing.T) {
		adm := phAdmission(t, e, "gate-inc", e.phySip)
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)
		// Belum ada pengkajian sama sekali.
		status, out = phVerify(t, e, rxID, map[string]any{})
		phWantError(t, status, out, http.StatusBadRequest, "assessment incomplete")
		// Butir wajib masih 'pending' tetap dianggap belum selesai.
		phReviewOne(t, e, rxID, "klinis", "indikasi", "pending", false)
		status, out = phVerify(t, e, rxID, map[string]any{})
		phWantError(t, status, out, http.StatusBadRequest, "assessment incomplete")
	})

	t.Run("prb_without_document", func(t *testing.T) {
		adm := phAdmission(t, e, "gate-prb", e.phySip)
		// Payer utama BPJS → guard PRB aktif.
		bpjsID := pcCreatePayer(t, e.qeEnv, "BPJS-PHB", "BPJS PRB", "bpjs")
		if _, err := e.pool.Exec(context.Background(),
			"UPDATE operations.admission SET primary_payer_id = $1::uuid WHERE id = $2::uuid", bpjsID, adm); err != nil {
			t.Fatalf("set bpjs payer: %v", err)
		}
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		body["is_prb"] = true
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)
		phReviewsAll(t, e, rxID)

		// Tanpa berkas → 400.
		status, out = phVerify(t, e, rxID, map[string]any{})
		phWantError(t, status, out, http.StatusBadRequest, "prb document required")

		// Dengan berkas berkas_prb yang cocok payload → sukses.
		mediaID := phMedia(t, e, adm, "berkas_prb", "merchant/prb-gates")
		status, out = phVerify(t, e, rxID, map[string]any{"prb_media_id": mediaID})
		payMapData(t, status, out, http.StatusOK)
	})

	t.Run("allergy_exact_requires_override", func(t *testing.T) {
		adm := phAdmission(t, e, "gate-alg", e.phySip)
		var personID string
		if err := e.pool.QueryRow(context.Background(),
			"SELECT person_id::text FROM operations.admission WHERE id = $1::uuid", adm).Scan(&personID); err != nil {
			t.Fatalf("find person: %v", err)
		}
		// Nama item bebas = "Paracetamol Bebas gates" → cocok persis.
		itemName := "Paracetamol Bebas gates"
		if _, err := e.pool.Exec(context.Background(),
			"INSERT INTO core.patient_allergy (company_id, person_id, allergy_type, substance_name, is_active) VALUES ($1,$2,'drug',$3,true)",
			e.companyID, personID, itemName); err != nil {
			t.Fatalf("seed allergy: %v", err)
		}
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)
		phReviewsAll(t, e, rxID)

		// Tanpa override → 400.
		status, out = phVerify(t, e, rxID, map[string]any{})
		phWantError(t, status, out, http.StatusBadRequest, "allergy block override required")
		// Override tanpa alasan → tetap 400.
		status, out = phVerify(t, e, rxID, map[string]any{
			"allergy_block_override": map[string]any{"reason": "  "},
		})
		phWantError(t, status, out, http.StatusBadRequest, "allergy block override required")
		// Override beralasan → sukses + event allergy_block_override.
		status, out = phVerify(t, e, rxID, map[string]any{
			"allergy_block_override": map[string]any{"reason": "pasien toleran, konfirmasi dokter"},
		})
		payMapData(t, status, out, http.StatusOK)
		phHasEvent(t, phEvents(t, e, rxID), "allergy_block_override")
	})

	t.Run("external_in_requires_3_screening", func(t *testing.T) {
		adm := phAdmission(t, e, "gate-ext", "")
		mediaID := phMedia(t, e, adm, "rx_scan", "merchant/rx-scan-gates")
		rx := phExternalOrder(t, e, adm, mediaID, []map[string]any{phItem(e.bebas, 2)})
		rxID, _ := rx["id"].(string)

		// 18 butir tanpa skrining.kelengkapan (wajib hanya external_in) → 400.
		phReviewsAll(t, e, rxID)
		status, out := phVerify(t, e, rxID, map[string]any{})
		phWantError(t, status, out, http.StatusBadRequest, "assessment incomplete")

		// Butir kelengkapan diisi → sukses.
		phReviewOne(t, e, rxID, "skrining", "kelengkapan", "sesuai", true)
		status, out = phVerify(t, e, rxID, map[string]any{})
		data := payMapData(t, status, out, http.StatusOK)
		if got, _ := data["prescription"].(map[string]any)["status"].(string); got != "verified" {
			t.Fatalf("external_in status = %v, want verified", data["prescription"])
		}
	})

	t.Run("success_verified_charge_and_event", func(t *testing.T) {
		adm := phAdmission(t, e, "gate-ok", e.phySip)
		body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)
		phReviewsAll(t, e, rxID)

		status, out = phVerify(t, e, rxID, map[string]any{})
		data := payMapData(t, status, out, http.StatusOK)
		header, _ := data["prescription"].(map[string]any)
		if got, _ := header["status"].(string); got != "verified" {
			t.Fatalf("status = %v, want verified", header["status"])
		}
		charges, _ := data["charges"].([]any)
		if len(charges) == 0 {
			t.Fatalf("verify sukses harus membuat charge, dapat %v", data["charges"])
		}
		var nCharges int
		if err := e.pool.QueryRow(context.Background(),
			"SELECT COUNT(*) FROM operations.charge WHERE source_ref = $1::uuid AND status = 'active'", rxID).Scan(&nCharges); err != nil {
			t.Fatalf("count charges: %v", err)
		}
		if nCharges != len(charges) {
			t.Fatalf("charge DB = %d, respons = %d", nCharges, len(charges))
		}
		phHasEvent(t, phEvents(t, e, rxID), "charge_created")
	})
}

// ---- @AC-5 status transition guard ----

// TestPharmacyReview_StatusGuard — transisi liar ditolak 409 invalid status
// transition: review pada resep verified, dan revision-request pada resep
// cancelled.
func TestPharmacyReview_StatusGuard(t *testing.T) {
	e := phNewEnv(t, "sguard")
	adm := phAdmission(t, e, "sguard", e.phySip)
	body := phOrderBody(adm, []map[string]any{phItem(e.bebas, 2)})
	body["apotek_location_id"] = e.apotekID
	status, out := phOrder(t, e, body)
	rx := payMapData(t, status, out, http.StatusCreated)
	rxID, _ := rx["id"].(string)

	// verified → review ditolak (verified tidak bisa kembali ke verified).
	phReviewsAll(t, e, rxID)
	status, out = phVerify(t, e, rxID, map[string]any{})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost,
		"/api/v1/pharmacy/prescriptions/"+rxID+"/review", map[string]any{"reviews": []map[string]any{
			{"group_name": "klinis", "item_key": "indikasi", "result": "sesuai", "resolved": true},
		}})
	phWantError(t, status, out, http.StatusConflict, "invalid status transition")

	// cancelled → revision-request ditolak.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/cancel",
		map[string]any{"reason": "tes transisi liar", "cancel_actor": "patient"})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/revision-request",
		map[string]any{"items": []map[string]any{{"item_id": e.bebas, "usulan": "ganti dosis", "alasan": "tes"}}})
	phWantError(t, status, out, http.StatusConflict, "invalid status transition")
}

// ---- @AC-5 tangga tingkat 1: revision ----

// TestPharmacyLadder_Revision — revision-request oleh apoteker → status
// revision_requested; keputusan oleh dokter SELAIN prescriber → 400 revision
// not allowed; approve oleh prescriber mengubah nilai item + line_status
// changed + event revision_decided, status kembali ordered.
func TestPharmacyLadder_Revision(t *testing.T) {
	e := phNewEnv(t, "rev")
	ctx := context.Background()
	doctor := phSeedDoctorUser(t, ctx, e, "revdoc", "SIP-REV")
	adm := phAdmission(t, e, "rev", e.phySip)
	rx := phOrderAs(t, e, adm, doctor.userID, []map[string]any{phItem(e.bebas, 2)})
	rxID, _ := rx["id"].(string)

	// Apoteker (owner) mengusulkan perbaikan → revision_requested.
	status, out := qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/revision-request",
		map[string]any{"items": []map[string]any{{"item_id": e.bebas, "usulan": "dosis 2 tablet", "alasan": "dosis melebihi standar"}}})
	data := payMapData(t, status, out, http.StatusOK)
	if got, _ := data["status"].(string); got != "revision_requested" {
		t.Fatalf("revision status = %v, want revision_requested", data["status"])
	}
	phHasEvent(t, phEvents(t, e, rxID), "revision_requested")

	// Keputusan oleh BUKAN prescriber (owner ≠ doctor) → 400.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/revision-decision",
		map[string]any{"decision": "approve", "items": []map[string]any{
			{"item_id": e.bebas, "field": "dose", "lama": "1 tablet", "baru": "2 tablet"},
		}})
	phWantError(t, status, out, http.StatusBadRequest, "revision not allowed")

	// Approve oleh prescriber → ordered + item berubah.
	status, out = qeRequestToken(t, e.router, http.MethodPost,
		"/api/v1/pharmacy/prescriptions/"+rxID+"/revision-decision", doctor.token, e.companyID, e.merchantID,
		map[string]any{"decision": "approve", "items": []map[string]any{
			{"item_id": e.bebas, "field": "dose", "lama": "1 tablet", "baru": "2 tablet"},
		}})
	data = payMapData(t, status, out, http.StatusOK)
	if got, _ := data["status"].(string); got != "ordered" {
		t.Fatalf("decision status = %v, want ordered", data["status"])
	}
	if got := phItemField(t, e, rxID, e.bebas, "dose"); got != "2 tablet" {
		t.Fatalf("item dose = %q, want 2 tablet", got)
	}
	if got := phItemLineStatus(t, e, rxID, e.bebas); got != "changed" {
		t.Fatalf("line_status = %q, want changed", got)
	}
	phHasEvent(t, phEvents(t, e, rxID), "revision_decided")
}

// ---- @AC-5 tangga tingkat 2: phone cosign ----

// TestPharmacyLadder_Cosign — bukti kurang / nomor beda tanpa alasan /
// narkotika / item bukan baris resep semuanya ditolak dengan literal kontrak;
// sukses mengubah item + line_status changed + event phone_cosign, status
// tetap ordered.
func TestPharmacyLadder_Cosign(t *testing.T) {
	e := phNewEnv(t, "cos")
	ctx := context.Background()
	doctor := phSeedDoctorUser(t, ctx, e, "cosdoc", "SIP-COS")

	t.Run("narcotic_not_allowed", func(t *testing.T) {
		adm := phAdmission(t, e, "cos-nark", e.phySip)
		body := phOrderBody(adm, []map[string]any{phItem(e.narkotika, 1)})
		body["apotek_location_id"] = e.apotekID
		status, out := phOrder(t, e, body)
		rx := payMapData(t, status, out, http.StatusCreated)
		rxID, _ := rx["id"].(string)
		status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/phone-cosign",
			map[string]any{"waktu": "2026-12-23T10:00:00+07:00", "phone": doctor.phone, "doctor_name": "Dr. cosdoc",
				"changes": []map[string]any{{"item_id": e.narkotika, "field": "dose", "lama": "1 tablet", "baru": "2 tablet"}}})
		phWantError(t, status, out, http.StatusBadRequest, "cosign narcotic not allowed")
	})

	adm := phAdmission(t, e, "cos", e.phySip)
	rx := phOrderAs(t, e, adm, doctor.userID, []map[string]any{phItem(e.bebas, 2)})
	rxID, _ := rx["id"].(string)

	post := func(body map[string]any) (int, map[string]any) {
		t.Helper()
		return qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/phone-cosign", body)
	}
	change := func(itemID, field, lama, baru string) map[string]any {
		return map[string]any{"item_id": itemID, "field": field, "lama": lama, "baru": baru}
	}

	t.Run("evidence_incomplete", func(t *testing.T) {
		// Nama dokter kosong.
		b := map[string]any{"waktu": "2026-12-23T10:00:00+07:00", "phone": doctor.phone, "doctor_name": "  ",
			"changes": []map[string]any{change(e.bebas, "frequency", "3x1", "2x1")}}
		status, out := post(b)
		phWantError(t, status, out, http.StatusBadRequest, "cosign evidence incomplete")
		// Nilai lama tidak cocok dengan nilai item saat ini.
		b["doctor_name"] = "Dr. cosdoc"
		b["changes"] = []map[string]any{change(e.bebas, "frequency", "4x1", "2x1")}
		status, out = post(b)
		phWantError(t, status, out, http.StatusBadRequest, "cosign evidence incomplete")
		// Bukti per-baris lama kosong.
		b["changes"] = []map[string]any{change(e.bebas, "frequency", "  ", "2x1")}
		status, out = post(b)
		phWantError(t, status, out, http.StatusBadRequest, "cosign evidence incomplete")
	})

	t.Run("phone_mismatch_without_reason", func(t *testing.T) {
		b := map[string]any{"waktu": "2026-12-23T10:00:00+07:00", "phone": "081999999999", "doctor_name": "Dr. cosdoc",
			"changes": []map[string]any{change(e.bebas, "frequency", "3x1", "2x1")}}
		status, out := post(b)
		phWantError(t, status, out, http.StatusBadRequest, "cosign phone number mismatch")
		// Nomor beda DENGAN alasan → lolos guard nomor (jadi sukses di bawah).
		b["alasan_beda"] = "dokter memakai nomor prbaktek"
		status, out = post(b)
		payMapData(t, status, out, http.StatusOK)
		phHasEvent(t, phEvents(t, e, rxID), "phone_cosign")
	})

	t.Run("unknown_item_rejected", func(t *testing.T) {
		b := map[string]any{"waktu": "2026-12-23T10:00:00+07:00", "phone": doctor.phone, "doctor_name": "Dr. cosdoc",
			"changes": []map[string]any{change("00000000-0000-0000-0000-00000000c051", "frequency", "3x1", "2x1")}}
		status, out := post(b)
		phWantError(t, status, out, http.StatusBadRequest, "cosign evidence incomplete")
	})

	t.Run("success_changes_item", func(t *testing.T) {
		// Guard nomor sudah lewat (test sebelumnya mengubah frequency ke 2x1);
		// cosign lanjutan mengubah dose dengan bukti lengkap nomor prescriber.
		b := map[string]any{"waktu": "2026-12-23T10:05:00+07:00", "phone": doctor.phone, "doctor_name": "Dr. cosdoc",
			"changes": []map[string]any{change(e.bebas, "dose", "1 tablet", "2 tablet")}}
		status, out := post(b)
		data := payMapData(t, status, out, http.StatusOK)
		if got, _ := data["status"].(string); got != "ordered" {
			t.Fatalf("status setelah cosign = %v, want ordered", data["status"])
		}
		if got := phItemField(t, e, rxID, e.bebas, "dose"); got != "2 tablet" {
			t.Fatalf("item dose = %q, want 2 tablet", got)
		}
		if got := phItemLineStatus(t, e, rxID, e.bebas); got != "changed" {
			t.Fatalf("line_status = %q, want changed", got)
		}
		phHasEvent(t, phEvents(t, e, rxID), "phone_cosign")
	})
}

// ---- @AC-5 tangga tingkat 4: hold + cancel ----

// TestPharmacyLadder_HoldCancel — hold menyimpan escalate_at = now +
// hold_sla_minutes setting; batal oleh fasilitas (bukan prescriber) → 400
// cancel not allowed; batal pasien (petugas manage) dan batal dokter
// (prescriber) → cancelled + charge aktif di-void + event charge_voided.
func TestPharmacyLadder_HoldCancel(t *testing.T) {
	e := phNewEnv(t, "hold")
	ctx := context.Background()
	doctor := phSeedDoctorUser(t, ctx, e, "holddoc", "SIP-HOLD")

	// SLA setting merchant (lazy-create default).
	status, out := qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/settings", nil)
	setting := payMapData(t, status, out, http.StatusOK)
	slaMin, _ := setting["hold_sla_minutes"].(float64)

	adm := phAdmission(t, e, "hold", e.phySip)
	rx := phOrderAs(t, e, adm, doctor.userID, []map[string]any{phItem(e.bebas, 2)})
	rxID, _ := rx["id"].(string)

	// Hold dengan alasan → on_hold + escalate_at sesuai SLA.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/hold",
		map[string]any{"reason": "menunggu konfirmasi dosis"})
	data := payMapData(t, status, out, http.StatusOK)
	if got, _ := data["status"].(string); got != "on_hold" {
		t.Fatalf("hold status = %v, want on_hold", data["status"])
	}
	holdAt, err1 := time.Parse(time.RFC3339, data["hold_at"].(string))
	escAt, err2 := time.Parse(time.RFC3339, data["escalate_at"].(string))
	if err1 != nil || err2 != nil {
		t.Fatalf("hold_at/escalate_at tidak valid: %v %v (%v)", data["hold_at"], data["escalate_at"], err1)
	}
	if want := time.Duration(slaMin) * time.Minute; escAt.Sub(holdAt) != want {
		t.Fatalf("escalate_at - hold_at = %v, want %v (SLA setting)", escAt.Sub(holdAt), want)
	}
	phHasEvent(t, phEvents(t, e, rxID), "hold")

	// Batal oleh fasilitas: cancel_actor=physician tapi pemanggil bukan
	// prescriber → 400 cancel not allowed.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/cancel",
		map[string]any{"reason": "batal sepihak fasilitas", "cancel_actor": "physician"})
	phWantError(t, status, out, http.StatusBadRequest, "cancel not allowed")

	// Release-hold → kembali ordered.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/release-hold", nil)
	data = payMapData(t, status, out, http.StatusOK)
	if got, _ := data["status"].(string); got != "ordered" {
		t.Fatalf("release-hold status = %v, want ordered", data["status"])
	}

	// Batal pasien oleh petugas manage pada resep verified dengan charge →
	// cancelled + seluruh charge aktif di-void + event charge_voided.
	phReviewsAll(t, e, rxID)
	status, out = phVerify(t, e, rxID, map[string]any{})
	payMapData(t, status, out, http.StatusOK)
	var nActive int
	if err := e.pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM operations.charge WHERE source_ref = $1::uuid AND status = 'active'", rxID).Scan(&nActive); err != nil {
		t.Fatalf("count active charges: %v", err)
	}
	if nActive == 0 {
		t.Fatalf("prasyarat gagal: verify harus membuat charge aktif")
	}
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/cancel",
		map[string]any{"reason": "pasien memilih pulang", "cancel_actor": "patient"})
	data = payMapData(t, status, out, http.StatusOK)
	if got, _ := data["status"].(string); got != "cancelled" {
		t.Fatalf("cancel pasien status = %v, want cancelled", data["status"])
	}
	var nStillActive int
	if err := e.pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM operations.charge WHERE source_ref = $1::uuid AND status = 'active'", rxID).Scan(&nStillActive); err != nil {
		t.Fatalf("count charges after void: %v", err)
	}
	if nStillActive != 0 {
		t.Fatalf("charge aktif setelah cancel = %d, want 0", nStillActive)
	}
	phHasEvent(t, phEvents(t, e, rxID), "charge_voided")
	phHasEvent(t, phEvents(t, e, rxID), "cancelled")

	// Batal dokter oleh prescriber sendiri (izin create) → cancelled.
	adm2 := phAdmission(t, e, "hold-doc", e.phySip)
	rx2 := phOrderAs(t, e, adm2, doctor.userID, []map[string]any{phItem(e.bebas, 1)})
	rx2ID, _ := rx2["id"].(string)
	status, out = qeRequestToken(t, e.router, http.MethodPost,
		"/api/v1/pharmacy/prescriptions/"+rx2ID+"/cancel", doctor.token, e.companyID, e.merchantID,
		map[string]any{"reason": "terapi dihentikan", "cancel_actor": "physician"})
	data = payMapData(t, status, out, http.StatusOK)
	if got, _ := data["status"].(string); got != "cancelled" {
		t.Fatalf("cancel dokter status = %v, want cancelled", data["status"])
	}
	if got, _ := data["cancel_actor"].(string); got != "physician" {
		t.Fatalf("cancel_actor = %v, want physician", data["cancel_actor"])
	}
}

// ---- @AC-5 tangga tingkat 3: takeover ----

// TestPharmacyLadder_Takeover — dokter lain dengan SIP aktif mengambil alih
// resep revision_requested → status ordered + snapshot prescriber baru +
// event takeover; tanpa SIP aktif → 400 prescriber sip required; pada resep
// verified → 409 invalid status transition.
func TestPharmacyLadder_Takeover(t *testing.T) {
	e := phNewEnv(t, "take")
	ctx := context.Background()
	doctor := phSeedDoctorUser(t, ctx, e, "takedoc", "SIP-TAKE")
	noSip := phSeedDoctorUser(t, ctx, e, "takenosip", "")
	adm := phAdmission(t, e, "take", e.phySip)

	// Resep revision_requested dari prescriber doctor.
	rx := phOrderAs(t, e, adm, doctor.userID, []map[string]any{phItem(e.bebas, 2)})
	rxID, _ := rx["id"].(string)
	status, out := qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/revision-request",
		map[string]any{"items": []map[string]any{{"item_id": e.bebas, "usulan": "ganti aturan pakai", "alasan": "tes takeover"}}})
	payMapData(t, status, out, http.StatusOK)

	// Prescriber baru tanpa SIP aktif → 400.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/takeover",
		map[string]any{"prescriber_user_id": noSip.userID})
	phWantError(t, status, out, http.StatusBadRequest, "prescriber sip required")

	// Dokter lain dengan SIP → ordered + prescriber baru + event.
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rxID+"/takeover",
		map[string]any{"prescriber_user_id": doctor.userID})
	data := payMapData(t, status, out, http.StatusOK)
	if got, _ := data["status"].(string); got != "ordered" {
		t.Fatalf("takeover status = %v, want ordered", data["status"])
	}
	if got, _ := data["prescriber_user_id"].(string); got != doctor.userID {
		t.Fatalf("prescriber_user_id = %v, want %s", data["prescriber_user_id"], doctor.userID)
	}
	snap, _ := data["prescriber_snapshot"].(map[string]any)
	if got, _ := snap["phone"].(string); got != doctor.phone {
		t.Fatalf("snapshot phone = %v, want %s", snap["phone"], doctor.phone)
	}
	phHasEvent(t, phEvents(t, e, rxID), "takeover")

	// Resep verified tidak bisa di-takeover → 409.
	adm2 := phAdmission(t, e, "take-verified", e.phySip)
	rx2 := phOrderAs(t, e, adm2, doctor.userID, []map[string]any{phItem(e.bebas, 1)})
	rx2ID, _ := rx2["id"].(string)
	phReviewsAll(t, e, rx2ID)
	status, out = phVerify(t, e, rx2ID, map[string]any{})
	payMapData(t, status, out, http.StatusOK)
	status, out = qeRequest(t, e.qeEnv, http.MethodPost, "/api/v1/pharmacy/prescriptions/"+rx2ID+"/takeover",
		map[string]any{"prescriber_user_id": doctor.userID})
	phWantError(t, status, out, http.StatusConflict, "invalid status transition")
}
