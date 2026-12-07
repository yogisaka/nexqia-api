-- nexqia-api/migrations/000123_inventory_review_alur_baru.up.sql
-- Spec 2026-12-05-gudang-menu-review-design §4.2 (D9).

CREATE TABLE inventory.stock_outage (
    id              uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id      uuid NOT NULL REFERENCES core.company(id),
    merchant_id     uuid NOT NULL REFERENCES core.merchant(id),
    item_id         uuid NOT NULL REFERENCES inventory.item(id),
    location_id     uuid NOT NULL REFERENCES core.location(id),
    requested_qty   numeric(14,3) NOT NULL CHECK (requested_qty > 0),
    available_qty   numeric(14,3) NOT NULL CHECK (available_qty >= 0),
    source          text NOT NULL CHECK (source IN ('material_request','purchase_request','reorder')),
    ref_id          uuid,
    reason          text NOT NULL,
    status          text NOT NULL DEFAULT 'open' CHECK (status IN ('open','resolved')),
    created_by      uuid NOT NULL REFERENCES core.app_user(id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    row_version     integer NOT NULL DEFAULT 1
);
CREATE INDEX idx_stock_outage_merchant_status ON inventory.stock_outage (merchant_id, status);
ALTER TABLE inventory.stock_outage ENABLE ROW LEVEL SECURITY;
CREATE POLICY stock_outage_isolation ON inventory.stock_outage USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_stock_outage_touch BEFORE UPDATE ON inventory.stock_outage FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_stock_outage_tenant BEFORE INSERT OR UPDATE ON inventory.stock_outage FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();
GRANT SELECT, INSERT, UPDATE ON inventory.stock_outage TO app_runtime;

CREATE TABLE inventory.fridge_temp_log_ack (
    log_id      uuid PRIMARY KEY REFERENCES inventory.fridge_temp_log(id),
    handled_by  uuid NOT NULL REFERENCES core.app_user(id),
    handled_at  timestamptz NOT NULL DEFAULT now(),
    note        text
);
ALTER TABLE inventory.fridge_temp_log_ack ENABLE ROW LEVEL SECURITY;
CREATE POLICY fridge_temp_log_ack_isolation ON inventory.fridge_temp_log_ack
    USING (EXISTS (
        SELECT 1 FROM inventory.fridge_temp_log l
        WHERE l.id = log_id
          AND l.merchant_id = current_setting('app.current_merchant_id')::uuid
    ));
GRANT SELECT, INSERT ON inventory.fridge_temp_log_ack TO app_runtime;
REVOKE UPDATE, DELETE ON inventory.fridge_temp_log_ack FROM app_runtime;

INSERT INTO core.permission (id, code, description, module) VALUES
    ('00000000-0000-0000-0004-000000000027', 'inventory.consignment.settle', 'Mengajukan & menyelesaikan setoran konsinyasi', 'inventory'),
    ('00000000-0000-0000-0004-000000000028', 'inventory.barcode.manage', 'Mengelola barcode item gudang', 'inventory')
ON CONFLICT DO NOTHING;
INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('inventory.consignment.settle', 'inventory.barcode.manage')
WHERE r.name IN ('Admin Klinik', 'Admin RS', 'Owner') AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.code = 'petugas_gudang' AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('inventory.consignment.settle', 'inventory.barcode.manage')
ON CONFLICT DO NOTHING;
UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama', 'klinik_utama', 'rumah_sakit');
