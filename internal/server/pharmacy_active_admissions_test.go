//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
)

// TestPharmacyActiveAdmissions covers the pharmacy active-admission picker
// (GET /pharmacy/active-admissions, halaman "Terima resep luar"):
//
// @AC-1 list hanya kunjungan outpatient berstatus registered (aktif) milik
//
//	merchant, dengan field kontrak id/person_id/patient_name/
//	medical_record_no/admission_at/admission_type/payer_name.
//
// @AC-2 filter q cocok nama pasien; q tanpa hasil = data kosong.
// @AC-3 user tanpa izin pharmacy.prescription.view → 403.
func TestPharmacyActiveAdmissions(t *testing.T) {
	ctx := context.Background()
	e := phNewEnv(t, "admsel")

	// Pasien aktif: person + MRN eksplisit + admission registered outpatient
	// (mergeSeedAdmission: payer 'self_pay' bernama "Payer <label>").
	activePerson := pcNewPerson(t, e.qeEnv, "Zulkarnaen Admsel")
	if _, err := e.pool.Exec(ctx,
		"UPDATE core.person SET medical_record_no = $1 WHERE id = $2",
		"MR-ADMSEL-01", activePerson); err != nil {
		t.Fatalf("set mrn: %v", err)
	}
	mergeSeedAdmission(t, ctx, e.pool, e.companyID, e.merchantID, activePerson, "ADMA")

	// Pasien non-aktif: admission registered lalu di-discharge → tidak boleh
	// muncul (hitungan dari definisi kontrak: status 'registered' saja).
	inactivePerson := pcNewPerson(t, e.qeEnv, "Pasien Selesai Admsel")
	mergeSeedAdmission(t, ctx, e.pool, e.companyID, e.merchantID, inactivePerson, "ADMB")
	if _, err := e.pool.Exec(ctx,
		"UPDATE operations.admission SET status = 'discharged' WHERE merchant_id = $1 AND person_id = $2",
		e.merchantID, inactivePerson); err != nil {
		t.Fatalf("discharge admission: %v", err)
	}

	// @AC-1 list tanpa q: hanya admission aktif.
	status, out := qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/active-admissions", nil)
	if status != http.StatusOK {
		t.Fatalf("list = %d %v", status, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("data = %d rows, want 1 (registered saja): %v", len(rows), out)
	}
	row := rows[0].(map[string]any)
	if row["person_id"] != activePerson {
		t.Fatalf("person_id = %v, want %s", row["person_id"], activePerson)
	}
	if row["patient_name"] != "Zulkarnaen Admsel" {
		t.Fatalf("patient_name = %v", row["patient_name"])
	}
	if row["medical_record_no"] != "MR-ADMSEL-01" {
		t.Fatalf("medical_record_no = %v", row["medical_record_no"])
	}
	if row["admission_type"] != "outpatient" {
		t.Fatalf("admission_type = %v", row["admission_type"])
	}
	if row["payer_name"] != "Payer ADMA" {
		t.Fatalf("payer_name = %v, want 'Payer ADMA' (kolom core.payer.name)", row["payer_name"])
	}
	if row["id"] == nil || row["admission_at"] == nil {
		t.Fatalf("id/admission_at wajib ada: %v", row)
	}
	meta := out["meta"].(map[string]any)
	if meta["limit"] == nil || meta["offset"] == nil {
		t.Fatalf("meta limit/offset wajib ada: %v", meta)
	}

	// @AC-2 q cocok nama → baris pasien; q tanpa hasil → data kosong.
	status, out = qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/active-admissions?q=Zulkarnaen", nil)
	if status != http.StatusOK {
		t.Fatalf("list q nama = %d %v", status, out)
	}
	if rows, _ = out["data"].([]any); len(rows) != 1 {
		t.Fatalf("q nama = %d rows, want 1", len(rows))
	}
	status, out = qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/active-admissions?q=MR-ADMSEL", nil)
	if status != http.StatusOK {
		t.Fatalf("list q mrn = %d %v", status, out)
	}
	if rows, _ = out["data"].([]any); len(rows) != 1 {
		t.Fatalf("q mrn = %d rows, want 1", len(rows))
	}
	status, out = qeRequest(t, e.qeEnv, http.MethodGet, "/api/v1/pharmacy/active-admissions?q=nieko", nil)
	if status != http.StatusOK {
		t.Fatalf("list q kosong = %d %v", status, out)
	}
	if rows, _ = out["data"].([]any); len(rows) != 0 {
		t.Fatalf("q tanpa hasil = %d rows, want 0", len(rows))
	}

	// @AC-3 tanpa izin pharmacy.prescription.view → 403.
	noPerm := mergeUserToken(t, ctx, e.pool, e.companyID, e.merchantID, "admsel.noperm", []string{})
	status, out = qeRequestToken(t, e.router, http.MethodGet, "/api/v1/pharmacy/active-admissions", noPerm, e.companyID, e.merchantID, nil)
	if status != http.StatusForbidden {
		t.Fatalf("tanpa izin = %d %v, want 403", status, out)
	}
}
