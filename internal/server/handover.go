// internal/server/handover.go
// Read endpoint for signed handover proofs (E10, plan
// 2026-12-10-inventory-dokumen-bukti plan-02 Task 3, spec §R R-08): one
// bukti serah terima (SBBK / IMT number) per owner document.
// inventory.handover_proof RLS is COMPANY-level (migration 000134), so the
// handler enforces ownership explicitly: IMT proofs are readable by the
// sending OR the receiving merchant; every other owner type only by the
// merchant that owns the proof row.
package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// validHandoverOwnerType reports whether ownerType is one of the E10
// whitelisted handover owners (spec §T D-E E10).
func validHandoverOwnerType(t string) bool {
	switch t {
	case "inter_merchant_transfer", "material_request", "stock_transfer":
		return true
	}
	return false
}

// GetHandoverProofHandler godoc
// @Summary Read one signed handover proof (SBBK)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param ownerType path string true "inter_merchant_transfer|material_request|stock_transfer"
// @Param ownerId path string true "Owner document UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/handovers/{ownerType}/{ownerId} [get]
func GetHandoverProofHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	ownerType := c.Param("ownerType")
	if !validHandoverOwnerType(ownerType) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	ownerID, ok := parseUUID(c.Param("ownerId"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	if ownerType == "inter_merchant_transfer" {
		// GUARD MILIK: RLS handover_proof company-level → IMT boleh dibaca
		// merchant pengirim ATAU penerima saja (E10; R-03 salinan
		// "Rangkap — pengirim").
		t, err := q.GetInterMerchantTransferByID(c.Request.Context(), ownerID)
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if t.FromMerchantID != merchantID && t.ToMerchantID != merchantID {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
	}
	p, err := q.GetHandoverProofByOwner(c.Request.Context(), sqlcgen.GetHandoverProofByOwnerParams{
		OwnerType: ownerType, OwnerID: ownerID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// GUARD MILIK owner lain: bukti harus milik merchant konteks (:id).
	if ownerType != "inter_merchant_transfer" && p.MerchantID != merchantID {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	var receiverUserID any
	if p.ReceiverUserID.Valid {
		receiverUserID = p.ReceiverUserID.String()
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"doc_no":           p.DocNo,
		"receiver_name":    p.ReceiverName,
		"receiver_user_id": receiverUserID,
		"signed_at":        tsOrNil(p.SignedAt),
		"signature":        json.RawMessage(p.Signature),
	}, "meta": gin.H{}})
}
