-- migrations/000139_pharmacy_prescription.down.sql
-- Kebalikan 000139: hapus skema pharmacy + cleanup seed izin/role.

BEGIN;

DROP SCHEMA pharmacy CASCADE;

DELETE FROM core.role_permission
WHERE permission_id IN (SELECT id FROM core.permission WHERE code LIKE 'pharmacy.%');

DELETE FROM core.template_role_permission
WHERE permission_id IN (SELECT id FROM core.permission WHERE code LIKE 'pharmacy.%');

DELETE FROM core.template_role
WHERE name = 'Apoteker'
  AND template_id IN (SELECT id FROM core.template WHERE scope = 'platform' AND kind = 'role');

DELETE FROM core.permission WHERE code LIKE 'pharmacy.%';

UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role' AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

COMMIT;
