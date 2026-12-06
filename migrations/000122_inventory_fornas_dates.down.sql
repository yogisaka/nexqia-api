ALTER TABLE inventory.item
    DROP COLUMN IF EXISTS fornas_start,
    DROP COLUMN IF EXISTS fornas_end;
