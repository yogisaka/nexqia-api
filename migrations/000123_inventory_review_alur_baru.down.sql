-- nexqia-api/migrations/000123_inventory_review_alur_baru.down.sql

DELETE FROM core.template_role_permission trp
USING core.permission p
WHERE trp.permission_id = p.id AND p.code IN ('inventory.consignment.settle', 'inventory.barcode.manage');
DELETE FROM core.role_permission rp
USING core.permission p
WHERE rp.permission_id = p.id AND p.code IN ('inventory.consignment.settle', 'inventory.barcode.manage');
DELETE FROM core.permission WHERE code IN ('inventory.consignment.settle', 'inventory.barcode.manage');
UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama', 'klinik_utama', 'rumah_sakit');

DROP TABLE IF EXISTS inventory.fridge_temp_log_ack;
DROP TABLE IF EXISTS inventory.stock_outage;
