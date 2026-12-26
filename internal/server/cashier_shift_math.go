// internal/server/cashier_shift_math.go
// Aturan hitung shift kasir (spec 2026-12-23-kasir-rajal-v1 §T.5). Fungsi
// murni tanpa gin/DB; semua nilai dalam sen int64.
package server

// shiftExpectedCash = opening_float + kas dari payment_line (NET) + kas masuk
// (NET) − setoran (NET). Baris cermin koreksi sudah menegasikan amount, jadi
// NET-nya otomatis benar.
func shiftExpectedCash(openingFloatCents, cashLineNetCents, cashInNetCents, setoranNetCents int64) int64 {
	return openingFloatCents + cashLineNetCents + cashInNetCents - setoranNetCents
}

// shiftVariance = counted − expected.
func shiftVariance(countedCents, expectedCents int64) int64 {
	return countedCents - expectedCents
}

// shiftCloseDecision memutuskan tutup shift (close_mode dari
// GetCashierSetting; thresholdCents dari close_threshold_amount):
// self → "closed"; supervisor → "pending" (blind); threshold →
// |variance| <= threshold → "closed", else "pending".
func shiftCloseDecision(closeMode string, varianceCents, thresholdCents int64) (status string, blind bool) {
	switch closeMode {
	case "supervisor":
		return "pending_verification", true
	case "threshold":
		v := varianceCents
		if v < 0 {
			v = -v
		}
		if v <= thresholdCents {
			return "closed", false
		}
		return "pending_verification", false
	default: // "self"
		return "closed", false
	}
}
