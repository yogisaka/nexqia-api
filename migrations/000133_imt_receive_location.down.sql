-- Kembalikan NOT NULL: dokumen tanpa lokasi tujuan di-backfill dari lokasi
-- asal (perilaku lama to_location_id = from_location_id).
UPDATE inventory.inter_merchant_transfer
SET to_location_id = from_location_id
WHERE to_location_id IS NULL;
ALTER TABLE inventory.inter_merchant_transfer
  ALTER COLUMN to_location_id SET NOT NULL;
