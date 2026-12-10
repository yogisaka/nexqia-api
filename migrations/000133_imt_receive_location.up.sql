-- Penerima menentukan lokasi masuk saat Terima (pola transfer antar unit ERP):
-- pengirim tidak perlu tahu lokasi gudang penerima, jadi to_location_id
-- menjadi opsional pada draf/kirim dan diisi saat POST /receive
-- (body to_location_id, divalidasi milik merchant penerima).
ALTER TABLE inventory.inter_merchant_transfer
  ALTER COLUMN to_location_id DROP NOT NULL;
