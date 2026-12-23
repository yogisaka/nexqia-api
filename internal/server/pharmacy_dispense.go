// internal/server/pharmacy_dispense.go
// Farmasi Rajal v1 (spec 2026-12-22-farmasi-rajal-rebaseline §R2.5–§R2.8,
// R3-a/R3-h): penyiapan (racikan Perbpom 5/2026 2.54), periksa akhir (cek
// ganda high-alert/LASA + guard ED), penyerahan (guard lunas, SIPA, FEFO),
// retur, dan salinan resep (external_out).
package server

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterPharmacyDispenseRoutes wires the Task 4 pharmacy endpoints (server.go).
func RegisterPharmacyDispenseRoutes(rg *gin.RouterGroup) {
	rg.POST("/pharmacy/prescriptions/:id/prepare", PreparePrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/double-check", DoubleCheckPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/dispense", DispensePrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/return", ReturnPrescriptionHandler)
	rg.POST("/pharmacy/prescriptions/:id/copy", CopyPrescriptionHandler)
}

// ---- payload ----

type prepareBahan struct {
	ItemID   string  `json:"item_id" binding:"required"`
	QtyTaken float64 `json:"qty_taken" binding:"required"`
}

type prepareCompounding struct {
	Perhitungan    string         `json:"perhitungan"`
	Bahan          []prepareBahan `json:"bahan"`
	PreparerUserID string         `json:"preparer_user_id"`
}

type prepareBlock struct {
	BlockNo     int                `json:"block_no" binding:"required,min=1"`
	Compounding prepareCompounding `json:"compounding"`
}

type prepareRequest struct {
	Blocks          []prepareBlock `json:"blocks" binding:"required,min=1,dive"`
	NoCrushOverride *struct {
		Reason string `json:"reason"`
	} `json:"no_crush_override"`
}

type doubleCheckRequest struct {
	SecondCheckerUserID string `json:"second_checker_user_id"`
	Overrides           []struct {
		ItemID        string `json:"item_id" binding:"required"`
		OverrideLotID string `json:"override_lot_id" binding:"required"`
		Alasan        string `json:"alasan" binding:"required"`
	} `json:"overrides"`
}

type takerIdentity struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Phone   string `json:"phone"`
}

type dispenseRequest struct {
	Taker         *takerIdentity `json:"taker"`
	EducationNote string         `json:"education_note"`
	// FEFO override lot (AC-11): lot lain beralasan — lot wajib milik salah
	// satu item resep di lokasi apotek; salah lot → 400 override lot not
	// allowed; override ≠ pilihan FEFO wajib beralasan.
	OverrideLotID  *string `json:"override_lot_id"`
	OverrideReason string  `json:"override_reason"`
}

type returnItem struct {
	ItemID    string  `json:"item_id" binding:"required"`
	Qty       float64 `json:"qty" binding:"required"`
	Condition string  `json:"condition" binding:"required,oneof=layak karantina"`
}

type returnRequest struct {
	Items  []returnItem `json:"items" binding:"required,min=1,dive"`
	Alasan string       `json:"alasan" binding:"required"`
}

type copyRequest struct {
	Items []struct {
		ItemID string `json:"item_id" binding:"required"`
		Det    bool   `json:"det"`
	} `json:"items" binding:"required,min=1,dive"`
}

// ---- helpers ----

// preparerOf reads the actor of the latest 'prepared' event (the peracik
// that the second checker must differ from).
func preparerOf(ctx context.Context, q *sqlcgen.Queries, rxID pgtype.UUID) (pgtype.UUID, error) {
	events, err := q.ListPrescriptionEvents(ctx, rxID)
	if err != nil {
		return pgtype.UUID{}, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == "prepared" {
			return events[i].ActorUserID, nil
		}
	}
	return pgtype.UUID{}, nil
}

// fefoFirstLot returns the FEFO-first candidate lot of one item at the
// apotek location (LockIssuableStock rows re-sorted with the ledger's pick
// order); an override lot is honored first and requires a reason (issueStock
// enforces the same rule at dispense).
func fefoFirstLot(ctx context.Context, q *sqlcgen.Queries, merchantID, locationID, itemID, overrideLotID pgtype.UUID, onDate time.Time) (sqlcgen.LockIssuableStockRow, error) {
	rows, err := q.LockIssuableStock(ctx, sqlcgen.LockIssuableStockParams{
		MerchantID: merchantID, LocationID: locationID, ItemID: itemID, ExpiryDate: pgDate(onDate),
	})
	if err != nil {
		return sqlcgen.LockIssuableStockRow{}, err
	}
	if len(rows) == 0 {
		return sqlcgen.LockIssuableStockRow{}, nil
	}
	cands := make([]stockCandidate, 0, len(rows))
	for _, row := range rows {
		cands = append(cands, stockCandidate{row: row})
	}
	if overrideLotID.Valid {
		for _, cand := range cands {
			if cand.row.LotID == overrideLotID {
				return cand.row, nil
			}
		}
	}
	// Keep the ledger FEFO order for the pick.
	sort.SliceStable(cands, func(i, j int) bool { return lessStockCandidate(cands[i], cands[j]) })
	return cands[0].row, nil
}

// ---- POST /:id/prepare (verified → prepared) ----

// PreparePrescriptionHandler godoc
// @Summary Penyiapan resep: catatan peracikan racikan + guard no-crush
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body prepareRequest true "Penyiapan"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/prepare [post]
func PreparePrescriptionHandler(c *gin.Context) {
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
	if !rxCanTransition(rx.Status, "prepared") {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req prepareRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	compByBlock := make(map[int]prepareCompounding, len(req.Blocks))
	for _, b := range req.Blocks {
		compByBlock[b.BlockNo] = b.Compounding
	}

	// Isi minimum catatan peracikan Perbpom 5/2026 2.54: tanggal (= created_at
	// event), nomor resep, perhitungan, nama bahan, jumlah pengambilan, nama
	// peracik — tanggal/nomor resep diambil dari sistem, sisanya wajib payload.
	items, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, item := range items {
		if item.BlockKind != "racikan" {
			continue
		}
		comp, found := compByBlock[int(item.BlockNo)]
		if !found || strings.TrimSpace(comp.Perhitungan) == "" ||
			len(comp.Bahan) == 0 || strings.TrimSpace(comp.PreparerUserID) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
			return
		}
		if _, okID := parseUUID(comp.PreparerUserID); !okID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
			return
		}
		for _, bh := range comp.Bahan {
			if _, okID := parseUUID(bh.ItemID); !okID || bh.QtyTaken <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
				return
			}
		}
	}

	// Bahan no_crush tidak boleh digerus kecuali override apoteker beralasan.
	noCrush := false
	for _, item := range items {
		inv, err := q.GetInventoryItemByID(ctx, item.ItemID)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if inv.NoCrush {
			noCrush = true
			break
		}
	}
	if noCrush && (req.NoCrushOverride == nil || strings.TrimSpace(req.NoCrushOverride.Reason) == "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no crush override required"})
		return
	}

	updated, err := q.UpdatePrescriptionStatus(ctx, sqlcgen.UpdatePrescriptionStatusParams{
		ID: rx.ID, Status: "prepared", UpdatedBy: userID, RowVersion: rx.RowVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "prepared",
		mustJSON(map[string]any{
			"prescription_no": rx.PrescriptionNo,
			"blocks":          req.Blocks,
			"no_crush_override": func() any {
				if req.NoCrushOverride != nil {
					return map[string]any{"reason": req.NoCrushOverride.Reason}
				}
				return nil
			}(),
		})); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": prescriptionJSON(updated)})
}

// ---- POST /:id/double-check (prepared → ready | blocked_c6) ----

// DoubleCheckPrescriptionHandler godoc
// @Summary Periksa akhir: cek ganda high-alert/LASA + guard ED lot FEFO
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body doubleCheckRequest true "Periksa akhir"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/double-check [post]
func DoubleCheckPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()
	if !rxCanTransition(rx.Status, "ready") {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req doubleCheckRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	items, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// High-alert/LASA wajib petugas kedua ≠ peracik (400 double check required).
	needSecond := false
	for _, item := range items {
		if item.IsHighAlert || item.IsLasa {
			needSecond = true
			break
		}
	}
	preparer, err := preparerOf(ctx, q, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !preparer.Valid {
		preparer = rx.UpdatedBy
	}
	var secondChecker pgtype.UUID
	if req.SecondCheckerUserID != "" {
		if id, okID := parseUUID(req.SecondCheckerUserID); okID {
			secondChecker = id
		}
	}
	if needSecond && (!secondChecker.Valid || secondChecker == preparer) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "double check required"})
		return
	}

	// Guard ED: lot FEFO pertama tiap item harus berumur cukup utk lama
	// pemakaian (days); ED < hari ini + days → 400 expiry insufficient,
	// kecuali override lot lain beralasan (FEFO override).
	loc, err := merchantLocation(ctx, q, rx.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	today, err := txDayStart(ctx, q, loc)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	overrideByItem := make(map[string]pgtype.UUID, len(req.Overrides))
	for _, ov := range req.Overrides {
		lotID, okLot := parseUUID(ov.OverrideLotID)
		if !okLot {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid override_lot_id"})
			return
		}
		overrideByItem[ov.ItemID] = lotID
	}
	lots := make([]gin.H, 0, len(items))
	for _, item := range items {
		var overrideLot pgtype.UUID
		if id, has := overrideByItem[item.ItemID.String()]; has {
			overrideLot = id
		}
		lot, err := fefoFirstLot(ctx, q, rx.MerchantID, rx.ApotekLocationID, item.ItemID,
			overrideLot, today)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if !lot.LotID.Valid {
			continue // tidak ada kandidat — kegagalan stok ditangkap di dispense
		}
		if lot.ExpiryDate.Valid {
			minED := today.AddDate(0, 0, int(item.Days))
			if lot.ExpiryDate.Time.Before(minED) && !overrideLot.Valid {
				c.JSON(http.StatusBadRequest, gin.H{"error": "expiry insufficient"})
				return
			}
		}
		lots = append(lots, gin.H{"item_id": uuidJSON(item.ItemID), "lot_id": uuidJSON(lot.LotID)})
	}

	target := "ready"
	if rx.BillingBlockedC6 {
		target = "blocked_c6"
	}
	updated, err := q.UpdatePrescriptionStatus(ctx, sqlcgen.UpdatePrescriptionStatusParams{
		ID: rx.ID, Status: target, UpdatedBy: userID, RowVersion: rx.RowVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	payload := gin.H{"second_checker_user_id": uuidJSON(secondChecker), "lots": lots}
	if len(req.Overrides) > 0 {
		payload["overrides"] = req.Overrides
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "double_check", mustJSON(payload)); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": prescriptionJSON(updated)})
}

// ---- POST /:id/dispense (ready|blocked_c6 → dispensed) ----

// DispensePrescriptionHandler godoc
// @Summary Penyerahan obat: guard lunas, SIPA, identitas pengambil, edukasi, FEFO
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body dispenseRequest true "Penyerahan"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/dispense [post]
func DispensePrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionDispense)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()
	if !rxCanTransition(rx.Status, "dispensed") {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	var req dispenseRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Gerbang lunas (SEAM:PAYMENT lewat releaseInfo — pay_first/trust).
	release, err := releaseInfo(ctx, q, rx, rx.CompanyID, rx.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if can, _ := release["can_dispense"].(bool); !can {
		c.JSON(http.StatusConflict, gin.H{"error": "payment required"})
		return
	}

	// Akun tagihan finalized → tidak boleh dispense (existing behavior).
	acct, err := q.GetBillingAccountByAdmission(ctx, rx.AdmissionID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	if err == nil && acct.Status != "open" {
		c.JSON(http.StatusConflict, gin.H{"error": "billing is finalized"})
		return
	}

	// Narkotika/psikotropika: SIPA aktif apoteker + identitas pengambil wajib.
	var sipaNo pgtype.Text
	if rx.ContainsNarcotic {
		sipa, errSipa := q.GetActiveSipaByUser(ctx, userID)
		if errors.Is(errSipa, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "valid sipa required"})
			return
		}
		if errSipa != nil {
			respondInternalError(c, errSipa)
			return
		}
		sipaNo = pgtype.Text{String: sipa.LicenseNumber, Valid: true}
		if req.Taker == nil || req.Taker.Name == "" || req.Taker.Address == "" || req.Taker.Phone == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "taker identity required"})
			return
		}
	}

	// Edukasi obat wajib dicatat (400 education required).
	if strings.TrimSpace(req.EducationNote) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "education required"})
		return
	}

	items, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	now, err := q.TransactionTime(ctx)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// FEFO override lot (AC-11): lot valid milik salah satu item resep →
	// dipakai untuk item itu (menggantikan pilihan FEFO); lot tidak dikenal →
	// 400 override lot not allowed; override ≠ pilihan FEFO wajib beralasan
	// (400 override needs a reason — literal sama dengan ledger). Validasi
	// berjalan SEBELUM penulisan stok; respons ≥400 rollback via RunRequestTx.
	overrideLotID := pgtype.UUID{}
	overrideItemID := pgtype.UUID{}
	useOverride := false
	if req.OverrideLotID != nil && strings.TrimSpace(*req.OverrideLotID) != "" {
		id, okLot := parseUUID(strings.TrimSpace(*req.OverrideLotID))
		if !okLot {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid override_lot_id"})
			return
		}
		overrideLotID = id
		reason := strings.TrimSpace(req.OverrideReason)
		for _, item := range items {
			lot, errF := fefoFirstLot(ctx, q, rx.MerchantID, rx.ApotekLocationID, item.ItemID, id, now.Time)
			if errF != nil {
				respondInternalError(c, errF)
				return
			}
			if !lot.LotID.Valid || lot.LotID != id {
				continue
			}
			overrideItemID = item.ItemID
			fefo, errF := fefoFirstLot(ctx, q, rx.MerchantID, rx.ApotekLocationID, item.ItemID, pgtype.UUID{}, now.Time)
			if errF != nil {
				respondInternalError(c, errF)
				return
			}
			useOverride = fefo.LotID != id
			if useOverride && reason == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "override needs a reason"})
				return
			}
			break
		}
		if !overrideItemID.Valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "override lot not allowed"})
			return
		}
	}

	// Stok keluar FEFO per item non-racikan & per komponen racikan — SATU
	// ref dispense; gagal stok → 409 (rollback tx, status tetap ready).
	lots := make([]gin.H, 0, len(items))
	for _, item := range items {
		ovLot, ovReason := pgtype.UUID{}, ""
		if useOverride && item.ItemID == overrideItemID {
			ovLot, ovReason = overrideLotID, strings.TrimSpace(req.OverrideReason)
		}
		parts, errIssue := issueStock(ctx, q, rx.MerchantID, rx.CompanyID, userID,
			rx.ApotekLocationID, item.ItemID, item.Quantity, now.Time,
			stockRef{RefType: "dispense", RefID: rx.ID}, ovLot, ovReason)
		if errIssue != nil {
			if respondStockError(c, errIssue) {
				return
			}
			respondInternalError(c, errIssue)
			return
		}
		for _, p := range parts {
			lots = append(lots, gin.H{
				"item_id": uuidJSON(item.ItemID), "lot_id": uuidJSON(p.LotID),
				"qty": numericJSON(p.Qty),
			})
		}
	}

	updated, err := q.UpdatePrescriptionDispense(ctx, sqlcgen.UpdatePrescriptionDispenseParams{
		ID:          rx.ID,
		DispensedAt: pgtype.Timestamptz{Time: now.Time, Valid: true},
		DispensedBy: userID, SipaSnapshot: sipaNo,
		TakerSnapshot: func() []byte {
			if req.Taker == nil {
				return []byte("{}")
			}
			return mustJSON(map[string]any{
				"name": req.Taker.Name, "address": req.Taker.Address, "phone": req.Taker.Phone,
			})
		}(),
		EducationNote: optText(req.EducationNote),
		EducationAt:   pgtype.Timestamptz{Time: now.Time, Valid: true},
		UpdatedBy:     userID, RowVersion: rx.RowVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, item := range items {
		if _, err := q.UpdatePrescriptionItemLineStatus(ctx, sqlcgen.UpdatePrescriptionItemLineStatusParams{
			ID: item.ID, LineStatus: "dispensed", UpdatedBy: userID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "dispensed",
		mustJSON(map[string]any{"lots": lots})); err != nil {
		respondInternalError(c, err)
		return
	}
	// Antrean: tiket tahap pharmacy dikelola modul Antrean existing — TIDAK
	// ditandai dari API farmasi (DESAIN BARU 2026-12-23).
	c.JSON(http.StatusOK, gin.H{"data": prescriptionJSON(updated)})
}

// ---- POST /:id/return (dispensed → returned | tetap dispensed) ----

// ReturnPrescriptionHandler godoc
// @Summary Retur obat ke stok (lot sama via reversal dispense) + void charge
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body returnRequest true "Retur"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/return [post]
func ReturnPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionReturn)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()
	var req returnRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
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
	returnedQty := make(map[string]float64, len(req.Items))
	for _, ri := range req.Items {
		item, found := byItemID[ri.ItemID]
		if !found || ri.Qty <= 0 || ri.Qty > milliFloat(item.Quantity) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
			return
		}
		returnedQty[ri.ItemID] += ri.Qty
	}
	// Guard kumulatif LINTAS request: Σ|qty dispensed| dari SEMUA move
	// dispense (tanpa saringan reversal) membatasi total retur semua
	// permintaan per item; retur bertahap diakumulasi dari move
	// prescription_return (qty POSITIF). Loop berjalan atas SEMUA item
	// resep agar retur permintaan sebelumnya tetap dihitung untuk item
	// yang tidak disentuh permintaan ini (keputusan returned vs partial).
	// Guard berjalan SEBELUM cek status (basis spec:211 retur total →
	// returned): kelebihan qty pada resep yang sudah returned tetap 409
	// return qty exceeds dispensed, bukan invalid status transition.
	cumulativeQty := make(map[string]float64, len(items))
	for _, item := range items {
		itemID := item.ItemID.String()
		moves, errM := q.ListDispenseMovesByRef(ctx, sqlcgen.ListDispenseMovesByRefParams{
			RefID: rx.ID, ItemID: item.ItemID,
		})
		if errM != nil {
			respondInternalError(c, errM)
			return
		}
		dispensed := 0.0
		for _, mv := range moves {
			dispensed += milliFloat(negateNumeric(mv.Quantity))
		}
		retMoves, errR := q.ListReturnMovesByRef(ctx, sqlcgen.ListReturnMovesByRefParams{
			CompanyID: rx.CompanyID, RefID: rx.ID, ItemID: item.ItemID,
		})
		if errR != nil {
			respondInternalError(c, errR)
			return
		}
		returnedSoFar := 0.0
		for _, rm := range retMoves {
			returnedSoFar += milliFloat(rm.Quantity)
		}
		if returnedQty[itemID]+returnedSoFar > dispensed {
			c.JSON(http.StatusConflict, gin.H{"error": "return qty exceeds dispensed"})
			return
		}
		// Kumulatif lintas request: retur sebelumnya ikut dihitung untuk
		// keputusan "returned" vs partial di akhir handler.
		cumulativeQty[itemID] = returnedQty[itemID] + returnedSoFar
	}
	if rx.Status != "dispensed" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}

	// Tagihan: akun finalized → 409; masih open → void charge aktif resep.
	acct, err := q.GetBillingAccountByAdmission(ctx, rx.AdmissionID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	if err == nil && acct.Status != "open" {
		c.JSON(http.StatusConflict, gin.H{"error": "billing is finalized"})
		return
	}
	if err == nil {
		active, errCh := q.ListActiveChargesBySourceRef(ctx, rx.ID)
		if errCh != nil {
			respondInternalError(c, errCh)
			return
		}
		for _, ch := range active {
			if _, err := q.VoidCharge(ctx, sqlcgen.VoidChargeParams{
				ID: ch.ID, VoidReason: optText("prescription returned " + rx.PrescriptionNo), VoidedBy: userID,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
			if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "charge_voided",
				mustJSON(map[string]any{"charge_id": uuidJSON(ch.ID), "reason": "prescription returned"})); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		if len(active) > 0 {
			if _, err := recomputeAccount(c, q, acct); err != nil &&
				!errors.Is(err, errPriceMissing) && !errors.Is(err, errAlreadyResponded) {
				respondInternalError(c, err)
				return
			}
		}
	}

	// Stok kembali: reversal gerakan dispense (lot sama, qty positif,
	// ref_type prescription_return) — pola stock_out.go (supplier_return).
	now, err := q.TransactionTime(ctx)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	returned := make([]gin.H, 0, len(req.Items))
	for _, ri := range req.Items {
		item := byItemID[ri.ItemID]
		moves, errM := q.ListDispenseMovesByRef(ctx, sqlcgen.ListDispenseMovesByRefParams{
			RefID: rx.ID, ItemID: item.ItemID,
		})
		if errM != nil {
			respondInternalError(c, errM)
			return
		}
		// Kondisi retur menentukan status saldo stok kembali: layak →
		// available, karantina → quarantine (tidak langsung terjual).
		backStatus := "available"
		if ri.Condition == "karantina" {
			backStatus = "quarantine"
		}
		remaining := ri.Qty
		// Sisa open per move dispense = |qty move| − Σ qty retur yang
		// sudah mereversal move itu (retur bertahap lintas request).
		retMoves, errR := q.ListReturnMovesByRef(ctx, sqlcgen.ListReturnMovesByRefParams{
			CompanyID: rx.CompanyID, RefID: rx.ID, ItemID: item.ItemID,
		})
		if errR != nil {
			respondInternalError(c, errR)
			return
		}
		reversedByMove := make(map[string]float64, len(retMoves))
		for _, rm := range retMoves {
			reversedByMove[rm.ReversalOf.String()] += milliFloat(rm.Quantity)
		}
		totalOpen := 0.0
		for _, mv := range moves {
			totalOpen += milliFloat(negateNumeric(mv.Quantity)) - reversedByMove[mv.ID.String()]
		}
		if totalOpen < remaining {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
			return
		}
		for _, mv := range moves {
			if remaining <= 0 {
				break
			}
			openMove := milliFloat(negateNumeric(mv.Quantity)) - reversedByMove[mv.ID.String()]
			if openMove <= 0 {
				continue
			}
			take := openMove
			if take > remaining {
				take = remaining
			}
			// Dimensi supplier hanya terkunci untuk lot consignment (pola
			// stock_out); lot purchase → supplier NULL agar constraint
			// chk_stock_balance_supplier tidak menolak retur.
			var supplier pgtype.UUID
			if mv.Source == "consignment" {
				sup, errS := balanceSupplierAtSlot(ctx, TxFromContext(c), rx.MerchantID, rx.ApotekLocationID, mv.LotID, mv.Source, backStatus)
				if errS != nil {
					respondInternalError(c, errS)
					return
				}
				supplier = sup
			}
			if _, err := applyStockMove(ctx, q, rx.MerchantID, rx.CompanyID, userID, stockMoveInput{
				Key: stockKey{
					LocationID: rx.ApotekLocationID, LotID: mv.LotID,
					Source: mv.Source, Status: backStatus, SupplierID: supplier,
				},
				ItemID:     item.ItemID,
				Qty:        floatToNumeric(take),
				UnitCost:   mv.UnitCost,
				MoveType:   "reversal",
				RefType:    "prescription_return",
				RefID:      rx.ID,
				ReversalOf: mv.ID,
				Reason:     req.Alasan,
				MoveDate:   now.Time,
			}); err != nil {
				if respondStockError(c, err) {
					return
				}
				respondInternalError(c, err)
				return
			}
			remaining -= take
		}
		if remaining > 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
			return
		}
		returned = append(returned, gin.H{
			"item_id": ri.ItemID, "qty": ri.Qty, "condition": ri.Condition,
		})
	}

	// Retur seluruh item (kumulatif lintas request) → returned; sebagian →
	// tetap dispensed. Status penuh murni dari cek kumulatif per item resep
	// (basis spec:211, AC-21) — permintaan retur tidak wajib menyentuh
	// semua item sekaligus. Flag `partial` milik PERMINTAAN ini (semantik
	// HEAD): true bila permintaan tidak menutup seluruh item + qty penuh.
	full := true
	for _, it := range items {
		if cumulativeQty[it.ItemID.String()] < milliFloat(it.Quantity) {
			full = false
			break
		}
	}
	fullReq := len(returnedQty) == len(items)
	for _, ri := range req.Items {
		if ri.Qty < milliFloat(byItemID[ri.ItemID].Quantity) {
			fullReq = false
			break
		}
	}
	var updated *sqlcgen.PharmacyPrescription
	if full {
		row, err := q.UpdatePrescriptionStatus(ctx, sqlcgen.UpdatePrescriptionStatusParams{
			ID: rx.ID, Status: "returned", UpdatedBy: userID, RowVersion: rx.RowVersion,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		rowCopy := row
		updated = &rowCopy
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "returned",
		mustJSON(map[string]any{
			"alasan": req.Alasan, "items": returned, "partial": !fullReq,
		})); err != nil {
		respondInternalError(c, err)
		return
	}
	data := gin.H{"returned": returned, "partial": !fullReq, "alasan": req.Alasan}
	if updated != nil {
		data["prescription"] = prescriptionJSON(*updated)
	} else {
		data["status"] = rx.Status
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

// milliFloat renders a numeric as float (retur payload comparison); values
// outside float precision fall back to the milli scale.
func milliFloat(n pgtype.Numeric) float64 {
	m, err := numericToMilli(n)
	if err != nil {
		return 0
	}
	return float64(m) / 1000
}

// ---- POST /:id/copy (salinan resep → external) ----

// CopyPrescriptionHandler godoc
// @Summary Terbitkan salinan resep (det/nedet per item, tanpa stok/tagihan)
// @Tags pharmacy
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body copyRequest true "Salinan"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /pharmacy/prescriptions/{id}/copy [post]
func CopyPrescriptionHandler(c *gin.Context) {
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)
	q := sqlcgen.New(TxFromContext(c))
	rxRow, ok := loadPharmacyPrescription(c, q, PermPharmacyPrescriptionManage)
	if !ok {
		return
	}
	rx := rowToPrescription(rxRow)
	ctx := c.Request.Context()

	// Sumber salinan: resep ordered/verified (spec R3-a).
	if rx.Status != "ordered" && rx.Status != "verified" {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	if rx.ContainsNarcotic {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external narcotics not allowed"})
		return
	}
	setting, err := requireSetting(ctx, q, companyID, rx.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if setting.HandoverMode != "external" && setting.HandoverMode != "both" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "external out not allowed"})
		return
	}
	var req copyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Nama + SIP apoteker penerbit wajib (Perbpom 5/2026 2.80/3.98).
	sipa, errSipa := q.GetActiveSipaByUser(ctx, userID)
	if errors.Is(errSipa, pgx.ErrNoRows) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "issuer sip required"})
		return
	}
	if errSipa != nil {
		respondInternalError(c, errSipa)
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
	marked := make([]gin.H, 0, len(req.Items))
	for _, ci := range req.Items {
		item, found := byItemID[ci.ItemID]
		if !found {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
			return
		}
		line := "copy_nedet"
		if ci.Det {
			line = "copy_det"
		}
		if _, err := q.UpdatePrescriptionItemLineStatus(ctx, sqlcgen.UpdatePrescriptionItemLineStatusParams{
			ID: item.ID, LineStatus: line, UpdatedBy: userID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		marked = append(marked, gin.H{"item_id": ci.ItemID, "det": ci.Det})
	}

	updated, err := q.UpdatePrescriptionExternal(ctx, sqlcgen.UpdatePrescriptionExternalParams{
		ID: rx.ID, UpdatedBy: userID, RowVersion: rx.RowVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "copy_issued",
		mustJSON(map[string]any{
			"issued_by": uuidJSON(userID), "issuer_name": issuerName(ctx, q, userID),
			"issuer_sip": sipa.LicenseNumber, "items": marked,
		})); err != nil {
		respondInternalError(c, err)
		return
	}
	// Salinan dicetak FE (plan-02) dari data resep + event — TANPA stok/tagihan.
	c.JSON(http.StatusOK, gin.H{"data": prescriptionJSON(updated)})
}

// issuerName resolves the pharmacist display name for the copy_issued event.
func issuerName(ctx context.Context, q *sqlcgen.Queries, userID pgtype.UUID) string {
	row, err := q.GetPrescriberIdentityByUser(ctx, userID)
	if err != nil {
		return ""
	}
	return row.FullName
}
