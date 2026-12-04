-- internal/db/queries/service_item_material.sql
-- core.service_item_material (migration 000117, spec
-- 2026-12-04-cppt-tindakan-revisi-design §4.2): kit bahan standar per
-- service item prosedur.

-- ListServiceItemMaterialActive — active kit lines of one service item with
-- the display names and the item kind (needed to resolve per-line origin).
-- name: ListServiceItemMaterialActive :many
SELECT sim.id, sim.service_item_id, sim.item_id, sim.quantity, sim.unit_id, sim.note,
       i.name AS item_name, i.item_kind AS item_kind,
       u.name AS unit_name
FROM core.service_item_material sim
JOIN inventory.item i ON i.id = sim.item_id AND i.is_active AND i.deleted_at IS NULL
JOIN inventory.item_unit iu ON iu.id = sim.unit_id
JOIN inventory.unit u ON u.id = iu.unit_id
WHERE sim.service_item_id = $1 AND sim.deleted_at IS NULL
ORDER BY i.name;

-- GetServiceItemMaterial — one active kit line.
-- name: GetServiceItemMaterial :one
SELECT * FROM core.service_item_material
WHERE service_item_id = $1 AND item_id = $2 AND deleted_at IS NULL;

-- UpsertServiceItemMaterial — insert the line, or reactivate a soft-deleted
-- row when one exists (unique index uq_service_item_material_active only
-- covers active rows, so a reactivated row keeps its id).
-- name: UpsertServiceItemMaterial :one
WITH upd AS (
    UPDATE core.service_item_material
       SET quantity = $5, unit_id = $6, note = $7,
           deleted_at = NULL, deleted_by = NULL
     WHERE core.service_item_material.service_item_id = $3
       AND core.service_item_material.item_id = $4
       AND core.service_item_material.deleted_at IS NOT NULL
    RETURNING *
), ins AS (
    INSERT INTO core.service_item_material
        (company_id, merchant_id, service_item_id, item_id, quantity, unit_id, note, created_by)
    SELECT $1, $2, $3, $4, $5, $6, $7, $8
    WHERE NOT EXISTS (SELECT 1 FROM upd)
    RETURNING *
)
SELECT * FROM upd UNION ALL SELECT * FROM ins;

-- SoftDeleteServiceItemsNotIn — soft-delete every active kit line whose item
-- is no longer part of the PUT payload.
-- name: SoftDeleteServiceItemsNotIn :execrows
UPDATE core.service_item_material
   SET deleted_at = now(), deleted_by = $3
 WHERE service_item_id = $1
   AND deleted_at IS NULL
   AND NOT (item_id = ANY($2::uuid[]));

-- SoftDeleteServiceItemMaterial — soft-delete one kit line.
-- name: SoftDeleteServiceItemMaterial :execrows
UPDATE core.service_item_material
   SET deleted_at = now(), deleted_by = $3
 WHERE service_item_id = $1 AND item_id = $2 AND deleted_at IS NULL;
