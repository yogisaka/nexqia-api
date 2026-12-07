-- internal/db/queries/import_batch.sql
-- Jejak batch impor gudang (migrasi 000126; plan
-- 2026-12-05-gudang-p2-api-ekspor-impor Task 4) + lookup lokasi gudang
-- untuk impor saldo awal. RLS import_batch_isolation hidup via GUC
-- app.current_merchant_id (TenantMiddleware); trg_import_batch_touch
-- mengurus updated_at/row_version pada UPDATE.

-- name: UpsertImportBatchResult :one
-- Catat/alihkan hasil validasi satu batch_key: batch 'validated'/'failed'
-- ditimpa validasi baru (kontrak idempotensi D2); apply sukses menulis
-- status 'applied' langsung dalam transaksi yang sama dengan posting.
INSERT INTO inventory.import_batch (
    company_id, merchant_id, kind, batch_key, file_name,
    total_rows, failed_rows, status, created_by
) VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('kind')::text, sqlc.arg('batch_key')::text,
    sqlc.arg('file_name')::text, sqlc.arg('total_rows')::integer,
    sqlc.arg('failed_rows')::integer, sqlc.arg('status')::text,
    sqlc.arg('created_by')::uuid
)
ON CONFLICT (merchant_id, kind, batch_key) DO UPDATE SET
    file_name   = EXCLUDED.file_name,
    total_rows  = EXCLUDED.total_rows,
    failed_rows = EXCLUDED.failed_rows,
    status      = EXCLUDED.status
RETURNING *;

-- name: GetImportBatchByKey :one
SELECT * FROM inventory.import_batch
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND kind = sqlc.arg('kind')::text
  AND batch_key = sqlc.arg('batch_key')::text;

-- name: GetWarehouseLocationByCode :one
-- Lokasi impor saldo awal: kode + fungsi 'warehouse' (kolom functions).
SELECT * FROM core.location
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND code = sqlc.arg('code')::text
  AND sqlc.arg('loc_function')::text = ANY(functions)
  AND deleted_at IS NULL;
