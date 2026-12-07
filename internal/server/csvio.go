// internal/server/csvio.go
// Modul CSV bersama gudang (plan 2026-12-05-gudang-p2-api-ekspor-impor
// Task 2): batas ukuran/baris ekspor-impor, nama file ber-stempel waktu zona
// merchant, deteksi pemisah dan strip BOM untuk jalur impor Task 4.
package server

import (
	"bytes"
	"errors"
	"fmt"
	"time"
)

const (
	csvComma          = ','
	csvMaxBytes       = 10 << 20 // 10 MB
	csvMaxRows        = 5000     // default; saldo awal memakai csvMaxRowsOpening
	csvMaxRowsOpening = 50000
)

// csvFilename builds "<entitas>-<YYYYMMDDTHHmm>.csv". The timestamp MUST be
// merchant-local: callers pass time.Now().In(merchantLocation) — NOT
// localDayStart (a T0000 stamp on every file violates R14).
func csvFilename(entitas string, t time.Time) string {
	return fmt.Sprintf("%s-%s.csv", entitas, t.Format("20060102T1504"))
}

// csvDetectDelimiter counts ';' vs ',' occurrences on the header line; a tie
// is won by comma (RFC 4180 default); neither present → error.
func csvDetectDelimiter(headerLine []byte) (rune, error) {
	comma := bytes.Count(headerLine, []byte{','})
	semi := bytes.Count(headerLine, []byte{';'})
	switch {
	case comma == 0 && semi == 0:
		return 0, errors.New("csv: no delimiter found in header line")
	case comma >= semi:
		return csvComma, nil
	default:
		return ';', nil
	}
}

// csvStripBOM removes a leading UTF-8 BOM (EF BB BF) if present.
func csvStripBOM(b []byte) []byte {
	if bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}) {
		return b[3:]
	}
	return b
}
