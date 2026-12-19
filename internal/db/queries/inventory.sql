-- internal/db/queries/inventory.sql
-- inventory.unit dictionary, company-level item master, packaging and
-- ingredients (spec 2026-10-07-tariff-c-drug-master-pricing §3.2-§3.5).
-- Multi-table queries qualify every column with its table alias (lesson from
-- ReopenPreviousPriceVersion: sqlc rejects the ambiguous unqualified form).

-- name: ListInventoryUnits :many
SELECT u.id, u.code, u.name, u.ucum_code
FROM inventory.unit u
ORDER BY u.sort_order;

-- name: GetInventoryUnitByID :one
SELECT u.* FROM inventory.unit u WHERE u.id = $1;

-- name: CreateInventoryItem :one
INSERT INTO inventory.item (
    company_id, code, name, item_kind, pricing_category, base_unit_id,
    kfa_code, kfa_pov_code, non_kfa, non_kfa_reason, nie,
    dosage_form, drug_class, is_oot, is_fornas, fornas_period, is_high_alert,
    fornas_start, fornas_end,
    is_lasa, lasa_note, is_generic, het_amount, het_effective_from,
    min_fraction, no_crush, bud_after_open_hours,
    bud_after_reconstitution_hours, is_single_dose, storage_temp,
    track_batch, track_expiry, track_serial, is_active,
    manufacturer_id, category_id, is_prescribable, is_consumable,
    created_by, updated_by
) VALUES (
    $1, $2, $3, $4, $5, $6,
    $7, $8, $9, $10, $11,
    $12, $13, $14, $15, $16, $17,
    $18, $19, $20, $21, $22,
    $23, $24, $25,
    $26, $27, $28,
    $29, $30, $31, $32,
    $33, $34, $35, $36,
    $37, $38, $39, $40
)
RETURNING *;

-- name: MaxItemCodeSeq :one
-- Nomor terbesar suffix kode otomatis "ITM-<n>" milik satu company (hanya
-- baris live; MAX tanpa baris tetap mengembalikan satu baris NULL).
SELECT COALESCE(MAX(substring(i.code from '^ITM-([0-9]+)$')::bigint), 0)::bigint AS max_seq
FROM inventory.item i
WHERE i.company_id = $1 AND i.code ~ '^ITM-[0-9]{4,}$' AND i.deleted_at IS NULL;

-- name: GetInventoryItemByID :one
SELECT i.* FROM inventory.item i WHERE i.id = $1 AND i.deleted_at IS NULL;

-- name: ListInventoryItems :many
-- cat_path mirrors ListInventoryItemsExport: one row per ancestor level (node
-- first, root last); category_path below aggregates the path ROOT first.
-- (sqlc's engine rejects a recursive CTE nested in a LATERAL join, so the
-- CTE lives at the top level and the aggregation is a correlated subquery.)
WITH RECURSIVE cat_path(node_id, cat_id, parent_id, depth, name) AS (
    SELECT c.id, c.id, c.parent_id, 0, c.name
      FROM inventory.category c
     WHERE c.company_id = sqlc.arg('company_id')::uuid AND c.deleted_at IS NULL
    UNION ALL
    SELECT cp.node_id, c.id, c.parent_id, cp.depth + 1, c.name
      FROM cat_path cp
      JOIN inventory.category c ON c.id = cp.parent_id
     WHERE c.deleted_at IS NULL
)
SELECT i.id, i.code, i.name, i.item_kind, i.pricing_category, i.drug_class,
       u.code AS base_unit_code, i.kfa_code, i.non_kfa, i.het_amount, i.is_active,
       i.manufacturer_id, m.name AS manufacturer_name, i.category_id, i.is_prescribable, i.is_consumable,
       i.is_oot, i.is_fornas, i.is_high_alert, i.is_lasa, i.row_version,
       (SELECT string_agg(cp.name, ' › ' ORDER BY cp.depth DESC)
          FROM cat_path cp WHERE cp.node_id = i.category_id) AS category_path,
       (SELECT string_agg(un.code, ' › ' ORDER BY iu.factor DESC, iu.id DESC)
          FROM inventory.item_unit iu
          JOIN inventory.unit un ON un.id = iu.unit_id
         WHERE iu.item_id = i.id AND iu.is_active) AS kemasan_chain
FROM inventory.item i
JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN inventory.manufacturer m ON m.id = i.manufacturer_id
WHERE i.company_id = sqlc.arg('company_id')::uuid AND i.deleted_at IS NULL
  AND (sqlc.narg('item_kind')::text IS NULL OR i.item_kind = sqlc.narg('item_kind')::text)
  AND (sqlc.narg('is_active')::boolean IS NULL OR i.is_active = sqlc.narg('is_active')::boolean)
  AND (sqlc.narg('q')::text IS NULL OR i.code ILIKE '%' || sqlc.narg('q')::text || '%' OR i.name ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('category_ids')::uuid[] IS NULL OR i.category_id = ANY(sqlc.narg('category_ids')::uuid[]))
  AND (sqlc.narg('prescribable')::boolean IS NULL OR i.is_prescribable = sqlc.narg('prescribable')::boolean)
  AND (sqlc.narg('consumable')::boolean IS NULL OR i.is_consumable = sqlc.narg('consumable')::boolean)
  AND (sqlc.narg('uncategorized')::boolean IS NOT TRUE OR i.category_id IS NULL)
  AND (sqlc.narg('manufacturer_id')::uuid IS NULL OR i.manufacturer_id = sqlc.narg('manufacturer_id')::uuid)
ORDER BY i.name
LIMIT sqlc.arg('row_limit')::integer OFFSET sqlc.arg('row_offset')::integer;

-- name: CountInventoryItems :one
SELECT COUNT(*)
FROM inventory.item i
WHERE i.company_id = sqlc.arg('company_id')::uuid AND i.deleted_at IS NULL
  AND (sqlc.narg('item_kind')::text IS NULL OR i.item_kind = sqlc.narg('item_kind')::text)
  AND (sqlc.narg('is_active')::boolean IS NULL OR i.is_active = sqlc.narg('is_active')::boolean)
  AND (sqlc.narg('q')::text IS NULL OR i.code ILIKE '%' || sqlc.narg('q')::text || '%' OR i.name ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('category_ids')::uuid[] IS NULL OR i.category_id = ANY(sqlc.narg('category_ids')::uuid[]))
  AND (sqlc.narg('prescribable')::boolean IS NULL OR i.is_prescribable = sqlc.narg('prescribable')::boolean)
  AND (sqlc.narg('consumable')::boolean IS NULL OR i.is_consumable = sqlc.narg('consumable')::boolean)
  AND (sqlc.narg('uncategorized')::boolean IS NOT TRUE OR i.category_id IS NULL)
  AND (sqlc.narg('manufacturer_id')::uuid IS NULL OR i.manufacturer_id = sqlc.narg('manufacturer_id')::uuid);

-- name: ListItemCategoryPath :many
-- Rantai nama kategori dari node ke root (baris pertama = node, terakhir = root).
WITH RECURSIVE path AS (
    SELECT id, parent_id, name FROM inventory.category WHERE id = sqlc.arg('category_id')::uuid
    UNION ALL
    SELECT c.id, c.parent_id, c.name FROM inventory.category c
      JOIN path p ON c.id = p.parent_id
)
SELECT name FROM path;

-- name: UpdateInventoryItem :one
UPDATE inventory.item i SET
    name = COALESCE(sqlc.narg('name')::text, i.name),
    kfa_code = COALESCE(sqlc.narg('kfa_code')::text, i.kfa_code),
    kfa_pov_code = COALESCE(sqlc.narg('kfa_pov_code')::text, i.kfa_pov_code),
    non_kfa = COALESCE(sqlc.narg('non_kfa')::boolean, i.non_kfa),
    non_kfa_reason = COALESCE(sqlc.narg('non_kfa_reason')::text, i.non_kfa_reason),
    nie = COALESCE(sqlc.narg('nie')::text, i.nie),
    -- 4 kolom clearable: nilai NULL eksplisit (bukan COALESCE) — handler
    -- mengirim keep-current atau NULL ("" dari FE = clear).
    manufacturer_id = sqlc.narg('manufacturer_id')::uuid,
    category_id = COALESCE(sqlc.narg('category_id')::uuid, i.category_id),
    is_prescribable = COALESCE(sqlc.narg('is_prescribable')::boolean, i.is_prescribable),
    is_consumable = COALESCE(sqlc.narg('is_consumable')::boolean, i.is_consumable),
    dosage_form = COALESCE(sqlc.narg('dosage_form')::text, i.dosage_form),
    drug_class = COALESCE(sqlc.narg('drug_class')::text, i.drug_class),
    is_oot = COALESCE(sqlc.narg('is_oot')::boolean, i.is_oot),
    is_fornas = COALESCE(sqlc.narg('is_fornas')::boolean, i.is_fornas),
    fornas_period = COALESCE(sqlc.narg('fornas_period')::text, i.fornas_period),
    fornas_start = sqlc.narg('fornas_start')::date,
    fornas_end = sqlc.narg('fornas_end')::date,
    is_high_alert = COALESCE(sqlc.narg('is_high_alert')::boolean, i.is_high_alert),
    is_lasa = COALESCE(sqlc.narg('is_lasa')::boolean, i.is_lasa),
    lasa_note = COALESCE(sqlc.narg('lasa_note')::text, i.lasa_note),
    is_generic = COALESCE(sqlc.narg('is_generic')::boolean, i.is_generic),
    -- het_amount non-COALESCE (pair chk_item_het_pair dengan
    -- het_effective_from di atas): handler mengirim keep-current atau NULL.
    het_amount = sqlc.narg('het_amount')::numeric,
    het_effective_from = sqlc.narg('het_effective_from')::date,
    min_fraction = COALESCE(sqlc.narg('min_fraction')::numeric, i.min_fraction),
    no_crush = COALESCE(sqlc.narg('no_crush')::boolean, i.no_crush),
    bud_after_open_hours = COALESCE(sqlc.narg('bud_after_open_hours')::integer, i.bud_after_open_hours),
    bud_after_reconstitution_hours = COALESCE(sqlc.narg('bud_after_reconstitution_hours')::integer, i.bud_after_reconstitution_hours),
    is_single_dose = COALESCE(sqlc.narg('is_single_dose')::boolean, i.is_single_dose),
    storage_temp = COALESCE(sqlc.narg('storage_temp')::text, i.storage_temp),
    track_batch = COALESCE(sqlc.narg('track_batch')::boolean, i.track_batch),
    track_expiry = COALESCE(sqlc.narg('track_expiry')::boolean, i.track_expiry),
    track_serial = COALESCE(sqlc.narg('track_serial')::boolean, i.track_serial),
    is_active = COALESCE(sqlc.narg('is_active')::boolean, i.is_active),
    updated_by = sqlc.arg('updated_by')::uuid
WHERE i.id = sqlc.arg('item_id')::uuid
  AND i.row_version = sqlc.arg('expected_row_version')::integer
  AND i.deleted_at IS NULL
RETURNING i.*;

-- name: SoftDeleteInventoryItem :execrows
UPDATE inventory.item i SET deleted_at = now(), deleted_by = sqlc.arg('deleted_by')::uuid
WHERE i.id = sqlc.arg('item_id')::uuid AND i.deleted_at IS NULL;

-- name: ListInventoryItemIngredients :many
SELECT gi.* FROM inventory.item_ingredient gi
WHERE gi.item_id = $1
ORDER BY gi.sort_order, gi.id;

-- name: DeleteInventoryItemIngredients :execrows
DELETE FROM inventory.item_ingredient gi WHERE gi.item_id = $1;

-- name: InsertInventoryItemIngredient :one
INSERT INTO inventory.item_ingredient (
    company_id, item_id, ingredient_code, ingredient_name, strength,
    strength_unit, per_quantity, per_unit, sort_order
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: ListInventoryItemUnits :many
SELECT iu.*, u.code AS unit_code, u.name AS unit_name
FROM inventory.item_unit iu
JOIN inventory.unit u ON u.id = iu.unit_id
WHERE iu.item_id = $1 AND iu.is_active
ORDER BY iu.factor, iu.id;

-- name: GetInventoryItemUnitByID :one
SELECT iu.*, u.code AS unit_code, u.name AS unit_name
FROM inventory.item_unit iu
JOIN inventory.unit u ON u.id = iu.unit_id
WHERE iu.id = $1;

-- name: InsertInventoryItemUnit :one
INSERT INTO inventory.item_unit (
    company_id, item_id, unit_id, factor, kfa_packaging_code,
    is_default_purchase, is_default_issue, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: ClearInventoryItemDefaultPurchase :execrows
UPDATE inventory.item_unit iu SET is_default_purchase = false
WHERE iu.item_id = $1 AND iu.is_default_purchase;

-- name: ClearInventoryItemDefaultIssue :execrows
UPDATE inventory.item_unit iu SET is_default_issue = false
WHERE iu.item_id = $1 AND iu.is_default_issue;

-- name: UpdateInventoryItemUnit :one
UPDATE inventory.item_unit iu SET
    is_active = COALESCE(sqlc.narg('is_active')::boolean, iu.is_active),
    is_default_purchase = COALESCE(sqlc.narg('is_default_purchase')::boolean, iu.is_default_purchase),
    is_default_issue = COALESCE(sqlc.narg('is_default_issue')::boolean, iu.is_default_issue),
    kfa_packaging_code = COALESCE(sqlc.narg('kfa_packaging_code')::text, iu.kfa_packaging_code)
WHERE iu.id = sqlc.arg('item_unit_id')::uuid
RETURNING iu.*;

-- §3.6 per-merchant formulary (spec §4.1). Every column of the multi-table
-- row queries is aliased and qualified.
-- name: ListMerchantFormulary :many
SELECT mi.id, mi.service_item_id, mi.default_location_id, mi.is_active,
       mi.reference_amount, mi.reference_item_unit_id, mi.reference_factor,
       mi.reference_updated_at, mi.row_version,
       i.id AS item_id, i.code AS item_code, i.name AS item_name,
       i.item_kind AS item_kind, i.pricing_category AS item_pricing_category,
       i.drug_class AS item_drug_class, i.het_amount AS item_het_amount,
       u.code AS base_unit_code, ru.code AS reference_unit_code
FROM inventory.merchant_item mi
JOIN inventory.item i ON i.id = mi.item_id
JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN inventory.item_unit riu ON riu.id = mi.reference_item_unit_id
LEFT JOIN inventory.unit ru ON ru.id = riu.unit_id
WHERE mi.merchant_id = sqlc.arg('merchant_id')::uuid AND mi.deleted_at IS NULL
  AND (sqlc.narg('q')::text IS NULL OR i.code ILIKE '%' || sqlc.narg('q')::text || '%' OR i.name ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('is_active')::boolean IS NULL OR mi.is_active = sqlc.narg('is_active')::boolean)
ORDER BY i.name;

-- name: GetMerchantFormularyRow :one
SELECT mi.id, mi.service_item_id, mi.default_location_id, mi.is_active,
       mi.reference_amount, mi.reference_item_unit_id, mi.reference_factor,
       mi.reference_updated_at, mi.row_version,
       i.id AS item_id, i.code AS item_code, i.name AS item_name,
       i.item_kind AS item_kind, i.pricing_category AS item_pricing_category,
       i.drug_class AS item_drug_class, i.het_amount AS item_het_amount,
       u.code AS base_unit_code, ru.code AS reference_unit_code
FROM inventory.merchant_item mi
JOIN inventory.item i ON i.id = mi.item_id
JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN inventory.item_unit riu ON riu.id = mi.reference_item_unit_id
LEFT JOIN inventory.unit ru ON ru.id = riu.unit_id
WHERE mi.id = $1 AND mi.deleted_at IS NULL;

-- Soft delete one formulary entry (plan 2026-12-05-barang-obat-fondasi-c Task 5).
-- name: DeleteMerchantFormularyEntry :many
UPDATE inventory.merchant_item
SET deleted_at = now(), deleted_by = sqlc.arg('deleted_by')::uuid
WHERE id = sqlc.arg('id')::uuid AND deleted_at IS NULL
RETURNING id, service_item_id;

-- Soft delete the tariff service_item paired with a formulary entry (same
-- plan); deleted_by is nullable on core.service_item but always set here —
-- chk_service_item_soft_delete requires deleted_at ⇒ deleted_by.
-- name: DeleteFormularyServiceItem :execrows
UPDATE core.service_item
SET deleted_at = now(), deleted_by = sqlc.arg('deleted_by')::uuid
WHERE id = sqlc.arg('id')::uuid AND deleted_at IS NULL;

-- Formulary paged + count (spec 2026-12-05-barang-obat-fondasi §5.2/Plan E).
-- Kolom sama dengan ListMerchantFormulary + is_prescribable/is_consumable +
-- lokasi default (kode + nama).
-- name: ListMerchantFormularyPaged :many
SELECT mi.id, mi.service_item_id, mi.default_location_id, mi.is_active,
       mi.reference_amount, mi.reference_item_unit_id, mi.reference_factor,
       mi.reference_updated_at, mi.row_version,
       i.id AS item_id, i.code AS item_code, i.name AS item_name,
       i.item_kind AS item_kind, i.pricing_category AS item_pricing_category,
       i.drug_class AS item_drug_class, i.het_amount AS item_het_amount,
       i.is_prescribable AS is_prescribable, i.is_consumable AS is_consumable,
       u.code AS base_unit_code, ru.code AS reference_unit_code,
       loc.code AS location_code, loc.name AS location_name
FROM inventory.merchant_item mi
JOIN inventory.item i ON i.id = mi.item_id
JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN inventory.item_unit riu ON riu.id = mi.reference_item_unit_id
LEFT JOIN inventory.unit ru ON ru.id = riu.unit_id
LEFT JOIN core.location loc ON loc.id = mi.default_location_id
WHERE mi.merchant_id = sqlc.arg('merchant_id')::uuid AND mi.deleted_at IS NULL
  AND (sqlc.narg('q')::text IS NULL OR i.code ILIKE '%' || sqlc.narg('q')::text || '%' OR i.name ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('default_location_id')::uuid IS NULL OR mi.default_location_id = sqlc.narg('default_location_id')::uuid)
  AND (sqlc.narg('is_active')::boolean IS NULL OR mi.is_active = sqlc.narg('is_active')::boolean)
ORDER BY i.name
LIMIT sqlc.arg('row_limit')::integer OFFSET sqlc.arg('row_offset')::integer;

-- name: CountMerchantFormulary :one
SELECT COUNT(*)
FROM inventory.merchant_item mi
JOIN inventory.item i ON i.id = mi.item_id
WHERE mi.merchant_id = sqlc.arg('merchant_id')::uuid AND mi.deleted_at IS NULL
  AND (sqlc.narg('q')::text IS NULL OR i.code ILIKE '%' || sqlc.narg('q')::text || '%' OR i.name ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('default_location_id')::uuid IS NULL OR mi.default_location_id = sqlc.narg('default_location_id')::uuid)
  AND (sqlc.narg('is_active')::boolean IS NULL OR mi.is_active = sqlc.narg('is_active')::boolean);

-- Impor/ekspor helper (spec §5.6/§9.4). category_path = nama per level
-- dipisah literal " > " (root dulu); packages = "unit:factor;…" urut factor.
-- name: ListInventoryItemsExport :many
WITH RECURSIVE cat_path(node_id, cat_id, parent_id, depth, name) AS (
    SELECT c.id, c.id, c.parent_id, 0, c.name
      FROM inventory.category c
     WHERE c.company_id = sqlc.arg('company_id')::uuid AND c.deleted_at IS NULL
    UNION ALL
    SELECT cp.node_id, c.id, c.parent_id, cp.depth + 1, c.name
      FROM cat_path cp
      JOIN inventory.category c ON c.id = cp.parent_id
     WHERE c.deleted_at IS NULL
)
SELECT i.code, i.name, i.item_kind,
       (SELECT string_agg(cp.name, ' > ' ORDER BY cp.depth DESC)
          FROM cat_path cp
         WHERE cp.node_id = i.category_id) AS category_path,
       u.code AS base_unit_code,
       (SELECT string_agg(u2.code || ':' || trim(to_char(iu.factor, 'FM990.999'), '.'), ';' ORDER BY iu.factor)
          FROM inventory.item_unit iu
          JOIN inventory.unit u2 ON u2.id = iu.unit_id
         WHERE iu.item_id = i.id AND iu.is_active) AS packages,
       i.is_prescribable, i.is_consumable,
       m.name AS manufacturer_name,
       i.kfa_code, i.kfa_pov_code, i.nie, i.drug_class,
       i.storage_temp, i.min_fraction, i.het_amount
FROM inventory.item i
JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN inventory.manufacturer m ON m.id = i.manufacturer_id
WHERE i.company_id = sqlc.arg('company_id')::uuid
  AND i.deleted_at IS NULL AND i.is_active
ORDER BY i.code;

-- Lookup unit untuk impor/ekspor: template/CSV memakai KODE unit
-- (tablet, kapsul) — cocokkan code lowercase dulu, fallback nama
-- (migrasi 000067:14 — code UNIQUE).
-- name: GetInventoryUnitByCode :one
SELECT u.* FROM inventory.unit u
WHERE LOWER(u.code) = LOWER(sqlc.arg('unit_code')::text)
   OR LOWER(u.name) = LOWER(sqlc.arg('unit_code')::text)
ORDER BY (LOWER(u.code) = LOWER(sqlc.arg('unit_code')::text)) DESC, u.sort_order
LIMIT 1;

-- name: GetInventoryItemByCode :one
SELECT i.* FROM inventory.item i
WHERE i.company_id = sqlc.arg('company_id')::uuid AND i.code = sqlc.arg('code')::text
  AND i.deleted_at IS NULL;

-- name: GetMerchantItemByID :one
SELECT mi.* FROM inventory.merchant_item mi
WHERE mi.id = $1 AND mi.deleted_at IS NULL;

-- name: GetMerchantItemByMerchantItem :one
SELECT mi.* FROM inventory.merchant_item mi
WHERE mi.merchant_id = $1 AND mi.item_id = $2 AND mi.deleted_at IS NULL;

-- name: InsertMerchantItem :one
INSERT INTO inventory.merchant_item (
    company_id, merchant_id, item_id, service_item_id, default_location_id,
    is_active, created_by
) VALUES ($1, $2, $3, $4, $5, TRUE, $6)
RETURNING *;

-- name: UpdateMerchantItem :one
UPDATE inventory.merchant_item mi SET
    is_active = COALESCE(sqlc.narg('is_active')::boolean, mi.is_active),
    default_location_id = COALESCE(sqlc.narg('default_location_id')::uuid, mi.default_location_id),
    updated_by = sqlc.arg('updated_by')::uuid
WHERE mi.id = sqlc.arg('merchant_item_id')::uuid
  AND mi.row_version = sqlc.arg('expected_row_version')::integer
  AND mi.deleted_at IS NULL
RETURNING mi.*;

-- name: SetMerchantItemReference :one
UPDATE inventory.merchant_item mi SET
    reference_amount = sqlc.arg('reference_amount')::numeric,
    reference_item_unit_id = sqlc.arg('reference_item_unit_id')::uuid,
    reference_factor = sqlc.arg('reference_factor')::numeric,
    reference_updated_at = now(),
    reference_updated_by = sqlc.arg('reference_updated_by')::uuid,
    updated_by = sqlc.arg('reference_updated_by')::uuid
WHERE mi.id = sqlc.arg('merchant_item_id')::uuid AND mi.deleted_at IS NULL
RETURNING mi.*;

-- name: SetServiceItemActive :execrows
UPDATE core.service_item s SET
    is_active = sqlc.arg('is_active')::boolean,
    updated_by = sqlc.arg('updated_by')::uuid
WHERE s.id = sqlc.arg('service_item_id')::uuid AND s.deleted_at IS NULL;

-- §4.2 margin rules per price list × pricing category (spec
-- 2026-10-07-tariff-c-drug-master-pricing §3.7).

-- name: ListMarginRules :many
SELECT * FROM inventory.margin_rule WHERE price_list_id = $1 ORDER BY pricing_category;

-- name: DeleteMarginRules :exec
DELETE FROM inventory.margin_rule WHERE price_list_id = $1;

-- name: InsertMarginRule :exec
INSERT INTO inventory.margin_rule (
    company_id, merchant_id, price_list_id, pricing_category,
    margin_percent, rounding_unit, auto_approve, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ListMarginRulesForItem :many
-- Margin rules of one merchant matching the item category, on live, active,
-- non-derived lists only (derived lists adjust the base price instead).
SELECT mr.* FROM inventory.margin_rule mr
JOIN core.price_list pl ON pl.id = mr.price_list_id
WHERE mr.merchant_id = $1 AND mr.pricing_category = $2
  AND pl.deleted_at IS NULL AND pl.is_active AND pl.base_price_list_id IS NULL;

-- name: GetItemPricingInfo :one
SELECT pricing_category, het_amount, het_effective_from
FROM inventory.item WHERE id = $1;

-- HET of the formulary item behind a service item (spec §4.3); no row means
-- the service item is not a formulary drug (no HET applies).
-- name: GetHETForServiceItem :one
SELECT i.het_amount, i.het_effective_from
FROM inventory.merchant_item mi
JOIN inventory.item i ON i.id = mi.item_id
WHERE mi.service_item_id = $1 AND mi.deleted_at IS NULL;

-- name: ListActiveMerchantItemsWithReference :many
SELECT * FROM inventory.merchant_item
WHERE merchant_id = $1 AND is_active AND deleted_at IS NULL
  AND reference_amount IS NOT NULL;

-- §4.2 sell price proposals (spec §3.8).

-- name: SupersedePendingProposals :exec
UPDATE inventory.price_proposal SET status = 'superseded'
WHERE merchant_item_id = $1 AND price_list_id = $2 AND status = 'pending';

-- name: InsertPriceProposal :one
INSERT INTO inventory.price_proposal (
    company_id, merchant_id, merchant_item_id, price_list_id, reason,
    current_amount, proposed_amount, het_capped, status, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: DecidePriceProposal :exec
UPDATE inventory.price_proposal SET
    status = sqlc.arg('status')::text,
    effective_from = sqlc.arg('effective_from')::date,
    decided_by = sqlc.arg('decided_by'),
    decided_at = now()
WHERE id = sqlc.arg('id')::uuid;

-- name: GetPriceProposalByID :one
SELECT * FROM inventory.price_proposal WHERE id = $1;

-- name: GetPriceProposalDetail :one
SELECT p.*, si.code AS item_code, si.name AS item_name,
       pl.code AS list_code, pl.name AS list_name
FROM inventory.price_proposal p
JOIN inventory.merchant_item mi ON mi.id = p.merchant_item_id
JOIN core.service_item si ON si.id = mi.service_item_id
JOIN core.price_list pl ON pl.id = p.price_list_id
WHERE p.id = $1;

-- name: ListPriceProposals :many
SELECT p.*, si.code AS item_code, si.name AS item_name,
       pl.code AS list_code, pl.name AS list_name
FROM inventory.price_proposal p
JOIN inventory.merchant_item mi ON mi.id = p.merchant_item_id
JOIN core.service_item si ON si.id = mi.service_item_id
JOIN core.price_list pl ON pl.id = p.price_list_id
WHERE p.merchant_id = $1
  AND mi.deleted_at IS NULL AND si.deleted_at IS NULL
  AND (sqlc.narg('status')::text IS NULL OR p.status = sqlc.narg('status')::text)
  AND (sqlc.narg('price_list_id')::uuid IS NULL OR p.price_list_id = sqlc.narg('price_list_id')::uuid)
ORDER BY p.created_at DESC
LIMIT 500;

-- name: CountPendingPriceProposals :one
SELECT count(*) FROM inventory.price_proposal p
JOIN inventory.merchant_item mi ON mi.id = p.merchant_item_id
WHERE p.merchant_id = $1 AND p.status = 'pending' AND mi.deleted_at IS NULL;

-- Kelengkapan master item (spec §5.2 GET /inventory/completeness).
-- Basis: item aktif per company.

-- name: CountCompletenessNoCategory :one
SELECT COUNT(*) FROM inventory.item i
WHERE i.company_id = sqlc.arg('company_id')::uuid
  AND i.deleted_at IS NULL AND i.is_active
  AND i.category_id IS NULL;

-- name: CountCompletenessNoReference :one
-- merchant_item aktif milik merchant company yang belum punya harga referensi.
SELECT COUNT(*) FROM inventory.merchant_item mi
JOIN core.merchant m ON m.id = mi.merchant_id
     AND m.deleted_at IS NULL AND m.company_id = sqlc.arg('company_id')::uuid
WHERE mi.deleted_at IS NULL
  AND mi.reference_amount IS NULL;

-- name: CountCompletenessNoLocation :one
-- Item aktif yang belum punya referensi merchant dengan lokasi default terisi.
SELECT COUNT(*) FROM inventory.item i
LEFT JOIN inventory.merchant_item mi
       ON mi.item_id = i.id AND mi.deleted_at IS NULL AND mi.default_location_id IS NOT NULL
WHERE i.company_id = sqlc.arg('company_id')::uuid
  AND i.deleted_at IS NULL AND i.is_active
  AND mi.id IS NULL;

-- name: CountCompletenessNoKfa :one
SELECT COUNT(*) FROM inventory.item i
WHERE i.company_id = sqlc.arg('company_id')::uuid
  AND i.deleted_at IS NULL AND i.is_active
  AND i.item_kind IN ('drug','vaccine')
  AND i.kfa_code IS NULL AND i.non_kfa = false;

-- name: CountCompletenessNoIngredient :one
SELECT COUNT(*) FROM inventory.item i
LEFT JOIN inventory.item_ingredient gi ON gi.item_id = i.id
WHERE i.company_id = sqlc.arg('company_id')::uuid
  AND i.deleted_at IS NULL AND i.is_active
  AND i.item_kind IN ('drug','vaccine')
  AND gi.item_id IS NULL;

-- name: ListInventoryItemDuplicates :many
-- Kandidat duplikat nama item (pg_trgm, ambang 0.45 — spec §5.2 D-BO-17).
SELECT i.*, similarity(i.name, sqlc.arg('q')::text)::float4 AS similarity
FROM inventory.item i
WHERE i.company_id = sqlc.arg('company_id')::uuid
  AND i.deleted_at IS NULL
  AND similarity(i.name, sqlc.arg('q')::text)::float4 >= 0.45
ORDER BY similarity(i.name, sqlc.arg('q')::text)::float4 DESC
LIMIT 10;

-- name: GetRateComponentByMerchantCode :one
SELECT * FROM core.rate_component WHERE merchant_id = $1 AND code = $2 AND deleted_at IS NULL;
