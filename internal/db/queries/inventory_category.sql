-- Query kategori barang (fondasi barang — spec §5.1/§5.2).

-- name: ListInventoryCategories :many
-- Kategori aktif per company + jumlah item langsung dan total (termasuk turunan).
WITH RECURSIVE desc_map AS (
    SELECT id AS cat_id, id AS desc_id
      FROM inventory.category
     WHERE company_id = sqlc.arg('company_id')::uuid AND deleted_at IS NULL
    UNION ALL
    SELECT dm.cat_id, c.id
      FROM inventory.category c
      JOIN desc_map dm ON c.parent_id = dm.desc_id
     WHERE c.deleted_at IS NULL
)
SELECT c.id, c.company_id, c.parent_id, c.name, c.description,
       c.created_at, c.updated_at, c.row_version,
       (SELECT COUNT(*) FROM inventory.item i
         WHERE i.category_id = c.id AND i.deleted_at IS NULL) AS item_count_direct,
       (SELECT COUNT(*) FROM inventory.item i
          JOIN desc_map dm ON i.category_id = dm.desc_id
         WHERE dm.cat_id = c.id AND i.deleted_at IS NULL) AS item_count_total
  FROM inventory.category c
 WHERE c.company_id = sqlc.arg('company_id')::uuid AND c.deleted_at IS NULL
   AND (sqlc.narg('q')::text IS NULL OR c.name ILIKE '%' || sqlc.narg('q')::text || '%')
   AND (sqlc.narg('parent_id')::uuid IS NULL OR c.parent_id = sqlc.narg('parent_id')::uuid)
 ORDER BY c.name
 LIMIT sqlc.arg('row_limit')::integer OFFSET sqlc.arg('row_offset')::integer;

-- name: CountInventoryCategories :one
SELECT COUNT(*)
  FROM inventory.category c
 WHERE c.company_id = sqlc.arg('company_id')::uuid AND c.deleted_at IS NULL
   AND (sqlc.narg('q')::text IS NULL OR c.name ILIKE '%' || sqlc.narg('q')::text || '%')
   AND (sqlc.narg('parent_id')::uuid IS NULL OR c.parent_id = sqlc.narg('parent_id')::uuid);

-- name: GetInventoryCategoryByID :one
SELECT * FROM inventory.category WHERE id = $1 AND deleted_at IS NULL;

-- name: CreateInventoryCategory :one
INSERT INTO inventory.category (company_id, parent_id, name, description, created_by)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: UpdateInventoryCategory :one
UPDATE inventory.category SET
    name        = COALESCE(sqlc.narg('name')::text, name),
    description = COALESCE(sqlc.narg('description')::text, description),
    parent_id   = COALESCE(sqlc.narg('parent_id')::uuid, parent_id),
    updated_by  = sqlc.arg('updated_by')::uuid
 WHERE id = sqlc.arg('category_id')::uuid
   AND row_version = sqlc.arg('expected_row_version')::integer
   AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteInventoryCategory :execrows
UPDATE inventory.category SET deleted_at = now(), deleted_by = sqlc.arg('deleted_by')::uuid
 WHERE id = sqlc.arg('category_id')::uuid AND deleted_at IS NULL;

-- name: CountActiveCategoryChildren :one
SELECT COUNT(*) FROM inventory.category
 WHERE parent_id = $1 AND deleted_at IS NULL;

-- name: CountItemsInCategory :one
SELECT COUNT(*) FROM inventory.item
 WHERE category_id = $1 AND deleted_at IS NULL;

-- ResolveCategoryPath: path kategori dari daftar nama per level (dipisah
-- literal " > " di pemanggil) → id kategori terdalam, NULL bila tidak cocok
-- (impor CSV §5.6 — kategori HARUS sudah terdaftar, tidak auto-buat).
-- name: ResolveCategoryPath :one
WITH RECURSIVE walk(cat_id, parent_id, lvl) AS (
    SELECT c.id, c.parent_id, 1
      FROM inventory.category c
     WHERE c.company_id = sqlc.arg('company_id')::uuid
       AND c.deleted_at IS NULL
       AND c.parent_id IS NULL
       AND c.name = (sqlc.arg('path_names')::text[])[1]
    UNION ALL
    SELECT c.id, c.parent_id, w.lvl + 1
      FROM walk w
      JOIN inventory.category c ON c.parent_id = w.cat_id
     WHERE c.deleted_at IS NULL
       AND w.lvl + 1 <= array_length(sqlc.arg('path_names')::text[], 1)
       AND c.name = (sqlc.arg('path_names')::text[])[w.lvl + 1]
)
SELECT (array_agg(cat_id) FILTER (WHERE lvl = array_length(sqlc.arg('path_names')::text[], 1)))[1]::uuid AS id
  FROM walk;

-- name: ListCategoryDescendants :many
-- Semua id kategori turunan (termasuk dirinya) — dipakai filter item per kategori.
WITH RECURSIVE tree AS (
    SELECT id FROM inventory.category WHERE id = sqlc.arg('category_id')::uuid
    UNION ALL
    SELECT c.id FROM inventory.category c
      JOIN tree t ON c.parent_id = t.id
     WHERE c.deleted_at IS NULL
)
SELECT id FROM tree;
