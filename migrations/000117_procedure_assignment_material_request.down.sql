BEGIN;

-- Kebalikan urutan UP.
DELETE FROM core.template_role_permission WHERE template_role_id IN
    (SELECT tr.id FROM core.template_role tr
     JOIN core.template t ON t.id = tr.template_id
     WHERE t.kind = 'role' AND t.code = 'petugas_gudang' AND t.scope = 'platform');
DELETE FROM core.template_role WHERE template_id IN
    (SELECT id FROM core.template
     WHERE kind = 'role' AND code = 'petugas_gudang' AND scope = 'platform');
DELETE FROM core.template WHERE kind = 'role' AND code = 'petugas_gudang' AND scope = 'platform';

DELETE FROM core.role_permission WHERE permission_id IN
    (SELECT id FROM core.permission WHERE code = 'inventory.stock.prepare');
DELETE FROM core.permission WHERE code = 'inventory.stock.prepare';
UPDATE core.template SET version = version - 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

DROP TABLE IF EXISTS inventory.material_request_line;
DROP TABLE IF EXISTS inventory.material_request;
DROP TABLE IF EXISTS core.service_item_material;

DROP INDEX IF EXISTS clinical.idx_procedure_taken_assignee;
ALTER TABLE clinical.procedure_taken
    DROP CONSTRAINT IF EXISTS chk_procedure_completed_by,
    DROP CONSTRAINT IF EXISTS chk_procedure_cancelled_by,
    DROP COLUMN IF EXISTS assigned_to,
    DROP COLUMN IF EXISTS assigned_at,
    DROP COLUMN IF EXISTS assigned_by,
    DROP COLUMN IF EXISTS completed_by,
    DROP COLUMN IF EXISTS cancelled_by,
    DROP COLUMN IF EXISTS cancelled_at,
    DROP COLUMN IF EXISTS reassign_log;

COMMIT;
