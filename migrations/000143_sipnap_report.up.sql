-- migrations/000143_sipnap_report.up.sql
-- Laporan SIPNAP bulanan (spec 2026-12-27-sipnap-bulanan §T): skema reporting (pertama kali),
-- izin reporting.sipnap.view + grant template/role, tabel pelaporan per periode (upsert).
BEGIN;

-- Blok A: schema (pola 000142:10)
CREATE SCHEMA IF NOT EXISTS reporting;

-- Blok B: izin (pola 000142:492-500; UUID seri 0004 lanjutan 078)
INSERT INTO core.permission (id, code, description, module) VALUES
  ('00000000-0000-0000-0004-000000000078', 'reporting.sipnap.view',
   'Laporan SIPNAP bulanan narkotika, psikotropika, prekursor', 'reporting')
ON CONFLICT DO NOTHING;

-- Blok C: role template (pola 000142:511-525) + role merchant existing (pola 000142:534-544)
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code = 'reporting.sipnap.view'
WHERE tr.name IN ('Admin Klinik','Admin RS','Manajemen','Owner')
ON CONFLICT DO NOTHING;

INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code = 'reporting.sipnap.view'
WHERE r.name IN ('Admin Klinik','Admin RS','Manajemen','Owner') AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role' AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

-- Blok D: tabel pelaporan per periode (pola 000142:117-154) — SATU baris per merchant+periode
CREATE TABLE reporting.sipnap_submission (
    id            uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id    uuid NOT NULL REFERENCES core.company(id),
    merchant_id   uuid NOT NULL REFERENCES core.merchant(id),
    period_year   integer NOT NULL CHECK (period_year BETWEEN 2000 AND 2100),
    period_month  integer NOT NULL CHECK (period_month BETWEEN 1 AND 12),
    status        text NOT NULL CHECK (status IN ('periodik','nihil')),
    note          text CHECK (note IS NULL OR length(note) <= 500),
    submitted_at  timestamptz NOT NULL DEFAULT now(),
    submitted_by  uuid NOT NULL REFERENCES core.app_user(id),
    created_at    timestamptz NOT NULL DEFAULT now(),
    created_by    uuid,
    updated_at    timestamptz NOT NULL DEFAULT now(),
    updated_by    uuid,
    row_version   integer NOT NULL DEFAULT 1,
    CONSTRAINT uq_sipnap_submission_period UNIQUE (merchant_id, period_year, period_month)
);
CREATE TRIGGER trg_sipnap_submission_touch BEFORE UPDATE ON reporting.sipnap_submission
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_audit_sipnap_submission AFTER INSERT OR UPDATE OR DELETE ON reporting.sipnap_submission
    FOR EACH ROW EXECUTE FUNCTION core.trg_audit_row();
ALTER TABLE reporting.sipnap_submission ENABLE ROW LEVEL SECURITY;
CREATE POLICY sipnap_submission_isolation ON reporting.sipnap_submission
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_sipnap_submission_tenant_check BEFORE INSERT OR UPDATE ON reporting.sipnap_submission
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok E: grant runtime (pola 000142:551-555)
GRANT USAGE ON SCHEMA reporting TO app_runtime;
ALTER DEFAULT PRIVILEGES IN SCHEMA reporting GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA reporting TO app_runtime;

COMMIT;
