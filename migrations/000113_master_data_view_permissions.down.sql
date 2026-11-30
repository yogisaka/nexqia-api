BEGIN;

UPDATE core.template SET version = version - 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama', 'klinik_utama', 'rumah_sakit');

DELETE FROM core.template_role_permission trp
USING core.template_role tr, core.permission p
WHERE trp.template_role_id = tr.id AND trp.permission_id = p.id
  AND p.code IN ('core.department.view', 'core.tariff.view', 'core.physician.view');

DELETE FROM core.role_permission rp
USING core.permission p
WHERE rp.permission_id = p.id
  AND p.code IN ('core.department.view', 'core.tariff.view', 'core.physician.view');

DELETE FROM core.permission
WHERE code IN ('core.department.view', 'core.tariff.view', 'core.physician.view');

COMMIT;
