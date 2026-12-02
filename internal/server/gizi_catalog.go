// internal/server/gizi_catalog.go
// Gizi G2 (spec 2026-11-28-gizi-stunting-g2-design §6): katalog pangan TKPI —
// list + detail edisi aktif. Katalog ref.* global (tanpa RLS); harga item
// dibaca dari clinical.merchant_food_price di dalam request tx yang sama
// (RLS merchant aktif via TenantMiddleware).
package server

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// RegisterGiziCatalogRoutes — dipanggil dari RegisterClinicalRoutes
// (clinical_form.go) karena server.go di luar Files task.
func RegisterGiziCatalogRoutes(rg *gin.RouterGroup) {
	rg.GET("/clinical/food-items", AccessLog("food_catalog", "list", ""), ListFoodItemsHandler)
	rg.GET("/clinical/food-items/:code", AccessLog("food_catalog", "view", "code"), GetFoodItemHandler)
	rg.PUT("/clinical/food-items/:code/price", AccessLog("food_catalog", "manage", "code"), PutFoodItemPriceHandler)
	// Target kebutuhan G2 Task 4 (izin clinical.record.view — REVISI review
	// 2026-11-29: izin klinis existing retroaktif ke semua role tenant).
	rg.GET("/clinical/food-requirements", AccessLog("nutrition_target", "view", ""), GetFoodRequirementsHandler)
	rg.GET("/clinical/mpasi-target", AccessLog("nutrition_target", "list", ""), GetMpasiTargetHandler)
	// Formulasi paket G2 Task 5 (izin clinical.nutrition.write — kontrak).
	rg.GET("/clinical/nutrition-packages", AccessLog("nutrition_package", "view", ""), ListNutritionPackagesHandler)
	rg.POST("/clinical/nutrition-packages", AccessLog("nutrition_package", "manage", ""), CreateNutritionPackageHandler)
	rg.GET("/clinical/nutrition-packages/:id", AccessLog("nutrition_package", "view", "id"), GetNutritionPackageHandler)
	rg.PATCH("/clinical/nutrition-packages/:id", AccessLog("nutrition_package", "manage", "id"), PatchNutritionPackageHandler)
	rg.DELETE("/clinical/nutrition-packages/:id", AccessLog("nutrition_package", "manage", "id"), DeleteNutritionPackageHandler)
	rg.POST("/clinical/nutrition-packages/:id/compute", AccessLog("nutrition_package", "compute", "id"), ComputeNutritionPackageHandler)
	// Preskripsi multi-paket + override G2 Task 6 (izin clinical.nutrition.write
	// — kontrak). GET /clinical/nutrition-orders/:id didelegasikan ke handler
	// di clinical_nutrition.go (file GET order).
	rg.GET("/clinical/nutrition-orders/:id", AccessLog("nutrition_order", "view", "id"), GetNutritionOrderHandler)
	rg.POST("/clinical/nutrition-orders/:id/packages", AccessLog("nutrition_order", "manage", "id"), AddNutritionOrderPackageHandler)
	rg.DELETE("/clinical/nutrition-orders/:id/packages/:rowId", AccessLog("nutrition_order", "manage", "id"), DeleteNutritionOrderPackageHandler)
	rg.POST("/clinical/nutrition-orders/:id/target-overrides", AccessLog("nutrition_order", "manage", "id"), CreateNutritionOrderTargetOverrideHandler)
	rg.DELETE("/clinical/nutrition-orders/:id/target-overrides/:overrideId", AccessLog("nutrition_order", "manage", "id"), DeleteNutritionOrderTargetOverrideHandler)
}

// numericFloatAny renders an optional numeric as a JSON number (nil when
// NULL) — kontrak list: energi_kcal/protein_g angka, null bila tidak
// dianalisa. (numericFloat growth_series mengembalikan float64 murni.)
func numericFloatAny(n pgtype.Numeric) any {
	if !n.Valid {
		return nil
	}
	r, ok := new(big.Rat).SetString(numStr2(n))
	if !ok {
		return nil
	}
	f, _ := r.Float64()
	return f
}

// nullableText renders an optional text (nil when NULL).
func nullableText(t pgtype.Text) any {
	if !t.Valid {
		return nil
	}
	return t.String
}

// ListFoodItemsHandler godoc
// @Summary List food catalog items (active edition)
// @Tags clinical
// catalogLimitOffset reads ?limit=&offset= for katalog Gizi list endpoints.
// Behavior mirrors paginationParamsDefault (caller default, offset 0..MaxInt32,
// invalid → fallback) but accepts limit 1..1000; values >1000 clamp to 1000.
// FE fetches the full catalog in one request (±1.149 rows) — a 200-cap fell
// back to default 20/page, causing ~58 requests and per-user rate-limit 429s.
func catalogLimitOffset(c *gin.Context, defaultLimit int32) (limit, offset int32) {
	limit, offset = defaultLimit, 0
	if v, err := strconv.Atoi(c.Query("limit")); err == nil && v > 0 {
		limit = min(int32(v), 1000)
	}
	if v, err := strconv.Atoi(c.Query("offset")); err == nil && v >= 0 && v <= math.MaxInt32 {
		offset = int32(v)
	}
	return limit, offset
}

// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param search query string false "Search name or code"
// @Param group query string false "Food group code"
// @Param kind query string false "Kind (R=bahan, P=olahan)"
// @Param limit query int false "Page size (default 20, max 1000)"
// @Param offset query int false "Page offset"
// @Success 200 {object} apiResponse
// @Router /clinical/food-items [get]
func ListFoodItemsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermMasterFoodCatalogView, merchantID) {
		return
	}
	limit, offset := catalogLimitOffset(c, 20)
	var search, group, kind pgtype.Text
	if v := c.Query("search"); v != "" {
		search = pgtype.Text{String: v, Valid: true}
	}
	if v := c.Query("group"); v != "" {
		group = pgtype.Text{String: v, Valid: true}
	}
	if v := c.Query("kind"); v != "" {
		kind = pgtype.Text{String: v, Valid: true}
	}
	q := sqlcgen.New(TxFromContext(c))
	items, err := q.ListFoodItems(c.Request.Context(), sqlcgen.ListFoodItemsParams{
		Search: search, Group: group, Kind: kind, Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountFoodItems(c.Request.Context(), sqlcgen.CountFoodItemsParams{
		Search: search, Group: group, Kind: kind,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(items))
	for _, it := range items {
		data = append(data, gin.H{
			"code":        it.Code,
			"name":        it.Name,
			"group_code":  it.GroupCode,
			"kind":        it.Kind,
			"bdd_pct":     numericJSON(it.BddPct),
			"energi_kcal": numericFloatAny(it.Energi),
			"protein_g":   numericFloatAny(it.Protein),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{"limit": limit, "offset": offset, "total": total}})
}

// GetFoodItemHandler godoc
// @Summary Get a food catalog item detail (active edition)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param code path string true "Food item code"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /clinical/food-items/{code} [get]
func GetFoodItemHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermMasterFoodCatalogView, merchantID) {
		return
	}
	code := c.Param("code")
	q := sqlcgen.New(TxFromContext(c))
	item, err := q.GetFoodItemByCode(c.Request.Context(), code)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Item katalog tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	nutrients, err := q.ListFoodItemNutrients(c.Request.Context(), sqlcgen.ListFoodItemNutrientsParams{
		FoodItemId: item.ID, SourceVersion: item.SourceVersion,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Harga per merchant: query terpisah dalam tx yang sama (RLS merchant;
	// katalog ref.* tidak di-RLS). Tanpa baris harga → price null.
	price := any(nil)
	pRow, err := q.GetMerchantFoodPrice(c.Request.Context(), sqlcgen.GetMerchantFoodPriceParams{
		MerchantId: merchantID, FoodItemId: item.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if pRow.Price.Valid && pRow.GramPerUnit.Valid {
		pRat, _ := new(big.Rat).SetString(numStr2(pRow.Price))
		gRat, _ := new(big.Rat).SetString(numStr2(pRow.GramPerUnit))
		per100 := 0.0
		if pRat != nil && gRat != nil && gRat.Sign() != 0 {
			per100Rat := new(big.Rat).Quo(pRat, gRat)
			per100Rat.Mul(per100Rat, big.NewRat(100, 1))
			f, _ := per100Rat.Float64()
			per100 = math.Round(f*100) / 100
		}
		pf, _ := pRat.Float64()
		gf, _ := gRat.Float64()
		price = gin.H{"price": pf, "gram_per_unit": gf, "price_per_100g": per100}
	}
	nutrientList := make([]gin.H, 0, len(nutrients))
	energi := any(nil)
	protein := any(nil)
	for _, n := range nutrients {
		nutrientList = append(nutrientList, gin.H{
			"code":       n.NutrientCode,
			"value":      numericFloatAny(n.Value),
			"value_type": n.ValueType,
		})
		switch n.NutrientCode {
		case "energi":
			energi = numericFloatAny(n.Value)
		case "protein":
			protein = numericFloatAny(n.Value)
		}
	}
	data := gin.H{
		"code":           item.Code,
		"name":           item.Name,
		"group_code":     item.GroupCode,
		"kind":           item.Kind,
		"bdd_pct":        numericJSON(item.BddPct),
		"energi_kcal":    energi,
		"protein_g":      protein,
		"source_ref":     nullableText(item.SourceRef),
		"name_latin":     nullableText(item.NameLatin),
		"name_en":        nullableText(item.NameEn),
		"glossary":       nullableText(item.Glossary),
		"source_version": item.SourceVersion,
		"nutrients":      nutrientList,
		"price":          price,
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

// PermMasterFoodPriceManage — migration 000112 (gizi G2 Task 3; grant role
// Owner). Tulis harga pangan per tenant.
const PermMasterFoodPriceManage = "master.food_price.manage"

// numeric2 builds an exact numeric with 2 fraction digits from a float
// (price numeric(12,2), gram_per_unit numeric(8,2)).
func numeric2(f float64) pgtype.Numeric {
	return pgtype.Numeric{Int: big.NewInt(int64(math.Round(f * 100))), Exp: -2, Valid: true}
}

// PutFoodItemPriceHandler godoc
// @Summary Upsert merchant food price (per tenant)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param code path string true "Food item code"
// @Param body body object true "{\"price\":18500.00,\"gram_per_unit\":1000.00}"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /clinical/food-items/{code}/price [put]
func PutFoodItemPriceHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermMasterFoodPriceManage, merchantID) {
		return
	}
	var req struct {
		Price       *float64 `json:"price"`
		GramPerUnit *float64 `json:"gram_per_unit"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Price == nil || req.GramPerUnit == nil ||
		*req.Price <= 0 || *req.GramPerUnit <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Harga dan berat per satuan wajib lebih dari 0"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	item, err := q.GetFoodItemByCode(c.Request.Context(), c.Param("code"))
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Item katalog tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := q.UpsertMerchantFoodPrice(c.Request.Context(), sqlcgen.UpsertMerchantFoodPriceParams{
		CompanyId:   AuthCompanyID(c),
		MerchantId:  merchantID,
		FoodItemId:  item.ID,
		Price:       numeric2(*req.Price),
		GramPerUnit: numeric2(*req.GramPerUnit),
		UpdatedBy:   AuthUserID(c),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	// Konversi server: harga_per_100g = price/gram_per_unit×100 (spec §5.10),
	// dibulatkan ke 2 desimal (pola detail handler).
	per100 := math.Round(*req.Price / *req.GramPerUnit * 100 * 100) / 100
	c.JSON(http.StatusOK, gin.H{
		"price":          *req.Price,
		"gram_per_unit":  *req.GramPerUnit,
		"price_per_100g": per100,
	})
}

// --- Target kebutuhan G2 Task 4 (spec §5.6, plan 2026-11-28 Task 4) ---

var validGiziConditions = map[string]bool{
	"hamil_t1": true, "hamil_t2": true, "hamil_t3": true,
	"menyusui_0_6": true, "menyusui_6_12": true,
}

// targetNumericFloat converts a non-NULL numeric to float64 (kolom
// ref.*.value NOT NULL — numericFloatAny any-cast dihindari di loop target).
func targetNumericFloat(n pgtype.Numeric) float64 {
	r, ok := new(big.Rat).SetString(numStr2(n))
	if !ok {
		return 0
	}
	f, _ := r.Float64()
	return f
}

// resolveTarget — aturan berlapis spec §5.6: validasi profil/gender/kondisi,
// MPASI band untuk balita 6–23 bl, kelompok AKG via rentang usia + gender
// (gender 'u' cocok semua), base + inkremen kondisi. Error 4xx direspons
// DI DALAM helper (flat, pola repo) dan mengembalikan ok=false.
func resolveTarget(c *gin.Context, q *sqlcgen.Queries, profile string, ageMonths int, gender string, condition string) (group gin.H, targets []gin.H, mpasi any, ok bool) {
	targets = []gin.H{}
	if !validGiziProfiles[profile] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Profil gizi tidak valid"})
		return
	}
	if gender != "m" && gender != "f" && gender != "u" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Gender tidak valid (m|f|u)"})
		return
	}
	if condition != "" && !validGiziConditions[condition] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kondisi tidak valid"})
		return
	}
	if (profile == "bumil" || profile == "menyusui") && gender != "f" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kondisi hamil/menyusui hanya untuk profil perempuan"})
		return
	}
	if profile == "balita" && ageMonths < 6 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Formulasi untuk usia di bawah 6 bulan tidak didukung — ASI eksklusif"})
		return
	}
	// Balita 6–23 bl: tambahkan band MPASI Buku KIA (kontrak step 2).
	mpasi = nil
	if profile == "balita" && ageMonths <= 23 {
		bands, err := q.ListMpasiTargets(c.Request.Context())
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, b := range bands {
			if ageMonths >= int(b.AgeMinMonths) && ageMonths <= int(b.AgeMaxMonths) {
				mpasi = gin.H{
					"band":           b.Band,
					"age_min_months": b.AgeMinMonths,
					"age_max_months": b.AgeMaxMonths,
					"energy_kcal":    b.EnergyKcal,
					"mmf_min":        b.MmfMin,
					"mdd_min":        b.MddMin,
					"attribution":    b.Attribution,
				}
				break
			}
		}
	}
	grp, err := q.GetAkgGroupForAge(c.Request.Context(), sqlcgen.GetAkgGroupForAgeParams{
		AgeMonths: int32(ageMonths), Gender: gender,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kelompok AKG tidak tersedia untuk kombinasi usia/gender"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	group = gin.H{"group_key": grp.GroupKey, "label": grp.Label}
	reqs, err := q.ListNutrientRequirements(c.Request.Context(), grp.GroupKey)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	incs := map[string]float64{}
	if condition != "" {
		rows, err := q.ListNutrientRequirementIncrements(c.Request.Context(), condition)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		for _, r := range rows {
			incs[r.NutrientCode] = targetNumericFloat(r.Value)
		}
	}
	// Urutan respons deterministik: nutrient_code (kontrak diam).
	sort.Slice(reqs, func(i, j int) bool { return reqs[i].NutrientCode < reqs[j].NutrientCode })
	for _, r := range reqs {
		base := targetNumericFloat(r.Value)
		inc := incs[r.NutrientCode]
		targets = append(targets, gin.H{
			"nutrient_code": r.NutrientCode,
			"base":          base,
			"increment":     inc,
			"total":         base + inc,
		})
	}
	ok = true
	return
}

// GetFoodRequirementsHandler godoc
// @Summary Resolve target kebutuhan gizi (AKG + inkremen + MPASI band)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param profile query string true "Profil gizi (dewasa|lansia|bumil|menyusui|balita|anak)"
// @Param age_months query int true "Usia dalam bulan"
// @Param gender query string true "m|f|u"
// @Param condition query string false "hamil_t1..menyusui_6_12"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /clinical/food-requirements [get]
func GetFoodRequirementsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalRecordView, merchantID) {
		return
	}
	ageMonths, err := strconv.Atoi(c.Query("age_months"))
	if err != nil || ageMonths < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "age_months tidak valid"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	group, targets, mpasi, ok := resolveTarget(c, q, c.Query("profile"), ageMonths, c.Query("gender"), c.Query("condition"))
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"group":     group,
		"condition": c.Query("condition"),
		"targets":   targets,
		"mpasi":     mpasi,
	})
}

// GetMpasiTargetHandler godoc
// @Summary List 3 band MPASI (Buku KIA) — sumber tunggal MMF Band FE
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Router /clinical/mpasi-target [get]
func GetMpasiTargetHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalRecordView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	bands, err := q.ListMpasiTargets(c.Request.Context())
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(bands))
	for _, b := range bands {
		data = append(data, gin.H{
			"band":           b.Band,
			"age_min_months": b.AgeMinMonths,
			"age_max_months": b.AgeMaxMonths,
			"energy_kcal":    b.EnergyKcal,
			"mmf_min":        b.MmfMin,
			"mdd_min":        b.MddMin,
			"attribution":    b.Attribution,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

// --- Formulasi paket G2 Task 5 (spec §5.6, plan 2026-11-28 Task 5) ---

var validNutritionPackageKinds = map[string]bool{"menu_ranap": true, "pmt": true, "mpasi": true}

type nutritionPackageItemRequest struct {
	Code  string   `json:"code"`
	Grams *float64 `json:"grams"`
}

type nutritionPackageRequest struct {
	Name               string                        `json:"name"`
	Kind               string                        `json:"kind"`
	Notes              *string                       `json:"notes"`
	TargetProfile      *string                       `json:"target_profile"`
	TargetAgeMonths    *int                          `json:"target_age_months"`
	TargetGender       *string                       `json:"target_gender"`
	Items              []nutritionPackageItemRequest `json:"items"`
	ExpectedRowVersion *int64                        `json:"expected_row_version"`
}

// targetFieldsSet menghitung berapa dari 3 pointer sasaran yang non-nil.
func targetFieldsSet(req *nutritionPackageRequest) int {
	n := 0
	if req.TargetProfile != nil {
		n++
	}
	if req.TargetAgeMonths != nil {
		n++
	}
	if req.TargetGender != nil {
		n++
	}
	return n
}

// validateNutritionPackageTarget mengembalikan pesan 400 flat untuk sasaran
// yang tidak lengkap/tidak valid ("" bila kosong penuh atau lengkap+valid).
// Kontrak: sebagian terisi → "Sasaran paket tidak lengkap"; profil di luar
// validGiziProfiles → "Profil sasaran tidak valid"; gender bukan m|f|u →
// "Gender sasaran tidak valid"; usia di luar 0–1200 → "Usia sasaran tidak valid".
func validateNutritionPackageTarget(req *nutritionPackageRequest) string {
	set := targetFieldsSet(req)
	if set == 0 {
		return ""
	}
	if set < 3 {
		return "Sasaran paket tidak lengkap"
	}
	if !validGiziProfiles[*req.TargetProfile] {
		return "Profil sasaran tidak valid"
	}
	switch *req.TargetGender {
	case "m", "f", "u":
	default:
		return "Gender sasaran tidak valid"
	}
	if *req.TargetAgeMonths < 0 || *req.TargetAgeMonths > 1200 {
		return "Usia sasaran tidak valid"
	}
	return ""
}

// resolvePackageItems maps request codes to food_item IDs (active edition).
// Unknown codes are collected into the flat 400 contract message.
func resolvePackageItems(c *gin.Context, q *sqlcgen.Queries, items []nutritionPackageItemRequest) ([]pgtype.UUID, []pgtype.Numeric, bool) {
	ids := make([]pgtype.UUID, 0, len(items))
	grams := make([]pgtype.Numeric, 0, len(items))
	var unknown []string
	for _, it := range items {
		fi, err := q.GetFoodItemByCode(c.Request.Context(), it.Code)
		if errors.Is(err, pgx.ErrNoRows) {
			unknown = append(unknown, it.Code)
			continue
		}
		if err != nil {
			respondInternalError(c, err)
			return nil, nil, false
		}
		ids = append(ids, fi.ID)
		grams = append(grams, numeric2(*it.Grams))
	}
	if len(unknown) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kode item tidak dikenal: " + strings.Join(unknown, ", ")})
		return nil, nil, false
	}
	return ids, grams, true
}

// validateNutritionPackageRequest enforces the flat 400 contract messages.
// targetErr non-empty berarti sasaran tidak lengkap/invalid (400 kontrak).
func validateNutritionPackageRequest(req *nutritionPackageRequest) (string, pgtype.Text, string, bool) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return "", pgtype.Text{}, "", false
	}
	if !validNutritionPackageKinds[req.Kind] {
		return "", pgtype.Text{}, "", false
	}
	if len(req.Items) < 1 {
		return "", pgtype.Text{}, "", false
	}
	for _, it := range req.Items {
		if it.Grams == nil || *it.Grams <= 0 {
			return "", pgtype.Text{}, "", false
		}
	}
	targetErr := validateNutritionPackageTarget(req)
	var notes pgtype.Text
	if req.Notes != nil {
		notes = pgtype.Text{String: *req.Notes, Valid: true}
	}
	return name, notes, targetErr, true
}

// nutritionPackageJSON renders the package row (+ items when provided) to the
// snake_case contract shape.
func nutritionPackageJSON(p sqlcgen.ClinicalNutritionPackage, items []gin.H) gin.H {
	if items == nil {
		items = []gin.H{}
	}
	return gin.H{
		"id":                uuidJSON(p.ID),
		"name":              p.Name,
		"kind":              p.Kind,
		"notes":             nullableText(p.Notes),
		"target_profile":    nullableText(p.TargetProfile),
		"target_age_months": intOrNil(p.TargetAgeMonths),
		"target_gender":     nullableText(p.TargetGender),
		"row_version":       p.RowVersion,
		"created_at":        tsJSON(p.CreatedAt),
		"updated_at":        tsJSON(p.UpdatedAt),
		"items":             items,
	}
}

// CreateNutritionPackageHandler godoc
// @Summary Create a nutrition package (formulasi paket) with its items
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body nutritionPackageRequest true "Package data"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /clinical/nutrition-packages [post]
func CreateNutritionPackageHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	var req nutritionPackageRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	name, notes, targetErr, okReq := validateNutritionPackageRequest(&req)
	if !okReq || targetErr != "" {
		if targetErr != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": targetErr})
		} else if strings.TrimSpace(req.Name) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Nama paket wajib diisi"})
		} else if !validNutritionPackageKinds[req.Kind] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Jenis paket tidak valid"})
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Paket minimal 1 bahan"})
		}
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	ids, grams, okItems := resolvePackageItems(c, q, req.Items)
	if !okItems {
		return
	}
	if err := q.CreateNutritionPackage(ctx, sqlcgen.CreateNutritionPackageParams{
		CompanyId: AuthCompanyID(c), MerchantId: merchantID, Name: name,
		Kind: req.Kind, Notes: notes, CreatedBy: AuthUserID(c),
		TargetProfile:   nargText(req.TargetProfile),
		TargetAgeMonths: kebIntPtr(req.TargetAgeMonths),
		TargetGender:    nargText(req.TargetGender),
	}); err != nil {
		if isUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "Paket dengan nama itu sudah ada"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// :exec tanpa RETURNING — fetch ulang by (merchant, name) dalam tx yang sama.
	p, err := q.GetNutritionPackageByName(ctx, sqlcgen.GetNutritionPackageByNameParams{
		MerchantId: merchantID, Name: name,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for i := range ids {
		if err := q.AddPackageItem(ctx, sqlcgen.AddPackageItemParams{
			CompanyId: AuthCompanyID(c), MerchantId: merchantID,
			PackageId: p.ID, FoodItemId: ids[i], Grams: grams[i],
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	items, okJSON := packageItemsJSON(c, q, merchantID, p.ID)
	if !okJSON {
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": nutritionPackageJSON(p, items), "meta": gin.H{}})
}

// packageItemsJSON lists the items of a package with optional merchant price.
func packageItemsJSON(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, packageID pgtype.UUID) ([]gin.H, bool) {
	rows, err := q.ListPackageItemsWithPrice(c.Request.Context(), sqlcgen.ListPackageItemsWithPriceParams{
		MerchantId: merchantID, PackageId: packageID,
	})
	if err != nil {
		respondInternalError(c, err)
		return nil, false
	}
	items := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		price := any(nil)
		if r.Price.Valid && r.GramPerUnit.Valid {
			pf, _ := new(big.Rat).SetString(numStr2(r.Price))
			gf, _ := new(big.Rat).SetString(numStr2(r.GramPerUnit))
			var priceF, gramF float64
			if pf != nil {
				priceF, _ = pf.Float64()
			}
			if gf != nil {
				gramF, _ = gf.Float64()
			}
			per100 := 0.0
			if pf != nil && gf != nil && gf.Sign() != 0 {
				rat := new(big.Rat).Quo(pf, gf)
				rat.Mul(rat, big.NewRat(100, 1))
				per100, _ = rat.Float64()
				per100 = math.Round(per100*100) / 100
			}
			price = gin.H{"price": priceF, "gram_per_unit": gramF, "price_per_100g": per100}
		}
		items = append(items, gin.H{
			"code":  r.Code,
			"name":  r.Name,
			"grams": targetNumericFloat(r.Grams),
			"price": price,
		})
	}
	return items, true
}

// ListNutritionPackagesHandler godoc
// @Summary List nutrition packages of the merchant
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param search query string false "Search name"
// @Param kind query string false "Kind (menu_ranap|pmt|mpasi)"
// @Param target_profile query string false "Filter target profile (balita|anak|dewasa|lansia|bumil|menyusui)"
// @Param sort query string false "Sort (updated_desc default|updated_asc|name_asc|name_desc)"
// @Param limit query int false "Page size (default 20, max 1000)"
// @Param offset query int false "Page offset"
// @Success 200 {object} apiResponse
// @Router /clinical/nutrition-packages [get]
func ListNutritionPackagesHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	limit, offset := catalogLimitOffset(c, 20)
	var search, kind pgtype.Text
	if v := c.Query("search"); v != "" {
		search = pgtype.Text{String: v, Valid: true}
	}
	if v := c.Query("kind"); v != "" {
		kind = pgtype.Text{String: v, Valid: true}
	}
	// Filter profil sasaran: nilai di luar allowlist diabaikan (NULL).
	var targetProfile pgtype.Text
	if v := c.Query("target_profile"); v != "" && validGiziProfiles[v] {
		targetProfile = pgtype.Text{String: v, Valid: true}
	}
	// Sort: nilai tak dikenal → default updated_desc (tanpa 400).
	sort := "updated_desc"
	switch c.Query("sort") {
	case "updated_asc", "name_asc", "name_desc":
		sort = c.Query("sort")
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListNutritionPackages(c.Request.Context(), sqlcgen.ListNutritionPackagesParams{
		MerchantId: merchantID, Search: search, Kind: kind,
		TargetProfile: targetProfile, Sort: sort, Limit: limit, Offset: offset,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountNutritionPackages(c.Request.Context(), sqlcgen.CountNutritionPackagesParams{
		MerchantId: merchantID, Search: search, Kind: kind, TargetProfile: targetProfile,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		targetProfile := any(nil)
		if r.TargetProfile.Valid {
			targetProfile = r.TargetProfile.String
		}
		targetAge := any(nil)
		if r.TargetAgeMonths.Valid {
			targetAge = r.TargetAgeMonths.Int32
		}
		targetGender := any(nil)
		if r.TargetGender.Valid {
			targetGender = r.TargetGender.String
		}
		// Biaya/porsi: partial bila ada item tanpa harga; total dibulatkan
		// 2 desimal hanya bila semua item berharga (missing_count == 0),
		// selain itu null. cost_sum NULL (paket 0 item) → total null.
		costTotal := any(nil)
		if r.CostMissingCount == 0 && r.ItemCount > 0 {
			costTotal = math.Round(float64(r.CostSum)*100) / 100
		}
		data = append(data, gin.H{
			"id":                uuidJSON(r.ID),
			"name":              r.Name,
			"kind":              r.Kind,
			"target_profile":    targetProfile,
			"target_age_months": targetAge,
			"target_gender":     targetGender,
			"item_count":        r.ItemCount,
			"cost":              gin.H{"partial": r.CostMissingCount > 0, "total": costTotal, "missing_count": r.CostMissingCount},
			"created_at":        tsJSON(r.CreatedAt),
			"updated_at":        tsJSON(r.UpdatedAt),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{"limit": limit, "offset": offset, "total": total}})
}

// getPackageOr404 fetches a package and enforces tenant isolation (404).
func getPackageOr404(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, id pgtype.UUID, forUpdate bool) (sqlcgen.ClinicalNutritionPackage, bool) {
	var (
		p   sqlcgen.ClinicalNutritionPackage
		err error
	)
	if forUpdate {
		p, err = q.GetNutritionPackageForUpdate(c.Request.Context(), id)
	} else {
		p, err = q.GetNutritionPackage(c.Request.Context(), id)
	}
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && p.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Paket tidak ditemukan"})
		return sqlcgen.ClinicalNutritionPackage{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.ClinicalNutritionPackage{}, false
	}
	return p, true
}

// GetNutritionPackageHandler godoc
// @Summary Get a nutrition package detail with items (+ price when present)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Package UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /clinical/nutrition-packages/{id} [get]
func GetNutritionPackageHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	id, okID := parseUUID(c.Param("id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	p, okP := getPackageOr404(c, q, merchantID, id, false)
	if !okP {
		return
	}
	items, okJSON := packageItemsJSON(c, q, merchantID, p.ID)
	if !okJSON {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": nutritionPackageJSON(p, items), "meta": gin.H{}})
}

// PatchNutritionPackageHandler godoc
// @Summary Replace a nutrition package (replace-set items; optimistic locking)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Package UUID"
// @Param request body nutritionPackageRequest true "Full replacement"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /clinical/nutrition-packages/{id} [patch]
func PatchNutritionPackageHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	id, okID := parseUUID(c.Param("id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req nutritionPackageRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	name, notes, targetErr, okReq := validateNutritionPackageRequest(&req)
	if !okReq || targetErr != "" {
		if targetErr != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": targetErr})
		} else if strings.TrimSpace(req.Name) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Nama paket wajib diisi"})
		} else if !validNutritionPackageKinds[req.Kind] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Jenis paket tidak valid"})
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Paket minimal 1 bahan"})
		}
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	ids, grams, okItems := resolvePackageItems(c, q, req.Items)
	if !okItems {
		return
	}
	// FOR UPDATE: cek row_version dan tulis dalam lock yang sama (pola order).
	p, err := q.GetNutritionPackageForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && p.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Paket tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if req.ExpectedRowVersion == nil || int64(p.RowVersion) != *req.ExpectedRowVersion {
		c.JSON(http.StatusConflict, gin.H{"error": "Paket sudah diubah pengguna lain"})
		return
	}
	if err := q.UpdateNutritionPackage(ctx, sqlcgen.UpdateNutritionPackageParams{
		ID: id, Name: name, Kind: req.Kind, Notes: notes,
		TargetProfile:   nargText(req.TargetProfile),
		TargetAgeMonths: kebIntPtr(req.TargetAgeMonths),
		TargetGender:    nargText(req.TargetGender),
	}); err != nil {
		if isUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "Paket dengan nama itu sudah ada"})
			return
		}
		respondInternalError(c, err)
		return
	}
	// Replace-set: hapus seluruh item lama lalu tulis set baru — tx yang sama.
	if err := q.DeletePackageItems(ctx, id); err != nil {
		respondInternalError(c, err)
		return
	}
	for i := range ids {
		if err := q.AddPackageItem(ctx, sqlcgen.AddPackageItemParams{
			CompanyId: AuthCompanyID(c), MerchantId: merchantID,
			PackageId: id, FoodItemId: ids[i], Grams: grams[i],
		}); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	p, err = q.GetNutritionPackage(ctx, id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	items, okJSON := packageItemsJSON(c, q, merchantID, id)
	if !okJSON {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": nutritionPackageJSON(p, items), "meta": gin.H{}})
}

// DeleteNutritionPackageHandler godoc
// @Summary Delete a nutrition package (order snapshots stay intact via SET NULL)
// @Tags clinical
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Package UUID"
// @Success 204 "No Content"
// @Router /clinical/nutrition-packages/{id} [delete]
func DeleteNutritionPackageHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	id, okID := parseUUID(c.Param("id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	// 204 SELALU (kontrak): baris hilang/tenant lain → tetap 204; snapshot
	// order aman via FK ON DELETE SET NULL (DDL 000112 §10).
	if err := sqlcgen.New(TxFromContext(c)).DeleteNutritionPackage(c.Request.Context(), id); err != nil {
		respondInternalError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type computePackageRequest struct {
	Profile        string   `json:"profile"`
	AgeMonths      int      `json:"age_months"`
	Gender         string   `json:"gender"`
	Condition      *string  `json:"condition"`
	ServingsPerDay *float64 `json:"servings_per_day"`
}

// ComputeNutritionPackageHandler godoc
// @Summary Compute package totals, %AKG, MDD/MMF and cost (preview live)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Package UUID"
// @Param request body computePackageRequest true "Target profile"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /clinical/nutrition-packages/{id}/compute [post]
func ComputeNutritionPackageHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	id, okID := parseUUID(c.Param("id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req computePackageRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	servings := 1.0
	if req.ServingsPerDay != nil && *req.ServingsPerDay > 0 {
		servings = *req.ServingsPerDay
	}
	condition := ""
	if req.Condition != nil {
		condition = *req.Condition
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	if _, okP := getPackageOr404(c, q, merchantID, id, false); !okP {
		return
	}
	group, targets, mpasi, okT := resolveTarget(c, q, req.Profile, req.AgeMonths, req.Gender, condition)
	if !okT {
		return
	}
	// Total per nutrient per porsi (numeric(10,3)) × servings_per_day;
	// value NULL → baris nutrient_code NULL di-skip (kontrak §5.6).
	rows, err := q.ComputePackageItems(ctx, id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	totalsMap := map[string]float64{}
	for _, r := range rows {
		if !r.NutrientCode.Valid || !r.TotalPerPortion.Valid {
			continue
		}
		totalsMap[r.NutrientCode.String] += targetNumericFloat(r.TotalPerPortion) * servings
	}
	targetMap := map[string]float64{}
	for _, t := range targets {
		targetMap[t["nutrient_code"].(string)] = t["total"].(float64)
	}
	codes := make([]string, 0, len(totalsMap))
	for code := range totalsMap {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	totals := make([]gin.H, 0, len(codes))
	percentages := make([]gin.H, 0, len(codes))
	for _, code := range codes {
		total := math.Round(totalsMap[code]*1000) / 1000
		totals = append(totals, gin.H{"nutrient_code": code, "value": total})
		// target 0 / absen → % null (kontrak).
		var percent any
		if tgt, okPct := targetMap[code]; okPct && tgt != 0 {
			percent = math.Round(total/tgt*1000) / 10 // 1 desimal
		}
		percentages = append(percentages, gin.H{"nutrient_code": code, "percent": percent})
	}
	targetList := make([]gin.H, 0, len(targets))
	for _, t := range targets {
		targetList = append(targetList, gin.H{
			"nutrient_code": t["nutrient_code"],
			"total":         t["total"],
		})
	}
	// MDD: distinct mpasi_group → "{n}/8" (denominator 8 konvensi KIA);
	// mdd_met = n >= mdd_min band usia (band dari resolveTarget).
	var mpasiOut any
	if band, okBand := mpasi.(gin.H); okBand {
		groups, err := q.ComputePackageMddGroups(ctx, id)
		if err != nil {
			respondInternalError(c, err)
			return
		}
		n := len(groups)
		mddMin := 0
		if v, okM := band["mdd_min"].(int32); okM {
			mddMin = int(v)
		}
		mpasiOut = gin.H{
			"band":    band["band"],
			"mdd":     fmt.Sprintf("%d/8", n),
			"mdd_met": n >= mddMin,
			"mmf_min": band["mmf_min"],
		}
	}
	// Biaya: Σ price/gram_per_unit×100×grams/100 × servings bila semua item
	// punya harga; ada yang kosong → partial tanpa nilai total (kontrak).
	costRows, err := q.ComputePackageCost(ctx, sqlcgen.ComputePackageCostParams{
		MerchantId: merchantID, PackageId: id,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	missing := 0
	cost := 0.0
	for _, r := range costRows {
		if !r.Price.Valid || !r.GramPerUnit.Valid {
			missing++
			continue
		}
		price := targetNumericFloat(r.Price)
		gram := targetNumericFloat(r.GramPerUnit)
		if gram == 0 {
			missing++
			continue
		}
		cost += price / gram * 100 * targetNumericFloat(r.Grams) / 100
	}
	var costOut any
	if missing > 0 {
		costOut = gin.H{"partial": true, "missing_count": missing}
	} else {
		costOut = gin.H{"partial": false, "total": math.Round(cost*servings*100) / 100}
	}
	// Konvensi repo: sukses ter-envelope {"data": ...} — apiFetch FE membaca
	// body.data (apiClient.ts). Compute Task 5 API sempat telanjang → panel
	// total/MDD FE kosong (gate G2 percobaan 7).
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"totals":       totals,
		"target_group": group["group_key"],
		"targets":      targetList,
		"percentages":  percentages,
		"mpasi":        mpasiOut,
		"cost":         costOut,
	}})
}

// --- Preskripsi multi-paket + override G2 Task 6 (spec §5.2 #11-13, §6;
// plan 2026-11-28-gizi-stunting-g2-api Task 6) ---

// getOrderOr404 fetches a nutrition order (with diet join) and enforces
// tenant isolation — 404 flat untuk order milik merchant lain.
func getOrderOr404(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, id pgtype.UUID) (sqlcgen.GetNutritionOrderWithDietRow, bool) {
	o, err := q.GetNutritionOrderWithDiet(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && o.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "order diet tidak ditemukan"})
		return sqlcgen.GetNutritionOrderWithDietRow{}, false
	}
	if err != nil {
		respondInternalError(c, err)
		return sqlcgen.GetNutritionOrderWithDietRow{}, false
	}
	return o, true
}

// addOrderPackageRequest — POST .../packages body.
type addOrderPackageRequest struct {
	PackageID      string   `json:"package_id"`
	ServingsPerDay *float64 `json:"servings_per_day"`
}

// AddNutritionOrderPackageHandler godoc
// @Summary Attach a nutrition package to an order (snapshot name/kind/nutrients)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Nutrition order UUID"
// @Param request body addOrderPackageRequest true "Package + servings per day"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /clinical/nutrition-orders/{id}/packages [post]
func AddNutritionOrderPackageHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	id, okID := parseUUID(c.Param("id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req addOrderPackageRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	if req.ServingsPerDay == nil || *req.ServingsPerDay <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "servings_per_day wajib lebih dari 0"})
		return
	}
	packageID, okPkg := parseUUID(req.PackageID)
	if !okPkg {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid package_id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	o, okO := getOrderOr404(c, q, merchantID, id)
	if !okO {
		return
	}
	if o.Status != "active" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Order tidak aktif"})
		return
	}
	pkg, err := q.GetNutritionPackage(ctx, packageID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && pkg.MerchantID != merchantID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Paket bukan milik tenant ini"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if err := q.AddPackageToNutritionOrder(ctx, sqlcgen.AddPackageToNutritionOrderParams{
		CompanyId: AuthCompanyID(c), MerchantId: merchantID, OrderId: id,
		PackageId: pkg.ID, PackageName: pkg.Name, Kind: pkg.Kind,
		ServingsPerDay: numeric2(*req.ServingsPerDay),
	}); err != nil {
		respondInternalError(c, err)
		return
	}
	// :exec tanpa RETURNING — ambil ulang baris terakhir order dalam tx yang sama.
	row, err := q.GetLatestOrderPackageForOrder(ctx, id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Snapshot nutrient (spec §5.2 #12): value_per_day = total_per_portion ×
	// servings_per_day per nutrient — compute Task 5 dipakai ulang dalam tx
	// yang sama; angka beku (katalog boleh berubah setelahnya).
	rows, err := q.ComputePackageItems(ctx, pkg.ID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	nutrients := make([]sqlcgen.InsertOrderPackageNutrientParams, 0, len(rows))
	for _, r := range rows {
		if !r.NutrientCode.Valid || !r.TotalPerPortion.Valid {
			continue
		}
		v := math.Round(targetNumericFloat(r.TotalPerPortion)**req.ServingsPerDay*1000) / 1000
		nutrients = append(nutrients, sqlcgen.InsertOrderPackageNutrientParams{
			OrderPackageId: row.ID, NutrientCode: r.NutrientCode.String,
			ValuePerDay: numericFromFloat(&v),
		})
	}
	if len(nutrients) > 0 {
		if _, err := q.InsertOrderPackageNutrient(ctx, nutrients); err != nil {
			respondInternalError(c, err)
			return
		}
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"id":               uuidJSON(row.ID),
		"package_id":       uuidJSON(row.PackageID),
		"package_name":     row.PackageName,
		"kind":             row.Kind,
		"servings_per_day": targetNumericFloat(row.ServingsPerDay),
	}, "meta": gin.H{}})
}

// DeleteNutritionOrderPackageHandler godoc
// @Summary Remove a package row from an order (snapshot cascade-deleted)
// @Tags clinical
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Nutrition order UUID"
// @Param rowId path string true "Order package row UUID"
// @Success 204 "No Content"
// @Router /clinical/nutrition-orders/{id}/packages/{rowId} [delete]
func DeleteNutritionOrderPackageHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	rowID, okID := parseUUID(c.Param("rowId"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid rowId"})
		return
	}
	// 204 SELALU (pola DeleteNutritionPackageHandler): FK nutrient CASCADE
	// menghapus snapshot bersama barisnya (DDL 000112 §10).
	if err := sqlcgen.New(TxFromContext(c)).DeleteOrderPackage(c.Request.Context(), rowID); err != nil {
		respondInternalError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// createOrderTargetOverrideRequest — POST .../target-overrides body.
type createOrderTargetOverrideRequest struct {
	NutrientCode string   `json:"nutrient_code"`
	Value        *float64 `json:"value"`
	Reason       *string  `json:"reason"`
	Kind         string   `json:"kind"`
}

var validOrderTargetOverrideKinds = map[string]bool{"override": true, "exception": true}

// CreateNutritionOrderTargetOverrideHandler godoc
// @Summary Create a target override/exception for an order (reason mandatory)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Nutrition order UUID"
// @Param request body createOrderTargetOverrideRequest true "Override data"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /clinical/nutrition-orders/{id}/target-overrides [post]
func CreateNutritionOrderTargetOverrideHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	id, okID := parseUUID(c.Param("id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var req createOrderTargetOverrideRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	if req.Reason == nil || strings.TrimSpace(*req.Reason) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Alasan wajib diisi"})
		return
	}
	if !validOrderTargetOverrideKinds[req.Kind] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Jenis override tidak valid"})
		return
	}
	if req.Value == nil || *req.Value <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Nilai target wajib lebih dari 0"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	row, err := q.CreateOrderTargetOverride(c.Request.Context(), sqlcgen.CreateOrderTargetOverrideParams{
		CompanyId: AuthCompanyID(c), MerchantId: merchantID, OrderId: id,
		NutrientCode: req.NutrientCode, Value: numericFromFloat(req.Value),
		Reason: strings.TrimSpace(*req.Reason), Kind: req.Kind, CreatedBy: AuthUserID(c),
	})
	if isUniqueViolation(err) {
		c.JSON(http.StatusConflict, gin.H{"error": "Override untuk zat gizi itu sudah ada"})
		return
	}
	// nutrient_code FK (ref.nutrient) → kode tidak dikenal 400 flat, bukan 500.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Zat gizi tidak dikenal"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"id":            uuidJSON(row.ID),
		"nutrient_code": row.NutrientCode,
		"value":         targetNumericFloat(row.Value),
		"reason":        row.Reason,
		"kind":          row.Kind,
		"created_by":    uuidJSON(row.CreatedBy),
		"created_at":    tsJSON(row.CreatedAt),
	}, "meta": gin.H{}})
}

// DeleteNutritionOrderTargetOverrideHandler godoc
// @Summary Remove a target override/exception from an order
// @Tags clinical
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Nutrition order UUID"
// @Param overrideId path string true "Override UUID"
// @Success 204 "No Content"
// @Router /clinical/nutrition-orders/{id}/target-overrides/{overrideId} [delete]
func DeleteNutritionOrderTargetOverrideHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	overrideID, okID := parseUUID(c.Param("overrideId"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid overrideId"})
		return
	}
	// 204 SELALU (pola delete kontrak Task 6).
	if err := sqlcgen.New(TxFromContext(c)).DeleteOrderTargetOverride(c.Request.Context(), overrideID); err != nil {
		respondInternalError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// orderPackagesJSON lists snapshot package rows (+nutrient snapshot) of an
// order and their Σ grand totals — package_name/kind dibaca dari KOLOM
// SNAPSHOT (bukan JOIN paket; package_id NULL bila paket sudah dihapus).
func orderPackagesJSON(c *gin.Context, q *sqlcgen.Queries, orderID pgtype.UUID) ([]gin.H, []gin.H, bool) {
	ops, err := q.ListOrderPackages(c.Request.Context(), orderID)
	if err != nil {
		respondInternalError(c, err)
		return nil, nil, false
	}
	opn, err := q.ListOrderPackageNutrients(c.Request.Context(), orderID)
	if err != nil {
		respondInternalError(c, err)
		return nil, nil, false
	}
	byPkg := map[pgtype.UUID][]gin.H{}
	grand := map[string]float64{}
	for _, n := range opn {
		v := targetNumericFloat(n.ValuePerDay)
		grand[n.NutrientCode] += v
		byPkg[n.OrderPackageID] = append(byPkg[n.OrderPackageID], gin.H{
			"nutrient_code": n.NutrientCode,
			"value_per_day": math.Round(v*1000) / 1000,
		})
	}
	packages := make([]gin.H, 0, len(ops))
	for _, p := range ops {
		nutrients := byPkg[p.ID]
		if nutrients == nil {
			nutrients = []gin.H{}
		}
		packages = append(packages, gin.H{
			"id":               uuidJSON(p.ID),
			"package_id":       uuidJSON(p.PackageID),
			"package_name":     p.PackageName,
			"kind":             p.Kind,
			"servings_per_day": targetNumericFloat(p.ServingsPerDay),
			"nutrients":        nutrients,
		})
	}
	codes := make([]string, 0, len(grand))
	for code := range grand {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	grandTotals := make([]gin.H, 0, len(codes))
	for _, code := range codes {
		grandTotals = append(grandTotals, gin.H{
			"nutrient_code": code,
			"value_per_day": math.Round(grand[code]*1000) / 1000,
		})
	}
	return packages, grandTotals, true
}

// orderTargetJSON resolves the patient target from the order's active gizi
// episode (profile via episode; usia via giziAgeDays pola gizi_care.go:925-940;
// gender dari core.person) + overrides/exceptions ter-audit. Tanpa episode
// aktif → group_key null dan resolved kosong (bukan error).
func orderTargetJSON(c *gin.Context, q *sqlcgen.Queries, merchantID, admissionID, orderID pgtype.UUID) (gin.H, bool) {
	// Overrides/exceptions ter-audit selalu ikut (terlepas dari ada/tidaknya
	// episode aktif — override adalah data preskripsi, bukan target).
	overrides, err := q.ListOrderTargetOverrides(c.Request.Context(), orderID)
	if err != nil {
		respondInternalError(c, err)
		return nil, false
	}
	all := make([]gin.H, 0, len(overrides))
	for _, r := range overrides {
		all = append(all, gin.H{
			"nutrient_code": r.NutrientCode,
			"value":         targetNumericFloat(r.Value),
			"reason":        r.Reason,
			"kind":          r.Kind,
			"created_by":    uuidJSON(r.CreatedBy),
			"created_at":    tsJSON(r.CreatedAt),
		})
	}
	out := gin.H{
		"group_key":  nil,
		"resolved":   []gin.H{},
		"overrides":  filterOverrideKind(all, "override"),
		"exceptions": filterOverrideKind(all, "exception"),
	}
	episode, err := q.GetActiveNutritionEpisodeByAdmission(c.Request.Context(), admissionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, true
	}
	if err != nil {
		respondInternalError(c, err)
		return nil, false
	}
	adm, okA := giziAdmission(c, q, merchantID, admissionID)
	if !okA {
		return nil, false
	}
	gender := "u"
	switch adm.Gender.String {
	case "male":
		gender = "m"
	case "female":
		gender = "f"
	}
	// Usia = age_days terakhir ke bulan (floor/30.4375, pola gizi_care.go:435);
	// birth_date NULL → 0 bulan.
	ageMonths := 0
	ageDays, okAge := giziAgeDays(c, q, merchantID, adm.BirthDate, time.Now())
	if !okAge {
		return nil, false
	}
	if ageDays.Valid {
		ageMonths = int(math.Floor(float64(ageDays.Int32) / 30.4375))
	}
	group, targets, _, okT := resolveTarget(c, q, episode.Profile, ageMonths, gender, "")
	if !okT {
		return nil, false
	}
	resolved := make([]gin.H, 0, len(targets))
	for _, t := range targets {
		resolved = append(resolved, gin.H{
			"nutrient_code": t["nutrient_code"],
			"total":         t["total"],
		})
	}
	out["group_key"] = group["group_key"]
	out["resolved"] = resolved
	return out, true
}

// filterOverrideKind memilah baris override/exception untuk field terpisah.
func filterOverrideKind(rows []gin.H, kind string) []gin.H {
	out := []gin.H{}
	for _, r := range rows {
		if r["kind"] == kind {
			out = append(out, r)
		}
	}
	return out
}
