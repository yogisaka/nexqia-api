BEGIN;

-- ── A. Jejak batch impor gudang ──────────────────────────────────────────
CREATE TABLE inventory.import_batch (
    id          uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id  uuid NOT NULL REFERENCES core.company(id),
    merchant_id uuid NOT NULL REFERENCES core.merchant(id),
    kind        text NOT NULL CHECK (kind IN ('opening_balance','stock_level','fridge','kit','central_item','barcode')),
    batch_key   text NOT NULL,
    file_name   text NOT NULL,
    total_rows  integer NOT NULL,
    failed_rows integer NOT NULL DEFAULT 0,
    status      text NOT NULL DEFAULT 'validated' CHECK (status IN ('validated','applied','failed')),
    created_by  uuid NOT NULL REFERENCES core.app_user(id),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    row_version integer NOT NULL DEFAULT 1,
    UNIQUE (merchant_id, kind, batch_key)
);
ALTER TABLE inventory.import_batch ENABLE ROW LEVEL SECURITY;
CREATE POLICY import_batch_isolation ON inventory.import_batch
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_import_batch_touch BEFORE UPDATE ON inventory.import_batch
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_import_batch_tenant BEFORE INSERT OR UPDATE ON inventory.import_batch
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();
GRANT SELECT, INSERT, UPDATE ON inventory.import_batch TO app_runtime;

-- ── B. Izin impor gudang ─────────────────────────────────────────────────
INSERT INTO core.permission (id, code, description, module) VALUES
    ('00000000-0000-0000-0004-000000000064', 'inventory.stock.import', 'Impor data gudang (saldo awal, min/max)', 'inventory')
ON CONFLICT DO NOTHING;
INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('inventory.stock.import')
WHERE r.name IN ('Admin Klinik', 'Admin RS', 'Owner') AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.code = 'petugas_gudang' AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('inventory.stock.import')
ON CONFLICT DO NOTHING;
UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama', 'klinik_utama', 'rumah_sakit');

COMMIT;
