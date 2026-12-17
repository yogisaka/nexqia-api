// internal/server/document_attachments.go
// Dokumen bukti fisik — lampiran generik (plan
// 2026-12-10-inventory-dokumen-bukti plan-02 Task 6, spec §T D-B + tabel izin
// D-E, E6–E8): satu set endpoint upload/list/download/delete untuk
// inter_merchant_transfer, supplier_return, consignment_settlement, dan
// destruction. Inti unggah memakai helper bersama `storeUploadedAttachment`
// (Task 5); owner_table = nama tabel dokumen, purpose = 'document'.
package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
	"github.com/yogisaka/nexqia-api/internal/storage"
)

// documentAttachmentOwner is the minimal owner data the permission rules need:
// document status plus the merchant(s) that own it. Single-merchant documents
// carry an invalid FromMerchantID and the owning merchant in ToMerchantID.
type documentAttachmentOwner struct {
	Status         string
	FromMerchantID pgtype.UUID
	ToMerchantID   pgtype.UUID
}

// documentAttachmentKind is one whitelisted owner document type.
type documentAttachmentKind struct {
	OwnerTable string
	Load       func(tx *sqlcgen.Queries, id uuid.UUID) (documentAttachmentOwner, error)
}

// documentAttachmentKinds is the path whitelist (kontrak E6: nilai lain 404).
func documentAttachmentKinds() map[string]documentAttachmentKind {
	pgID := func(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }
	return map[string]documentAttachmentKind{
		"inter_merchant_transfer": {
			OwnerTable: "inter_merchant_transfer",
			Load: func(tx *sqlcgen.Queries, id uuid.UUID) (documentAttachmentOwner, error) {
				t, err := tx.GetInterMerchantTransferByID(context.Background(), pgID(id))
				if err != nil {
					return documentAttachmentOwner{}, err
				}
				return documentAttachmentOwner{
					Status:         t.Status,
					FromMerchantID: t.FromMerchantID,
					ToMerchantID:   t.ToMerchantID,
				}, nil
			},
		},
		"supplier_return": {
			OwnerTable: "supplier_return",
			Load: func(tx *sqlcgen.Queries, id uuid.UUID) (documentAttachmentOwner, error) {
				r, err := tx.GetSupplierReturnByID(context.Background(), pgID(id))
				if err != nil {
					return documentAttachmentOwner{}, err
				}
				return documentAttachmentOwner{Status: r.Status, ToMerchantID: r.MerchantID}, nil
			},
		},
		"consignment_settlement": {
			OwnerTable: "consignment_settlement",
			Load: func(tx *sqlcgen.Queries, id uuid.UUID) (documentAttachmentOwner, error) {
				s, err := tx.GetConsignmentSettlement(context.Background(), pgID(id))
				if err != nil {
					return documentAttachmentOwner{}, err
				}
				return documentAttachmentOwner{Status: s.Status, ToMerchantID: s.MerchantID}, nil
			},
		},
		"destruction": {
			OwnerTable: "destruction",
			Load: func(tx *sqlcgen.Queries, id uuid.UUID) (documentAttachmentOwner, error) {
				d, err := tx.GetDestructionByID(context.Background(), pgID(id))
				if err != nil {
					return documentAttachmentOwner{}, err
				}
				return documentAttachmentOwner{Status: d.Status, ToMerchantID: d.MerchantID}, nil
			},
		},
	}
}

// documentAttachmentOwnerTypes is the deterministic registration order.
var documentAttachmentOwnerTypes = []string{
	"inter_merchant_transfer", "supplier_return", "consignment_settlement", "destruction",
}

// documentAttachmentJSON renders one attachment row — bentuk PERSIS daftar
// lampiran GR (receipt_attachments.go:73-82).
func documentAttachmentJSON(m sqlcgen.ListDocumentAttachmentsRow) gin.H {
	return gin.H{
		"media_id":         m.MediaID.String(),
		"file_name":        m.FileName,
		"mime":             m.Mime,
		"size":             m.Size,
		"uploaded_by_name": m.UploadedByName,
		"created_at":       tsOrNil(m.CreatedAt),
	}
}

// loadDocumentAttachmentOwner resolves the kind + owner row. Writes 400/404/500
// and returns false on failure.
func loadDocumentAttachmentOwner(c *gin.Context, q *sqlcgen.Queries, ownerType string) (documentAttachmentOwner, string, bool) {
	kind, ok := documentAttachmentKinds()[ownerType]
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return documentAttachmentOwner{}, "", false
	}
	ownerID, okID := parseUUID(c.Param("ownerId"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return documentAttachmentOwner{}, "", false
	}
	owner, err := kind.Load(q, uuid.UUID(ownerID.Bytes))
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return documentAttachmentOwner{}, "", false
	}
	if err != nil {
		respondInternalError(c, err)
		return documentAttachmentOwner{}, "", false
	}
	return owner, kind.OwnerTable, true
}

// callerHasMerchantPermission is RequirePermissionForMerchant WITHOUT writing
// the 403 — the delete rule needs the bare boolean to pick 403 vs 409.
// Writes 500 (respondInternalError) on DB failure; responded=false then.
func callerHasMerchantPermission(c *gin.Context, code string, merchantID pgtype.UUID) (has, responded bool) {
	if !merchantID.Valid {
		return false, true
	}
	q := sqlcgen.New(TxFromContext(c))
	roleID, err := effectiveRoleID(c, q, AuthUserID(c), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return false, false
	}
	if !roleID.Valid {
		return false, true
	}
	ok, err := q.UserHasPermission(c.Request.Context(), sqlcgen.UserHasPermissionParams{
		UserID: AuthUserID(c), MerchantID: merchantID, Code: code, RoleID: roleID,
	})
	if err != nil {
		respondInternalError(c, err)
		return false, false
	}
	return ok, true
}

// documentAttachmentReadAllowed implements the BACA column of the D-E table:
// inventory.stock.view — for IMT at merchant from OR to (read both sides).
func documentAttachmentReadAllowed(c *gin.Context, ownerType string, owner documentAttachmentOwner) (allowed, responded bool) {
	if ownerType == "inter_merchant_transfer" {
		for _, m := range []pgtype.UUID{owner.ToMerchantID, owner.FromMerchantID} {
			has, ok := callerHasMerchantPermission(c, PermStockView, m)
			if !ok {
				return false, false
			}
			if has {
				return true, true
			}
		}
		return false, true
	}
	return callerHasMerchantPermission(c, PermStockView, owner.ToMerchantID)
}

// documentAttachmentUploadMerchant implements the UNGGAH column of the D-E
// table and returns the merchant the media row (and object key) belongs to —
// always the merchant whose permission granted the write, i.e. the caller's
// own active merchant context.
func documentAttachmentUploadMerchant(c *gin.Context, ownerType string, owner documentAttachmentOwner) (merchantID pgtype.UUID, allowed, responded bool) {
	switch ownerType {
	case "inter_merchant_transfer":
		switch owner.Status {
		case "draft", "sent":
			merchantID = owner.FromMerchantID
		case "received":
			merchantID = owner.ToMerchantID
		default:
			return pgtype.UUID{}, false, true
		}
		has, ok := callerHasMerchantPermission(c, PermStockManage, merchantID)
		return merchantID, has, ok
	case "supplier_return":
		merchantID = owner.ToMerchantID
		has, ok := callerHasMerchantPermission(c, PermStockReturn, merchantID)
		return merchantID, has, ok
	case "consignment_settlement":
		merchantID = owner.ToMerchantID
		has, ok := callerHasMerchantPermission(c, PermConsignmentSettle, merchantID)
		return merchantID, has, ok
	case "destruction":
		merchantID = owner.ToMerchantID
		has, ok := callerHasMerchantPermission(c, PermStockDestroy, merchantID)
		return merchantID, has, ok
	}
	return pgtype.UUID{}, false, true
}

// UploadDocumentAttachmentHandler godoc
// @Summary Upload a document attachment (multipart file, ≤5 MB, pdf/jpeg/png/webp)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param ownerType path string true "inter_merchant_transfer|supplier_return|consignment_settlement|destruction"
// @Param ownerId path string true "Owner document UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/document-attachments/{ownerType}/{ownerId} [post]
func UploadDocumentAttachmentHandler(c *gin.Context, ownerType string) {
	q := sqlcgen.New(TxFromContext(c))
	owner, ownerTable, ok := loadDocumentAttachmentOwner(c, q, ownerType)
	if !ok {
		return
	}
	merchantID, allowed, responded := documentAttachmentUploadMerchant(c, ownerType, owner)
	if responded && !allowed {
		c.JSON(http.StatusForbidden, gin.H{"error": "missing permission"})
		return
	}
	if !allowed {
		return
	}
	ownerID, _ := parseUUID(c.Param("ownerId"))
	link, err := storeUploadedAttachment(c, merchantID, ownerTable, ownerID, "document", AuthUserID(c))
	if err != nil || link == nil {
		return
	}
	// Re-read through the list query so the response uses the same shape.
	rows, err := q.ListDocumentAttachments(c.Request.Context(), sqlcgen.ListDocumentAttachmentsParams{
		OwnerTable: ownerTable, OwnerID: ownerID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, m := range rows {
		if m.MediaID == link.MediaID {
			c.JSON(http.StatusCreated, gin.H{"data": documentAttachmentJSON(m), "meta": gin.H{}})
			return
		}
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"media_id": link.MediaID.String()}, "meta": gin.H{}})
}

// ListDocumentAttachmentsHandler godoc
// @Summary List documents attached to one owner document
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param ownerType path string true "inter_merchant_transfer|supplier_return|consignment_settlement|destruction"
// @Param ownerId path string true "Owner document UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/document-attachments/{ownerType}/{ownerId} [get]
func ListDocumentAttachmentsHandler(c *gin.Context, ownerType string) {
	q := sqlcgen.New(TxFromContext(c))
	owner, ownerTable, ok := loadDocumentAttachmentOwner(c, q, ownerType)
	if !ok {
		return
	}
	if allowed, responded := documentAttachmentReadAllowed(c, ownerType, owner); !allowed || !responded {
		if responded && !allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": "missing permission"})
		}
		return
	}
	ownerID, _ := parseUUID(c.Param("ownerId"))
	rows, err := q.ListDocumentAttachments(c.Request.Context(), sqlcgen.ListDocumentAttachmentsParams{
		OwnerTable: ownerTable, OwnerID: ownerID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, m := range rows {
		data = append(data, documentAttachmentJSON(m))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// DownloadDocumentAttachmentHandler godoc
// @Summary Download one attached document (streams the stored object)
// @Tags inventory
// @Produce octet-stream
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param ownerType path string true "inter_merchant_transfer|supplier_return|consignment_settlement|destruction"
// @Param ownerId path string true "Owner document UUID"
// @Param mediaId path string true "Media UUID"
// @Success 200 {string} string
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 503 {object} apiErrorResponse
// @Router /merchants/{id}/document-attachments/{ownerType}/{ownerId}/{mediaId}/content [get]
func DownloadDocumentAttachmentHandler(c *gin.Context, ownerType string) {
	q := sqlcgen.New(TxFromContext(c))
	owner, ownerTable, ok := loadDocumentAttachmentOwner(c, q, ownerType)
	if !ok {
		return
	}
	if allowed, responded := documentAttachmentReadAllowed(c, ownerType, owner); !allowed || !responded {
		if responded && !allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": "missing permission"})
		}
		return
	}
	mediaID, okM := parseUUID(c.Param("mediaId"))
	if !okM {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	ownerID, _ := parseUUID(c.Param("ownerId"))
	// Link harus milik dokumen ini (bukan media lain via id langsung).
	if _, err := q.GetDocumentAttachmentLink(c.Request.Context(), sqlcgen.GetDocumentAttachmentLinkParams{
		OwnerTable: ownerTable, OwnerID: ownerID, MediaID: mediaID,
	}); errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "attachment not found"})
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}
	media, err := q.GetMediaByID(c.Request.Context(), mediaID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "attachment not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	store, err := goodsReceiptObjectStore()
	if err != nil {
		respondInternalError(c, err)
		return
	}
	rc, err := store.Get(c.Request.Context(), media.StorageKey)
	if errors.Is(err, storage.ErrNotConfigured) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "penyimpanan objek belum dikonfigurasi"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	defer rc.Close()
	c.Header("Content-Type", media.MimeType)
	c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(media.OriginalFilename))
	c.Status(http.StatusOK)
	_, _ = io.Copy(c.Writer, rc)
}

// DeleteDocumentAttachmentHandler godoc
// @Summary Delete one attached document
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param ownerType path string true "inter_merchant_transfer|supplier_return|consignment_settlement|destruction"
// @Param ownerId path string true "Owner document UUID"
// @Param mediaId path string true "Media UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /merchants/{id}/document-attachments/{ownerType}/{ownerId}/{mediaId} [delete]
func DeleteDocumentAttachmentHandler(c *gin.Context, ownerType string) {
	q := sqlcgen.New(TxFromContext(c))
	owner, ownerTable, ok := loadDocumentAttachmentOwner(c, q, ownerType)
	if !ok {
		return
	}
	mediaID, okM := parseUUID(c.Param("mediaId"))
	if !okM {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	ownerID, _ := parseUUID(c.Param("ownerId"))
	link, err := q.GetDocumentAttachmentLink(c.Request.Context(), sqlcgen.GetDocumentAttachmentLinkParams{
		OwnerTable: ownerTable, OwnerID: ownerID, MediaID: mediaID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "attachment not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Aturan hapus D-B (pola receipt_attachments.go:328-330): pengunggah = user
	// ATAU (dokumen berstatus draft DAN pemanggil berizin UNGGAH kind itu);
	// pemanggil tanpa izin unggah → 403; sisanya → 409 INVALID_STATE.
	uploader := link.UploadedBy
	isUploader := uploader.Valid && uploader == AuthUserID(c)
	if !isUploader {
		_, allowed, responded := documentAttachmentUploadMerchant(c, ownerType, owner)
		if responded && !allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": "missing permission"})
			return
		}
		if !allowed {
			return
		}
		if owner.Status != "draft" {
			c.JSON(http.StatusConflict, gin.H{"error": "INVALID_STATE"})
			return
		}
	}
	if err := q.SoftDeleteDocumentAttachment(c.Request.Context(), sqlcgen.SoftDeleteDocumentAttachmentParams{
		OwnerTable: ownerTable, OwnerID: ownerID, MediaID: mediaID,
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"media_id": mediaID.String()}, "meta": gin.H{}})
}
