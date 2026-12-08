-- IMT draf (review-ready gudang 2026-12-08): kiriman antar-merchant kini
-- dibuat sebagai draf (tanpa gerakan stok); POST /inter-merchant-transfers/:id/send
-- yang mengunci saldo, mencatat transfer_out, memindahkan serial, dan
-- mengisi sent_at/sent_by. Nomor seri item track_serial disimpan di baris
-- draf (serial_nos) karena body endpoint send dari FE tidak membawa payload.

ALTER TABLE inventory.inter_merchant_transfer
  DROP CONSTRAINT inter_merchant_transfer_status_check;
ALTER TABLE inventory.inter_merchant_transfer
  ADD CONSTRAINT inter_merchant_transfer_status_check
  CHECK (status IN ('draft','sent','received','cancelled'));
ALTER TABLE inventory.inter_merchant_transfer
  ALTER COLUMN status SET DEFAULT 'draft';

ALTER TABLE inventory.inter_merchant_transfer_line
  ADD COLUMN serial_nos jsonb NOT NULL DEFAULT '[]';
ALTER TABLE inventory.inter_merchant_transfer_line
  ADD CONSTRAINT inter_merchant_transfer_line_serial_nos_check
  CHECK (jsonb_typeof(serial_nos) = 'array');
