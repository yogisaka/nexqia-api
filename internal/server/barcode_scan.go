// internal/server/barcode_scan.go
// Resolve scan barcode/QR (plan 2026-12-05-gudang-p3-api-alur-baru Task 4,
// spec 2026-12-05-gudang-menu-review-design §5.5-H): parser GS1 AI 01/10/17
// dengan fallback lookup barcode internal di inventory.item_barcode
// (migrasi 000125). Registrasi route dipanggil dari server.go oleh Task 6.
package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// errNotGS1 marks a code that does not start with GS1 AI(01)+GTIN14, so the
// caller falls back to the internal barcode lookup (kontrak Task 4).
var errNotGS1 = errors.New("not a gs1 code")

// gs1AIs are the only application identifiers this parser understands:
// AI 01 = 14 digit GTIN (fixed), AI 10 = lot (variable, sampai AI berikutnya
// atau group separator), AI 17 = YYMMDD expiry (fixed 6).
func isGS1AI(s string) bool {
	return s == "10" || s == "17"
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

// gs1Parse parses a GS1 string starting with AI(01): gtin (14 digit), lot,
// exp ("YYYY-MM-DD") and unparsed (sisa karakter sebelum/antara AI yang tidak
// terurai — FE memakainya untuk indikator "sebagian terbaca").
func gs1Parse(code string) (gtin, lot, exp, unparsed string, err error) {
	if len(code) < 16 || code[:2] != "01" || !allDigits(code[2:16]) {
		return "", "", "", "", errNotGS1
	}
	gtin = code[2:16]
	rest := code[16:]
	for i := 0; i < len(rest); {
		switch {
		case i+1 < len(rest) && rest[i:i+2] == "10":
			j := i + 2
			for j < len(rest) && rest[j] != 0x1d &&
				!(j+1 < len(rest) && isGS1AI(rest[j:j+2])) {
				j++
			}
			lot = rest[i+2 : j]
			i = j
		case i+1 < len(rest) && rest[i:i+2] == "17":
			if i+8 > len(rest) || !allDigits(rest[i+2:i+8]) {
				return "", "", "", "", errNotGS1
			}
			exp = "20" + rest[i+2:i+4] + "-" + rest[i+4:i+6] + "-" + rest[i+6:i+8]
			i += 8
		default:
			j := i
			for j < len(rest) && rest[j] != 0x1d &&
				!(j+1 < len(rest) && isGS1AI(rest[j:j+2])) {
				j++
			}
			unparsed += rest[i:j]
			i = j
		}
	}
	return gtin, lot, exp, unparsed, nil
}

// ParseGS1 is the exported parser surface (kontrak Task 4); the scan handler
// uses gs1Parse directly because it also needs the unparsed remainder.
func ParseGS1(code string) (gtin, lot, exp string, err error) {
	g, l, e, _, err := gs1Parse(code)
	return g, l, e, err
}

// RegisterBarcodeScanRoutes wires the scan endpoint under the authenticated
// tenant group (server.go, Task 6).
func RegisterBarcodeScanRoutes(rg *gin.RouterGroup) {
	rg.POST("/merchants/:id/scan/resolve", ResolveBarcodeScanHandler)
}

// ResolveBarcodeScanHandler godoc
// @Summary Resolve a scanned barcode/QR code to an item (GS1 or internal)
// @Tags inventory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /merchants/{id}/scan/resolve [post]
func ResolveBarcodeScanHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if !bindJSONOrFields(c, &req) {
		return
	}
	if req.Code == "" {
		fieldErr(c, "validation_failed", "code", "Kode barcode wajib diisi")
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// GS1 dulu; gagal parse → fallback barcode internal (kontrak Task 4).
	// Kind lookup dipisah per jalur: GTIN hanya cocok kind 'gs1', kode
	// non-GS1 hanya kind 'internal' — bare GTIN tanpa AI(01) tidak boleh
	// ter-resolve dari row gs1.
	gtin, lot, exp, unparsed, errGS1 := gs1Parse(req.Code)
	lookup := req.Code
	kind := "internal"
	if errGS1 == nil {
		lookup = gtin
		kind = "gs1"
	}
	row, err := q.GetItemBarcodeResolve(c.Request.Context(), sqlcgen.GetItemBarcodeResolveParams{
		Barcode: lookup, Kind: kind, MerchantFilter: merchantID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "BARCODE_UNKNOWN"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	var lotOut, expOut any
	if errGS1 == nil {
		if lot != "" {
			lotOut = lot
		}
		if exp != "" {
			expOut = exp
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"match":     true,
		"item_id":   row.ItemID.String(),
		"item_code": row.ItemCode,
		"item_name": row.ItemName,
		"lot":       lotOut,
		"exp_date":  expOut,
		"pack_qty":  nil,
		"unparsed":  unparsed,
	}, "meta": gin.H{}})
}
