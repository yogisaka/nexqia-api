BEGIN;
DELETE FROM core.template_role_permission trp
USING core.permission p WHERE trp.permission_id = p.id AND p.code = 'quality.indicator.view';
DELETE FROM core.role_permission rp
USING core.permission p WHERE rp.permission_id = p.id AND p.code = 'quality.indicator.view';
DELETE FROM core.permission WHERE code = 'quality.indicator.view';
UPDATE core.template SET version = version - 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama', 'klinik_utama', 'rumah_sakit');
DROP TABLE IF EXISTS quality.indicator;
COMMIT;
