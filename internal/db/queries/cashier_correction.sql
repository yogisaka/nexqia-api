-- Koreksi kasir pasca-bayar (plan-06 Task 2, spec 2026-12-23-kasir-rajal-v1
-- §T.5 alokasi bersih + R2.10 batal baris pasca-bayar).

-- Guard reopen (AC-14, R2.11): Σ amount NET semua alokasi pembayaran satu
-- akun tagihan — baris cermin reversal (reversal_of NOT NULL) ikut
-- terhitung, jadi kwitansi yang sudah dibatalkan tidak menghalangi reopen.
-- name: SumAllocationNetByAccount :one
SELECT COALESCE(SUM(amount), 0)::numeric AS total
FROM operations.payment_allocation
WHERE account_id = $1;
