-- 000119: tambah kolom row_version pada core.notification.
-- Bug: core.notification (000014:19-20) memakai trigger trg_touch_row tetapi
-- tidak punya kolom row_version, sehingga setiap UPDATE tabel ini gagal
-- dengan SQLSTATE 42703 (column "row_version" does not exist).
-- Perbaikan disetujui user pada 2026-12-04 (run plan 2026-12-04-cppt-tindakan-revisi-api Task 3).
ALTER TABLE core.notification ADD COLUMN row_version bigint NOT NULL DEFAULT 1;
