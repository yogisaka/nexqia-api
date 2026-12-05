-- 000121: formulary delete — replace the PLAIN UNIQUE (merchant_id, code)
-- constraint on core.service_item with a partial unique index so a soft-deleted
-- service item (removed from a merchant formulary) can be re-added with the
-- same code (plan 2026-12-05-barang-obat-fondasi-c-fe-item-kategori-formularium
-- Task 5, opsi a).
ALTER TABLE core.service_item
    DROP CONSTRAINT IF EXISTS service_item_merchant_id_code_key;

CREATE UNIQUE INDEX uq_service_item_merchant_code_active
    ON core.service_item (merchant_id, code)
    WHERE deleted_at IS NULL;
