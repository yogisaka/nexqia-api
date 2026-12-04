-- internal/db/queries/material_request.sql
-- inventory.material_request + _line (migration 000117, spec
-- 2026-12-04-cppt-tindakan-revisi-design §4.3): requests bahan tindakan
-- otomatis dari kit + notifikasi gudang.

-- name: CreateMaterialRequest :one
INSERT INTO inventory.material_request
    (company_id, merchant_id, procedure_taken_id, admission_id,
     origin_location_id, target_location_id, requested_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: CreateMaterialRequestLine :one
INSERT INTO inventory.material_request_line
    (company_id, merchant_id, material_request_id, item_id, quantity, unit_id, kit_line_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetMaterialRequest :one
SELECT * FROM inventory.material_request WHERE id = $1;

-- name: ListMaterialRequestsByAdmission :many
SELECT * FROM inventory.material_request
WHERE admission_id = $1
ORDER BY requested_at DESC;

-- ListMaterialRequestsByMerchant — status null = semua status.
-- name: ListMaterialRequestsByMerchant :many
SELECT * FROM inventory.material_request
WHERE merchant_id = $1
  AND (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status')::text)
ORDER BY requested_at DESC;

-- name: ListMaterialRequestLines :many
SELECT * FROM inventory.material_request_line
WHERE material_request_id = $1
ORDER BY created_at, id;

-- UpdateMaterialRequestStatus — one guarded transition: only applies when the
-- current status still equals expected_status; actor columns are filled by
-- the transition the caller performs (NULL narg = kolom tidak diubah).
-- name: UpdateMaterialRequestStatus :one
UPDATE inventory.material_request SET
    status = sqlc.arg('status')::text,
    prepared_by  = COALESCE(sqlc.narg('prepared_by')::uuid,  prepared_by),
    prepared_at  = COALESCE(sqlc.narg('prepared_at')::timestamptz, prepared_at),
    issued_by    = COALESCE(sqlc.narg('issued_by')::uuid,    issued_by),
    issued_at    = COALESCE(sqlc.narg('issued_at')::timestamptz, issued_at),
    received_by  = COALESCE(sqlc.narg('received_by')::uuid,  received_by),
    received_at  = COALESCE(sqlc.narg('received_at')::timestamptz, received_at),
    cancelled_by = COALESCE(sqlc.narg('cancelled_by')::uuid, cancelled_by),
    cancelled_at = COALESCE(sqlc.narg('cancelled_at')::timestamptz, cancelled_at),
    cancelled_reason = COALESCE(sqlc.narg('cancelled_reason')::text, cancelled_reason),
    note = COALESCE(sqlc.narg('note')::text, note)
WHERE id = sqlc.arg('id')::uuid
  AND status = sqlc.arg('expected_status')::text
RETURNING *;

-- ListActiveMaterialRequestsByProcedure — requests an order-cancel cascade
-- may still cancel (requested/preparing/ready).
-- name: ListActiveMaterialRequestsByProcedure :many
SELECT * FROM inventory.material_request
WHERE procedure_taken_id = $1
  AND status IN ('requested', 'preparing', 'ready')
ORDER BY requested_at;

-- MarkNotificationReadByReference — mark the gudang notification(s) of one
-- business reference as read.
-- name: MarkNotificationReadByReference :execrows
UPDATE core.notification SET is_read = true
WHERE reference_table = $1 AND reference_id = $2 AND NOT is_read;
