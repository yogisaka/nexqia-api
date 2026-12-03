// internal/server/gizi_indicator_cache.go
// Gizi-Stunting G3 (spec 2026-12-02 §5.4): cache in-proc payload indikator
// per merchant, TTL 60 detik, LRU ±32 merchant — pola PERSIS
// gizi_followup.go:362-388 (plan G1 review-fixes). Kunci invalidasi dini =
// fingerprint FNV(filter + view + max timestamp & count sumber
// GiziIndicatorFingerprint).
package server

import (
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

type giziIndicatorCacheEntry struct {
	fingerprint uint64
	payload     any
	at          time.Time
}

const (
	giziIndicatorCacheTTL = 60 * time.Second
	giziIndicatorCacheMax = 32
)

var (
	giziIndicatorCacheMu    sync.Mutex
	giziIndicatorCacheData  = map[pgtype.UUID]*giziIndicatorCacheEntry{}
	giziIndicatorCacheOrder []pgtype.UUID // LRU: ujung akhir = paling baru
)

// ResetGiziIndicatorCacheForTest kosongkan cache — jalur test integration
// (diekspor; pola ResetGiziFollowupCacheForTest).
func ResetGiziIndicatorCacheForTest() {
	giziIndicatorCacheMu.Lock()
	giziIndicatorCacheData = map[pgtype.UUID]*giziIndicatorCacheEntry{}
	giziIndicatorCacheOrder = nil
	giziIndicatorCacheMu.Unlock()
}

// giziIndicatorCacheGet ambil payload masih hidup (fingerprint + TTL cocok);
// hit LRU pemakaian ulang.
func giziIndicatorCacheGet(merchantID pgtype.UUID, fp uint64) (any, bool) {
	now := time.Now()
	giziIndicatorCacheMu.Lock()
	defer giziIndicatorCacheMu.Unlock()
	e, ok := giziIndicatorCacheData[merchantID]
	if !ok || e.fingerprint != fp || now.Sub(e.at) >= giziIndicatorCacheTTL {
		return nil, false
	}
	for i, id := range giziIndicatorCacheOrder {
		if id == merchantID {
			giziIndicatorCacheOrder = append(giziIndicatorCacheOrder[:i], giziIndicatorCacheOrder[i+1:]...)
			break
		}
	}
	giziIndicatorCacheOrder = append(giziIndicatorCacheOrder, merchantID)
	return e.payload, true
}

// giziIndicatorCachePut simpan payload + evict LRU melewati batas.
func giziIndicatorCachePut(merchantID pgtype.UUID, fp uint64, payload any) {
	now := time.Now()
	giziIndicatorCacheMu.Lock()
	defer giziIndicatorCacheMu.Unlock()
	giziIndicatorCacheData[merchantID] = &giziIndicatorCacheEntry{fingerprint: fp, payload: payload, at: now}
	for i, id := range giziIndicatorCacheOrder {
		if id == merchantID {
			giziIndicatorCacheOrder = append(giziIndicatorCacheOrder[:i], giziIndicatorCacheOrder[i+1:]...)
			break
		}
	}
	giziIndicatorCacheOrder = append(giziIndicatorCacheOrder, merchantID)
	for len(giziIndicatorCacheOrder) > giziIndicatorCacheMax {
		evict := giziIndicatorCacheOrder[0]
		giziIndicatorCacheOrder = giziIndicatorCacheOrder[1:]
		delete(giziIndicatorCacheData, evict)
	}
}

// giziIndicatorFingerprint sidik jari filter + baris mentah sumber (query
// GiziIndicatorFingerprint): view menentukan payload (population/quality),
// max timestamp + count membatalkan lebih awal saat data berubah.
func giziIndicatorFingerprint(view string, f giziIndicatorFilter, raw sqlcgen.GiziIndicatorFingerprintRow) uint64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "v=%s;df=%s;dt=%s;ws=%s;re=%s;g=%s;",
		view,
		f.DateFrom.Format(time.RFC3339), f.DateTo.Format(time.RFC3339),
		f.WindowStart.Format(time.RFC3339), f.RangeEndExcl.Format(time.RFC3339),
		f.Group)
	fmt.Fprintf(h, "reg=%s;unit=%s;", f.RegionVillageConceptID.String(), f.UnitID.String())
	fmt.Fprintf(h, "tc=%s;", f.TrendCode)
	fmt.Fprintf(h, "mm=%v;ms=%v;mo=%v;an=%d;ep=%d;sc=%d;od=%d;",
		raw.MaxMeasuredAt, raw.MaxScreeningAt, raw.MaxOrderCreatedAt,
		raw.AnthropometryCount, raw.EpisodeCount, raw.ScreeningCount, raw.OrderCount)
	return h.Sum64()
}
