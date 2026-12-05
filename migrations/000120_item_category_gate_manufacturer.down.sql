BEGIN;
ALTER TABLE inventory.item
    DROP CONSTRAINT IF EXISTS chk_item_category_company,
    DROP CONSTRAINT IF EXISTS chk_item_manufacturer_company,
    DROP COLUMN IF EXISTS is_consumable,
    DROP COLUMN IF EXISTS is_prescribable,
    DROP COLUMN IF EXISTS category_id,
    DROP COLUMN IF EXISTS manufacturer_id;
ALTER TABLE inventory.item RENAME COLUMN manufacturer_text TO manufacturer;
DROP TABLE IF EXISTS inventory.manufacturer;
DROP TABLE IF EXISTS inventory.category;
DROP FUNCTION IF EXISTS inventory.trg_category_parent_check();
COMMIT;
