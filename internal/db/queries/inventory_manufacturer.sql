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
