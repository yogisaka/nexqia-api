// internal/server/price_list_io.go
// CSV export and multipart import of the manual prices of one price list
// (plan 2026-11-27-tariff-redesign-api Task 5, spec
// 2026-11-27-tariff-redesign-design §4.7/§4.8).
package server

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// maxPriceImportBytes is the STD-22 import cap (spec §4.8: 2 MB).
const maxPriceImportBytes int64 = 2 << 20

// ExportPricesHandler godoc
// @Summary Export the live prices of a price list as CSV
// @Tags tariff
// @Produce text/csv
// @Security BearerAuth
// @Param id path string true "Price list UUID"
// @Success 200 {string} string "CSV"
// @Failure 404 {object} apiErrorResponse
// @Router /price-lists/{id}/prices-export.csv [get]
func ExportPricesHandler(c *gin.Context) {
	list, ok := loadPriceListAuthorized(c, c.Param("id"))
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	onDate, okDate := requestDate(c, q, list.MerchantID, "")
	if !okDate {
		return
	}
	// Live rows at today (merchant timezone); item metadata resolved per item.
	rows, err := q.ListEffectiveRatesForList(c.Request.Context(), sqlcgen.ListEffectiveRatesForListParams{
		PriceListID: list.ID, OnDate: onDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	byItem := map[pgtype.UUID][]sqlcgen.ListEffectiveRatesForListRow{}
	for _, r := range rows {
		byItem[r.ServiceItemID] = append(byItem[r.ServiceItemID], r)
	}
	// Deterministic order by item code.
	ids := make([]pgtype.UUID, 0, len(byItem))
	for id := range byItem {
		ids = append(ids, id)
	}
	itemCode := make(map[pgtype.UUID]string, len(ids))
	for _, id := range ids {
		item, errItem := q.GetServiceItemByID(c.Request.Context(), id)
		if errItem != nil {
			respondInternalError(c, errItem)
			return
		}
		itemCode[id] = item.Code
	}
	sort.Slice(ids, func(i, j int) bool { return itemCode[ids[i]] < itemCode[ids[j]] })

	var sb strings.Builder
	w := csv.NewWriter(&sb)
	w.Comma = ';'
	if err := w.Write([]string{"kode", "nama", "kategori", "komponen", "nominal", "berlaku_mulai"}); err != nil {
		respondInternalError(c, err)
		return
	}
	for _, id := range ids {
		// Per-item live rows carry the live version's effective_from (§4.7).
		live, errRates := q.ListEffectiveRatesForItem(c.Request.Context(), sqlcgen.ListEffectiveRatesForItemParams{
			PriceListID: list.ID, ServiceItemID: id, OnDate: onDate,
		})
		if errRates != nil {
			respondInternalError(c, errRates)
			return
		}
		item, errItem := q.GetServiceItemByID(c.Request.Context(), id)
		if errItem != nil {
			respondInternalError(c, errItem)
			return
		}
		for _, r := range live {
			cents, errC := numericToCents(r.Amount)
			if errC != nil {
				respondInternalError(c, errC)
				return
			}
			if err := w.Write([]string{
				csvSafe(item.Code), csvSafe(item.Name), csvSafe(item.ItemType),
				csvSafe(r.Code), formatCents(cents), r.EffectiveFrom.Time.Format("2006-01-02"),
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		respondInternalError(c, err)
		return
	}
	body := sb.String()
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"prices-%s-%s.csv\"",
		list.Code, onDate.Time.Format("20060102")))
	c.Data(http.StatusOK, "text/csv; charset=utf-8", []byte(body))
}

// piFailedLine is one rejected CSV line of an import.
type piFailedLine struct {
	Line   int
	Code   string
	Reason string
}

// ImportPricesHandler godoc
// @Summary Import manual prices of a price list from CSV (multipart)
// @Tags tariff
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param id path string true "Price list UUID"
// @Param file formData file true "CSV file (kode;komponen;nominal, max 2 MB)"
// @Param effective_from formData string true "Effective date YYYY-MM-DD (>= today)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /price-lists/{id}/prices-import [post]
func ImportPricesHandler(c *gin.Context) {
	list, ok := loadPriceListAuthorized(c, c.Param("id"))
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// effective_from is mandatory and never in the merchant's past.
	rawFrom := c.PostForm("effective_from")
	effFrom, okDate := parseAPIDate(rawFrom)
	if !okDate {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tanggal berlaku harus hari ini atau setelahnya"})
		return
	}
	effDate := pgtype.Date{Time: effFrom, Valid: true}
	loc, err := merchantLocation(c.Request.Context(), q, list.MerchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Compare as calendar dates: parseAPIDate yields UTC midnight while
	// localDayStart is midnight in the merchant zone.
	today := localDayStart(time.Now(), loc)
	if effFrom.Format("2006-01-02") < today.Format("2006-01-02") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tanggal berlaku harus hari ini atau setelahnya"})
		return
	}
	fh, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file wajib"})
		return
	}
	f, err := fh.Open()
	if err != nil {
		respondInternalError(c, err)
		return
	}
	defer f.Close()
	// Buffered read capped at 2 MB + 1: an over-limit upload is rejected
	// before parsing (spec §4.8, pola person_document.go).
	buf, err := io.ReadAll(io.LimitReader(f, maxPriceImportBytes+1))
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if int64(len(buf)) > maxPriceImportBytes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file melebihi 2 MB"})
		return
	}
	mimeType := strings.TrimSpace(strings.SplitN(http.DetectContentType(buf), ";", 2)[0])
	if mimeType != "text/csv" && mimeType != "text/plain" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "jenis file tidak didukung (hanya CSV)"})
		return
	}
	// Parse: header must be exactly kode;komponen;nominal.
	reader := csv.NewReader(strings.NewReader(string(buf)))
	reader.Comma = ';'
	records, err := reader.ReadAll()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "header CSV harus: kode;komponen;nominal"})
		return
	}
	if len(records) == 0 || strings.Join(records[0], ";") != "kode;komponen;nominal" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "header CSV harus: kode;komponen;nominal"})
		return
	}
	type target struct {
		compID pgtype.UUID
		cents  int64
	}
	byItem := map[string]map[string]target{} // itemID -> compCode -> target
	seen := map[string]struct{}{}            // "code\x00compCode" pairs already seen in-file
	var failed []piFailedLine
	var valid int
	for i, rec := range records[1:] {
		line := i + 2 // header is line 1
		if len(rec) < 3 {
			rec = append(rec, make([]string, 3-len(rec))...)
		}
		code, compCode, nominal := strings.TrimSpace(rec[0]), strings.TrimSpace(rec[1]), strings.TrimSpace(rec[2])
		if code == "" {
			failed = append(failed, piFailedLine{Line: line, Code: code,
				Reason: fmt.Sprintf("%d. Kolom kode kosong", line)})
			continue
		}
		// Duplicate (kode, komponen) pair in-file: first occurrence stays
		// valid, later ones land in failed (spec §4.8, review temuan A6).
		dupKey := code + "\x00" + compCode
		if _, dup := seen[dupKey]; dup {
			failed = append(failed, piFailedLine{Line: line, Code: code,
				Reason: "kode dan komponen duplikat di file"})
			continue
		}
		seen[dupKey] = struct{}{}
		item, errItem := q.GetServiceItemByMerchantCode(c.Request.Context(), sqlcgen.GetServiceItemByMerchantCodeParams{
			MerchantID: list.MerchantID, Code: code,
		})
		if errors.Is(errItem, pgx.ErrNoRows) {
			failed = append(failed, piFailedLine{Line: line, Code: code,
				Reason: fmt.Sprintf("%d. Layanan %s tidak ditemukan — buat dulu di tab Layanan", line, code)})
			continue
		}
		if errItem != nil {
			respondInternalError(c, errItem)
			return
		}
		comp, errComp := q.GetRateComponentByMerchantCode(c.Request.Context(), sqlcgen.GetRateComponentByMerchantCodeParams{
			MerchantID: list.MerchantID, Code: compCode,
		})
		if errors.Is(errComp, pgx.ErrNoRows) {
			failed = append(failed, piFailedLine{Line: line, Code: code,
				Reason: fmt.Sprintf("%d. Komponen %s tidak ada — tambahkan di tab Komponen", line, compCode)})
			continue
		}
		if errComp != nil {
			respondInternalError(c, errComp)
			return
		}
		cents, errCents := parseCents(nominal)
		if errCents != nil || cents < 0 {
			failed = append(failed, piFailedLine{Line: line, Code: code,
				Reason: fmt.Sprintf("%d. Nominal tidak valid: %s", line, nominal)})
			continue
		}
		if byItem[item.ID.String()] == nil {
			byItem[item.ID.String()] = map[string]target{}
		}
		byItem[item.ID.String()][comp.Code] = target{compID: comp.ID, cents: cents}
		valid++
	}
	// Deterministic write order (advisory locks sorted by UUID, pola Task 4).
	itemIDs := make([]string, 0, len(byItem))
	for id := range byItem {
		itemIDs = append(itemIDs, id)
	}
	sort.Strings(itemIDs)
	var applied, unchanged int
	for _, itemIDStr := range itemIDs {
		itemID, okID := parseUUID(itemIDStr)
		if !okID {
			respondInternalError(c, fmt.Errorf("invalid item uuid from fixture"))
			return
		}
		// Live rows at the effective date, grouped per component code.
		liveRows, errRates := q.ListEffectiveRatesForItem(c.Request.Context(), sqlcgen.ListEffectiveRatesForItemParams{
			PriceListID: list.ID, ServiceItemID: itemID, OnDate: effDate,
		})
		if errRates != nil {
			respondInternalError(c, errRates)
			return
		}
		live := map[string]int64{}
		for _, r := range liveRows {
			cents, errC := numericToCents(r.Amount)
			if errC != nil {
				respondInternalError(c, errC)
				return
			}
			live[r.Code] = cents
		}
		same := len(live) == len(byItem[itemIDStr])
		if same {
			for compCode, tg := range byItem[itemIDStr] {
				if l, ok := live[compCode]; !ok || l != tg.cents {
					same = false
					break
				}
			}
		}
		if same {
			unchanged++
			continue
		}
		// Same write path as SetPriceListPriceHandler (pola price_list.go):
		// advisory lock, close the open version, insert the new one.
		if !lockItemPrice(c, q, list.MerchantID, list.ID, itemID) {
			return
		}
		latest, errLatest := q.LatestPriceVersion(c.Request.Context(), sqlcgen.LatestPriceVersionParams{
			PriceListID: list.ID, ServiceItemID: itemID,
		})
		if errLatest != nil {
			respondInternalError(c, errLatest)
			return
		}
		if latest.Valid && !effDate.Time.After(latest.Time) {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("effective_from must be after the latest price version %s", latest.Time.Format("2006-01-02"))})
			return
		}
		if err := q.ClosePriceVersion(c.Request.Context(), sqlcgen.ClosePriceVersionParams{
			CloseOn:   pgtype.Date{Time: effFrom.AddDate(0, 0, -1), Valid: true},
			UpdatedBy: AuthUserID(c), PriceListID: list.ID, ServiceItemID: itemID,
		}); err != nil {
			respondInternalError(c, err)
			return
		}
		for _, tg := range byItem[itemIDStr] {
			if err := q.InsertPriceRow(c.Request.Context(), sqlcgen.InsertPriceRowParams{
				CompanyID: AuthCompanyID(c), MerchantID: list.MerchantID,
				ServiceItemID: itemID, RateComponentID: tg.compID, PriceListID: list.ID,
				Amount: centsToNumeric(tg.cents), EffectiveFrom: effDate, CreatedBy: AuthUserID(c),
			}); err != nil {
				respondInternalError(c, err)
				return
			}
		}
		applied++
	}
	failedJSON := make([]gin.H, 0, len(failed))
	for _, fl := range failed {
		failedJSON = append(failedJSON, gin.H{"line": fl.Line, "code": fl.Code, "reason": fl.Reason})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"valid": valid, "applied": applied, "unchanged": unchanged, "failed": failedJSON,
	}, "meta": gin.H{}})
}
