-- migrations/000124_inventory_consignment_settlement.up.sql
-- Setoran konsinyasi (plan 2026-12-05-gudang-p3-api-alur-baru Task 2).

BEGIN;

-- ── A. Header settlement ─────────────────────────────────────────────────
CREATE TABLE inventory.consignment_settlement (
    id            uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id    uuid NOT NULL REFERENCES core.company(id),
    merchant_id   uuid NOT NULL REFERENCES core.merchant(id),
    supplier_id   uuid NOT NULL REFERENCES core.supplier(id),
    settlement_no text NOT NULL,
    period_start  date NOT NULL,
    period_end    date NOT NULL CHECK (period_end >= period_start),
    status        text NOT NULL DEFAULT 'draft'
                  CHECK (status IN ('draft','submitted','paid','void')),
    total_qty     numeric(14,3) NOT NULL DEFAULT 0,
    total_amount  numeric(18,2) NOT NULL DEFAULT 0,
    note          text,
    void_reason   text,
    created_by    uuid REFERENCES core.app_user(id),
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    row_version   integer NOT NULL DEFAULT 1,
    submitted_at  timestamptz,
    paid_at       timestamptz
);
CREATE INDEX idx_consignment_settlement_status
    ON inventory.consignment_settlement (merchant_id, status);
-- Satu settlement aktif per supplier+periode; void bebas (pola partial unique 000121).
CREATE UNIQUE INDEX consignment_settlement_active_period
    ON inventory.consignment_settlement (merchant_id, supplier_id, period_start, period_end)
    WHERE status <> 'void';
-- settlement_no format ST-YYYYMMDD-0001, urutan harian per merchant (handler T5).
CREATE UNIQUE INDEX consignment_settlement_no_unique
    ON inventory.consignment_settlement (merchant_id, settlement_no);
ALTER TABLE inventory.consignment_settlement ENABLE ROW LEVEL SECURITY;
CREATE POLICY consignment_settlement_isolation ON inventory.consignment_settlement
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_consignment_settlement_touch BEFORE UPDATE ON inventory.consignment_settlement
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_consignment_settlement_tenant BEFORE INSERT OR UPDATE ON inventory.consignment_settlement
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- ── B. Line settlement (amount = GENERATED — dihitung Postgres) ──────────
CREATE TABLE inventory.consignment_settlement_line (
    id            uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id    uuid NOT NULL REFERENCES core.company(id),
    merchant_id   uuid NOT NULL REFERENCES core.merchant(id),
    settlement_id uuid NOT NULL REFERENCES inventory.consignment_settlement(id) ON DELETE CASCADE,
    item_id       uuid NOT NULL REFERENCES inventory.item(id),
    lot_id        uuid REFERENCES inventory.lot(id),
    qty           numeric(14,3) NOT NULL CHECK (qty > 0),
    unit_price    numeric(18,2) NOT NULL DEFAULT 0,
    amount        numeric(18,2) NOT NULL GENERATED ALWAYS AS (qty * unit_price) STORED
);
CREATE INDEX idx_consignment_settlement_line_settlement
    ON inventory.consignment_settlement_line (settlement_id);
ALTER TABLE inventory.consignment_settlement_line ENABLE ROW LEVEL SECURITY;
CREATE POLICY consignment_settlement_line_isolation ON inventory.consignment_settlement_line
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_consignment_settlement_line_tenant_check BEFORE INSERT OR UPDATE ON inventory.consignment_settlement_line
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

COMMIT;
