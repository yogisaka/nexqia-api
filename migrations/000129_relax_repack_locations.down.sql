-- Re-add chk_repack_locations exactly as it was in 000082.
-- NOTE: re-add dapat gagal bila sudah ada baris repack dengan
-- out_location_id = in_location_id (konsekuensi relax 000129).
ALTER TABLE inventory.repack
  ADD CONSTRAINT chk_repack_locations CHECK (out_location_id <> in_location_id);
