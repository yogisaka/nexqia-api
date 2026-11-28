// internal/server/gizi_followup.go
// Worklist follow-up gizi lintas admission + bell summary + determinan strip
// + input WASH (plan 2026-11-27-gizi-stunting-g1-api Task 4, spec §6.2-§6.5).
// Read-model TANPA tabel baru: episode gizi AKTIF terakhir per person
// (membership §6.2) + resolver jatuh tempo 3 anchor + agregasi determinan
// (fungsi Task 2 nutrition_determinant.go). Semua handler jalan di tx
// ambient RunRequestTx; tanggal mengikuti zona merchant (merchant_day.go).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// giziFollowupComputed hasil resolve satu baris worklist: payload JSON +
// nilai terkomputasi untuk filter/urutan (level risiko, status, hari
// terlambat, jatuh tempo).
type giziFollowupComputed struct {
	item  gin.H
	level string
	hari  *int
	due   *time.Time
}

// giziWashValueSet value set kolom WASH (CHECK literal migration 000111) —
// divalidasi di handler supaya pelanggaran value set 400 (bukan 500 dari DB).
var (
	giziWashSumberAir = map[string]bool{
		"pipa": true, "kran_umum": true, "sumur_terlindungi": true,
		"mata_air_terlindungi": true, "sungai_mata_air_tak_terlindungi": true,
		"danau_kolam_tak_terlindungi": true, "air_hujan": true,
	}
	giziWashJamban    = map[string]bool{"sembarangan": true, "jamban_sendiri": true}
	giziWashPenampung = map[string]bool{
		"tangki_septik": true, "sistem_pengolahan": true, "cubluk": true, "dibuang_langsung": true,
	}
)

// giziDaysLate hari terlambat = txDay − jatuh tempo (integer ≥0; jatuh tempo
// hari ini → 0, belum jatuh tempo → 0 — spec §6.2).
func giziDaysLate(txDay, due time.Time) int {
	d := int(txDay.Sub(due).Hours() / 24)
	if d < 0 {
		return 0
	}
	return d
}

// giziMonthsOn usia bulan = floor(hari / 30.4375) (konvensi gizi_care.go);
// birth_date kosong / masa depan → nil.
func giziMonthsOn(birth pgtype.Date, txDay time.Time) any {
	if !birth.Valid {
		return nil
	}
	days := int(txDay.Sub(birth.Time).Hours() / 24)
	if days <= 0 {
		return nil
	}
	return int(math.Floor(float64(days) / 30.4375))
}

// giziResolveFollowupRow resolve satu baris worklist (spec §6.2): level
// risiko (risk engine; risk_override efektif bila diisi), determinan chip,
// rule follow-up, lalu jatuh tempo + status per anchor:
//   - bumil (rule anchor 'anc') → next_visit_date ANC terakhir episode
//     kehamilan aktif; NULL/tanpa episode → belum_dijadwalkan; tanggal
//     lampau → terlambat, hari ini → menunggu, depan → ikut_anc;
//   - admission inpatient → form asuhan_gizi terbaru sections.me_reassessment
//     (mapping literal: ranap_h3 = admission_at+3 hari, ranap_h7 = +7 hari,
//     saat_pulang = discharge_at (NULL → menunggu), kondisi_berubah →
//     menunggu, tanpa form → menunggu); anchor terpilih = yang TERAWAL;
//   - non-inpatient → admission_at episode + interval_days rule.
func giziResolveFollowupRow(ctx context.Context, c *gin.Context, q *sqlcgen.Queries, loc *time.Location, txDay time.Time, r sqlcgen.ListGiziFollowupRowsRow) (giziFollowupComputed, error) {
	var out giziFollowupComputed

	// Level dari risk engine dengan txDay hari transaksi worklist (RENDAH #9
	// — sama dengan txDay resolver, bukan time.Now() engine).
	risk, _, err := evaluateGiziRiskTx(ctx, q, r.PersonID, r.AdmissionID, r.Profile, txDay)
	if err != nil {
		return out, err
	}
	level, _ := risk["level"].(string)
	if r.RiskOverride.Valid { // override efektif = level yang dipakai FE badge
		level = r.RiskOverride.String
	}
	out.level = level

	rule, err := q.GetNutritionFollowupRule(ctx, sqlcgen.GetNutritionFollowupRuleParams{
		Profile: r.Profile, RiskLevel: level,
	})
	if err != nil {
		return out, err
	}

	admissionAt := r.AdmissionAt.Time
	anchor := rule.Anchor
	var due *time.Time
	status := ""
	switch {
	case rule.Anchor == "anc": // bumil — ikut jadwal ANC
		kebEp, err := giziActiveCareEpisodeByKind(c, r.PersonID, "kehamilan")
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return out, err
		default:
			v, err := q.GetLatestAncVisit(ctx, kebEp.ID)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
			case err != nil:
				return out, err
			default:
				if v.NextVisitDate.Valid {
					d := localDayStart(v.NextVisitDate.Time, loc)
					due = &d
				}
			}
		}
		if due == nil {
			status = "belum_dijadwalkan"
		} else {
			// RAW tanpa clamp: jatuh tempo depan → ikut_anc (giziDaysLate
			// meng-clamp ≥0 sehingga cabang ikut_anc butuh selisih mentah).
			days := int(txDay.Sub(*due).Hours() / 24)
			switch {
			case days > 0:
				status = "terlambat"
			case days == 0:
				status = "menunggu"
			default:
				status = "ikut_anc"
			}
		}
	case r.AdmissionType == "inpatient": // anchor me_reassessment
		anchor = "me_reassessment"
		forms, err := q.ListAsuhanGiziByAdmission(ctx, r.AdmissionID)
		if err != nil {
			return out, err
		}
		var opts []string
		if len(forms) > 0 {
			var fd struct {
				Sections map[string]json.RawMessage `json:"sections"`
			}
			if json.Unmarshal(forms[0].FormData, &fd) == nil {
				if raw, ok := fd.Sections["me_reassessment"]; ok {
					_ = json.Unmarshal(raw, &opts)
				}
			}
		}
		for _, opt := range opts { // kandidat TERAWAL menang
			var cand *time.Time
			switch opt {
			case "ranap_h3":
				d := admissionAt.AddDate(0, 0, 3)
				cand = &d
			case "ranap_h7":
				d := admissionAt.AddDate(0, 0, 7)
				cand = &d
			case "saat_pulang":
				if r.DischargeAt.Valid {
					d := r.DischargeAt.Time
					cand = &d
				}
			default: // kondisi_berubah / nilai lain → monitoring manual
			}
			if cand != nil && (due == nil || cand.Before(*due)) {
				due = cand
			}
		}
		if due == nil {
			status = "menunggu"
		} else {
			d := localDayStart(*due, loc)
			due = &d
			if giziDaysLate(txDay, d) > 0 {
				status = "terlambat"
			} else {
				status = "menunggu"
			}
		}
	default: // interval
		d := localDayStart(admissionAt.AddDate(0, 0, int(rule.IntervalDays.Int32)), loc)
		due = &d
		if giziDaysLate(txDay, d) > 0 {
			status = "terlambat"
		} else {
			status = "menunggu"
		}
	}
	out.due = due
	if due != nil {
		h := giziDaysLate(txDay, *due)
		out.hari = &h
	}

	// Siklus (cycle): null bila tanpa care_episode; kunjungan_count = ANC
	// visit untuk cycle kehamilan, jumlah admission person untuk cycle gizi.
	var cycle any
	if r.CycleID.Valid {
		count := 0
		if r.CycleKind.String == "kehamilan" {
			visits, err := q.ListAncVisitsByEpisode(ctx, r.CycleID)
			if err != nil {
				return out, err
			}
			count = len(visits)
		} else {
			n, errK := q.CountKunjunganByPerson(ctx, r.PersonID)
			if errK != nil {
				return out, errK
			}
			count = int(n)
		}
		cycle = gin.H{
			"id":              uuidJSON(r.CycleID),
			"kind":            r.CycleKind.String,
			"ordinal_no":      r.OrdinalNo,
			"started_at":      r.CycleStartedAt.Time.In(loc).Format("2006-01-02"),
			"kunjungan_count": count,
		}
	}

	// Determinan chip §6.2 (domain tanpa data TIDAK masuk array; wash +
	// sos_ek placeholder TETAP tampil).
	flags, err := giziDeterminantFlags(ctx, q, sqlcgen.CorePerson{
		ID: r.PersonID, CompanyID: r.PersonCompanyID, BirthDate: r.BirthDate,
		Gender: r.Gender, EducationConceptID: r.EducationConceptID,
	}, txDay)
	if err != nil {
		return out, err
	}
	chips := []gin.H{}
	switch {
	case flags.InfeksiAktif != "":
		chips = append(chips, gin.H{"domain": "infeksi", "status": "aktif",
			"label": "Infeksi: " + flags.InfeksiAktif + " aktif"})
	case flags.InfeksiRiwayat:
		chips = append(chips, gin.H{"domain": "infeksi", "status": "riwayat",
			"label": "Infeksi riwayat"})
	}
	if r.Profile == "balita" || r.Profile == "anak" {
		switch {
		case flags.ImunisasiTertunda:
			chips = append(chips, gin.H{"domain": "imunisasi", "status": "tertunda", "label": "Imunisasi tertunda"})
		case flags.ImunisasiKosong: // temuan #3: riwayat kosong = belum diisi
			chips = append(chips, gin.H{"domain": "imunisasi", "status": "belum_diisi", "label": "Imunisasi: belum diisi"})
		default:
			chips = append(chips, gin.H{"domain": "imunisasi", "status": "lengkap", "label": "Imunisasi lengkap"})
		}
	}
	washLabels := map[string]string{
		"buruk": "WASH buruk", "cukup": "WASH cukup", "baik": "WASH baik", "belum_diisi": "WASH belum diisi",
	}
	chips = append(chips, gin.H{"domain": "wash", "status": flags.WashStatus, "label": washLabels[flags.WashStatus]})

	// Sos-ek: pendidikan = display konsep education person; penjamin = nama
	// payer admission TERAKHIR person (temuan #2 — bukan admission baris
	// episode; NULL → 'umum' = rentan, tanpa admission → belum diisi).
	pendidikan := ""
	if r.EducationConceptID.Valid {
		if disp, err := q.GetConceptDisplayByID(ctx, r.EducationConceptID); err == nil && disp != "" {
			pendidikan = disp
		}
	}
	payerID, payerFound, errPayer := giziLatestAdmissionPayerID(ctx, q, r.PersonID)
	if errPayer != nil {
		return out, errPayer
	}
	var payerName string
	if payerFound && payerID.Valid {
		if payer, err := q.GetPayerByID(ctx, payerID); err == nil {
			payerName = payer.Name
		}
	}
	sosStatus, sosLabel := "belum_diisi", "Sos-ek: —"
	switch {
	case flags.SosEkRentan:
		sosStatus, sosLabel = "rentan", "Sos-ek: umum"
		if pendidikan != "" {
			sosLabel += " · " + pendidikan
		}
	case payerFound && payerID.Valid:
		sosStatus, sosLabel = "tercatat", "Sos-ek: "+payerName
		if pendidikan != "" {
			sosLabel += " · " + pendidikan
		}
	}
	chips = append(chips, gin.H{"domain": "sos_ek", "status": sosStatus, "label": sosLabel})

	// Tanggal respons = YYYY-MM-DD zona merchant (pgx mengembalikan
	// timestamptz dengan lokasi UTC — render selalu via .In(loc)).
	var kunjunganTerakhir any
	if r.KunjunganTerakhir.Valid {
		kunjunganTerakhir = r.KunjunganTerakhir.Time.In(loc).Format("2006-01-02")
	}
	var jatuhTempo any
	if due != nil {
		jatuhTempo = due.In(loc).Format("2006-01-02")
	}
	var hariLate any
	if out.hari != nil {
		hariLate = *out.hari
	}
	out.item = gin.H{
		"person_id":            uuidJSON(r.PersonID),
		"person_name":          r.FullName,
		"rm":                   textJSON(r.MedicalRecordNo),
		"usia_bulan":           giziMonthsOn(r.BirthDate, txDay),
		"profile":              r.Profile,
		"cycle":                cycle,
		"risk":                 gin.H{"level": level},
		"determinan":           chips,
		"kunjungan_terakhir":   kunjunganTerakhir,
		"jatuh_tempo":          jatuhTempo,
		"anchor":               anchor,
		"hari_terlambat":       hariLate,
		"status":               status,
		"episode_admission_id": uuidJSON(r.AdmissionID),
	}
	return out, nil
}

// giziFollowupDayStarts resolve merchant location + txDayStart (zona merchant,
// jebakan profil — BUKAN time.Now() mentah).
func giziFollowupDayStarts(ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID) (*time.Location, time.Time, error) {
	loc, err := merchantLocation(ctx, q, merchantID)
	if err != nil {
		loc, _ = time.LoadLocation(defaultMerchantTimezone)
	}
	txDay, err := txDayStart(ctx, q, loc)
	if err != nil {
		return nil, time.Time{}, err
	}
	return loc, txDay, nil
}

// Cache resolve worklist per merchant (plan 2026-11-28-gizi-stunting-g1-
// review-fixes Task 2 revisi — kontrak disetujui user 2026-11-28): array
// resolve PENUH (pra-filter/paginasi) di-cache TTL 60 detik in-process,
// SATU sumber untuk handler worklist + summary. LRU sederhana ±32 merchant,
// guard mutex (handler gin concurrent). Entri stale ≤60s diterima kontrak;
// perubahan baris mentah ListGiziFollowupRows membatalkan lebih awal via
// fingerprint (count + admission + started_at + admission_at + discharge_at
// + admission_type + risk_override).
type giziFollowupCacheEntry struct {
	fingerprint uint64
	computed    []giziFollowupComputed
	at          time.Time
}

const (
	giziFollowupCacheTTL = 60 * time.Second
	giziFollowupCacheMax = 32
)

var (
	giziFollowupCacheMu    sync.Mutex
	giziFollowupCacheData  = map[pgtype.UUID]*giziFollowupCacheEntry{}
	giziFollowupCacheOrder []pgtype.UUID // LRU: ujung akhir = paling baru
)

// ResetGiziFollowupCacheForTest kosongkan cache — jalur test integration
// (diekspor: dipanggil dari package server_test; test existing tidak perlu
// memanggilnya karena merchant unik per test + fingerprint membatalkan saat
// baris berubah).
func ResetGiziFollowupCacheForTest() {
	giziFollowupCacheMu.Lock()
	giziFollowupCacheData = map[pgtype.UUID]*giziFollowupCacheEntry{}
	giziFollowupCacheOrder = nil
	giziFollowupCacheMu.Unlock()
}

// giziFollowupFingerprint sidik jari murah baris mentah (tanpa resolve).
func giziFollowupFingerprint(rows []sqlcgen.ListGiziFollowupRowsRow) uint64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "n=%d;", len(rows))
	for _, r := range rows {
		fmt.Fprintf(h, "%s|%d|%d|%d|%s|%s;",
			r.AdmissionID, r.StartedAt.Time.Unix(), r.AdmissionAt.Time.Unix(),
			r.DischargeAt.Time.Unix(), r.AdmissionType, r.RiskOverride.String)
	}
	return h.Sum64()
}

// giziFollowupComputedAll resolve penuh array worklist merchant (query TANPA
// filter SQL) dengan cache per merchantID. Slice hasil DIBAGIKAN antar
// request — pemanggil DILARANG memutasi elemennya (filter/paginasi pakai
// slice baru). Resolve memakai txDay hari transaksi pemanggil (RENDAH #9).
func giziFollowupComputedAll(ctx context.Context, c *gin.Context, q *sqlcgen.Queries, loc *time.Location, txDay time.Time, merchantID pgtype.UUID) ([]giziFollowupComputed, error) {
	rows, err := q.ListGiziFollowupRows(ctx, sqlcgen.ListGiziFollowupRowsParams{})
	if err != nil {
		return nil, err
	}
	fp := giziFollowupFingerprint(rows)
	now := time.Now()
	giziFollowupCacheMu.Lock()
	if e, ok := giziFollowupCacheData[merchantID]; ok && e.fingerprint == fp && now.Sub(e.at) < giziFollowupCacheTTL {
		out := e.computed
		for i, id := range giziFollowupCacheOrder {
			if id == merchantID {
				giziFollowupCacheOrder = append(giziFollowupCacheOrder[:i], giziFollowupCacheOrder[i+1:]...)
				break
			}
		}
		giziFollowupCacheOrder = append(giziFollowupCacheOrder, merchantID)
		giziFollowupCacheMu.Unlock()
		return out, nil
	}
	giziFollowupCacheMu.Unlock()
	computed := make([]giziFollowupComputed, 0, len(rows))
	for _, r := range rows {
		item, err := giziResolveFollowupRow(ctx, c, q, loc, txDay, r)
		if err != nil {
			return nil, err
		}
		computed = append(computed, item)
	}
	giziFollowupCacheMu.Lock()
	giziFollowupCacheData[merchantID] = &giziFollowupCacheEntry{fingerprint: fp, computed: computed, at: now}
	for i, id := range giziFollowupCacheOrder {
		if id == merchantID {
			giziFollowupCacheOrder = append(giziFollowupCacheOrder[:i], giziFollowupCacheOrder[i+1:]...)
			break
		}
	}
	giziFollowupCacheOrder = append(giziFollowupCacheOrder, merchantID)
	for len(giziFollowupCacheOrder) > giziFollowupCacheMax {
		evict := giziFollowupCacheOrder[0]
		giziFollowupCacheOrder = giziFollowupCacheOrder[1:]
		delete(giziFollowupCacheData, evict)
	}
	giziFollowupCacheMu.Unlock()
	return computed, nil
}

// ListGiziNutritionFollowupHandler godoc
// @Summary Worklist follow-up gizi lintas admission (G1, spec §6.2)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param person_id query string false "Person UUID (fetch per-person badge)"
// @Param q query string false "Nama / RM ilike"
// @Param profile query string false "Profil gizi"
// @Param risk query string false "tinggi|sedang|rendah"
// @Param late query string false "semua|terlambat|late14|menunggu"
// @Success 200 {object} apiResponse
// @Router /clinical/nutrition-followup [get]
func ListGiziNutritionFollowupHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	var personID pgtype.UUID
	if v := c.Query("person_id"); v != "" {
		id, okID := parseUUID(v)
		if !okID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid person_id"})
			return
		}
		personID = id
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	loc, txDay, err := giziFollowupDayStarts(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	limit, offset := paginationParamsDefault(c, 20)
	// Resolve penuh via cache per merchant (kontrak revisi Task 2): SATU
	// sumber worklist + summary; filter person_id/q/profile lama-SQL kini
	// dievaluasi di Go atas array ter-cache (hasil identik).
	computed, err := giziFollowupComputedAll(ctx, c, q, loc, txDay, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Filter SQL-lama (person_id/q/profile) + terkomputasi (late/risk).
	// Slice BARU — computed dibagikan antar request, jangan mutasi.
	qf := strings.ToLower(c.Query("q"))
	pf := c.Query("profile")
	filtered := make([]giziFollowupComputed, 0, len(computed))
	for _, it := range computed {
		if personID.Valid && it.item["person_id"] != personID.String() {
			continue
		}
		if qf != "" {
			name, _ := it.item["person_name"].(string)
			rm, _ := it.item["rm"].(string)
			if !strings.Contains(strings.ToLower(name), qf) && !strings.Contains(strings.ToLower(rm), qf) {
				continue
			}
		}
		if pf != "" && it.item["profile"] != pf {
			continue
		}
		status, _ := it.item["status"].(string)
		switch c.Query("late") {
		case "terlambat":
			if status != "terlambat" {
				continue
			}
		case "late14":
			if it.hari == nil || *it.hari < 14 {
				continue
			}
		case "menunggu":
			if status != "menunggu" {
				continue
			}
		}
		if v := c.Query("risk"); v != "" && it.level != v {
			continue
		}
		filtered = append(filtered, it)
	}
	// Urutan kontrak: hari_terlambat DESC NULLS LAST, jatuh_tempo ASC.
	sort.SliceStable(filtered, func(i, j int) bool {
		ib, jb := filtered[i].hari != nil, filtered[j].hari != nil
		if ib != jb {
			return ib // non-null dulu (NULLS LAST)
		}
		if ib && *filtered[i].hari != *filtered[j].hari {
			return *filtered[i].hari > *filtered[j].hari
		}
		if filtered[i].due != nil && filtered[j].due != nil && !filtered[i].due.Equal(*filtered[j].due) {
			return filtered[i].due.Before(*filtered[j].due)
		}
		return false
	})
	total := len(filtered)
	off := int(offset)
	if off > total {
		off = total
	}
	end := off + int(limit)
	if end > total {
		end = total
	}
	items := make([]gin.H, 0, end-off)
	for _, it := range filtered[off:end] {
		items = append(items, it.item)
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "meta": gin.H{"limit": limit, "offset": offset, "total": total}})
}

// GetGiziNutritionFollowupSummaryHandler godoc
// @Summary Bell count follow-up gizi (G1, spec §6.3)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Router /clinical/nutrition-followup/summary [get]
func GetGiziNutritionFollowupSummaryHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	loc, txDay, err := giziFollowupDayStarts(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Resolve penuh via cache per merchant — SATU sumber dengan worklist.
	computed, err := giziFollowupComputedAll(ctx, c, q, loc, txDay, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	late14 := 0
	for _, it := range computed {
		if it.hari != nil && *it.hari >= 14 {
			late14++
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"total": len(computed), "late_14plus": late14,
	}, "meta": gin.H{}})
}

// ListGiziNutritionDeterminantsHandler godoc
// @Summary Determinan strip per person (G1, spec §6.4)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param person_id query string true "Person UUID"
// @Success 200 {object} apiResponse
// @Router /clinical/nutrition-determinants [get]
func ListGiziNutritionDeterminantsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	personID, okID := parseUUID(c.Query("person_id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid person_id"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	loc, txDay, err := giziFollowupDayStarts(ctx, q, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	person, err := q.GetPersonByID(ctx, personID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "person tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	flags, err := giziDeterminantFlags(ctx, q, person, txDay)
	if err != nil {
		respondInternalError(c, err)
		return
	}

	// Infeksi — label STRIP §6.4 (lebih kaya dari chip worklist): baris A/B
	// terbaru menentukan status (loop sama dengan giziDeterminantFlags).
	dxRows, err := q.ListRecentDiagnosesByPerson(ctx, personID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	infeksiStatus, infeksiLabel := "belum_diisi", "tidak ada diagnosis infeksi tercatat"
	for _, r := range dxRows {
		code := r.PrimaryCode
		if code == "" || (code[0] != 'A' && code[0] != 'B') {
			continue
		}
		at := r.AdmissionAt.Time
		switch {
		case !at.Before(txDay.AddDate(0, 0, -30)):
			infeksiStatus = "aktif"
			infeksiLabel = "Aktif: " + r.PrimaryDisplay
		case !at.Before(txDay.AddDate(-1, 0, 0)):
			infeksiStatus = "riwayat"
			infeksiLabel = "Riwayat " + r.PrimaryDisplay + " (" + at.In(loc).Format("Jan 2006") + ")"
		}
		break
	}

	// Imunisasi — gate profil (temuan #4): domain imunisasi HANYA bila episode
	// gizi AKTIF terakhir person = balita/anak; bumil/dewasa → domain tidak
	// muncul di strip. Riwayat kosong → belum_diisi "Belum diisi" (temuan #3).
	imunProfile := ""
	imunStatus, imunLabel := "belum_diisi", "Belum diisi"
	epRows, err := q.ListNutritionEpisodesByPerson(ctx, personID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	for _, e := range epRows {
		if e.Status == "active" {
			imunProfile = e.Profile
			break // started_at DESC (query existing)
		}
	}
	if imunProfile == "balita" || imunProfile == "anak" {
		usia := giziMonthsOn(person.BirthDate, txDay)
		switch {
		case usia == nil: // guard nil: tanpa DOB valid → Belum diisi, bukan "<nil> bln"
			imunStatus, imunLabel = "belum_diisi", "Belum diisi"
		case flags.ImunisasiTertunda:
			imunStatus = "tertunda"
			imunLabel = fmt.Sprintf("Tertunda usia %v bln", usia)
		case flags.ImunisasiKosong:
			imunStatus = "belum_diisi"
			imunLabel = "Belum diisi"
		default:
			imunStatus = "lengkap"
			imunLabel = fmt.Sprintf("Lengkap usia %v bln", usia)
		}
	}

	// WASH — status + diisi_pada (recorded_at) dari baris context.
	washStatus, washLabel := flags.WashStatus, "Belum diisi"
	var diisiPada any
	wctx, err := q.GetPersonEnvironmentContextByPerson(ctx, sqlcgen.GetPersonEnvironmentContextByPersonParams{
		CompanyID: person.CompanyID, PersonID: personID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		respondInternalError(c, err)
		return
	default:
		diisiPada = wctx.RecordedAt.Time.In(loc).Format("2006-01-02")
		prefix := map[string]string{"buruk": "Buruk", "cukup": "Cukup", "baik": "Baik"}[washStatus]
		if prefix != "" {
			washLabel = prefix + " · diisi " + wctx.RecordedAt.Time.In(loc).Format("02 Jan 2006")
		}
	}

	// Sos-ek — 3 field mentah (FE render chip), TANPA label gabungan.
	// Penjamin dari admission TERAKHIR person (temuan #2) — bukan admission
	// baris-diagnosis teratas; tanpa admission → penjamin null.
	payerID, payerFound, errPayer := giziLatestAdmissionPayerID(ctx, q, personID)
	if errPayer != nil {
		respondInternalError(c, errPayer)
		return
	}
	var penjamin any
	if payerFound {
		if payerID.Valid {
			if payer, errP := q.GetPayerByID(ctx, payerID); errP == nil {
				penjamin = payer.Name
			}
		} else {
			penjamin = "umum"
		}
	}
	var pendidikan any
	if person.EducationConceptID.Valid {
		if disp, errD := q.GetConceptDisplayByID(ctx, person.EducationConceptID); errD == nil && disp != "" {
			pendidikan = disp
		}
	}
	// Pekerjaan (temuan #1): display konsep job person — mekanisme PERSIS
	// pendidikan (GetConceptDisplayByID); tanpa job_concept_id → null.
	var pekerjaan any
	if person.JobConceptID.Valid {
		if disp, errJ := q.GetConceptDisplayByID(ctx, person.JobConceptID); errJ == nil && disp != "" {
			pekerjaan = disp
		}
	}
	data := gin.H{
		"infeksi": gin.H{
			"status": infeksiStatus, "label": infeksiLabel,
			"sumber": "riwayat diagnosis pasien (tanpa input baru)",
		},
		"wash": gin.H{
			"status": washStatus, "label": washLabel, "diisi_pada": diisiPada,
			"sumber": "Buku KIA 2024 — Kesehatan Lingkungan",
		},
		"sos_ek": gin.H{
			"penjamin": penjamin, "pendidikan": pendidikan, "pekerjaan": pekerjaan,
			"sumber": "data administrasi pasien (tanpa input baru)",
		},
	}
	if imunProfile == "balita" || imunProfile == "anak" { // gate profil #4
		data["imunisasi"] = gin.H{
			"status": imunStatus, "label": imunLabel,
			"sumber": "catatan imunisasi pasien",
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

// createPersonEnvironmentContextRequest body WASH (field persis kolom
// clinical.person_environment_context migration 000111; pointer = deteksi
// field hilang — semua NOT NULL wajib).
type createPersonEnvironmentContextRequest struct {
	PersonID               string  `json:"person_id" binding:"required"`
	SumberAirMinum         *string `json:"sumber_air_minum"`
	Jamban                 *string `json:"jamban"`
	JambanPenampung        *string `json:"jamban_penampung"`
	KlosetAntiVektor       *bool   `json:"kloset_anti_vektor"`
	OlahAirRebus           *bool   `json:"olah_air_rebus"`
	OlahAirEndapSaring     *bool   `json:"olah_air_endap_saring"`
	OlahAirWadahAman       *bool   `json:"olah_air_wadah_aman"`
	CtpsTempat             *bool   `json:"ctps_tempat"`
	CtpsAirMengalir        *bool   `json:"ctps_air_mengalir"`
	CtpsSabun              *bool   `json:"ctps_sabun"`
	SampahTidakSerakan     *bool   `json:"sampah_tidak_serakan"`
	SampahTempatTertutup   *bool   `json:"sampah_tempat_tertutup"`
	SampahPilah            *bool   `json:"sampah_pilah"`
	SampahTidakBakar       *bool   `json:"sampah_tidak_bakar"`
	SampahTidakBuangSungai *bool   `json:"sampah_tidak_buang_sungai"`
	LimbahTidakGenangan    *bool   `json:"limbah_tidak_genangan"`
	LimbahSaluranKedap     *bool   `json:"limbah_saluran_kedap"`
	LimbahSumurResapan     *bool   `json:"limbah_sumur_resapan"`
	SourceRef              *string `json:"source_ref"`
}

// giziWashFieldError respons 400 kontrak spec §6.5.
func giziWashFieldError(c *gin.Context, field string) {
	c.JSON(http.StatusBadRequest, gin.H{"error": "invalid value for field '" + field + "'"})
}

// CreatePersonEnvironmentContextHandler godoc
// @Summary Input konteks lingkungan (WASH) sekali isi (G1, spec §6.5)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body createPersonEnvironmentContextRequest true "Jawaban WASH"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /clinical/person-environment-context [post]
func CreatePersonEnvironmentContextHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalNutritionWrite, merchantID) {
		return
	}
	var req createPersonEnvironmentContextRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	personID, okID := parseUUID(req.PersonID)
	if !okID {
		giziWashFieldError(c, "person_id")
		return
	}
	// Validasi NOT NULL + value set CHECK 000111 (400 sebelum menyentuh DB).
	if req.SumberAirMinum == nil || !giziWashSumberAir[*req.SumberAirMinum] {
		giziWashFieldError(c, "sumber_air_minum")
		return
	}
	if req.Jamban == nil || !giziWashJamban[*req.Jamban] {
		giziWashFieldError(c, "jamban")
		return
	}
	if req.Jamban != nil && *req.Jamban == "jamban_sendiri" &&
		(req.JambanPenampung == nil || !giziWashPenampung[*req.JambanPenampung]) {
		giziWashFieldError(c, "jamban_penampung")
		return
	}
	for _, b := range []struct {
		name string
		val  *bool
	}{
		{"kloset_anti_vektor", req.KlosetAntiVektor},
		{"olah_air_rebus", req.OlahAirRebus},
		{"olah_air_endap_saring", req.OlahAirEndapSaring},
		{"olah_air_wadah_aman", req.OlahAirWadahAman},
		{"ctps_tempat", req.CtpsTempat},
		{"ctps_air_mengalir", req.CtpsAirMengalir},
		{"ctps_sabun", req.CtpsSabun},
		{"sampah_tidak_serakan", req.SampahTidakSerakan},
		{"sampah_tempat_tertutup", req.SampahTempatTertutup},
		{"sampah_pilah", req.SampahPilah},
		{"sampah_tidak_bakar", req.SampahTidakBakar},
		{"sampah_tidak_buang_sungai", req.SampahTidakBuangSungai},
		{"limbah_tidak_genangan", req.LimbahTidakGenangan},
		{"limbah_saluran_kedap", req.LimbahSaluranKedap},
		{"limbah_sumur_resapan", req.LimbahSumurResapan},
	} {
		if b.val == nil {
			giziWashFieldError(c, b.name)
			return
		}
	}
	sourceRef := "manual"
	if req.SourceRef != nil && *req.SourceRef != "" {
		sourceRef = *req.SourceRef
	}
	jambanPenampung := pgtype.Text{}
	if req.JambanPenampung != nil {
		jambanPenampung = pgtype.Text{String: *req.JambanPenampung, Valid: true}
	}
	q := sqlcgen.New(TxFromContext(c))
	// Sekali isi (UNIQUE company+person, D-G1-03): 23505 → 409 kontrak.
	err := q.CreatePersonEnvironmentContext(c.Request.Context(), sqlcgen.CreatePersonEnvironmentContextParams{
		CompanyID: AuthCompanyID(c), PersonID: personID,
		SumberAirMinum: *req.SumberAirMinum, Jamban: *req.Jamban,
		JambanPenampung:  jambanPenampung,
		KlosetAntiVektor: *req.KlosetAntiVektor,
		OlahAirRebus:     *req.OlahAirRebus, OlahAirEndapSaring: *req.OlahAirEndapSaring,
		OlahAirWadahAman: *req.OlahAirWadahAman,
		CtpsTempat:       *req.CtpsTempat, CtpsAirMengalir: *req.CtpsAirMengalir, CtpsSabun: *req.CtpsSabun,
		SampahTidakSerakan: *req.SampahTidakSerakan, SampahTempatTertutup: *req.SampahTempatTertutup,
		SampahPilah: *req.SampahPilah, SampahTidakBakar: *req.SampahTidakBakar,
		SampahTidakBuangSungai: *req.SampahTidakBuangSungai,
		LimbahTidakGenangan:    *req.LimbahTidakGenangan, LimbahSaluranKedap: *req.LimbahSaluranKedap,
		LimbahSumurResapan: *req.LimbahSumurResapan,
		SourceRef:          sourceRef, RecordedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
		RecordedBy: AuthUserID(c),
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		c.JSON(http.StatusConflict, gin.H{"error": "kondisi lingkungan sudah tercatat"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"person_id": personID.String()}, "meta": gin.H{}})
}
