-- internal/db/queries/stock_outage.sql
-- Kekosongan stok (stock_outage), ack suhu lemari (fridge_temp_log_ack)
-- dan resolve scan barcode (plan 2026-12-05-gudang-p3-api-alur-baru Task 4,
-- spec 2026-12-05-gudang-menu-review-design §4.2, §5.4, §5.5-H).

-- name: InsertStockOutage :one
INSERT INTO inventory.stock_outage (
    company_id, merchant_id, item_id, location_id,
    requested_qty, available_qty, source, ref_id, reason, created_by
) VALUES ($1, $2, $3, $4, $5, $6, 'material_request', $7, $8, $9)
RETURNING id;

-- name: ListStockOutages :many
SELECT o.id, o.item_id, o.location_id, o.requested_qty, o.available_qty,
       o.status, o.reason, o.created_at,
       i.code AS item_code, i.name AS item_name
FROM inventory.stock_outage o
JOIN inventory.item i ON i.id = o.item_id
WHERE o.merchant_id = $1
  AND (sqlc.narg('status')::text IS NULL OR sqlc.narg('status')::text = '' OR o.status = sqlc.narg('status')::text)
ORDER BY o.created_at DESC, o.id DESC
LIMIT $2 OFFSET $3;

-- name: CountStockOutages :one
SELECT count(*) FROM inventory.stock_outage o
WHERE o.merchant_id = $1
  AND (sqlc.narg('status')::text IS NULL OR sqlc.narg('status')::text = '' OR o.status = sqlc.narg('status')::text);

-- name: GetFridgeTempLogByID :one
SELECT id, company_id, merchant_id, fridge_id, logged_at, temperature, taken_by, note
FROM inventory.fridge_temp_log
WHERE id = $1;

-- name: GetFridgeTempLogAck :one
SELECT log_id, handled_by, handled_at, note
FROM inventory.fridge_temp_log_ack
WHERE log_id = $1;

-- name: InsertFridgeTempLogAck :exec
INSERT INTO inventory.fridge_temp_log_ack (log_id, handled_by, note)
VALUES ($1, $2, $3);

-- name: GetItemBarcodeResolve :one
SELECT b.id, b.barcode, b.kind, b.merchant_id, b.item_id,
       i.code AS item_code, i.name AS item_name
FROM inventory.item_barcode b
JOIN inventory.item i ON i.id = b.item_id
WHERE b.barcode = $1
  AND b.active
  AND b.kind = sqlc.arg('kind')::text
  AND (sqlc.arg('merchant_filter')::uuid IS NULL OR b.merchant_id = sqlc.arg('merchant_filter')::uuid OR b.merchant_id IS NULL)
ORDER BY b.merchant_id NULLS LAST, b.created_at DESC
LIMIT 1;
