// internal/server/pharmacy_flow.go
// Farmasi Rajal v1 (spec 2026-12-22-farmasi-rajal-rebaseline §R2.3/§R2.3a):
// pengkajian resep (72/2016), verify + tagihan charge-after-verify, dan tangga
// penyelesaian resep bermasalah (revision, co-sign telepon, takeover, hold,
// cancel) serta eskalasi read-derived.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// assessmentItem = satu butir pengkajian Permenkes 72/2016 (hal. 28–29) —
// konstanta kontrak Task 3: administrasi 6, farmasetik 4, klinis 6, skrining 3.
type assessmentItem struct{ Group, Key string }

var assessmentItems = []assessmentItem{
	// Administrasi (6)
	{"administrasi", "nama_pasien"}, {"administrasi", "umur"},
	{"administrasi", "jenis_kelamin"}, {"administrasi", "berat_tinggi_badan"},
	{"administrasi", "identitas_paraf_dokter"}, {"administrasi", "tanggal_resep_unit_asal"},
	// Farmasetik (4)
	{"farmasetik", "nama_bentuk_kekuatan"}, {"farmasetik", "dosis_jumlah"},
	{"farmasetik", "stabilitas"}, {"farmasetik", "aturan_pakai"},
	// Klinis (6)
	{"klinis", "indikasi"}, {"klinis", "duplikasi"}, {"klinis", "alergi_rotd"},
	{"klinis", "kontraindikasi"}, {"klinis", "interaksi"}, {"klinis", "kesesuaian_rute"},
	// Skrining (3) — kelengkapan wajib hanya external_in (kontrak "2+").
	{"skrining", "keaslian"}, {"skrining", "kewajaran"}, {"skrining", "kelengkapan"},
}

var assessmentItemSet = func() map[assessmentItem]bool {
	m := make(map[assessmentItem]bool, len(assessmentItems))
	for _, it := range assessmentItems {
		m[it] = true
	}
	return m
}()

// rxTransitions = guard transisi status pusat (map literal; di luar map →
// 409 invalid status transition).
var rxTransitions = map[string]map[string]bool{
	"ordered":            {"verified": true, "revision_requested": true, "on_hold": true, "cancelled": true},
	"revision_requested": {"ordered": true, "cancelled": true},
	"on_hold":            {"ordered": true, "cancelled": true},
	"verified":           {"prepared": true, "cancelled": true},
	"prepared":           {"ready": true, "blocked_c6": true, "cancelled": true},
	"ready":              {"dispensed": true, "cancelled": true},
	"blocked_c6":         {"dispensed": true},
	"dispensed":          {"returned": true},
	"returned":           {},
	"cancelled":          {},
	"external":           {},
}

func rxCanTransition(from, to string) bool { return rxTransitions[from][to] }

// editableItemFields = whitelist field klinis baris resep (revision approve /
// koreksi manual / phone cosign).
var editableItemFields = map[string]bool{
	"dose": true, "route": true, "frequency": true, "days": true,
	"quantity": true, "instruction": true,
}

// loadPharmacyPrescription = pola tulis Task 2: merchant header + izin, id
// path, baca resep (404), izin ulang pada merchant resep.
func loadPharmacyPrescription(c *gin.Context, q *sqlcgen.Queries, perm string) (sqlcgen.GetPrescriptionByIDRow, bool) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return sqlcgen.GetPrescriptionByIDRow{}, false
	}
	if !RequirePermissionForMerchant(c, perm, merchantID) {
		return sqlcgen.GetPrescriptionByIDRow{}, false
	}
	rxID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return sqlcgen.GetPrescriptionByIDRow{}, false
	}
	rx, err := q.GetPrescriptionByID(c.Request.Context(), rxID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "prescription not found"})
		return sqlcgen.GetPrescriptionByIDRow{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.GetPrescriptionByIDRow{}, false
	}
	if !RequirePermissionForMerchant(c, perm, rx.MerchantID) {
		return sqlcgen.GetPrescriptionByIDRow{}, false
	}
	return rx, true
}

// ---- POST /:id/review — upsert batch butir pengkajian ----

type prescriptionReviewItem struct {
	GroupName string `json:"group_name" binding:"required"`
	ItemKey   string `json:"item_key" binding:"required"`
	Result    string `json:"result" binding:"required,oneof=pending sesuai bermasalah"`
	Note      string `json:"note"`
	Resolved  *bool  `json:"resolved"`
}

type prescriptionReviewRequest struct {
	Reviews []prescriptionReviewItem `json:"reviews" binding:"required,min=1,dive"`
}

// ReviewPrescriptionHandler godoc
// @Summary Upsert batch hasil pengkajian resep (Permenkes 72/2016)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body prescriptionReviewRequest true "Hasil pengkajian"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/review [post]
func ReviewPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rx, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	ctx := c.Request.Context()

	// Pengkajian diperbolehkan sebelum verify, termasuk saat revision/hold.
	if !rxCanTransition(rx.Status, "verified") && rx.Status != "revision_requested" && rx.Status != "on_hold" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req prescriptionReviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	now, err := q.TransactionTime(ctx)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, r := range req.Reviews {
		if !assessmentItemSet[assessmentItem{Group: r.GroupName, Key: r.ItemKey}] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid review item"})
			return
		}
		var resolved pgtype.Bool
		if r.Resolved != nil {
			resolved = pgtype.Bool{Bool: *r.Resolved, Valid: true}
		}
		if _, err := q.UpsertPrescriptionReview(ctx, sqlcgen.UpsertPrescriptionReviewParams{
			CompanyID: companyID, PrescriptionID: rx.ID,
			GroupName: r.GroupName, ItemKey: r.ItemKey, Result: r.Result,
			Note: optText(r.Note), Resolved: resolved,
			AssessedBy: userID,
			AssessedAt: pgtype.Timestamptz{Time: now.Time, Valid: true},
			UpdatedBy:  userID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "assessment_submitted",
		mustJSON(map[string]any{"count": len(req.Reviews)})); err != nil {
		respondInternalError(c, err)
		return
	}
	reviews, err := q.ListPrescriptionReviews(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"reviewed": len(req.Reviews), "reviews": len(reviews)}})
}

// ---- verify guard helpers ----

// assessmentComplete memeriksa butir wajib ≠ pending + bermasalah wajib
// resolved + catatan (400 assessment incomplete).
func assessmentComplete(kind string, reviews []sqlcgen.PharmacyPrescriptionReview) bool {
	existing := make(map[string]sqlcgen.PharmacyPrescriptionReview, len(reviews))
	for _, r := range reviews {
		existing[r.ItemKey] = r
	}
	for _, it := range assessmentItems {
		// Skrining kelengkapan wajib hanya resep luar (kontrak "2+"/3 skrining).
		if it.Group == "skrining" && it.Key == "kelengkapan" && kind != "external_in" {
			continue
		}
		r, ok := existing[it.Key]
		if !ok || r.Result == "pending" {
			return false
		}
	}
	for _, r := range reviews {
		if r.Result == "bermasalah" {
			note := textVal(r.Note)
			if !r.Resolved.Valid || !r.Resolved.Bool || strings.TrimSpace(note) == "" {
				return false
			}
		}
	}
	return true
}

// exactAllergyMatches menghitung cocok persis nama item vs zat aktif alergi
// pasien (dinormalisasi) — pola warnings.allergy detail (Task 2).
func exactAllergyMatches(ctx context.Context, q *sqlcgen.Queries, personID pgtype.UUID, items []sqlcgen.PharmacyPrescriptionItem) ([]string, error) {
	allergies, err := q.ListPatientAllergiesByPerson(ctx, personID)
	if err != nil {
		return nil, err
	}
	normalize := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	var matched []string
	for _, item := range items {
		var snap map[string]any
		_ = json.Unmarshal(item.ItemSnapshot, &snap)
		name, _ := snap["name"].(string)
		if name == "" {
			continue
		}
		n := normalize(name)
		for _, al := range allergies {
			if s := normalize(al.SubstanceName); s != "" && s == n {
				matched = append(matched, al.SubstanceName)
			}
		}
	}
	return matched, nil
}

// admissionCoveredByCapitationOrPackage = sumber billing_blocked_c6: payer
// utama BPJS + profil kerja sama fasilitas kapitasi (fktp_capitation) atau
// paket (fkrtl) — pola defaultCoverage billing_account.go.
func admissionCoveredByCapitationOrPackage(ctx context.Context, q *sqlcgen.Queries, admissionID pgtype.UUID) (bool, error) {
	admission, err := q.GetAdmissionByID(ctx, admissionID)
	if err != nil {
		return false, err
	}
	if !admission.PrimaryPayerID.Valid {
		return false, nil
	}
	payerType, err := q.GetPayerType(ctx, admission.PrimaryPayerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if payerType != "bpjs" {
		return false, nil
	}
	merchant, err := q.GetMerchantByID(ctx, admission.MerchantID)
	if err != nil {
		return false, err
	}
	return merchant.BpjsCooperation == "fktp_capitation" || merchant.BpjsCooperation == "fkrtl", nil
}

// ---- Tagihan (charge builder — dipanggil verify) ----

// createPrescriptionCharges — SATU guard awal: kind external_out ATAU
// billing_blocked_c6 → tidak ada charge sama sekali (AC-27 / AC-15). Else
// satu charge per item (source 'dispense') + satu charge tuslah/embalase
// bila merchant memakai pharmacy_fee; harga dirakit oleh recomputeAccount
// (resolvePrice + capAtHET, price_resolve.go) atas split engine existing.
// Event charge_created per charge yang dibuat.
func createPrescriptionCharges(c *gin.Context, q *sqlcgen.Queries, rx *sqlcgen.PharmacyPrescription, items []sqlcgen.PharmacyPrescriptionItem) ([]gin.H, error) {
	if rx.Kind == "external_out" || rx.BillingBlockedC6 {
		return nil, nil
	}
	ctx := c.Request.Context()

	if err := q.InsertBillingAccountIfAbsent(ctx, sqlcgen.InsertBillingAccountIfAbsentParams{
		CompanyID: rx.CompanyID, MerchantID: rx.MerchantID, AdmissionID: rx.AdmissionID,
	}); err != nil {
		return nil, err
	}
	acct, err := q.GetBillingAccountByAdmission(ctx, rx.AdmissionID)
	if err != nil {
		return nil, err
	}
	if acct.Status != "open" {
		return nil, nil
	}

	loc, err := merchantLocation(ctx, q, rx.MerchantID)
	if err != nil {
		return nil, err
	}
	day, err := txDayStart(ctx, q, loc)
	if err != nil {
		return nil, err
	}

	created := make([]sqlcgen.OperationsCharge, 0, len(items)+1)
	for _, item := range items {
		svc, err := q.GetMerchantItemServiceItem(ctx, sqlcgen.GetMerchantItemServiceItemParams{
			MerchantID: rx.MerchantID, ItemID: item.ItemID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue // item tanpa referensi service item katalog → tanpa charge
		}
		if err != nil {
			return nil, err
		}
		ch, err := q.InsertDispenseCharge(ctx, sqlcgen.InsertDispenseChargeParams{
			CompanyID: rx.CompanyID, MerchantID: rx.MerchantID, AccountID: acct.ID,
			AdmissionID: rx.AdmissionID, ServiceItemID: svc.ID,
			Quantity:    item.Quantity,
			ServiceDate: pgtype.Date{Time: day, Valid: true},
			SourceRef:   rx.ID, Note: optText(rx.PrescriptionNo), CreatedBy: rx.UpdatedBy,
		})
		if err != nil {
			return nil, err
		}
		created = append(created, ch)
	}
	// Tuslah/embalase: bila merchant memakai pharmacy_fee (satu charge, qty 1).
	if svcFee, err := q.GetMerchantServiceItemByType(ctx, sqlcgen.GetMerchantServiceItemByTypeParams{
		MerchantID: rx.MerchantID, ItemType: "pharmacy_fee",
	}); err == nil {
		ch, err := q.InsertDispenseCharge(ctx, sqlcgen.InsertDispenseChargeParams{
			CompanyID: rx.CompanyID, MerchantID: rx.MerchantID, AccountID: acct.ID,
			AdmissionID: rx.AdmissionID, ServiceItemID: svcFee.ID,
			Quantity:    pgtype.Numeric{Int: big.NewInt(1), Exp: 0, Valid: true},
			ServiceDate: pgtype.Date{Time: day, Valid: true},
			SourceRef:   rx.ID, Note: optText(rx.PrescriptionNo), CreatedBy: rx.UpdatedBy,
		})
		if err != nil {
			return nil, err
		}
		created = append(created, ch)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	if len(created) == 0 {
		return nil, nil
	}
	// Harga (resolvePrice + capAtHET) direkonstruksi split engine existing.
	if _, err := recomputeAccount(c, q, acct); err != nil {
		if errors.Is(err, errPriceMissing) {
			err = nil // item tanpa harga tidak menggagalkan verify (KEPUTUSAN)
		} else if errors.Is(err, errAlreadyResponded) {
			return nil, errAlreadyResponded
		} else {
			return nil, err
		}
	}
	out := make([]gin.H, 0, len(created))
	for _, ch := range created {
		if err := insertPrescriptionEvent(ctx, q, rx.CompanyID, rx.ID, rx.UpdatedBy, "charge_created",
			mustJSON(map[string]any{
				"charge_id": uuidJSON(ch.ID), "service_item_id": uuidJSON(ch.ServiceItemID),
				"source": "dispense", "prescription_no": rx.PrescriptionNo,
			})); err != nil {
			return nil, err
		}
		out = append(out, gin.H{"charge_id": uuidJSON(ch.ID), "service_item_id": uuidJSON(ch.ServiceItemID)})
	}
	return out, nil
}

// ---- POST /:id/verify (ordered → verified) ----

type verifyPrescriptionRequest struct {
	PrbMediaID           string `json:"prb_media_id"`
	AllergyBlockOverride *struct {
		Reason string `json:"reason"`
	} `json:"allergy_block_override"`
}

// VerifyPrescriptionHandler godoc
// @Summary Verify resep: guard pengkajian, alergi, PRB → tagihan
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body verifyPrescriptionRequest true "Verify"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/verify [post]
func VerifyPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()

	if rx.Kind == "external_out" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external out not allowed"})
		return
	}
	if !rxCanTransition(rx.Status, "verified") {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req verifyPrescriptionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Guard pengkajian: seluruh butir wajib ≠ pending; bermasalah wajib
	// resolved + catatan.
	reviews, err := q.ListPrescriptionReviews(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !assessmentComplete(rx.Kind, reviews) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "assessment incomplete"})
		return
	}

	// PRB/kronis BPJS: ≥1 berkas pendukung tercatat (media_link admission
	// purpose 'berkas_prb' menunjuk media yang cocok payload prb_media_id).
	admission, err := q.GetAdmissionByID(ctx, rx.AdmissionID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if rx.IsPrb || rx.IsChronic {
		payerBPJS := false
		if admission.PrimaryPayerID.Valid {
			payerType, errPayer := q.GetPayerType(ctx, admission.PrimaryPayerID)
			if errors.Is(errPayer, pgx.ErrNoRows) {
				payerType = ""
			} else if errPayer != nil {
				respondInternalError(c, errPayer)
				return
			}
			payerBPJS = payerType == "bpjs"
		}
		if payerBPJS {
			mediaID, okMedia := parseUUID(req.PrbMediaID)
			var prbCount int64
			if okMedia {
				prbCount, err = q.CountAdmissionPrbMedia(ctx, sqlcgen.CountAdmissionPrbMediaParams{
					AdmissionID: rx.AdmissionID, MediaID: mediaID,
				})
				if err != nil {
					respondInternalError(c, err)
					return
				}
			}
			if prbCount == 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "prb document required"})
				return
			}
		}
	}

	// Alergi cocok persis = blokir sampai override apoteker beralasan.
	items, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	exact, err := exactAllergyMatches(ctx, q, admission.PersonID, items)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if len(exact) > 0 {
		if req.AllergyBlockOverride == nil || strings.TrimSpace(req.AllergyBlockOverride.Reason) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "allergy block override required"})
			return
		}
		if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "allergy_block_override",
			mustJSON(map[string]any{"reason": req.AllergyBlockOverride.Reason, "substances": exact})); err != nil {
			respondInternalError(c, err)
			return
		}
	}

	// Transisi ordered → verified (optimistic row_version).
	updated, err := q.UpdatePrescriptionStatus(ctx, sqlcgen.UpdatePrescriptionStatusParams{
		ID: rx.ID, Status: "verified", UpdatedBy: userID, RowVersion: rx.RowVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// billing_blocked_c6 dari coverage admission (kapitasi/paket → true).
	blocked, err := admissionCoveredByCapitationOrPackage(ctx, q, rx.AdmissionID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if blocked {
		if _, err := q.UpdatePrescriptionBillingBlocked(ctx, sqlcgen.UpdatePrescriptionBillingBlockedParams{
			ID: rx.ID, BillingBlockedC6: true, UpdatedBy: userID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		updated.BillingBlockedC6 = true
	}

	// Tagihan charge-after-verify (guard external_out/C6 di dalam builder).
	charges, err := createPrescriptionCharges(c, q, &updated, items)
	if err != nil {
		if errors.Is(err, errAlreadyResponded) {
			return
		}
		respondInternalError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"prescription":       prescriptionJSON(updated),
		"charges":            charges,
		"billing_blocked_c6": updated.BillingBlockedC6,
	}})
}

// ---- Tangga penyelesaian: edit baris bersama ----

// applyItemEdit menerapkan satu perubahan field baris (whitelist) dan
// menandai line_status 'changed'; mengembalikan nilai lama utk event.
func applyItemEdit(ctx context.Context, q *sqlcgen.Queries, userID pgtype.UUID, item sqlcgen.PharmacyPrescriptionItem, field, baru string) (string, bool, error) {
	p := sqlcgen.UpdatePrescriptionItemEditParams{ID: item.ID, UpdatedBy: userID}
	lama := ""
	switch field {
	case "dose":
		lama, p.Dose = item.Dose, pgtype.Text{String: baru, Valid: true}
	case "route":
		lama, p.Route = item.Route, pgtype.Text{String: baru, Valid: true}
	case "frequency":
		lama, p.Frequency = item.Frequency, pgtype.Text{String: baru, Valid: true}
	case "instruction":
		lama = textVal(item.Instruction)
		p.Instruction = pgtype.Text{String: baru, Valid: true}
	case "days":
		lama = strconv.Itoa(int(item.Days))
		v, err := strconv.Atoi(baru)
		if err != nil || v < 1 {
			return "", false, nil
		}
		p.Days = pgtype.Int4{Int32: int32(v), Valid: true}
	case "quantity":
		lama = numStr2(item.Quantity)
		v, err := strconv.ParseFloat(baru, 64)
		if err != nil || v <= 0 {
			return "", false, nil
		}
		p.Quantity = floatToNumeric(v)
	default:
		return "", false, nil
	}
	if _, err := q.UpdatePrescriptionItemEdit(ctx, p); err != nil {
		return "", false, err
	}
	return lama, true, nil
}

type itemChangePayload struct {
	ItemID string `json:"item_id" binding:"required"`
	Field  string `json:"field" binding:"required"`
	Lama   string `json:"lama"`
	Baru   string `json:"baru" binding:"required"`
}

// ---- POST /:id/revision-request (ordered → revision_requested) ----

type revisionRequestPayload struct {
	Items []struct {
		ItemID string `json:"item_id" binding:"required"`
		Usulan string `json:"usulan" binding:"required"`
		Alasan string `json:"alasan" binding:"required"`
	} `json:"items" binding:"required,min=1,dive"`
}

// RevisionRequestHandler godoc
// @Summary Usulan perbaikan resep per baris (Tingkat 1 tangga penyelesaian)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body revisionRequestPayload true "Usulan"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/revision-request [post]
func RevisionRequestHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()
	if !rxCanTransition(rx.Status, "revision_requested") {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req revisionRequestPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if _, err := q.UpdatePrescriptionStatus(ctx, sqlcgen.UpdatePrescriptionStatusParams{
		ID: rx.ID, Status: "revision_requested", UpdatedBy: userID, RowVersion: rx.RowVersion,
	}); errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}
	changes := make([]gin.H, 0, len(req.Items))
	for _, it := range req.Items {
		changes = append(changes, gin.H{"item_id": it.ItemID, "usulan": it.Usulan, "alasan": it.Alasan})
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "revision_requested",
		mustJSON(map[string]any{"items": changes})); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"status": "revision_requested", "items": changes}})
}

// ---- POST /:id/revision-decision (revision_requested → ordered) ----

type revisionDecisionPayload struct {
	Decision string              `json:"decision" binding:"required,oneof=approve reject manual"`
	Reason   string              `json:"reason"`
	Items    []itemChangePayload `json:"items" binding:"dive"`
}

// RevisionDecisionHandler godoc
// @Summary Keputusan dokter atas usulan revision (approve/reject/koreksi manual)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body revisionDecisionPayload true "Keputusan"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/revision-decision [post]
func RevisionDecisionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionCreate)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()

	// Hanya prescriber (penulis/alih) yang memutuskan.
	if !rx.PrescriberUserID.Valid || rx.PrescriberUserID != userID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "revision not allowed"})
		return
	}
	// Hanya dari revision_requested (400 revision not allowed di luar itu).
	if !rxCanTransition(rx.Status, "ordered") || rx.Status != "revision_requested" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "revision not allowed"})
		return
	}
	var req revisionDecisionPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Decision == "reject" && strings.TrimSpace(req.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "revision not allowed"})
		return
	}

	items, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	byItemID := make(map[string]sqlcgen.PharmacyPrescriptionItem, len(items))
	for _, it := range items {
		byItemID[it.ItemID.String()] = it
	}

	changes := make([]gin.H, 0, len(req.Items))
	if req.Decision != "reject" {
		for _, ch := range req.Items {
			item, found := byItemID[ch.ItemID]
			if !found || !editableItemFields[ch.Field] {
				c.JSON(http.StatusBadRequest, gin.H{"error": "revision not allowed"})
				return
			}
			lama, applied, err := applyItemEdit(ctx, q, userID, item, ch.Field, ch.Baru)
			if err != nil {
				respondInternalError(c, err)
				return
			}
			if !applied {
				c.JSON(http.StatusBadRequest, gin.H{"error": "revision not allowed"})
				return
			}
			changes = append(changes, gin.H{"item_id": ch.ItemID, "field": ch.Field, "lama": lama, "baru": ch.Baru})
		}
	}
	if _, err := q.UpdatePrescriptionStatus(ctx, sqlcgen.UpdatePrescriptionStatusParams{
		ID: rx.ID, Status: "ordered", UpdatedBy: userID, RowVersion: rx.RowVersion,
	}); errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}
	payload := gin.H{"decision": req.Decision, "changes": changes}
	if req.Reason != "" {
		payload["reason"] = req.Reason
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "revision_decided", mustJSON(payload)); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"status": "ordered", "decision": req.Decision, "changes": changes}})
}

// ---- POST /:id/phone-cosign (Tingkat 2 — konfirmasi telepon) ----

type phoneCosignPayload struct {
	Waktu      string              `json:"waktu"`
	Phone      string              `json:"phone"`
	DoctorName string              `json:"doctor_name"`
	AlasanBeda string              `json:"alasan_beda"`
	Changes    []itemChangePayload `json:"changes" binding:"required,min=1,dive"`
}

// PhoneCosignHandler godoc
// @Summary Co-sign apoteker atas persetujuan telepon (bukti wajib lengkap)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body phoneCosignPayload true "Co-sign"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/phone-cosign [post]
func PhoneCosignHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()

	// Hanya non-narkotika (narkotika/psikotropika/prekursor Tingkat 1/3).
	if rx.ContainsNarcotic {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cosign narcotic not allowed"})
		return
	}
	// Dikaji ulang setelahnya: hanya dari ordered.
	if rx.Status != "ordered" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req phoneCosignPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Bukti wajib: waktu, nomor telepon, nama dokter, per-baris lama→baru.
	if strings.TrimSpace(req.Waktu) == "" || strings.TrimSpace(req.Phone) == "" ||
		strings.TrimSpace(req.DoctorName) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cosign evidence incomplete"})
		return
	}

	items, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	byItemID := make(map[string]sqlcgen.PharmacyPrescriptionItem, len(items))
	for _, it := range items {
		byItemID[it.ItemID.String()] = it
	}

	// Nomor yang dihubungi harus nomor dokter pada snapshot (beda wajib alasan).
	var snap struct {
		Phone string `json:"phone"`
	}
	_ = json.Unmarshal(rx.PrescriberSnapshot, &snap)
	if req.Phone != snap.Phone && strings.TrimSpace(req.AlasanBeda) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cosign phone number mismatch"})
		return
	}

	changes := make([]gin.H, 0, len(req.Changes))
	for _, ch := range req.Changes {
		item, found := byItemID[ch.ItemID]
		// Hanya baris existing; bukti per-baris lama→baru wajib.
		if !found || !editableItemFields[ch.Field] ||
			strings.TrimSpace(ch.Lama) == "" || strings.TrimSpace(ch.Baru) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cosign evidence incomplete"})
			return
		}
		current := ""
		switch ch.Field {
		case "dose":
			current = item.Dose
		case "route":
			current = item.Route
		case "frequency":
			current = item.Frequency
		case "instruction":
			current = textVal(item.Instruction)
		case "days":
			current = strconv.Itoa(int(item.Days))
		case "quantity":
			current = numStr2(item.Quantity)
		}
		if current != ch.Lama {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cosign evidence incomplete"})
			return
		}
		if _, applied, err := applyItemEdit(ctx, q, userID, item, ch.Field, ch.Baru); err != nil {
			respondInternalError(c, err)
			return
		} else if !applied {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cosign evidence incomplete"})
			return
		}
		changes = append(changes, gin.H{"item_id": ch.ItemID, "field": ch.Field, "lama": ch.Lama, "baru": ch.Baru})
	}

	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "phone_cosign",
		mustJSON(gin.H{
			"waktu": req.Waktu, "phone": req.Phone, "doctor_name": req.DoctorName,
			"alasan_beda": req.AlasanBeda, "changes": changes,
		})); err != nil {
		respondInternalError(c, err)
		return
	}
	// Status tetap ordered — dikaji ulang setelahnya.
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"status": rx.Status, "changes": changes}})
}

// ---- POST /:id/takeover (Tingkat 3 — dokter lain mengambil alih) ----

type takeoverPayload struct {
	PrescriberUserID string `json:"prescriber_user_id" binding:"required"`
}

// TakeoverPrescriptionHandler godoc
// @Summary Dokter lain mengambil alih penulisan resep (SIP valid)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body takeoverPayload true "Penulis baru"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/takeover [post]
func TakeoverPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionCreate)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()

	// Status ordered / revision_requested → kembali ordered.
	if rx.Status != "ordered" && rx.Status != "revision_requested" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req takeoverPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	newID, okID := parseUUID(req.PrescriberUserID)
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid prescriber_user_id"})
		return
	}
	// SIP valid = core.physician AKTIF (is_active, belum dihapus) milik user.
	identity, err := q.GetActivePhysicianIdentityByUser(ctx, newID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "prescriber sip required"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	newIdentity := prescriberIdentity{
		Name: identity.FullName, Sip: textVal(identity.SipNumber),
		Address: textVal(identity.Address), Phone: textVal(identity.Phone),
	}
	if _, err := q.UpdatePrescriptionPrescriber(ctx, sqlcgen.UpdatePrescriptionPrescriberParams{
		ID: rx.ID, PrescriberUserID: newID,
		PrescriberSnapshot: newIdentity.snapshotJSON(),
		Status:             "ordered", UpdatedBy: userID, RowVersion: rx.RowVersion,
	}); errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "takeover",
		mustJSON(map[string]any{
			"old_prescriber_user_id": uuidJSON(rx.PrescriberUserID),
			"new_prescriber_user_id": uuidJSON(newID),
			"prescriber_snapshot":    json.RawMessage(newIdentity.snapshotJSON()),
		})); err != nil {
		respondInternalError(c, err)
		return
	}
	updated, err := q.GetPrescriptionByID(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": prescriptionJSON(*rowToPrescription(updated))})
}

// ---- POST /:id/hold + /:id/release-hold (Tingkat 4) ----

type holdPayload struct {
	Reason string `json:"reason" binding:"required"`
}

// HoldPrescriptionHandler godoc
// @Summary Tahan resep (on_hold, charge belum dibuat, SLA eskalasi merchant)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body holdPayload true "Alasan"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/hold [post]
func HoldPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()
	if !rxCanTransition(rx.Status, "on_hold") {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req holdPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Charge belum dibuat: sudah ada charge aktif → tidak boleh hold.
	active, err := q.ListActiveChargesBySourceRef(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if len(active) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "hold not allowed"})
		return
	}
	setting, err := requireSetting(ctx, q, companyID, rx.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	now, err := q.TransactionTime(ctx)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	escalateAt := now.Time.Add(time.Duration(setting.HoldSlaMinutes) * time.Minute)
	updated, err := q.UpdatePrescriptionHold(ctx, sqlcgen.UpdatePrescriptionHoldParams{
		ID: rx.ID, Status: "on_hold",
		HoldReason: optText(req.Reason),
		HoldAt:     pgtype.Timestamptz{Time: now.Time, Valid: true},
		EscalateAt: pgtype.Timestamptz{Time: escalateAt, Valid: true},
		UpdatedBy:  userID, RowVersion: rx.RowVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "hold",
		mustJSON(map[string]any{"reason": req.Reason, "escalate_at": escalateAt.Format(time.RFC3339)})); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": prescriptionJSON(updated)})
}

// ReleaseHoldPrescriptionHandler godoc
// @Summary Lepas tahan resep (on_hold → ordered)
// @Tags pharmacy
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/release-hold [post]
func ReleaseHoldPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()
	if !rxCanTransition(rx.Status, "ordered") {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	updated, err := q.UpdatePrescriptionHold(ctx, sqlcgen.UpdatePrescriptionHoldParams{
		ID: rx.ID, Status: "ordered",
		HoldReason: pgtype.Text{}, HoldAt: pgtype.Timestamptz{}, EscalateAt: pgtype.Timestamptz{},
		UpdatedBy: userID, RowVersion: rx.RowVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "hold_released", []byte("{}")); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": prescriptionJSON(updated)})
}

// ---- POST /:id/cancel ----

type cancelPayload struct {
	CancelActor               string `json:"cancel_actor" binding:"required,oneof=patient physician"`
	Reason                    string `json:"reason"`
	ReplacementPrescriptionID string `json:"replacement_prescription_id"`
}

// CancelPrescriptionHandler godoc
// @Summary Batal resep (pasien memilih / dokter menghentikan terapi)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body cancelPayload true "Pembatalan"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/cancel [post]
func CancelPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()
	if !rxCanTransition(rx.Status, "cancelled") {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req cancelPayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Izin: patient = petugas manage atas pernyataan pasien; physician = hanya
	// prescriber/alih dengan izin create; selain itu → cancel not allowed.
	switch req.CancelActor {
	case "patient":
		if strings.TrimSpace(req.Reason) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cancel not allowed"})
			return
		}
	case "physician":
		if !RequirePermissionForMerchant(c, PermPharmacyPrescriptionCreate, rx.MerchantID) {
			return
		}
		if !rx.PrescriberUserID.Valid || rx.PrescriberUserID != userID || strings.TrimSpace(req.Reason) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cancel not allowed"})
			return
		}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "cancel not allowed"})
		return
	}

	// Void charge aktif resep (source_ref = id resep) + event charge_voided.
	active, err := q.ListActiveChargesBySourceRef(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, ch := range active {
		if _, err := q.VoidCharge(ctx, sqlcgen.VoidChargeParams{
			ID: ch.ID, VoidReason: optText("prescription cancelled " + rx.PrescriptionNo), VoidedBy: userID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "charge_voided",
			mustJSON(map[string]any{"charge_id": uuidJSON(ch.ID), "reason": "prescription cancelled"})); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if len(active) > 0 {
		if err := q.InsertBillingAccountIfAbsent(ctx, sqlcgen.InsertBillingAccountIfAbsentParams{
			CompanyID: rx.CompanyID, MerchantID: rx.MerchantID, AdmissionID: rx.AdmissionID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		acct, err := q.GetBillingAccountByAdmission(ctx, rx.AdmissionID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if _, err := recomputeAccount(c, q, acct); err != nil && !errors.Is(err, errPriceMissing) && !errors.Is(err, errAlreadyResponded) {
			respondInternalError(c, err)
			return
		}
	}

	now, err := q.TransactionTime(ctx)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if _, err := q.UpdatePrescriptionCancel(ctx, sqlcgen.UpdatePrescriptionCancelParams{
		ID:          rx.ID,
		CancelledAt: pgtype.Timestamptz{Time: now.Time, Valid: true},
		CancelledBy: userID, CancelReason: req.Reason, CancelActor: req.CancelActor,
		RowVersion: rx.RowVersion,
	}); errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}
	payload := gin.H{"cancel_actor": req.CancelActor, "reason": req.Reason}
	if req.ReplacementPrescriptionID != "" {
		payload["replacement_prescription_id"] = req.ReplacementPrescriptionID
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "cancelled", mustJSON(payload)); err != nil {
		respondInternalError(c, err)
		return
	}
	updated, err := q.GetPrescriptionByID(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": prescriptionJSON(*rowToPrescription(updated))})
}

// ---- POST /:id/escalate (eskakasi manual apoteker PJ; v1 read-derived) ----

type escalatePayload struct {
	Level string `json:"level"`
}

// EscalatePrescriptionHandler godoc
// @Summary Catat eskalasi resep on_hold (payload tingkat; pengingat read-derived)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body escalatePayload true "Tingkat eskalasi"
// @Success 200 {object} apiResponse
// @Failure 409 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/escalate [post]
func EscalatePrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()
	if rx.Status != "on_hold" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req escalatePayload
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	level := req.Level
	if strings.TrimSpace(level) == "" {
		level = "pj_apoteker"
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "escalated",
		mustJSON(map[string]any{"level": level})); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": uuidJSON(rx.ID), "status": rx.Status, "escalation_level": level}})
}
