BEGIN;

-- ── B. Kebalikan izin impor gudang ───────────────────────────────────────
DELETE FROM core.template_role_permission trp
USING core.permission p
WHERE trp.permission_id = p.id AND p.code IN ('inventory.stock.import');
DELETE FROM core.role_permission rp
USING core.permission p
WHERE rp.permission_id = p.id AND p.code IN ('inventory.stock.import');
DELETE FROM core.permission WHERE code IN ('inventory.stock.import');
UPDATE core.template SET version = version - 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama', 'klinik_utama', 'rumah_sakit');

-- ── A. Kebalikan tabel jejak batch impor ─────────────────────────────────
DROP TABLE inventory.import_batch;

COMMIT;
