// internal/server/gizi_catalog.go
// Gizi G2 (spec 2026-11-28-gizi-stunting-g2-design §6): katalog pangan TKPI —
// list + detail edisi aktif. Katalog ref.* global (tanpa RLS); harga item
// dibaca dari clinical.merchant_food_price di dalam request tx yang sama
// (RLS merchant aktif via TenantMiddleware).
package server

import (
	"errors"
	"math"
	"math/big"
	"net/http"
	"sort"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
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
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param search query string false "Search name or code"
// @Param group query string false "Food group code"
// @Param kind query string false "Kind (R=bahan, P=olahan)"
// @Param limit query int false "Page size (default 20, max 100)"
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
	limit, offset := paginationParamsDefault(c, 20)
	if limit > 100 {
		limit = 100
	}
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
