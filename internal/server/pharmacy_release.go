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

// SEAM:PAYMENT — diisi plan kasir (payung 13 K1a). Kontrak: kembalikan
// (paidPatientAmount string numerik, known bool, err) = total pembayaran pasien
// tercatat utk admission. v1: return "0", false, nil.
func paymentStatusForAdmission(ctx context.Context, q *sqlcgen.Queries, admissionID pgtype.UUID) (string, bool, error) {
	_ = ctx
	_ = q
	_ = admissionID
	return "0", false, nil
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
