-- migrations/000143_sipnap_report.down.sql
BEGIN;

DROP TABLE IF EXISTS reporting.sipnap_submission;
DROP SCHEMA IF EXISTS reporting;
DELETE FROM core.role_permission
WHERE permission_id IN (SELECT id FROM core.permission WHERE code = 'reporting.sipnap.view');
DELETE FROM core.template_role_permission
WHERE permission_id IN (SELECT id FROM core.permission WHERE code = 'reporting.sipnap.view');
DELETE FROM core.permission WHERE code = 'reporting.sipnap.view';
UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role' AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

COMMIT;
