-- nexqia-api/migrations/000127_inventory_compliance.down.sql
-- Kebalikan 000127_inventory_compliance.up.sql.

-- Saksi objek → larik nama string.
UPDATE inventory.destruction
SET witnesses = (SELECT COALESCE(jsonb_agg(w ->> 'name'), '[]'::jsonb)
                 FROM jsonb_array_elements(witnesses) AS w)
WHERE jsonb_typeof(witnesses) = 'array'
  AND EXISTS (SELECT 1 FROM jsonb_array_elements(witnesses) AS w
              WHERE jsonb_typeof(w) = 'object' AND w ? 'name');

ALTER TABLE inventory.lot DROP COLUMN recalled_at;

ALTER TABLE inventory.merchant_setting
  DROP COLUMN opname_interval_days,
  DROP COLUMN fridge_validation_months,
  DROP COLUMN idle_days;

ALTER TABLE inventory.fridge DROP CONSTRAINT chk_fridge_temp_range;
ALTER TABLE inventory.fridge
  DROP COLUMN validated_at,
  DROP COLUMN temp_max,
  DROP COLUMN temp_min,
  DROP COLUMN kind;

ALTER TABLE inventory.goods_receipt_line DROP COLUMN inspection_note;

ALTER TABLE inventory.goods_receipt DROP CONSTRAINT uq_goods_receipt_receipt_no;
ALTER TABLE inventory.goods_receipt ALTER COLUMN receipt_no DROP NOT NULL;
ALTER TABLE inventory.goods_receipt DROP COLUMN receipt_no;
