-- Tanggal efektif catatan mutasi status (plan 2026-12-07-gudang-p2b-api-
-- mockup-align, keputusan user "Ubah API ke mockup"): panel "Ubah status
-- stok" mengirim tanggal efektif opsional. Nullable — NULL berarti catatan
-- memakai waktu transaksi; pembacaan riwayat menampilkan
-- COALESCE(effective_date, created_at).
ALTER TABLE inventory.stock_move
    ADD COLUMN effective_date date;
