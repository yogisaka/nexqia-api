// internal/server/stock_report.go
// Stock reports (plan 2026-10-07-inventory-17a Task 6, spec
// 2026-10-07-inventory-17-stock-procurement §4.6): stock on hand with
// valuation, stock card with running balance, near-expiry buckets and
// reorder suggestions. Read-only — no stock_balance or stock_move writes;
// mutations stay in the locked ledger (stock_ledger.go). Money renders as
// an exact decimal string; avg_cost keeps its numeric(19,6) scale and
// rupiah values are rounded to cents (spec §8.3).
package server

import (
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// PermStockView guards read-only stock reports (permission
// inventory.stock.view, migration 000071).
const PermStockView = "inventory.stock.view"

// ratFromString parses an exact decimal string; quantity and cost columns
// always render as finite decimals.
func ratFromString(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return new(big.Rat)
	}
	return r
}

// optionalQueryUUID reads an optional UUID query parameter; on a malformed
// value it writes 400 and returns false.
func optionalQueryUUID(c *gin.Context, name string) (pgtype.UUID, bool) {
	v := c.Query(name)
	if v == "" {
		return pgtype.UUID{}, true
	}
	id, ok := parseUUID(v)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid " + name})
		return pgtype.UUID{}, false
	}
	return id, true
}

// nargQueryText maps an optional query string to a nullable text param.
func nargQueryText(c *gin.Context, name string) pgtype.Text {
	v := c.Query(name)
	return pgtype.Text{String: v, Valid: v != ""}
}

// optionalQueryDate reads an optional YYYY-MM-DD query parameter.
func optionalQueryDate(c *gin.Context, name string) (pgtype.Date, bool) {
	v := c.Query(name)
	if v == "" {
		return pgtype.Date{}, true
	}
	d, ok := parseDateStr(v)
	if !ok || !d.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid " + name})
		return pgtype.Date{}, false
	}
	return d, true
}

// §4.6 stock on hand + valuation.

// stockOnHandFilter is the shared filter set built ONCE and reused by the
// paged list, the total count and the bucket counts (plan 2026-12-05-gudang-
// p1a-api-list-stok Task 1; pattern incident.go:385-411).
type stockOnHandFilter struct {
	MerchantID    pgtype.UUID
	Q             pgtype.Text
	ItemID        pgtype.UUID
	LocationID    pgtype.UUID
	Source        pgtype.Text
	Status        pgtype.Text
	DrugClass     pgtype.Text
	FlagOot       pgtype.Bool
	FlagHighAlert pgtype.Bool
	FlagLasa      pgtype.Bool
	Chip          pgtype.Text
	ChipDateEd30  pgtype.Date
	ChipDateEdM1  pgtype.Date
	ChipDateEdM2  pgtype.Date
	IdleDays      int32
}

// stockOnHandBucketDates derives the chip/bucket cut dates from the
// merchant-local day (merchant_day.go) and its near-expiry settings
// (defaults 3 and 6 months when no setting row exists, like the
// near-expiry report).
func stockOnHandBucketDates(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (today time.Time, ed30, edM1, edM2 pgtype.Date, ok bool) {
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return time.Time{}, pgtype.Date{}, pgtype.Date{}, pgtype.Date{}, false
	}
	t, errDay := txDayStart(c.Request.Context(), q, loc)
	if errDay != nil {
		respondInternalError(c, errDay)
		return time.Time{}, pgtype.Date{}, pgtype.Date{}, pgtype.Date{}, false
	}
	m1, m2 := int16(3), int16(6)
	setting, err := q.GetMerchantNearExpiryMonths(c.Request.Context(), merchantID)
	if err == nil {
		m1, m2 = setting.NearExpiryMonths1, setting.NearExpiryMonths2
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return time.Time{}, pgtype.Date{}, pgtype.Date{}, pgtype.Date{}, false
	}
	date := func(t time.Time) pgtype.Date {
		y, m, d := t.Date()
		return pgtype.Date{Time: time.Date(y, m, d, 0, 0, 0, 0, time.UTC), Valid: true}
	}
	return t, date(t.AddDate(0, 0, 30)), date(t.AddDate(0, int(m1), 0)), date(t.AddDate(0, int(m2), 0)), true
}

// parseStockOnHandPagedParams validates the envelope-mode filters; any
// invalid value writes 400 INVALID_PARAM and returns false.
func parseStockOnHandPagedParams(c *gin.Context, f *stockOnHandFilter) bool {
	f.Q = nargQueryText(c, "q")
	f.Source = nargQueryText(c, "source")
	f.DrugClass = nargQueryText(c, "drug_class")
	if v := c.Query("item_id"); v != "" {
		id, valid := parseUUID(v)
		if !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return false
		}
		f.ItemID = id
	}
	if v := c.Query("location_id"); v != "" {
		id, valid := parseUUID(v)
		if !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return false
		}
		f.LocationID = id
	}
	if v := c.Query("status"); v != "" && !validStockStatus(v) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return false
	}
	f.Status = nargQueryText(c, "status")
	if v := c.Query("flags"); v != "" {
		for _, flag := range strings.Split(v, ",") {
			switch flag {
			case "oot":
				f.FlagOot = pgtype.Bool{Bool: true, Valid: true}
			case "high_alert":
				f.FlagHighAlert = pgtype.Bool{Bool: true, Valid: true}
			case "lasa":
				f.FlagLasa = pgtype.Bool{Bool: true, Valid: true}
			default:
				c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
				return false
			}
		}
	}
	switch v := c.Query("chip"); v {
	case "":
	case "ed_30", "ed_m1", "ed_m2", "below_min", "idle":
		f.Chip = pgtype.Text{String: v, Valid: true}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return false
	}
	return true
}

// stockOnHandRowJSON renders one flat on-hand row with the contract key set
// (19a #9). exp_days = expiry_date − today in the merchant timezone.
func stockOnHandRowJSON(r sqlcgen.ListStockOnHandPagedRow, today time.Time) gin.H {
	var expDays any
	if r.ExpiryDate.Valid {
		ty, tm, td := today.Date()
		dy, dm, dd := r.ExpiryDate.Time.In(today.Location()).Date()
		t0 := time.Date(ty, tm, td, 0, 0, 0, 0, today.Location())
		d0 := time.Date(dy, dm, dd, 0, 0, 0, 0, today.Location())
		expDays = int(d0.Sub(t0).Hours() / 24)
	}
	return gin.H{
		"id":            r.ID.String(),
		"item_id":       r.ItemID.String(),
		"item_code":     r.ItemCode,
		"item_name":     r.ItemName,
		"item_kind":     r.ItemKind,
		"drug_class":    textOrNil(r.DrugClass),
		"is_high_alert": r.IsHighAlert,
		"is_lasa":       r.IsLasa,
		"is_oot":        r.IsOot,
		"nie":           textOrNil(r.Nie),
		"location_id":   r.LocationID.String(),
		"location_code": r.LocationCode,
		"location_name": r.LocationName,
		"lot_id":        r.LotID.String(),
		"batch_no":      r.BatchNo,
		"expiry_date":   dateOrNil(r.ExpiryDate),
		"exp_days":      expDays,
		"qty_on_hand":   numericExact(r.QtyOnHand),
		"unit_code":     textOrNil(r.UnitCode),
		"unit_cost":     numericExact(r.UnitCost),
		"value":         numericExact(r.Value),
		"source":        r.Source,
		"status":        r.Status,
		"is_recalled":   r.IsRecalled,
		"min_qty":       numericExactOrNil(r.MinQty),
		"max_qty":       numericExactOrNil(r.MaxQty),
		"last_move_at":  tsOrNil(r.LastMoveAt),
		"track_serial":  r.TrackSerial,
		"track_expiry":  r.TrackExpiry,
	}
}

// StockOnHandHandler godoc
// @Summary Stock on hand per location/item/lot with valuation
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param location_id query string false "Filter by location UUID"
// @Param item_id query string false "Filter by item UUID"
// @Param q query string false "Search item code or name"
// @Param status query string false "available|quarantine|damaged"
// @Param chip query string false "ed_30|ed_m1|ed_m2|below_min (idle arrives with plan P3b)"
// @Param flags query string false "Comma list of oot|high_alert|lasa (AND)"
// @Param drug_class query string false "Drug class filter"
// @Param limit query int false "Page size (envelope mode; fallback default 20)"
// @Param offset query int false "Page offset (envelope mode)"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/stock [get]
func StockOnHandHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	// Dual-shape: no limit/offset → the legacy response, byte-compatible
	// (additive-only rollout, plan 2026-12-05-gudang-p1a-api-list-stok).
	if c.Query("limit") == "" && c.Query("offset") == "" {
		stockOnHandLegacy(c, merchantID)
		return
	}
	stockOnHandPaged(c, merchantID)
}

// stockOnHandLegacy is the pre-r4 on-hand response (legacy shape kept for
// the live menu; stock_report_test.go asserts it unchanged).
func stockOnHandLegacy(c *gin.Context, merchantID pgtype.UUID) {
	locID, okL := optionalQueryUUID(c, "location_id")
	if !okL {
		return
	}
	itemID, okI := optionalQueryUUID(c, "item_id")
	if !okI {
		return
	}
	status := nargQueryText(c, "status")
	if status.Valid && !validStockStatus(status.String) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status filter"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	var rows []sqlcgen.ListStockOnHandRow
	var err error
	if status.Valid {
		// Status filter requested → the dedicated status query (spec §5.2 #5).
		byStatus, errS := q.ListStockOnHandByStatus(c.Request.Context(), sqlcgen.ListStockOnHandByStatusParams{
			MerchantID: merchantID,
			Status:     status.String,
			LocationID: locID,
			ItemID:     itemID,
			Q:          nargQueryText(c, "q"),
		})
		if errS == nil {
			rows = make([]sqlcgen.ListStockOnHandRow, len(byStatus))
			for i, r := range byStatus {
				rows[i] = sqlcgen.ListStockOnHandRow(r)
			}
		}
		err = errS
	} else {
		rows, err = q.ListStockOnHand(c.Request.Context(), sqlcgen.ListStockOnHandParams{
			MerchantID: merchantID,
			LocationID: locID,
			ItemID:     itemID,
			Status:     status,
			Q:          nargQueryText(c, "q"),
		})
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	total := new(big.Rat)
	for _, r := range rows {
		total.Add(total, ratFromString(numericExact(r.Value)))
		out = append(out, gin.H{
			"location": r.LocationID.String(),
			"item": gin.H{
				"id":        r.ItemID.String(),
				"code":      r.ItemCode,
				"name":      r.ItemName,
				"base_unit": textOrNil(r.BaseUnitCode),
			},
			"lot": gin.H{
				"batch_no":    r.BatchNo,
				"expiry_date": dateOrNil(r.ExpiryDate),
				"is_recalled": r.IsRecalled,
			},
			"source":   r.Source,
			"status":   r.Status,
			"quantity": numericExact(r.Quantity),
			"avg_cost": numericExact(r.AvgCost),
			"value":    numericExact(r.Value),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"rows":        out,
		"total_value": total.FloatString(2),
	}, "meta": gin.H{}})
}

// stockOnHandPaged serves the envelope mode: {data:[rows],meta:{limit,
// offset,total,total_value,counts}} with chip/drug-class/flag filters.
func stockOnHandPaged(c *gin.Context, merchantID pgtype.UUID) {
	q := sqlcgen.New(TxFromContext(c))
	limit, offset := paginationParamsDefault(c, 20)
	var f stockOnHandFilter
	f.MerchantID = merchantID
	if !parseStockOnHandPagedParams(c, &f) {
		return
	}
	today, ed30, edM1, edM2, okDay := stockOnHandBucketDates(c, q, merchantID)
	if !okDay {
		return
	}
	f.ChipDateEd30, f.ChipDateEdM1, f.ChipDateEdM2 = ed30, edM1, edM2
	// idle bucket threshold (P3b Task 6 b): the merchant setting idle_days,
	// default 90 (migration 000127 default) when no setting row exists.
	f.IdleDays = 90
	if setting, errIdle := q.GetMerchantSetting(c.Request.Context(), merchantID); errIdle == nil {
		f.IdleDays = setting.IdleDays
	} else if !errors.Is(errIdle, pgx.ErrNoRows) {
		respondInternalError(c, errIdle)
		return
	}
	rows, err := q.ListStockOnHandPaged(c.Request.Context(), sqlcgen.ListStockOnHandPagedParams{
		MerchantID:    f.MerchantID,
		Q:             f.Q,
		ItemID:        f.ItemID,
		LocationID:    f.LocationID,
		Source:        f.Source,
		Status:        f.Status,
		DrugClass:     f.DrugClass,
		FlagOot:       f.FlagOot,
		FlagHighAlert: f.FlagHighAlert,
		FlagLasa:      f.FlagLasa,
		Chip:          f.Chip,
		ChipDateEd30:  f.ChipDateEd30,
		ChipDateEdM1:  f.ChipDateEdM1,
		ChipDateEdM2:  f.ChipDateEdM2,
		IdleDays:      f.IdleDays,
		Limit:         pgtype.Int4{Int32: limit, Valid: true},
		Offset:        pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountStockOnHand(c.Request.Context(), sqlcgen.CountStockOnHandParams{
		MerchantID:    f.MerchantID,
		Q:             f.Q,
		ItemID:        f.ItemID,
		LocationID:    f.LocationID,
		Source:        f.Source,
		Status:        f.Status,
		DrugClass:     f.DrugClass,
		FlagOot:       f.FlagOot,
		FlagHighAlert: f.FlagHighAlert,
		FlagLasa:      f.FlagLasa,
		Chip:          f.Chip,
		ChipDateEd30:  f.ChipDateEd30,
		ChipDateEdM1:  f.ChipDateEdM1,
		ChipDateEdM2:  f.ChipDateEdM2,
		IdleDays:      f.IdleDays,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Counts follow every non-chip filter but never the chip (review focus #3).
	buckets, err := q.CountStockOnHandBuckets(c.Request.Context(), sqlcgen.CountStockOnHandBucketsParams{
		MerchantID:    f.MerchantID,
		Q:             f.Q,
		ItemID:        f.ItemID,
		LocationID:    f.LocationID,
		Source:        f.Source,
		Status:        f.Status,
		DrugClass:     f.DrugClass,
		FlagOot:       f.FlagOot,
		FlagHighAlert: f.FlagHighAlert,
		FlagLasa:      f.FlagLasa,
		Ed30Date:      f.ChipDateEd30,
		EdM1Date:      f.ChipDateEdM1,
		EdM2Date:      f.ChipDateEdM2,
		IdleDays:      f.IdleDays,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out, outTotal := make([]gin.H, 0, len(rows)), new(big.Rat)
	for _, r := range rows {
		outTotal.Add(outTotal, ratFromString(numericExact(r.Value)))
		out = append(out, stockOnHandRowJSON(r, today))
	}
	outCount, errCount := q.CountStockLevelsOutOfStock(c.Request.Context(), merchantID)
	if errCount != nil {
		respondInternalError(c, errCount)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{
		"limit":       limit,
		"offset":      offset,
		"total":       total,
		"total_value": outTotal.FloatString(2),
		"counts": gin.H{
			"ed_30":     buckets.Ed30,
			"ed_m1":     buckets.EdM1,
			"ed_m2":     buckets.EdM2,
			"below_min": buckets.BelowMin,
			"idle":      buckets.Idle,
			"out":       outCount,
		},
	}})
}

// §4.6 stock card.

// stockCardRootJSON renders the shared card root (both shapes): the r4
// master-data keys on top of item_id / opening_balance / moves.
func stockCardRootJSON(itemID pgtype.UUID, item sqlcgen.InventoryItem, unitCode, locationName any, opening pgtype.Numeric, moves []gin.H) gin.H {
	return gin.H{
		"item_id":         itemID.String(),
		"item_code":       item.Code,
		"item_name":       item.Name,
		"unit_code":       unitCode,
		"location_name":   locationName,
		"drug_class":      textOrNil(item.DrugClass),
		"is_high_alert":   item.IsHighAlert,
		"is_lasa":         item.IsLasa,
		"opening_balance": numericExact(opening),
		"moves":           moves,
	}
}

// stockCardMoveJSON renders one card move with the r4 columns; balance is
// the running total (accumulated by the caller in move order).
func stockCardMoveJSON(m sqlcgen.ListStockCardMovesPagedRow, balance *big.Rat) gin.H {
	balance.Add(balance, ratFromString(numericExact(m.Quantity)))
	// COALESCE(p.full_name, u.username) arrives as "" when the move has no
	// author; counterpart_location_name is "" outside transfer pairs.
	var createdByName, counterpartName any
	if m.CreatedByName != "" {
		createdByName = m.CreatedByName
	}
	if m.CounterpartLocationName != "" {
		counterpartName = m.CounterpartLocationName
	}
	// doc_no (P3b Task 6 c): GR receipt_no / destruction destruction_no when
	// the move references one of them, null otherwise.
	var docNo any
	if m.DocNo != "" {
		docNo = m.DocNo
	}
	return gin.H{
		"id":                        m.ID.String(),
		"move_date":                 dateText(m.MoveDate),
		"created_at":                tsOrNil(m.CreatedAt),
		"move_type":                 m.MoveType,
		"location_id":               m.LocationID.String(),
		"location_name":             m.LocationName,
		"lot_id":                    m.LotID.String(),
		"batch_no":                  m.BatchNo,
		"expiry_date":               dateOrNil(m.ExpiryDate),
		"source":                    m.Source,
		"status":                    m.Status,
		"quantity":                  numericExact(m.Quantity),
		"unit_code":                 textOrNil(m.UnitCode),
		"unit_cost":                 numericExact(m.UnitCost),
		"ref_type":                  textOrNil(m.RefType),
		"ref_id":                    uuidOrNil(m.RefID),
		"reason":                    textOrNil(m.Reason),
		"created_by_name":           createdByName,
		"counterpart_location_name": counterpartName,
		"doc_no":                    docNo,
		"balance":                   balance.FloatString(3),
	}
}

// StockCardHandler godoc
// @Summary Stock card: opening balance plus moves with a running balance
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Param item_id query string true "Item UUID"
// @Param location_id query string false "Filter by location UUID"
// @Param source query string false "Balance source filter (envelope mode)"
// @Param date_from query string false "YYYY-MM-DD inclusive (envelope mode)"
// @Param date_to query string false "YYYY-MM-DD inclusive (envelope mode)"
// @Param from query string false "YYYY-MM-DD inclusive (legacy shape)"
// @Param to query string false "YYYY-MM-DD inclusive (legacy shape)"
// @Param limit query int false "Page size (envelope mode; fallback default 20)"
// @Param offset query int false "Page offset (envelope mode)"
// @Success 200 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Router /merchants/{id}/stock-card [get]
func StockCardHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	// item_id is required in both shapes; a missing or malformed value is
	// 400 INVALID_PARAM (plan 2026-12-05-gudang-p1a-api-list-stok Task 2 a).
	rawItem := c.Query("item_id")
	if rawItem == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return
	}
	itemID, okI := parseUUID(rawItem)
	if !okI {
		c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	item, err := q.GetInventoryItemByID(c.Request.Context(), itemID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	unitCode, errUnit := q.GetItemUnitCode(c.Request.Context(), itemID)
	if errUnit != nil {
		respondInternalError(c, errUnit)
		return
	}
	// Root location_name follows the location filter (null when unfiltered).
	var locationName any
	if c.Query("location_id") != "" {
		locID, okL := parseUUID(c.Query("location_id"))
		if !okL {
			c.JSON(http.StatusBadRequest, gin.H{"error": "INVALID_PARAM"})
			return
		}
		loc, errLoc := q.GetLocationByID(c.Request.Context(), locID)
		if errLoc != nil {
			respondInternalError(c, errLoc)
			return
		}
		locationName = loc.Name
	}
	// Dual-shape: no limit/offset → the legacy response, byte-compatible
	// (additive-only rollout; the new r4 keys are additive).
	if c.Query("limit") == "" && c.Query("offset") == "" {
		legacyCard(c, q, merchantID, itemID, item, textOrNil(unitCode), locationName)
		return
	}
	pagedCard(c, q, merchantID, itemID, item, textOrNil(unitCode), locationName)
}

// legacyCard serves the pre-r4 card shape (data object, empty meta) with the
// legacy from/to date params; stock_report_test.go asserts the old keys.
func legacyCard(c *gin.Context, q *sqlcgen.Queries, merchantID, itemID pgtype.UUID, item sqlcgen.InventoryItem, unitCode, locationName any) {
	locID, okL := optionalQueryUUID(c, "location_id")
	if !okL {
		return
	}
	fromDate, okF := optionalQueryDate(c, "from")
	if !okF {
		return
	}
	toDate, okT := optionalQueryDate(c, "to")
	if !okT {
		return
	}
	opening, err := q.SumStockCardOpening(c.Request.Context(), sqlcgen.SumStockCardOpeningParams{
		MerchantID: merchantID,
		ItemID:     itemID,
		LocationID: locID,
		FromDate:   fromDate,
		ToDate:     toDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moves, err := q.ListStockCardMoves(c.Request.Context(), sqlcgen.ListStockCardMovesParams{
		MerchantID: merchantID,
		ItemID:     itemID,
		LocationID: locID,
		FromDate:   fromDate,
		ToDate:     toDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	balance := ratFromString(numericExact(opening))
	out := make([]gin.H, 0, len(moves))
	for _, m := range moves {
		out = append(out, stockCardMoveJSON(sqlcgen.ListStockCardMovesPagedRow(m), balance))
	}
	c.JSON(http.StatusOK, gin.H{"data": stockCardRootJSON(itemID, item, unitCode, locationName, opening, out), "meta": gin.H{}})
}

// pagedCard serves the envelope mode: the same data object plus
// meta:{limit,offset,total} (total = jumlah gerakan terfilter); pagination
// applies to moves only and the opening balance stays un-paged.
func pagedCard(c *gin.Context, q *sqlcgen.Queries, merchantID, itemID pgtype.UUID, item sqlcgen.InventoryItem, unitCode, locationName any) {
	limit, offset := paginationParamsDefault(c, 20)
	locID, okL := optionalQueryUUID(c, "location_id")
	if !okL {
		return
	}
	fromDate, okF := optionalQueryDate(c, "date_from")
	if !okF {
		return
	}
	toDate, okT := optionalQueryDate(c, "date_to")
	if !okT {
		return
	}
	source := nargQueryText(c, "source")
	filters := sqlcgen.CountStockCardMovesParams{
		MerchantID: merchantID,
		ItemID:     itemID,
		LocationID: locID,
		FromDate:   fromDate,
		ToDate:     toDate,
		Source:     source,
	}
	opening, err := q.SumStockCardOpening(c.Request.Context(), sqlcgen.SumStockCardOpeningParams{
		MerchantID: merchantID,
		ItemID:     itemID,
		LocationID: locID,
		FromDate:   fromDate,
		ToDate:     toDate,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	moves, err := q.ListStockCardMovesPaged(c.Request.Context(), sqlcgen.ListStockCardMovesPagedParams{
		MerchantID: filters.MerchantID,
		ItemID:     filters.ItemID,
		LocationID: filters.LocationID,
		FromDate:   filters.FromDate,
		ToDate:     filters.ToDate,
		Source:     filters.Source,
		Limit:      pgtype.Int4{Int32: limit, Valid: true},
		Offset:     pgtype.Int4{Int32: offset, Valid: true},
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	total, err := q.CountStockCardMoves(c.Request.Context(), filters)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Running balance restarts from the opening balance on each page (contract
	// silent; page-order accumulation like the legacy shape).
	balance := ratFromString(numericExact(opening))
	out := make([]gin.H, 0, len(moves))
	for _, m := range moves {
		out = append(out, stockCardMoveJSON(m, balance))
	}
	c.JSON(http.StatusOK, gin.H{
		"data": stockCardRootJSON(itemID, item, unitCode, locationName, opening, out),
		"meta": gin.H{"limit": limit, "offset": offset, "total": total},
	})
}

// §4.6 near-expiry buckets.

// nearExpiryBucket is one ED-dekat group: quantity and rupiah value.
func nearExpiryBucket(quantity pgtype.Numeric, value *big.Rat) gin.H {
	return gin.H{
		"quantity": numericExact(quantity),
		"value":    value.FloatString(2),
	}
}

// StockNearExpiryHandler godoc
// @Summary Near-expiry buckets (expired, within setting 1 and 2 months)
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/stock/near-expiry [get]
func StockNearExpiryHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	// Buckets follow the merchant's day and its warehouse settings
	// (migration defaults 3 and 6 months when no setting row exists).
	m1, m2 := int16(3), int16(6)
	setting, err := q.GetMerchantNearExpiryMonths(c.Request.Context(), merchantID)
	if err == nil {
		m1, m2 = setting.NearExpiryMonths1, setting.NearExpiryMonths2
	} else if !errors.Is(err, pgx.ErrNoRows) {
		respondInternalError(c, err)
		return
	}
	loc, errLoc := merchantLocation(c.Request.Context(), q, merchantID)
	if errLoc != nil {
		respondInternalError(c, errLoc)
		return
	}
	// The merchant-local day comes from the transaction time (merchant_day.go),
	// not raw time.Now().
	today, errDay := txDayStart(c.Request.Context(), q, loc)
	if errDay != nil {
		respondInternalError(c, errDay)
		return
	}
	cut1 := today.AddDate(0, int(m1), 0)
	cut2 := today.AddDate(0, int(m2), 0)
	rows, err := q.ListNearExpiryTotals(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	expiredQty, in1Qty, in2Qty := pgtype.Numeric{}, pgtype.Numeric{}, pgtype.Numeric{}
	expiredVal, in1Val, in2Val := new(big.Rat), new(big.Rat), new(big.Rat)
	for _, r := range rows {
		ed := r.ExpiryDate.Time
		switch {
		case ed.Before(today):
			expiredQty = mustAddNumeric(expiredQty, r.Quantity)
			expiredVal.Add(expiredVal, ratFromString(numericExact(r.Value)))
		case !ed.After(cut1):
			in1Qty = mustAddNumeric(in1Qty, r.Quantity)
			in1Val.Add(in1Val, ratFromString(numericExact(r.Value)))
		case !ed.After(cut2):
			in2Qty = mustAddNumeric(in2Qty, r.Quantity)
			in2Val.Add(in2Val, ratFromString(numericExact(r.Value)))
		}
	}
	// Opened containers (spec 2026-10-20-inventory-17b §7.2 #1) are merged as
	// a SEPARATE bud_containers list: their contents still sit in the lot
	// balance above, so folding them into the buckets would double-count.
	budRows, errBud := q.ListNearExpiryBudContainers(c.Request.Context(), merchantID)
	if errBud != nil {
		respondInternalError(c, errBud)
		return
	}
	budContainers := make([]gin.H, 0, len(budRows))
	for _, r := range budRows {
		bud := r.BudAt.Time
		var bucket string
		switch {
		case bud.Before(today):
			bucket = "expired"
		case !bud.After(cut1):
			bucket = "within_1"
		case !bud.After(cut2):
			bucket = "within_2"
		default:
			continue // beyond every near-expiry window, like the lot buckets
		}
		budContainers = append(budContainers, gin.H{
			"container_id":       r.ID.String(),
			"item_name":          r.ItemName,
			"batch_no":           r.BatchNo,
			"remaining_base_qty": numericExact(r.RemainingBaseQty),
			"bud_at":             bud.Format(time.RFC3339),
			"bucket":             bucket,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"expired":        nearExpiryBucket(expiredQty, expiredVal),
		"within_1":       nearExpiryBucket(in1Qty, in1Val),
		"within_2":       nearExpiryBucket(in2Qty, in2Val),
		"bud_containers": budContainers,
	}, "meta": gin.H{}})
}

// mustAddNumeric sums two numerics rendered at quantity scale 3.
func mustAddNumeric(a, b pgtype.Numeric) pgtype.Numeric {
	sum := new(big.Rat).Add(ratFromString(numericExact(a)), ratFromString(numericExact(b)))
	var n pgtype.Numeric
	_ = n.Scan(sum.FloatString(3))
	return n
}

// §4.6 reorder suggestions.

// StockReorderHandler godoc
// @Summary Items below the location minimum with suggested order quantity
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Merchant UUID"
// @Success 200 {object} apiResponse
// @Router /merchants/{id}/stock/reorder [get]
func StockReorderHandler(c *gin.Context) {
	merchantID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermissionForMerchant(c, PermStockView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	rows, err := q.ListStockReorderRows(c.Request.Context(), merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		minMilli, errMin := numericToMilli(r.MinQty)
		availMilli, errAvail := numericToMilli(r.AvailableQty)
		if errMin != nil || errAvail != nil {
			respondInternalError(c, errMin)
			return
		}
		if availMilli >= minMilli {
			continue
		}
		suggested := new(big.Rat).Sub(
			ratFromString(numericExact(r.MaxQty)),
			ratFromString(numericExact(r.AvailableQty)))
		out = append(out, gin.H{
			"location_id": r.LocationID.String(),
			"item": gin.H{
				"id":   r.ItemID.String(),
				"code": r.ItemCode,
				"name": r.ItemName,
			},
			"min_qty":       numericExact(r.MinQty),
			"max_qty":       numericExact(r.MaxQty),
			"available_qty": numericExact(r.AvailableQty),
			"suggested":     suggested.FloatString(3),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "meta": gin.H{}})
}

// §5.2 #3 lot recall report (spec 2026-10-20-inventory-17b-procurement-
// special-cases): every remaining balance and the latest issue usages of one
// lot, company-wide.

// recallLotJSON renders the lot for the recall report (P3b Task 6 f): the
// lotJSON shape extended with the print keys item_code / item_name /
// unit_code / recalled_at. Do NOT widen lotJSON itself — other endpoints
// keep the narrow shape.
func recallLotJSON(l sqlcgen.GetLotWithItemByIDRow) gin.H {
	return gin.H{
		"id":          l.ID.String(),
		"batch_no":    l.BatchNo,
		"expiry_date": dateOrNil(l.ExpiryDate),
		"is_recalled": l.IsRecalled,
		"recall_note": textOrNil(l.RecallNote),
		"item_code":   l.ItemCode,
		"item_name":   l.ItemName,
		"unit_code":   textOrNil(l.UnitCode),
		"recalled_at": tsOrNil(l.RecalledAt),
	}
}

// RecallReportHandler godoc
// @Summary Lot recall report: lot, balances and issue usages across the company
// @Tags inventory
// @Produce json
// @Security BearerAuth
// @Param id path string true "Lot UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /lots/{id}/recall-report [get]
func RecallReportHandler(c *gin.Context) {
	lotID, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequireCompanyLevelPermission(c, PermStockView) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	lot, err := q.GetLotWithItemByID(c.Request.Context(), lotID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && lot.CompanyID != AuthCompanyID(c)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "lot not found"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// stock_balance / stock_move RLS pin rows to app.current_merchant_id, so the
	// company-wide scan re-pins the GUC per merchant of the company inside the
	// request transaction. Patient names never reach the application log — this
	// handler logs nothing. Merchants are paged until exhausted so the recall
	// report is never silently truncated.
	const merchantPage = 500
	var merchants []sqlcgen.CoreMerchant
	for offset := int32(0); ; offset += merchantPage {
		page, err := q.ListMerchantsByCompany(c.Request.Context(), sqlcgen.ListMerchantsByCompanyParams{
			CompanyID: AuthCompanyID(c), Limit: merchantPage, Offset: offset,
		})
		if err != nil {
			respondInternalError(c, err)
			return
		}
		merchants = append(merchants, page...)
		if len(page) < merchantPage {
			break
		}
	}
	balances := make([]gin.H, 0, len(merchants))
	usages := make([]gin.H, 0)
	seenBal := map[pgtype.UUID]bool{}
	seenUse := map[pgtype.UUID]bool{}
	tx := TxFromContext(c)
	for _, m := range merchants {
		if _, err := tx.Exec(c.Request.Context(),
			"SELECT set_config('app.current_merchant_id', $1, true)", m.ID.String()); err != nil {
			respondInternalError(c, err)
			return
		}
		bs, errB := q.ListRecallBalances(c.Request.Context(), sqlcgen.ListRecallBalancesParams{
			CompanyID: AuthCompanyID(c),
			LotID:     lotID,
		})
		if errB != nil {
			respondInternalError(c, errB)
			return
		}
		for _, b := range bs {
			if seenBal[b.ID] {
				continue // RLS already filtered; skip duplicated scan rows
			}
			seenBal[b.ID] = true
			balances = append(balances, gin.H{
				"merchant_id":   b.MerchantID.String(),
				"merchant_name": b.MerchantName,
				"location_id":   b.LocationID.String(),
				"location_name": b.LocationName,
				"status":        b.Status,
				"quantity":      numericExact(b.Quantity),
			})
		}
		us, errU := q.ListRecallUsages(c.Request.Context(), sqlcgen.ListRecallUsagesParams{
			CompanyID: AuthCompanyID(c),
			LotID:     lotID,
		})
		if errU != nil {
			respondInternalError(c, errU)
			return
		}
		for _, u := range us {
			if seenUse[u.ID] {
				continue
			}
			seenUse[u.ID] = true
			// created_by_name / patient_name arrive as "" when unknown /
			// when the move has no admission ref.
			var patientName, createdByName any
			if u.PatientName != "" {
				patientName = u.PatientName
			}
			if u.CreatedByName != "" {
				createdByName = u.CreatedByName
			}
			usages = append(usages, gin.H{
				"moved_at":        tsOrNil(u.MovedAt),
				"merchant_name":   u.MerchantName,
				"location_name":   u.LocationName,
				"move_type":       u.MoveType,
				"quantity":        numericExact(u.Quantity),
				"created_by_name": createdByName,
				"patient_name":    patientName,
			})
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"lot":      recallLotJSON(lot),
		"balances": balances,
		"usages":   usages,
	}, "meta": gin.H{}})
}
