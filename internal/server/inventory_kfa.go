package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/config"
	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// Proxy pencarian pabrik dari katalog KFA SatuSehat (manufaktur-management —
// spec §5.3 langkah 1–6). Bentuk respons upstream TERVERIFIKASI: farmasi v2
// `items.data[]`, alkes v3 `data[]` tanpa pembungkus `items`, `manufacturer`
// bisa null, `produksi_buatan` = lokal|import. Token di-cache di memori per
// process (pola internal/connect/satusehat.go:212-220, 258-264); token dan
// client secret tidak pernah masuk respons/log.

type kfaFarmasiResponse struct {
	Items struct {
		Data []kfaFarmasiProduct `json:"data"`
	} `json:"items"`
}

type kfaFarmasiProduct struct {
	Manufacturer   *string `json:"manufacturer"`
	NamaDagang     string  `json:"nama_dagang"`
	ProduksiBuatan string  `json:"produksi_buatan"` // "lokal" | "import"
}

type kfaAlkesResponse struct {
	Data []kfaAlkesProduct `json:"data"`
}

type kfaAlkesProduct struct {
	Manufacturer        *string `json:"manufacturer"`
	ManufacturerCountry *struct {
		Code string `json:"code"`
		Name string `json:"name"`
	} `json:"manufacturer_country"`
	NamaDagang string `json:"nama_dagang"`
}

type kfaCandidate struct {
	Name          string  `json:"name"`
	Country       *string `json:"country"`
	SampleProduct *string `json:"sample_product"`
	ProductCount  int64   `json:"product_count"`
}

// kfaTokenEntry menyimpan access token cache beserta waktu kedaluwarsa
// (expires_in - 60 detik).
type kfaTokenEntry struct {
	accessToken string
	expiry      time.Time
}

// InventoryKFASearchHandler godoc
// @Summary Cari kandidat pabrik dari katalog KFA SatuSehat
// @Description Proxy pencarian produk farmasi (kfa-v2) dan alkes (kfa-v3) SatuSehat; hasil diagregasi jadi kandidat nama pabrik unik. Butuh kredensial SatuSehat company terisi.
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param q query string true "Kata kunci nama produk (3-80 karakter)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 500 {object} apiErrorResponse
// @Failure 502 {object} apiErrorResponse
// @Failure 503 {object} apiErrorResponse
// @Router /inventory/manufacturers/kfa-search [get]
func InventoryKFASearchHandler(cfg config.Config) gin.HandlerFunc {
	// Cache token hidup di closure handler — dibuat sekali saat handler
	// diregistrasi, dibagi semua permintaan dalam satu process.
	var (
		mu     sync.Mutex
		tokens = map[string]kfaTokenEntry{}
	)
	return func(c *gin.Context) {
		if !RequireCompanyLevelPermission(c, PermInventoryItemManage) {
			return
		}
		company := AuthCompanyID(c)
		q := strings.TrimSpace(c.Query("q"))
		if len(q) < 3 || len(q) > 80 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "validation_failed", "message": "Masukkan minimal 3 karakter nama produk"})
			return
		}
		if cfg.IntegrationCredentialKey == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "credential_key_missing", "message": "Kunci enkripsi belum diisi di server"})
			return
		}
		qry := sqlcgen.New(TxFromContext(c))
		cred, err := qry.GetInventorySatusehatCredential(c.Request.Context(), sqlcgen.GetInventorySatusehatCredentialParams{
			CredentialKey: cfg.IntegrationCredentialKey, CompanyID: company,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "satusehat_not_configured", "message": "Kredensial SatuSehat belum diisi"})
				return
			}
			respondInternalError(c, err)
			return
		}
		baseURL := strings.TrimRight(strings.TrimSpace(cred.BaseUrl), "/")

		token, tokErr := kfaCachedToken(c.Request.Context(), &mu, tokens, company, baseURL, cred.ClientID, cred.ClientSecret)
		if tokErr != nil {
			log.Printf("kfa: gagal ambil token upstream: http %d", tokErr.httpStatus)
			c.JSON(http.StatusBadGateway, gin.H{"error": "satusehat_unavailable", "message": "SatuSehat tidak dapat dijangkau — coba lagi"})
			return
		}

		// Dua permintaan upstream PARALEL (sync.WaitGroup + channel kapasitas 2).
		type kfaUpstreamResult struct {
			source  string
			farmasi *kfaFarmasiResponse
			alkes   *kfaAlkesResponse
			status  int
		}
		results := make(chan kfaUpstreamResult, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			var resp kfaFarmasiResponse
			status, ok, _ := kfaFetchJSON(c.Request.Context(), http.MethodGet,
				baseURL+"/kfa-v2/products/all?page=1&size=50&product_type=farmasi&keyword="+url.QueryEscape(q),
				nil, token, &resp)
			var parsed *kfaFarmasiResponse
			if ok {
				parsed = &resp
			}
			results <- kfaUpstreamResult{source: "farmasi", farmasi: parsed, status: status}
		}()
		go func() {
			defer wg.Done()
			var resp kfaAlkesResponse
			body, _ := json.Marshal(map[string]any{"page": 1, "size": 50, "search": q})
			status, ok, _ := kfaFetchJSON(c.Request.Context(), http.MethodPost,
				baseURL+"/kfa-v3/alkes/products", body, token, &resp)
			var parsed *kfaAlkesResponse
			if ok {
				parsed = &resp
			}
			results <- kfaUpstreamResult{source: "alkes", alkes: parsed, status: status}
		}()
		wg.Wait()
		close(results)
		var resFarmasi, resAlkes kfaUpstreamResult
		for r := range results {
			if r.source == "farmasi" {
				resFarmasi = r
			} else {
				resAlkes = r
			}
		}
		farmasiOK := resFarmasi.farmasi != nil
		alkesOK := resAlkes.alkes != nil
		if !farmasiOK {
			log.Printf("kfa: upstream %s http %d", "farmasi", resFarmasi.status)
		}
		if !alkesOK {
			log.Printf("kfa: upstream %s http %d", "alkes", resAlkes.status)
		}
		if !farmasiOK && !alkesOK {
			c.JSON(http.StatusBadGateway, gin.H{"error": "satusehat_unavailable", "message": "SatuSehat tidak dapat dijangkau — coba lagi"})
			return
		}

		// Agregasi deterministik: farmasi dulu, lalu alkes (negara alkes menang).
		type kfaAgg struct {
			name      string
			country   *string
			count     int64
			sample    *string
			hasSample bool
		}
		agg := map[string]*kfaAgg{}
		addFarmasi := func(p kfaFarmasiProduct) {
			if p.Manufacturer == nil {
				return
			}
			name := strings.TrimSpace(*p.Manufacturer)
			if name == "" {
				return
			}
			key := strings.ToLower(name)
			entry, ok := agg[key]
			if !ok {
				var country *string
				if p.ProduksiBuatan == "lokal" {
					id := "ID"
					country = &id
				}
				entry = &kfaAgg{name: name, country: country}
				agg[key] = entry
			}
			entry.count++
			if !entry.hasSample && strings.TrimSpace(p.NamaDagang) != "" {
				s := strings.TrimSpace(p.NamaDagang)
				entry.sample, entry.hasSample = &s, true
			}
		}
		addAlkes := func(p kfaAlkesProduct) {
			if p.Manufacturer == nil {
				return
			}
			name := strings.TrimSpace(*p.Manufacturer)
			if name == "" {
				return
			}
			key := strings.ToLower(name)
			entry, ok := agg[key]
			if !ok {
				entry = &kfaAgg{name: name}
				agg[key] = entry
			}
			entry.count++
			if p.ManufacturerCountry != nil {
				code := strings.ToUpper(strings.TrimSpace(p.ManufacturerCountry.Code))
				if code != "" {
					entry.country = &code
				}
			}
			if !entry.hasSample && strings.TrimSpace(p.NamaDagang) != "" {
				s := strings.TrimSpace(p.NamaDagang)
				entry.sample, entry.hasSample = &s, true
			}
		}
		if farmasiOK {
			for _, p := range resFarmasi.farmasi.Items.Data {
				addFarmasi(p)
			}
		}
		if alkesOK {
			for _, p := range resAlkes.alkes.Data {
				addAlkes(p)
			}
		}

		candidates := make([]kfaCandidate, 0, len(agg))
		for _, entry := range agg {
			candidates = append(candidates, kfaCandidate{
				Name: entry.name, Country: entry.country,
				SampleProduct: entry.sample, ProductCount: entry.count,
			})
		}
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].ProductCount != candidates[j].ProductCount {
				return candidates[i].ProductCount > candidates[j].ProductCount
			}
			return strings.ToLower(candidates[i].Name) < strings.ToLower(candidates[j].Name)
		})
		if len(candidates) > 20 {
			candidates = candidates[:20]
		}
		c.JSON(http.StatusOK, gin.H{"data": candidates, "meta": gin.H{}})
	}
}

// kfaTokenError membawa status HTTP upstream bila permintaan token terjawab
// (0 = transport/timeout). Pesan error tidak pernah dikirim ke klien.
type kfaTokenError struct {
	httpStatus int
}

func (e *kfaTokenError) Error() string { return "kfa: token gagal" }

// kfaCachedToken mengembalikan access token dari cache memori (berlaku
// expires_in - 60 detik, kunci "kfa|<company>|<baseURL>") atau meminta baru
// lewat satusehatFetchToken.
func kfaCachedToken(ctx context.Context, mu *sync.Mutex, tokens map[string]kfaTokenEntry, company pgtype.UUID, baseURL, clientID, clientSecret string) (string, *kfaTokenError) {
	key := "kfa|" + company.String() + "|" + baseURL
	mu.Lock()
	if entry, ok := tokens[key]; ok && time.Now().Before(entry.expiry) {
		mu.Unlock()
		return entry.accessToken, nil
	}
	mu.Unlock()

	httpClient := &http.Client{Timeout: 8 * time.Second}
	accessToken, expiresIn, httpStatus, err := satusehatFetchToken(ctx, httpClient, baseURL, clientID, clientSecret)
	if err != nil {
		return "", &kfaTokenError{httpStatus: httpStatus}
	}
	entry := kfaTokenEntry{
		accessToken: accessToken,
		expiry:      time.Now().Add(time.Duration(expiresIn) * time.Second).Add(-60 * time.Second),
	}
	mu.Lock()
	tokens[key] = entry
	mu.Unlock()
	return entry.accessToken, nil
}

// kfaFetchJSON menjalankan satu permintaan upstream dan meng-decode body ke
// out bila status 2xx. Mengembalikan (status, ok, err); ok=false berarti
// sumber gagal (HTTP non-2xx, transport, decode) — error tidak dikirim klien.
func kfaFetchJSON(ctx context.Context, method, endpoint string, body []byte, token string, out any) (int, bool, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return 0, false, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpClient := &http.Client{Timeout: 8 * time.Second}
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		return 0, false, err
	}
	defer httpResp.Body.Close()
	respBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return httpResp.StatusCode, false, err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return httpResp.StatusCode, false, errUpstreamNon2xx
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return httpResp.StatusCode, false, err
	}
	return httpResp.StatusCode, true, nil
}

var errUpstreamNon2xx = errors.New("kfa: upstream non-2xx")
