BEGIN;

DROP TRIGGER IF EXISTS trg_item_barcode_tenant ON inventory.item_barcode;
DROP TRIGGER IF EXISTS trg_item_barcode_touch ON inventory.item_barcode;
DROP POLICY IF EXISTS item_barcode_isolation ON inventory.item_barcode;
ALTER TABLE inventory.item_barcode DISABLE ROW LEVEL SECURITY;
DROP TABLE inventory.item_barcode;

COMMIT;
