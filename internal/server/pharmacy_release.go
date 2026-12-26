// internal/server/pharmacy_release.go
// Gerbang penyerahan resep (payung 13 K1a / spec farmasi-rajal §R2.7): kebijakan
// release merchant (pay_first|trust) + seam pembayaran untuk plan kasir.
package server

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// SEAM:PAYMENT — diisi plan kasir (payung 13 K1a / plan-03 Task 2). Kontrak:
// kembalikan (nilai string numerik cents, known bool, err). due = Σ split
// pasien (charge aktif) + Σ receivable_adjustment to_patient; paid = Σ
// payment_allocation (SEMUA source). Lunas menurut §T.5: 0 ≤ due − paid < 100
// sen (selisih pembulatan) → kembalikan due agar unpaid ≤ 0 di gate;
// paid ≥ due → kembalikan paid. known = kunjungan punya baris tagihan.
func paymentStatusForAdmission(ctx context.Context, q *sqlcgen.Queries, admissionID pgtype.UUID) (string, bool, error) {
	totals, err := q.SumAdmissionSplitTotals(ctx, admissionID)
	if err != nil {
		return "", false, err
	}
	due, err := numericToCents(totals.PatientTotal)
	if err != nil {
		return "", false, err
	}
	adjusts, err := q.ListReceivableAdjustmentsForAdmission(ctx, admissionID)
	if err != nil {
		return "", false, err
	}
	for _, ra := range adjusts {
		c, err := numericToCents(ra.Amount)
		if err != nil {
			return "", false, err
		}
		due += c
	}
	allocs, err := q.SumPaymentAllocationsBySource(ctx, admissionID)
	if err != nil {
		return "", false, err
	}
	paid := int64(0)
	for _, a := range allocs {
		c, err := numericToCents(a.Total)
		if err != nil {
			return "", false, err
		}
		paid += c
	}
	known := totals.SplitCount > 0 || len(adjusts) > 0
	if !known {
		return "0", false, nil
	}
	if paid < due && due-paid < 100 {
		return formatCents(due), true, nil
	}
	return formatCents(paid), true, nil
}

// releaseInfo computes the release gate of one prescription: policy comes from
// the merchant setting (lazy-created), patient_unpaid = Σ charge_split
// party='patient' (active charges) − recorded patient payment. Blocked cases
// (billing_blocked_c6, external prescriptions, fully payer-covered bills) and
// the 'trust' policy dispense freely; 'pay_first' requires the patient share
// to be settled (reason "payment required").
func releaseInfo(ctx context.Context, q *sqlcgen.Queries, rx *sqlcgen.PharmacyPrescription, companyID, merchantID pgtype.UUID) (gin.H, error) {
	setting, err := q.GetPharmacyMerchantSetting(ctx, sqlcgen.GetPharmacyMerchantSettingParams{
		MerchantID: merchantID, CompanyID: companyID,
	})
	if err != nil {
		return nil, err
	}

	totals, err := q.SumAdmissionSplitTotals(ctx, rx.AdmissionID)
	if err != nil {
		return nil, err
	}
	patientTotal, err := numericToCents(totals.PatientTotal)
	if err != nil {
		return nil, err
	}
	paidRaw, _, err := paymentStatusForAdmission(ctx, q, rx.AdmissionID)
	if err != nil {
		return nil, err
	}
	paid, err := parseCents(paidRaw)
	if err != nil {
		return nil, err
	}

	unpaid := patientTotal - paid
	fullPayerCoverage := totals.SplitCount > 0 && patientTotal == 0
	external := rx.Kind == "external_out" || rx.Status == "external"

	canDispense := false
	reason := ""
	switch {
	case rx.BillingBlockedC6, external, fullPayerCoverage:
		canDispense = true
	case setting.ReleasePolicy == "pay_first":
		if paid > 0 && unpaid <= 0 {
			canDispense = true
		} else {
			reason = "payment required"
		}
	default: // "trust"
		canDispense = true
	}

	info := gin.H{
		"policy":         setting.ReleasePolicy,
		"patient_unpaid": formatCents(unpaid),
		"can_dispense":   canDispense,
	}
	if reason != "" {
		info["reason"] = reason
	}
	return info, nil
}

// rowToPrescription copies the flat GetPrescriptionByID join row back into the
// base pharmacy.prescription struct (releaseInfo and other helpers take it).
func rowToPrescription(r sqlcgen.GetPrescriptionByIDRow) *sqlcgen.PharmacyPrescription {
	return &sqlcgen.PharmacyPrescription{
		ID:                  r.ID,
		CompanyID:           r.CompanyID,
		MerchantID:          r.MerchantID,
		AdmissionID:         r.AdmissionID,
		PrescriptionNo:      r.PrescriptionNo,
		Status:              r.Status,
		Kind:                r.Kind,
		IsCito:              r.IsCito,
		IterRequested:       r.IterRequested,
		IterQuota:           r.IterQuota,
		IsChronic:           r.IsChronic,
		IsPrb:               r.IsPrb,
		IsDischargeMed:      r.IsDischargeMed,
		ContainsNarcotic:    r.ContainsNarcotic,
		PrescriberUserID:    r.PrescriberUserID,
		PrescriberSnapshot:  r.PrescriberSnapshot,
		ExternalOrigin:      r.ExternalOrigin,
		ExternalScanMediaID: r.ExternalScanMediaID,
		ExternalRxDate:      r.ExternalRxDate,
		ApotekLocationID:    r.ApotekLocationID,
		PharmacyNote:        r.PharmacyNote,
		PatientWeightKg:     r.PatientWeightKg,
		CopiedFromID:        r.CopiedFromID,
		IterNo:              r.IterNo,
		BillingBlockedC6:    r.BillingBlockedC6,
		HoldReason:          r.HoldReason,
		HoldAt:              r.HoldAt,
		EscalateAt:          r.EscalateAt,
		DispensedAt:         r.DispensedAt,
		DispensedBy:         r.DispensedBy,
		SipaSnapshot:        r.SipaSnapshot,
		TakerSnapshot:       r.TakerSnapshot,
		EducationNote:       r.EducationNote,
		EducationAt:         r.EducationAt,
		CancelledAt:         r.CancelledAt,
		CancelledBy:         r.CancelledBy,
		CancelReason:        r.CancelReason,
		CancelActor:         r.CancelActor,
		CreatedAt:           r.CreatedAt,
		CreatedBy:           r.CreatedBy,
		UpdatedAt:           r.UpdatedAt,
		UpdatedBy:           r.UpdatedBy,
		RowVersion:          r.RowVersion,
	}
}
