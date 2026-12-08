-- Balik ke skema tanpa draf IMT (gagal bila masih ada baris draf).
ALTER TABLE inventory.inter_merchant_transfer_line
  DROP CONSTRAINT IF EXISTS inter_merchant_transfer_line_serial_nos_check;
ALTER TABLE inventory.inter_merchant_transfer_line
  DROP COLUMN IF EXISTS serial_nos;

ALTER TABLE inventory.inter_merchant_transfer
  ALTER COLUMN status SET DEFAULT 'sent';
ALTER TABLE inventory.inter_merchant_transfer
  DROP CONSTRAINT inter_merchant_transfer_status_check;
ALTER TABLE inventory.inter_merchant_transfer
  ADD CONSTRAINT inter_merchant_transfer_status_check
  CHECK (status IN ('sent','received','cancelled'));
