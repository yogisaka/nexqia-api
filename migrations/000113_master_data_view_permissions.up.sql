BEGIN;

-- Izin baca list master data operasional (spec 2026-11-29-master-data-view-permission):
-- guard list diganti RequireAnyPermissionForMerchant(manage, view); kelola tetap manage.
INSERT INTO core.permission (id, code, description, module) VALUES
    ('00000000-0000-0000-0004-000000000057', 'core.department.view', 'Melihat master data poli/departemen', 'core'),
    ('00000000-0000-0000-0004-000000000058', 'core.tariff.view', 'Melihat penjamin dan katalog tarif', 'core'),
    ('00000000-0000-0000-0004-000000000059', 'core.physician.view', 'Melihat data dokter', 'core')
ON CONFLICT DO NOTHING;

-- Role sistem existing (Admin sengaja tidak diberikan: sudah memegang ketiga manage).
INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id
FROM core.role r
JOIN core.permission p ON p.code IN
    ('core.department.view', 'core.tariff.view', 'core.physician.view')
WHERE r.name IN ('Owner', 'Dokter', 'Kasir', 'Perawat', 'Pendaftaran')
  AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

-- Role bawaan template platform: merchant baru otomatis dapat izin baca ini.
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN
    ('core.department.view', 'core.tariff.view', 'core.physician.view')
WHERE tr.name IN ('Pendaftaran', 'Dokter', 'Dokter Spesialis', 'Perawat', 'Kasir')
ON CONFLICT DO NOTHING;

UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama', 'klinik_utama', 'rumah_sakit');

COMMIT;
