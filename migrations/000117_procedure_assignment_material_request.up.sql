BEGIN;

-- ── A. Penugasan + aktor akhir di clinical.procedure_taken ───────────────
ALTER TABLE clinical.procedure_taken
    ADD COLUMN assigned_to   uuid,
    ADD COLUMN assigned_at   timestamptz,
    ADD COLUMN assigned_by   uuid,
    ADD COLUMN completed_by  uuid,
    ADD COLUMN cancelled_by  uuid,
    ADD COLUMN cancelled_at  timestamptz,
    ADD COLUMN reassign_log  jsonb NOT NULL DEFAULT '[]';
UPDATE clinical.procedure_taken
   SET assigned_to = requested_by, assigned_at = requested_at, assigned_by = requested_by
 WHERE assigned_to IS NULL;
UPDATE clinical.procedure_taken SET completed_by = performed_by
 WHERE status = 'performed' AND completed_by IS NULL;
UPDATE clinical.procedure_taken SET cancelled_by = requested_by, cancelled_at = updated_at
 WHERE status = 'cancelled' AND cancelled_by IS NULL;
ALTER TABLE clinical.procedure_taken
    ALTER COLUMN assigned_to   SET NOT NULL,
    ALTER COLUMN assigned_at   SET NOT NULL,
    ALTER COLUMN assigned_by   SET NOT NULL,
    ADD CONSTRAINT chk_procedure_completed_by CHECK (status <> 'performed' OR completed_by IS NOT NULL),
    ADD CONSTRAINT chk_procedure_cancelled_by CHECK (status <> 'cancelled' OR (cancelled_by IS NOT NULL AND cancelled_at IS NOT NULL));
CREATE INDEX idx_procedure_taken_assignee ON clinical.procedure_taken (merchant_id, assigned_to, status)
    WHERE status IN ('requested', 'in_progress');

-- ── B. Kit bahan standar ─────────────────────────────────────────────────
CREATE TABLE core.service_item_material (
    id               uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id       uuid NOT NULL REFERENCES core.company(id),
    merchant_id      uuid NOT NULL REFERENCES core.merchant(id),
    service_item_id  uuid NOT NULL REFERENCES core.service_item(id),
    item_id          uuid NOT NULL REFERENCES inventory.item(id),
    quantity         numeric(12,3) NOT NULL CHECK (quantity > 0),
    unit_id          uuid NOT NULL REFERENCES inventory.item_unit(id),
    note             text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    created_by       uuid,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    deleted_at       timestamptz,
    deleted_by       uuid,
    row_version      integer NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX uq_service_item_material_active
    ON core.service_item_material (service_item_id, item_id)
    WHERE deleted_at IS NULL;
ALTER TABLE core.service_item_material ENABLE ROW LEVEL SECURITY;
CREATE POLICY service_item_material_isolation ON core.service_item_material
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_service_item_material_touch BEFORE UPDATE ON core.service_item_material
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_service_item_material_tenant BEFORE INSERT OR UPDATE ON core.service_item_material
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- ── C. Request bahan ─────────────────────────────────────────────────────
CREATE TABLE inventory.material_request (
    id                  uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id          uuid NOT NULL REFERENCES core.company(id),
    merchant_id         uuid NOT NULL REFERENCES core.merchant(id),
    procedure_taken_id  uuid NOT NULL REFERENCES clinical.procedure_taken(id),
    admission_id        uuid NOT NULL REFERENCES operations.admission(id),
    origin_location_id  uuid NOT NULL REFERENCES core.location(id),
    target_location_id  uuid NOT NULL REFERENCES core.location(id),
    status              text NOT NULL DEFAULT 'requested'
                        CHECK (status IN ('requested','preparing','ready','issued','received','cancelled','returned')),
    requested_by        uuid NOT NULL,
    requested_at        timestamptz NOT NULL DEFAULT now(),
    prepared_by         uuid, prepared_at timestamptz,
    issued_by           uuid, issued_at timestamptz,
    received_by         uuid, received_at timestamptz,
    cancelled_by        uuid, cancelled_at timestamptz, cancelled_reason text,
    note                text,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    row_version         integer NOT NULL DEFAULT 1,
    CONSTRAINT chk_material_request_issued  CHECK (status NOT IN ('issued','received','returned') OR (issued_by IS NOT NULL AND issued_at IS NOT NULL)),
    CONSTRAINT chk_material_request_received CHECK (status <> 'received' OR (received_by IS NOT NULL AND received_at IS NOT NULL)),
    CONSTRAINT chk_material_request_cancel  CHECK (status <> 'cancelled' OR (cancelled_by IS NOT NULL AND cancelled_reason IS NOT NULL AND cancelled_reason <> ''))
);
CREATE INDEX idx_material_request_queue ON inventory.material_request (merchant_id, status);
CREATE INDEX idx_material_request_procedure ON inventory.material_request (procedure_taken_id);
ALTER TABLE inventory.material_request ENABLE ROW LEVEL SECURITY;
CREATE POLICY material_request_isolation ON inventory.material_request
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_material_request_touch BEFORE UPDATE ON inventory.material_request
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_material_request_tenant BEFORE INSERT OR UPDATE ON inventory.material_request
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

CREATE TABLE inventory.material_request_line (
    id                  uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id          uuid NOT NULL REFERENCES core.company(id),
    merchant_id         uuid NOT NULL REFERENCES core.merchant(id),
    material_request_id uuid NOT NULL REFERENCES inventory.material_request(id),
    item_id             uuid NOT NULL REFERENCES inventory.item(id),
    quantity            numeric(12,3) NOT NULL CHECK (quantity > 0),
    unit_id             uuid NOT NULL REFERENCES inventory.item_unit(id),
    kit_line_id         uuid REFERENCES core.service_item_material(id),
    created_at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_material_request_line_request ON inventory.material_request_line (material_request_id);
ALTER TABLE inventory.material_request_line ENABLE ROW LEVEL SECURITY;
CREATE POLICY material_request_line_isolation ON inventory.material_request_line
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_material_request_line_tenant_check BEFORE INSERT OR UPDATE ON inventory.material_request_line
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- ── D. Izin ──────────────────────────────────────────────────────────────
INSERT INTO core.permission (id, code, description, module) VALUES
    ('00000000-0000-0000-0004-000000000063', 'inventory.stock.prepare', 'Menyiapkan & menyerahkan request bahan tindakan', 'inventory')
ON CONFLICT DO NOTHING;
INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('inventory.stock.prepare')
WHERE r.name IN ('Admin Klinik', 'Admin RS', 'Owner') AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

-- ── E. Role template Petugas Gudang ─────────────────────────────────────
INSERT INTO core.template (kind, code, name, description, scope, usage)
VALUES ('role', 'petugas_gudang', 'Petugas Gudang', 'Menyiapkan & menyerahkan bahan tindakan', 'platform', 'copy')
ON CONFLICT DO NOTHING;
INSERT INTO core.template_role (template_id, name, description, requires_physician_data, sort_order)
SELECT t.id, t.name, t.description, false,
       (SELECT COALESCE(MAX(tr.sort_order), 0) + 10 FROM core.template_role tr WHERE tr.template_id = t.id)
FROM core.template t
WHERE t.kind = 'role' AND t.code = 'petugas_gudang' AND t.scope = 'platform'
ON CONFLICT DO NOTHING;
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('inventory.stock.view', 'inventory.stock.prepare')
WHERE t.code = 'petugas_gudang'
ON CONFLICT DO NOTHING;
UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

COMMIT;
