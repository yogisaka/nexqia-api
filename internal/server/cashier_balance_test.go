//go:build integration

package server

import (
	"errors"
	"testing"
)

// TestCashierPayment_AllocationGuardUnit — fungsi MURNI alokasi/status/diskon
// (plan-03 Task 1; tanpa DB/container). Hitungan dari definisi §T.5:
// selisih sen ≤ 99 = LUNAS; money = masuk − deposit_add.
func TestCashierPayment_AllocationGuardUnit(t *testing.T) {
	// cashierPayStatus (sen): 185000 rupiah = 18500000 sen.
	cases := []struct {
		due, paid int64
		want      string
	}{
		{18500000, 0, "unpaid"},
		{18500000, 500000, "partial"},
		{18500000, 18500000 - 99, "paid"}, // sisa 99 sen = LUNAS (R2.3)
		{18500000, 18500000, "paid"},
		{18500000, 18500000 + 100, "overpaid"},
	}
	for _, c := range cases {
		if got := cashierPayStatus(c.due, c.paid); got != c.want {
			t.Fatalf("cashierPayStatus(%d,%d) = %s want %s", c.due, c.paid, got, c.want)
		}
	}

	// kas tak cukup menutup deposit_add → errAllocationExceedsPayment.
	if _, err := allocateCashierPayment(10000000, 0, 0, 5000000, 15000000); err != nil {
		t.Fatalf("money+discount (diskon bukan konsumsi kas): err = %v", err)
	}
	if _, err := allocateCashierPayment(10000000, 0, 20000000, 0, 0); !errors.Is(err, errAllocationExceedsPayment) {
		t.Fatalf("add > in: err = %v", err)
	}

	// alokasi ≤ masuk → tanpa error; money = masuk − add.
	specs, err := allocateCashierPayment(10000000, 0, 0, 0, 18500000)
	if err != nil || len(specs) != 1 || specs[0].Source != "money" || specs[0].Amount != 10000000 {
		t.Fatalf("plain = %v %v", specs, err)
	}
	// cicilan (masuk < sisa) → sah.
	if specs, err := allocateCashierPayment(5000000, 0, 0, 0, 18500000); err != nil || specs[0].Amount != 5000000 {
		t.Fatalf("cicilan = %v %v", specs, err)
	}
	// transaksi deposit murni (in = 0, apply > 0) → sah.
	specs, err = allocateCashierPayment(0, 7000000, 0, 0, 7000000)
	if err != nil || len(specs) != 1 || specs[0].Source != "deposit" {
		t.Fatalf("deposit murni = %v %v", specs, err)
	}
	// deposit_add terserap diskon → tanpa error.
	if _, err := allocateCashierPayment(10000000, 0, 5000000, 5000000, 0); err != nil {
		t.Fatalf("add+discount = %v", err)
	}
	// deposit_add tanpa tujuan (money tidak melunasi sisa) → unallocated.
	if _, err := allocateCashierPayment(10000000, 0, 5000000, 0, 18500000); !errors.Is(err, errCashierUnallocated) {
		t.Fatalf("unallocated: err = %v", err)
	}

	// diskon: percent = round_half_up(sisa × value/100) ke rupiah penuh.
	if got := cashierDiscountCents("percent", 18500000, 1000); got != 1850000 { // 10% × 185000 = 18500
		t.Fatalf("percent = %d want 1850000", got)
	}
	// 15% × 100000.55 → 15000.08 sen-level → dibulatkan ke rupiah penuh 15000.
	if got := cashierDiscountCents("percent", 10000055, 1500); got != 1500000 {
		t.Fatalf("percent rounding = %d want 1500000", got)
	}
	// nominal = nilai apa adanya.
	if got := cashierDiscountCents("nominal", 18500000, 2500000); got != 2500000 {
		t.Fatalf("nominal = %d want 2500000", got)
	}
}
