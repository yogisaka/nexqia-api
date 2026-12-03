BEGIN;
DELETE FROM core.template_role_permission WHERE permission_id IN
    (SELECT id FROM core.permission WHERE code IN
      ('clinical.procedure.view','clinical.procedure.request','clinical.procedure.perform'));
DELETE FROM core.role_permission WHERE permission_id IN
    (SELECT id FROM core.permission WHERE code IN
      ('clinical.procedure.view','clinical.procedure.request','clinical.procedure.perform'));
DELETE FROM core.permission WHERE code IN
    ('clinical.procedure.view','clinical.procedure.request','clinical.procedure.perform');
UPDATE core.template SET version = version - 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');
DELETE FROM core.template_clinical_form WHERE category = 'consent';
-- revert CHECK kategori (UP blok E2) — SETELAH baris consent dihapus di atas:
ALTER TABLE core.template_clinical_form DROP CONSTRAINT template_clinical_form_category_check;
ALTER TABLE core.template_clinical_form ADD CONSTRAINT template_clinical_form_category_check
    CHECK (category IN ('soap','keperawatan','assessment','gizi','resume','handover'));
DELETE FROM core.template WHERE kind = 'clinical_form' AND scope = 'platform'
  AND (code LIKE 'consent_%' OR code IN ('penolakan_tindakan','permohonan_rawat_inap'));
DROP INDEX IF EXISTS clinical_form.idx_form_instance_procedure;
ALTER TABLE clinical_form.form_instance DROP COLUMN IF EXISTS procedure_taken_id;
ALTER TABLE core.service_item DROP COLUMN IF EXISTS requires_consent;
DROP TABLE IF EXISTS clinical.procedure_finding;
DROP TABLE IF EXISTS clinical.material_used;
DROP TABLE IF EXISTS clinical.procedure_taken;
COMMIT;
