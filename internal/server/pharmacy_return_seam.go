// internal/server/pharmacy_return_seam.go
// Seam batal baris tagihan pasca-bayar (plan-06 Task 2, spec
// 2026-12-23-kasir-rajal-v1 R2.10/AC-13): charge sumber farmasi (source
// 'dispense', source_ref = id resep) yang di-void → retur farmasi otomatis
// dalam tx yang sama. MEKANIK STOK + EVENT saja — query/aturan PERSIS yang
// dipakai ReturnPrescriptionHandler (reversal dispense pada lot asal, guard
// kumulatif, status 'returned', event 'returned'); TANPA langkah void
// charge (charge sudah di-void pemanggil) dan tanpa mengubah perilaku
// endpoint /pharmacy/prescriptions/:id/return.
package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// voidLineReturnReason is the fixed alasan recorded on the auto return
// (kontrak DIAM — permintaan retur otomatis tidak punya body).
const voidLineReturnReason = "void baris tagihan pasca-bayar"

// reverseDispensedCharge reverses the dispense of one charge row: bila
// charge TIDAK terikat resep berstatus dispensed → nil (void saja). Bila
// terikat → retur penuh seluruh item resep (stok kembali ke lot asal via
// reversal move ref_type prescription_return, status resep 'returned',
// event 'returned'). Guard kumulatif retur existing tetap berlaku: total
// retur melebihi qty dispensed → 409 return qty exceeds dispensed (respons
// ditulis di sini, error errAlreadyResponded untuk pemanggil). Retur
// pasca-lunas TIDAK mengurangi kas — sisa akun boleh negatif (kredit
// pasien, diselesaikan Task 3).
func reverseDispensedCharge(c *gin.Context, q *sqlcgen.Queries, charge sqlcgen.OperationsCharge) error {
	if charge.Source != "dispense" || !charge.SourceRef.Valid {
		return nil
	}
	ctx := c.Request.Context()
	rxRow, err := q.GetPrescriptionByID(ctx, charge.SourceRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // resep tidak ditemukan → void saja
	}
	if err != nil {
		return err
	}
	rx := rowToPrescription(rxRow)
	if rx.Status != "dispensed" {
		return nil // bukan resep dispensed → void saja
	}
	companyID := AuthCompanyID(c)
	userID := AuthUserID(c)

	items, err := q.ListPrescriptionItems(ctx, rx.ID)
	if err != nil {
		return err
	}

	// Retur otomatis = PENUH seluruh item dispensed.
	returnedQty := make(map[string]float64, len(items))
	for _, item := range items {
		returnedQty[item.ItemID.String()] += milliFloat(item.Quantity)
	}

	// Guard kumulatif persis ReturnPrescriptionHandler: Σ|qty dispensed|
	// dari SEMUA move dispense membatasi total retur semua permintaan per
	// item; retur bertahap diakumulasi dari move prescription_return.
	cumulativeQty := make(map[string]float64, len(items))
	for _, item := range items {
		moves, errM := q.ListDispenseMovesByRef(ctx, sqlcgen.ListDispenseMovesByRefParams{
			RefID: rx.ID, ItemID: item.ItemID,
		})
		if errM != nil {
			return errM
		}
		dispensed := 0.0
		for _, mv := range moves {
			dispensed += milliFloat(negateNumeric(mv.Quantity))
		}
		retMoves, errR := q.ListReturnMovesByRef(ctx, sqlcgen.ListReturnMovesByRefParams{
			CompanyID: rx.CompanyID, RefID: rx.ID, ItemID: item.ItemID,
		})
		if errR != nil {
			return errR
		}
		returnedSoFar := 0.0
		for _, rm := range retMoves {
			returnedSoFar += milliFloat(rm.Quantity)
		}
		if returnedQty[item.ItemID.String()]+returnedSoFar > dispensed {
			c.JSON(http.StatusConflict, gin.H{"error": "return qty exceeds dispensed"})
			return errAlreadyResponded
		}
		cumulativeQty[item.ItemID.String()] = returnedQty[item.ItemID.String()] + returnedSoFar
	}

	// Stok kembali: reversal gerakan dispense (lot sama, qty positif,
	// ref_type prescription_return) — loop persis ReturnPrescriptionHandler
	// (retur otomatis selalu kondisi layak → status saldo 'available').
	now, err := q.TransactionTime(ctx)
	if err != nil {
		return err
	}
	returned := make([]gin.H, 0, len(items))
	for _, item := range items {
		qty := milliFloat(item.Quantity)
		moves, errM := q.ListDispenseMovesByRef(ctx, sqlcgen.ListDispenseMovesByRefParams{
			RefID: rx.ID, ItemID: item.ItemID,
		})
		if errM != nil {
			return errM
		}
		retMoves, errR := q.ListReturnMovesByRef(ctx, sqlcgen.ListReturnMovesByRefParams{
			CompanyID: rx.CompanyID, RefID: rx.ID, ItemID: item.ItemID,
		})
		if errR != nil {
			return errR
		}
		reversedByMove := make(map[string]float64, len(retMoves))
		for _, rm := range retMoves {
			reversedByMove[rm.ReversalOf.String()] += milliFloat(rm.Quantity)
		}
		totalOpen := 0.0
		for _, mv := range moves {
			totalOpen += milliFloat(negateNumeric(mv.Quantity)) - reversedByMove[mv.ID.String()]
		}
		if totalOpen < qty {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
			return errAlreadyResponded
		}
		remaining := qty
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
			// stock_out); lot purchase → supplier NULL.
			var supplier pgtype.UUID
			if mv.Source == "consignment" {
				sup, errS := balanceSupplierAtSlot(ctx, TxFromContext(c), rx.MerchantID, rx.ApotekLocationID, mv.LotID, mv.Source, "available")
				if errS != nil {
					return errS
				}
				supplier = sup
			}
			if _, err := applyStockMove(ctx, q, rx.MerchantID, rx.CompanyID, userID, stockMoveInput{
				Key: stockKey{
					LocationID: rx.ApotekLocationID, LotID: mv.LotID,
					Source: mv.Source, Status: "available", SupplierID: supplier,
				},
				ItemID:     item.ItemID,
				Qty:        floatToNumeric(take),
				UnitCost:   mv.UnitCost,
				MoveType:   "reversal",
				RefType:    "prescription_return",
				RefID:      rx.ID,
				ReversalOf: mv.ID,
				Reason:     voidLineReturnReason,
				MoveDate:   now.Time,
			}); err != nil {
				if respondStockError(c, err) {
					return errAlreadyResponded
				}
				return err
			}
			remaining -= take
		}
		if remaining > 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prescription incomplete"})
			return errAlreadyResponded
		}
		returned = append(returned, gin.H{
			"item_id": item.ItemID.String(), "qty": qty, "condition": "baik",
		})
	}

	// Retur seluruh item penuh → status resep 'returned' (retur otomatis
	// selalu penuh; guard kumulatif di atas menjamin tidak overshoot).
	if _, err := q.UpdatePrescriptionStatus(ctx, sqlcgen.UpdatePrescriptionStatusParams{
		ID: rx.ID, Status: "returned", UpdatedBy: userID, RowVersion: rx.RowVersion,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusConflict, gin.H{"error": "invalid status transition"})
			return errAlreadyResponded
		}
		return err
	}
	if err := insertPrescriptionEvent(ctx, q, companyID, rx.ID, userID, "returned",
		mustJSON(map[string]any{
			"alasan": voidLineReturnReason, "items": returned, "partial": false,
		})); err != nil {
		return err
	}
	return nil
}
