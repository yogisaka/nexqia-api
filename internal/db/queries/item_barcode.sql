-- internal/db/queries/item_barcode.sql
-- Master barcode item gudang (plan 2026-12-05-gudang-p3-api-alur-baru
-- Task 6, migrasi 000125): CRUD barcode sisi gudang. merchant_id NULL =
-- barcode global level company — ikut tampil di list merchant (scan resolve
-- juga membolehkan fallback global, queries/stock_outage.sql GetItemBarcodeResolve).

-- name: InsertItemBarcode :one
-- company_id diambil dari item (item company-scoped, sudah divalidasi ada —
-- FK menjamin konsistensi tenant tanpa query tambahan).
INSERT INTO inventory.item_barcode AS b (company_id, merchant_id, item_id, barcode, kind)
VALUES ((SELECT i.company_id FROM inventory.item i WHERE i.id = sqlc.arg('item_id')), sqlc.arg('merchant_id'), sqlc.arg('item_id')::uuid, sqlc.arg('barcode'), sqlc.arg('kind'))
RETURNING b.id;

-- name: ExistsItemBarcodeDuplicate :one
-- Dup-check handler (plan Task 3: merchant_id IS NOT DISTINCT FROM $2) —
-- index sentinel COALESCE menutup merchant_id NULL, soft-deleted tetap
-- mengikat (unique index tanpa WHERE active).
SELECT EXISTS(
    SELECT 1 FROM inventory.item_barcode
    WHERE barcode = $1 AND merchant_id IS NOT DISTINCT FROM $2
);

-- name: ListMerchantItemBarcodes :many
SELECT b.id, b.company_id, b.merchant_id, b.item_id, b.barcode, b.kind,
       b.active, b.created_at,
       i.code AS item_code, i.name AS item_name
FROM inventory.item_barcode b
JOIN inventory.item i ON i.id = b.item_id
WHERE (b.merchant_id = $1 OR b.merchant_id IS NULL)
  AND (sqlc.narg('q')::text IS NULL OR b.barcode ILIKE '%' || sqlc.narg('q')::text || '%')
ORDER BY b.created_at DESC, b.id DESC
LIMIT $2 OFFSET $3;

-- name: CountMerchantItemBarcodes :one
SELECT count(*)
FROM inventory.item_barcode b
WHERE (b.merchant_id = $1 OR b.merchant_id IS NULL)
  AND (sqlc.narg('q')::text IS NULL OR b.barcode ILIKE '%' || sqlc.narg('q')::text || '%');

-- name: GetItemBarcodeByID :one
SELECT id, company_id, merchant_id, item_id, barcode, kind, active
FROM inventory.item_barcode
WHERE id = $1;

-- name: SoftDeleteItemBarcode :execrows
UPDATE inventory.item_barcode SET active = false
WHERE id = $1 AND merchant_id = $2;
