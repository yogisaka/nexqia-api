-- Query master pabrik (fondasi barang — spec §5.1/§5.2).

-- name: ListInventoryManufacturers :many
SELECT * FROM inventory.manufacturer
 WHERE company_id = sqlc.arg('company_id')::uuid AND deleted_at IS NULL
   AND (sqlc.narg('q')::text IS NULL OR name ILIKE '%' || sqlc.narg('q')::text || '%')
 ORDER BY name
 LIMIT 50;

-- name: GetInventoryManufacturerByID :one
SELECT * FROM inventory.manufacturer WHERE id = $1 AND deleted_at IS NULL;

-- name: CreateInventoryManufacturer :one
INSERT INTO inventory.manufacturer (company_id, name, created_by)
VALUES ($1, $2, $3)
RETURNING *;

-- Get-or-create untuk impor CSV (spec §5.6; Task 3 auto-create pabrik).
-- Partial unique index uq_manufacturer_company_name_active (000120:84)
-- menuntut klausa WHERE deleted_at IS NULL di ON CONFLICT. Bila konflik →
-- DO NOTHING tanpa RETURNING row (pemanggil menangani ErrNoRows dengan
-- GetInventoryManufacturerByName).
-- name: GetOrCreateInventoryManufacturer :one
INSERT INTO inventory.manufacturer (id, company_id, name, created_by)
VALUES (sqlc.arg('id')::uuid, sqlc.arg('company_id')::uuid,
        sqlc.arg('name')::text, sqlc.arg('created_by')::uuid)
ON CONFLICT (company_id, name) WHERE deleted_at IS NULL DO NOTHING
RETURNING id;

-- name: GetInventoryManufacturerByName :one
SELECT id FROM inventory.manufacturer
WHERE company_id = sqlc.arg('company_id')::uuid
  AND name = sqlc.arg('name')::text
  AND deleted_at IS NULL;
