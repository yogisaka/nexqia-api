package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/config"
	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// Kredensial SatuSehat per COMPANY (manufaktur-management — spec §5.3).
// Satu baris inventory.satusehat_credential per company; secret terenkripsi
// pgp_sym_encrypt dengan cfg.IntegrationCredentialKey; TIDAK memakai
// connect.integration_config. Secret tidak pernah dikembalikan API.

// RegisterInventoryKfaRoutes memasang endpoint kredensial SatuSehat company dan
// proxy KFA. Semua path STATIS di bawah /inventory/manufacturers/ — HARUS
// dipanggil SEBELUM RegisterInventoryRoutes agar tidak tertelan /:id
// (preseden person_merge.go:38-43).
func RegisterInventoryKfaRoutes(rg *gin.RouterGroup, cfg config.Config) {
	rg.GET("/inventory/manufacturers/satusehat-config", GetInventorySatusehatCredentialHandler(cfg))
	rg.PUT("/inventory/manufacturers/satusehat-config", PutInventorySatusehatCredentialHandler(cfg))
	rg.POST("/inventory/manufacturers/satusehat-config/test", TestInventorySatusehatCredentialHandler(cfg))
	rg.GET("/inventory/manufacturers/kfa-search", InventoryKFASearchHandler(cfg))
}

// satusehatFetchToken meminta access token OAuth client_credentials dari SatuSehat.
// Bentuk payload & respons sama dengan internal/connect/satusehat.go:225-260.
// httpStatus = 0 bila permintaan tidak sampai terjawab (jaringan/timeout).
func satusehatFetchToken(ctx context.Context, httpClient *http.Client, baseURL, clientID, clientSecret string) (accessToken string, expiresIn int, httpStatus int, err error) {
	payload, err := json.Marshal(map[string]string{
		"client_id":     clientID,
		"client_secret": clientSecret,
	})
	if err != nil {
		return "", 0, 0, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/oauth2/v1/accesstoken", strings.NewReader(string(payload)))
	if err != nil {
		return "", 0, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		return "", 0, 0, err
	}
	defer httpResp.Body.Close()
	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return "", 0, httpResp.StatusCode, err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return "", 0, httpResp.StatusCode, fmt.Errorf("satusehat: token http %d", httpResp.StatusCode)
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", 0, httpResp.StatusCode, err
	}
	if parsed.AccessToken == "" {
		return "", parsed.ExpiresIn, httpResp.StatusCode, fmt.Errorf("satusehat: token kosong")
	}
	return parsed.AccessToken, parsed.ExpiresIn, httpResp.StatusCode, nil
}

// inventorySatusehatStatusJSON renders the credential status WITHOUT any
// secret field (spec §5.3 — GET never returns the secret).
func inventorySatusehatStatusJSON(cfg config.Config, row sqlcgen.GetInventorySatusehatCredentialStatusRow, found bool) gin.H {
	var baseURL, clientID any
	var isActive, lastTestOK any
	var lastTestedAt any
	if found {
		baseURL = row.BaseUrl
		clientID = row.ClientID
		isActive = row.IsActive
		if row.LastTestedAt.Valid {
			lastTestedAt = row.LastTestedAt.Time.UTC().Format("2006-01-02T15:04:05Z")
		}
		if row.LastTestOk.Valid {
			lastTestOK = row.LastTestOk.Bool
		}
	}
	return gin.H{
		"configured":     found,
		"base_url":       baseURL,
		"client_id":      clientID,
		"is_active":      isActive,
		"last_tested_at": lastTestedAt,
		"last_test_ok":   lastTestOK,
		"key_missing":    cfg.IntegrationCredentialKey == "",
	}
}

// GetInventorySatusehatCredentialHandler godoc
// @Summary Status kredensial SatuSehat company
// @Description Status konfigurasi SatuSehat per company; tidak pernah mengembalikan secret.
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 500 {object} apiErrorResponse
// @Router /inventory/manufacturers/satusehat-config [get]
func GetInventorySatusehatCredentialHandler(cfg config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
			return
		}
		company := AuthCompanyID(c)
		q := sqlcgen.New(TxFromContext(c))
		found := true
		row, err := q.GetInventorySatusehatCredentialStatus(c.Request.Context(), company)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				found = false
			} else {
				respondInternalError(c, err)
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"data": inventorySatusehatStatusJSON(cfg, row, found), "meta": gin.H{}})
	}
}

type inventorySatusehatCredentialInput struct {
	BaseURL      string `json:"base_url"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

var satusehatBaseURLPattern = regexp.MustCompile(`^https?://.+`)

// PutInventorySatusehatCredentialHandler godoc
// @Summary Simpan kredensial SatuSehat company
// @Description Upsert base_url/client_id; client_secret dikirim → ditulis ulang terenkripsi, kosong → secret lama dipertahankan.
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 500 {object} apiErrorResponse
// @Failure 503 {object} apiErrorResponse
// @Router /inventory/manufacturers/satusehat-config [put]
func PutInventorySatusehatCredentialHandler(cfg config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
			return
		}
		company := AuthCompanyID(c)
		var req inventorySatusehatCredentialInput
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": err.Error()})
			return
		}
		// Validasi urut, sebelum tulisan apa pun (spec §5.3).
		if cfg.IntegrationCredentialKey == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "credential_key_missing", "message": "Kunci enkripsi belum diisi di server"})
			return
		}
		baseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
		if !satusehatBaseURLPattern.MatchString(baseURL) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "Base URL harus diawali http:// atau https://"})
			return
		}
		clientID := strings.TrimSpace(req.ClientID)
		if clientID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "Client ID wajib diisi"})
			return
		}
		q := sqlcgen.New(TxFromContext(c))
		if secret := strings.TrimSpace(req.ClientSecret); secret != "" {
			if _, err := q.InsertInventorySatusehatCredential(c.Request.Context(), sqlcgen.InsertInventorySatusehatCredentialParams{
				CompanyID: company, BaseUrl: baseURL, ClientID: clientID,
				ClientSecret: secret, CredentialKey: cfg.IntegrationCredentialKey,
				CreatedBy: AuthUserID(c),
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		} else {
			rows, err := q.UpdateInventorySatusehatCredentialKeepingSecret(c.Request.Context(), sqlcgen.UpdateInventorySatusehatCredentialKeepingSecretParams{
				BaseUrl: baseURL, ClientID: clientID, UpdatedBy: AuthUserID(c), CompanyID: company,
			})
			if err != nil {
				respondInternalError(c, err)
				return
			}
			if rows == 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "Client secret wajib diisi untuk pertama kali"})
				return
			}
		}
		status, err := q.GetInventorySatusehatCredentialStatus(c.Request.Context(), company)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": inventorySatusehatStatusJSON(cfg, status, true), "meta": gin.H{}})
	}
}

// TestInventorySatusehatCredentialHandler godoc
// @Summary Uji koneksi SatuSehat company
// @Description Minta access token dari SatuSehat; kredensial kosong diisi dari tersimpanan; hasil dicatat last_tested_at/last_test_ok saja.
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 500 {object} apiErrorResponse
// @Failure 503 {object} apiErrorResponse
// @Router /inventory/manufacturers/satusehat-config/test [post]
func TestInventorySatusehatCredentialHandler(cfg config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
			return
		}
		company := AuthCompanyID(c)
		var req inventorySatusehatCredentialInput
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": err.Error()})
			return
		}
		baseURL := strings.TrimSpace(req.BaseURL)
		clientID := strings.TrimSpace(req.ClientID)
		clientSecret := strings.TrimSpace(req.ClientSecret)
		rowExists := false
		if baseURL == "" || clientID == "" || clientSecret == "" {
			// Butuh kredensial tersimpanan — membaca secret butuh kunci.
			if cfg.IntegrationCredentialKey == "" {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "credential_key_missing", "message": "Kunci enkripsi belum diisi di server"})
				return
			}
			q := sqlcgen.New(TxFromContext(c))
			stored, err := q.GetInventorySatusehatCredential(c.Request.Context(), sqlcgen.GetInventorySatusehatCredentialParams{
				CredentialKey: cfg.IntegrationCredentialKey, CompanyID: company,
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "Isi base URL, client ID, dan client secret terlebih dahulu"})
					return
				}
				respondInternalError(c, err)
				return
			}
			rowExists = true
			if baseURL == "" {
				baseURL = stored.BaseUrl
			}
			if clientID == "" {
				clientID = stored.ClientID
			}
			if clientSecret == "" {
				clientSecret = stored.ClientSecret
			}
		}
		if baseURL == "" || clientID == "" || clientSecret == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "Isi base URL, client ID, dan client secret terlebih dahulu"})
			return
		}
		httpClient := &http.Client{Timeout: 8 * time.Second}
		_, _, httpStatus, err := satusehatFetchToken(c.Request.Context(), httpClient, baseURL, clientID, clientSecret)
		ok := err == nil
		message := "Koneksi berhasil"
		switch {
		case ok:
		case httpStatus == 401 || httpStatus == 402 || httpStatus == 403:
			message = "Koneksi gagal — client_id atau client secret ditolak"
		default:
			message = "SatuSehat tidak dapat dijangkau — periksa Base URL dan jaringan"
		}
		// Tulisan hasil uji hanya bila baris kredensial sudah ada; query
		// Mark… sendiri adalah no-op (UPDATE 0 baris) bila belum ada.
		if !rowExists {
			q := sqlcgen.New(TxFromContext(c))
			if _, err := q.GetInventorySatusehatCredentialStatus(c.Request.Context(), company); err == nil {
				rowExists = true
			}
		}
		if rowExists {
			q := sqlcgen.New(TxFromContext(c))
			if err := q.MarkInventorySatusehatCredentialTested(c.Request.Context(), sqlcgen.MarkInventorySatusehatCredentialTestedParams{
				TestedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true}, Ok: ok, CompanyID: company,
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"data": gin.H{
			"ok": ok, "message": message, "tested_at": time.Now().UTC().Format(time.RFC3339),
		}, "meta": gin.H{}})
	}
}
