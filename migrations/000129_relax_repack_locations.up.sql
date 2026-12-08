-- 000129: relax inventory.repack.chk_repack_locations.
-- Keputusan user (2026-12-08, "Ubah API ke mockup"): repack same-location
-- (out_location_id = in_location_id) diizinkan karena mockup repack tidak
-- memuat field lokasi. Konsekuensi: tidak ada lagi guard DB yang mencegah
-- out = in; validasi lokasi (jika perlu) menjadi tanggung jawab API/UI.
ALTER TABLE inventory.repack
  DROP CONSTRAINT IF EXISTS chk_repack_locations;
