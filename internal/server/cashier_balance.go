// internal/server/cashier_balance.go
// Aturan hitung kasir (spec 2026-12-23-kasir-rajal-v1 §T.5): fungsi MURNI
// tanpa gin — status pelunasan, pecahan alokasi, dan diskon. Semua sen int64.
// Selisih sen ≤ 99 = LUNAS (R2.3); TIDAK ada pembulatan kasir.
package server

import "errors"

// cashierPayStatus maps (due, paid) to the payment status:
// balance < 0 → "overpaid"; 0 <= balance < 100 (sen) → "paid";
// balance >= 100 && paid > 0 → "partial"; lainnya → "unpaid".
func cashierPayStatus(dueCents, paidCents int64) string {
	balance := dueCents - paidCents
	switch {
	case balance < 0:
		return "overpaid"
	case balance < 100:
		return "paid"
	case paidCents > 0:
		return "partial"
	default:
		return "unpaid"
	}
}

// errAllocationExceedsPayment — Σ alokasi > Σ uang masuk (handler → 409
// "allocation exceeds payment amount").
var errAllocationExceedsPayment = errors.New("allocation exceeds payment amount")

// errCashierUnallocated — uang masuk > Σ alokasi (handler → 400
// "unallocated amount").
var errCashierUnallocated = errors.New("unallocated amount")

// allocationSpec is one operations.payment_allocation row to write:
// source ∈ money|deposit|discount|refund, amount in cents (non-zero).
type allocationSpec struct {
	Source string
	Amount int64
}

// allocateCashierPayment splits the payment into allocation rows (spec §T.5
// invarian: Σ lines.amount = alokasi(money) + deposit_add, seluruh money −
// deposit_add + deposit_apply + discount dialokasikan ke akun kunjungan).
// remainingCents = sisa tagihan pasien SEBELUM pembayaran ini.
//   - tunai kurang dari deposit_add (kas tak cukup menutup topup) →
//     errAllocationExceedsPayment (handler → 409);
//   - deposit_add tidak terserap discount/deposit_apply dan money juga tidak
//     melunasi sisa akun → errCashierUnallocated (handler → 400);
//   - cicilan (money < remaining) dan transaksi deposit murni (in = 0,
//     apply > 0) sah.
func allocateCashierPayment(inCents, depositApply, depositAdd, discount, remainingCents int64) ([]allocationSpec, error) {
	if depositApply < 0 || depositAdd < 0 || discount < 0 {
		return nil, errAllocationExceedsPayment
	}
	money := inCents - depositAdd
	// Diskon BUKAN konsumsi kas (mengurangi tagihan) — batas kas hanya
	// money + deposit_add = inCents; money < 0 = kas tak cukup.
	if money < 0 {
		return nil, errAllocationExceedsPayment
	}
	if depositApply+discount < depositAdd && money+depositApply+discount != remainingCents {
		return nil, errCashierUnallocated
	}
	var specs []allocationSpec
	if money > 0 {
		specs = append(specs, allocationSpec{Source: "money", Amount: money})
	}
	if depositApply > 0 {
		specs = append(specs, allocationSpec{Source: "deposit", Amount: depositApply})
	}
	if discount > 0 {
		specs = append(specs, allocationSpec{Source: "discount", Amount: discount})
	}
	return specs, nil
}

// cashierDiscountCents computes the discount amount (spec §T.5):
// "percent" → round_half_up(sisa × value/100) ke RUPAHIAN PENUH (value dalam
// sen, mis. "10" persen dikirim "10.00" = 1000 sen); "nominal" → value.
func cashierDiscountCents(kind string, remainingCents, valueCents int64) int64 {
	if kind != "percent" {
		return valueCents
	}
	if remainingCents <= 0 || valueCents <= 0 {
		return 0
	}
	// sisa × value% half-up ke sen, lalu half-up ke rupiah penuh.
	rawCents := (remainingCents*valueCents + 5000) / 10000
	return ((rawCents + 50) / 100) * 100
}
