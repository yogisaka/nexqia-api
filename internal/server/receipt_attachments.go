// internal/server/receipt_attachments.go
// Gudang P3b — lampiran dokumen penerimaan (plan
// 2026-12-06-gudang-p3b-api-kepatuhan Task 2 (d), spec r4 §5.5-A): multipart
// upload into core.media + core.media_link (owner_table 'goods_receipt',
// purpose 'receipt_doc') — persis pola procedure_media.go — plus list dan
// delete (dokumen draf ATAU pengunggah = pengguna).
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
	"github.com/yogisaka/nexqia-api/internal/storage"
)

// receiptDocMimes is the content-sniff whitelist for receipt documents
// (kontrak (d): application/pdf|image/jpeg|image/png|image/webp).
var receiptDocMimes = map[string]bool{
	"application/pdf": true,
	"image/jpeg":      true,
	"image/png":       true,
	"image/webp":      true,
}

// maxReceiptDocBytes is the kontrak cap (5 MB → 400 INVALID_FILE).
const maxReceiptDocBytes = 5 << 20

// The stock registrar takes no storage adapter (server.go is out of scope for
// the plan), so the attachment handlers resolve the object store lazily via
// storage.NewEnv — with an override for tests (KEPUTUSAN wiring).
var (
	attachmentStoreMu       sync.RWMutex
	attachmentStoreOverride storage.ObjectStorage
	attachmentStoreOnce     sync.Once
	attachmentStoreDefault  storage.ObjectStorage
	attachmentStoreErr      error
)

// SetGoodsReceiptAttachmentStore overrides the object store used by the
// goods-receipt attachment endpoints (test wiring; production uses the
// lazy storage.NewFromEnv default).
func SetGoodsReceiptAttachmentStore(s storage.ObjectStorage) {
	attachmentStoreMu.Lock()
	defer attachmentStoreMu.Unlock()
	attachmentStoreOverride = s
}

func goodsReceiptObjectStore() (storage.ObjectStorage, error) {
	attachmentStoreMu.RLock()
	override := attachmentStoreOverride
	attachmentStoreMu.RUnlock()
	if override != nil {
		return override, nil
	}
	attachmentStoreOnce.Do(func() {
		attachmentStoreDefault, attachmentStoreErr = storage.NewFromEnv()
	})
	return attachmentStoreDefault, attachmentStoreErr
}

// receiptAttachmentJSON renders one attachment row (kontrak (d) list keys).
func receiptAttachmentJSON(m sqlcgen.ListGoodsReceiptAttachmentsRow) gin.H {
	return gin.H{
		"media_id":         m.MediaID.String(),
		"file_name":        m.FileName,
		"mime":             m.Mime,
		"size":             m.Size,
		"uploaded_by_name": m.UploadedByName,
		"created_at":       tsOrNil(m.CreatedAt),
	}
}

// UploadGoodsReceiptAttachmentHandler godoc
// @Summary Upload a receipt document (multipart file, ≤5 MB, pdf/jpeg/png/webp)
// @Tags inventory
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Receipt UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /goods-receipts/{id}/attachments [post]
func UploadGoodsReceiptAttachmentHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	store, err := goodsReceiptObjectStore()
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ctx := c.Request.Context()
	fh, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_FILE"})
		return
	}
	f, err := fh.Open()
	if err != nil {
		respondInternalError(c, err)
		return
	}
	defer f.Close()
	// Capped read: an over-limit upload never reaches storage.
	buf, err := io.ReadAll(io.LimitReader(f, maxReceiptDocBytes+1))
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if int64(len(buf)) > maxReceiptDocBytes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_FILE"})
		return
	}
	mimeType := http.DetectContentType(buf)
	if !receiptDocMimes[mimeType] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_FILE"})
		return
	}
	sum := sha256.Sum256(buf)
	checksum := hex.EncodeToString(sum[:])
	key := "merchant/" + r.MerchantID.String() + "/" + checksum

	// K12 step 4: drop the orphaned object when the tx rolls back.
	putKey := ""
	defer func() {
		if putKey != "" && (c.IsAborted() || c.Writer.Status() >= http.StatusBadRequest) {
			_ = store.Delete(context.WithoutCancel(ctx), putKey)
		}
	}()
	media, err := q.GetMediaByChecksum(ctx, sqlcgen.GetMediaByChecksumParams{
		MerchantID: r.MerchantID, ChecksumSha256: checksum,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if _, _, err := store.Put(ctx, key, bytes.NewReader(buf), mimeType); err != nil {
			respondInternalError(c, err)
			return
		}
		putKey = key
		media, err = q.CreateMedia(ctx, sqlcgen.CreateMediaParams{
			CompanyID: AuthCompanyID(c), MerchantID: r.MerchantID,
			StorageProvider: "s3_cdn", StorageKey: key,
			OriginalFilename: fh.Filename, MimeType: mimeType,
			SizeBytes: int64(len(buf)), ChecksumSha256: checksum,
			UploadedBy: AuthUserID(c),
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if media, err = q.UpdateMediaStatus(ctx, sqlcgen.UpdateMediaStatusParams{
			ID: media.ID, Status: "ready", VirusScanStatus: "pending",
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	case err != nil:
		respondInternalError(c, err)
		return
	}
	if _, err := q.CreateMediaLink(ctx, sqlcgen.CreateMediaLinkParams{
		MediaID: media.ID, OwnerTable: "goods_receipt", OwnerID: r.ID,
		Purpose: "receipt_doc", CreatedBy: AuthUserID(c),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	// Re-read through the list query so the response uses the same shape.
	rows, err := q.ListGoodsReceiptAttachments(ctx, r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, m := range rows {
		if m.MediaID == media.ID {
			c.JSON(http.StatusCreated, gin.H{"data": receiptAttachmentJSON(m), "meta": gin.H{}})
			return
		}
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"media_id": media.ID.String()}, "meta": gin.H{}})
}

// ListGoodsReceiptAttachmentsHandler godoc
// @Summary List documents attached to one goods receipt
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Receipt UUID"
// @Success 200 {object} apiResponse
// @Router /goods-receipts/{id}/attachments [get]
func ListGoodsReceiptAttachmentsHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	rows, err := q.ListGoodsReceiptAttachments(c.Request.Context(), r.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, m := range rows {
		data = append(data, receiptAttachmentJSON(m))
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// DownloadGoodsReceiptAttachmentHandler godoc
// @Summary Download one attached receipt document (streams the stored object)
// @Description Streams the object from storage; anyone who can open the
// @Description receipt (list access) can download its documents.
// @Tags inventory
// @Produce octet-stream
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Receipt UUID"
// @Param mediaId path string true "Media UUID"
// @Success 200 {string} string
// @Failure 404 {object} apiErrorResponse
// @Failure 503 {object} apiErrorResponse
// @Router /goods-receipts/{id}/attachments/{mediaId}/content [get]
func DownloadGoodsReceiptAttachmentHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	mediaID, okM := parseUUID(c.Param("mediaId"))
	if !okM {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	ctx := c.Request.Context()
	// Link harus milik penerimaan ini (bukan media lain via id langsung).
	if _, err := q.GetGoodsReceiptAttachment(ctx, sqlcgen.GetGoodsReceiptAttachmentParams{
		OwnerID: r.ID, MediaID: mediaID,
	}); errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "attachment not found"})
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}
	media, err := q.GetMediaByID(ctx, mediaID)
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
	rc, err := store.Get(ctx, media.StorageKey)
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

// DeleteGoodsReceiptAttachmentHandler godoc
// @Summary Delete one attached receipt document
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Receipt UUID"
// @Param mediaId path string true "Media UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /goods-receipts/{id}/attachments/{mediaId} [delete]
func DeleteGoodsReceiptAttachmentHandler(c *gin.Context) {
	q := sqlcgen.New(TxFromContext(c))
	r, ok := loadGoodsReceipt(c, q, c.Param("id"))
	if !ok {
		return
	}
	mediaID, okM := parseUUID(c.Param("mediaId"))
	if !okM {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	link, err := q.GetGoodsReceiptAttachment(c.Request.Context(), sqlcgen.GetGoodsReceiptAttachmentParams{
		OwnerID: r.ID, MediaID: mediaID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "attachment not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Kontrak (d): hanya dokumen draf ATAU pengunggah = pengguna; selain
	// itu ditolak (kontrak diam bentuk respons → 409 INVALID_STATE).
	uploader := link.UploadedBy
	if r.Status != "draft" && (!uploader.Valid || uploader != AuthUserID(c)) {
		c.JSON(http.StatusConflict, gin.H{"error": "INVALID_STATE"})
		return
	}
	rows, err := q.DeleteGoodsReceiptAttachment(c.Request.Context(), sqlcgen.DeleteGoodsReceiptAttachmentParams{
		OwnerID: r.ID, MediaID: mediaID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if rows == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "attachment not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"media_id": mediaID.String()}, "meta": gin.H{}})
}
