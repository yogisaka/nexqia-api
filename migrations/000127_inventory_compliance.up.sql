-- nexqia-api/migrations/000127_inventory_compliance.up.sql
-- Spec 2026-12-05-gudang-menu-review-design r4 §4.2 (P3b) §5.5 A–H, D9, D12–D15.

-- (A) Nomor penerimaan harian per merchant: backfill lalu NOT NULL + UNIQUE.
ALTER TABLE inventory.goods_receipt ADD COLUMN receipt_no text;
WITH numbered AS (
  SELECT id, ROW_NUMBER() OVER (PARTITION BY merchant_id, received_on ORDER BY created_at, id) AS rn
  FROM inventory.goods_receipt)
UPDATE inventory.goods_receipt gr SET receipt_no =
  'GR-' || to_char(gr.received_on, 'YYYYMMDD') || '-' || lpad(numbered.rn::text, 4, '0')
FROM numbered WHERE gr.id = numbered.id;
ALTER TABLE inventory.goods_receipt ALTER COLUMN receipt_no SET NOT NULL;
ALTER TABLE inventory.goods_receipt ADD CONSTRAINT uq_goods_receipt_receipt_no UNIQUE (merchant_id, receipt_no);

-- (B) Catatan inspeksi penerimaan.
ALTER TABLE inventory.goods_receipt_line ADD COLUMN inspection_note text;

-- (C) Lemari pendingin: jenis (fridge/room), rentang suhu, tanggal validasi.
ALTER TABLE inventory.fridge
  ADD COLUMN kind text NOT NULL DEFAULT 'fridge' CHECK (kind IN ('fridge','room')),
  ADD COLUMN temp_min numeric(4,1) NOT NULL DEFAULT 2,
  ADD COLUMN temp_max numeric(4,1) NOT NULL DEFAULT 8,
  ADD COLUMN validated_at date,
  ADD CONSTRAINT chk_fridge_temp_range CHECK (temp_min < temp_max);

-- (D) Pengaturan kepatuhan gudang per merchant.
ALTER TABLE inventory.merchant_setting
  ADD COLUMN idle_days integer NOT NULL DEFAULT 90 CHECK (idle_days > 0),
  ADD COLUMN fridge_validation_months integer NOT NULL DEFAULT 12 CHECK (fridge_validation_months > 0),
  ADD COLUMN opname_interval_days integer NOT NULL DEFAULT 31 CHECK (opname_interval_days > 0);

-- (E) Waktu penarikan lot (recall).
ALTER TABLE inventory.lot ADD COLUMN recalled_at timestamptz;

-- (F) Saksi pemusnahan: konversi larik nama string → larik objek {name}.
UPDATE inventory.destruction
SET witnesses = (SELECT COALESCE(jsonb_agg(jsonb_build_object('name', w.value)), '[]'::jsonb)
                 FROM jsonb_array_elements(witnesses) AS w)
WHERE jsonb_typeof(witnesses) = 'array' AND jsonb_typeof(witnesses -> 0) = 'string';
