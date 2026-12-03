// internal/server/procedure_media.go
// CPPT Tab Tindakan — photo endpoints (plan
// 2026-12-03-cppt-tindakan-consent-api Task 3, spec §5.3 no.10): multipart
// upload reusing the object storage adapter (same K12 pattern as
// UploadPersonDocumentHandler) into core.media + core.media_link
// (owner_table 'procedure_taken', purpose 'procedure_photo'), plus the list.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
	"github.com/yogisaka/nexqia-api/internal/storage"
)

// procedurePhotoMimes is the content-sniff whitelist for procedure photos
// (plan kontrak: image/jpeg|image/png|image/webp).
var procedurePhotoMimes = map[string]bool{
	"image/jpeg": true,
	"image/png":  true,
	"image/webp": true,
}

// maxProcedurePhotoBytes is the plan kontrak cap (5 MB → 400 invalid_file).
const maxProcedurePhotoBytes = 5 << 20

// UploadProcedurePhotoHandler godoc
// @Summary Upload a procedure photo (multipart file, ≤5 MB, jpeg/png/webp)
// @Tags clinical
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /procedures/{id}/photos [post]
func UploadProcedurePhotoHandler(store storage.ObjectStorage) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseUUID(c.Param("id"))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
			return
		}
		q := sqlcgen.New(TxFromContext(c))
		ctx := c.Request.Context()
		p, okP := loadProcedure(c, q, id, false)
		if !okP {
			return
		}
		if !RequirePermissionForMerchant(c, PermClinicalProcedurePerform, p.MerchantID) {
			return
		}
		merchantID := p.MerchantID
		fh, err := c.FormFile("file")
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_file", "message": "file wajib"})
			return
		}
		f, err := fh.Open()
		if err != nil {
			respondInternalError(c, err)
			return
		}
		defer f.Close()
		// Capped read: an over-limit upload never reaches storage.
		buf, err := io.ReadAll(io.LimitReader(f, maxProcedurePhotoBytes+1))
		if err != nil {
			respondInternalError(c, err)
			return
		}
		if int64(len(buf)) > maxProcedurePhotoBytes {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_file", "message": "ukuran file melebihi 5 MB"})
			return
		}
		mimeType := http.DetectContentType(buf)
		if !procedurePhotoMimes[mimeType] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_file", "message": "hanya jpeg/png/webp"})
			return
		}
		sum := sha256.Sum256(buf)
		checksum := hex.EncodeToString(sum[:])
		key := "merchant/" + merchantID.String() + "/" + checksum

		// K12 step 4: drop the orphaned object when the tx rolls back.
		putKey := ""
		defer func() {
			if putKey != "" && (c.IsAborted() || c.Writer.Status() >= http.StatusBadRequest) {
				_ = store.Delete(context.WithoutCancel(c.Request.Context()), putKey)
			}
		}()
		media, err := q.GetMediaByChecksum(ctx, sqlcgen.GetMediaByChecksumParams{
			MerchantID: merchantID, ChecksumSha256: checksum,
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if _, _, err := store.Put(ctx, key, bytes.NewReader(buf), mimeType); err != nil {
				respondInternalError(c, err)
				return
			}
			putKey = key
			media, err = q.CreateMedia(ctx, sqlcgen.CreateMediaParams{
				CompanyID: AuthCompanyID(c), MerchantID: merchantID,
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
			MediaID: media.ID, OwnerTable: "procedure_taken", OwnerID: id,
			Purpose: "procedure_photo", CreatedBy: AuthUserID(c),
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		c.JSON(http.StatusCreated, gin.H{"data": gin.H{
			"id": uuidJSON(media.ID), "url": media.StorageKey,
		}, "meta": gin.H{}})
	}
}

// ListProcedurePhotosHandler godoc
// @Summary List photos of one procedure ({id,url} per media_link row)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Procedure UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /procedures/{id}/photos [get]
func ListProcedurePhotosHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	p, okP := loadProcedure(c, q, id, false)
	if !okP {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalProcedureView, p.MerchantID) {
		return
	}
	rows, err := q.ListProcedurePhotos(c.Request.Context(), []pgtype.UUID{id})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, ph := range rows {
		items = append(items, gin.H{"id": uuidJSON(ph.MediaID), "url": ph.StorageKey})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"items": items}, "meta": gin.H{}})
}
