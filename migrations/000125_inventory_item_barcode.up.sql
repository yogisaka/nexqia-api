BEGIN;

-- ── Master barcode item (plan 2026-12-05-gudang Task 3) ──────────────────
-- merchant_id NULL = barcode global di level company. Tidak ada constraint
-- inline UNIQUE (merchant_id, barcode): NULL-distinct meloloskan duplikat
-- global — index sentinel COALESCE di bawah yang menutupnya.
CREATE TABLE inventory.item_barcode (
    id           uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id   uuid NOT NULL REFERENCES core.company(id),
    merchant_id  uuid REFERENCES core.merchant(id),
    item_id      uuid NOT NULL REFERENCES inventory.item(id),
    barcode      text NOT NULL,
    kind         text NOT NULL CHECK (kind IN ('gs1','internal')),
    active       boolean NOT NULL DEFAULT true,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    row_version  integer NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX item_barcode_unique
    ON inventory.item_barcode (COALESCE(merchant_id, '00000000-0000-0000-0000-000000000000'::uuid), barcode);
CREATE INDEX idx_item_barcode_item ON inventory.item_barcode (item_id);
ALTER TABLE inventory.item_barcode ENABLE ROW LEVEL SECURITY;
CREATE POLICY item_barcode_isolation ON inventory.item_barcode
    USING (company_id = current_setting('app.current_company_id')::uuid);
CREATE TRIGGER trg_item_barcode_touch BEFORE UPDATE ON inventory.item_barcode
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_item_barcode_tenant BEFORE INSERT OR UPDATE ON inventory.item_barcode
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

COMMIT;
