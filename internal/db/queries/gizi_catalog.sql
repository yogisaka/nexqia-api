-- Katalog pangan G2 (spec 2026-11-28-gizi-stunting-g2-design §6; migrasi 000112).
-- Katalog ref.* tidak di-RLS (global per edisi); edisi aktif = satu baris
-- food_catalog_edition dengan is_active (partial unique index).

-- name: ListFoodItems :many
SELECT fi.id, fi.code, fi.name, fi.group_code, fi.kind, fi.bdd_pct,
       v_e.value AS energi, v_p.value AS protein
FROM ref.food_item fi
LEFT JOIN ref.food_nutrient_value v_e
       ON v_e.food_item_id = fi.id AND v_e.nutrient_code = 'energi'
      AND v_e.source_version = fi.source_version
LEFT JOIN ref.food_nutrient_value v_p
       ON v_p.food_item_id = fi.id AND v_p.nutrient_code = 'protein'
      AND v_p.source_version = fi.source_version
WHERE fi.source_version = (SELECT source_version FROM ref.food_catalog_edition WHERE is_active)
  AND (sqlc.narg('search')::text IS NULL OR fi.name ILIKE '%' || sqlc.narg('search')::text || '%' OR fi.code ILIKE '%' || sqlc.narg('search')::text || '%')
  AND (sqlc.narg('group')::text IS NULL OR fi.group_code = sqlc.narg('group')::text)
  AND (sqlc.narg('kind')::text IS NULL OR fi.kind = sqlc.narg('kind')::text)
ORDER BY fi.group_code, fi.code
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountFoodItems :one
SELECT count(*) FROM ref.food_item fi
WHERE fi.source_version = (SELECT source_version FROM ref.food_catalog_edition WHERE is_active)
  AND (sqlc.narg('search')::text IS NULL OR fi.name ILIKE '%' || sqlc.narg('search')::text || '%' OR fi.code ILIKE '%' || sqlc.narg('search')::text || '%')
  AND (sqlc.narg('group')::text IS NULL OR fi.group_code = sqlc.narg('group')::text)
  AND (sqlc.narg('kind')::text IS NULL OR fi.kind = sqlc.narg('kind')::text);

-- name: GetFoodItemByCode :one
SELECT fi.id, fi.code, fi.name, fi.group_code, fi.kind, fi.bdd_pct, fi.source_ref,
       fi.name_latin, fi.name_en, fi.glossary, fi.mpasi_group, fi.source_version
FROM ref.food_item fi
WHERE fi.code = sqlc.arg('code')
  AND fi.source_version = (SELECT source_version FROM ref.food_catalog_edition WHERE is_active);

-- name: ListFoodItemNutrients :many
SELECT v.nutrient_code, v.value, v.value_type
FROM ref.food_nutrient_value v
WHERE v.food_item_id = sqlc.arg('foodItemId') AND v.source_version = sqlc.arg('sourceVersion')
ORDER BY (SELECT sort_order FROM ref.nutrient n WHERE n.code = v.nutrient_code);

-- name: GetMerchantFoodPrice :one
SELECT price, gram_per_unit FROM clinical.merchant_food_price
WHERE merchant_id = sqlc.arg('merchantId') AND food_item_id = sqlc.arg('foodItemId');

-- name: UpsertMerchantFoodPrice :exec
INSERT INTO clinical.merchant_food_price
    (company_id, merchant_id, food_item_id, price, gram_per_unit, updated_by)
VALUES (sqlc.arg('companyId'), sqlc.arg('merchantId'), sqlc.arg('foodItemId'),
        sqlc.arg('price'), sqlc.arg('gramPerUnit'), sqlc.arg('updatedBy'))
ON CONFLICT (merchant_id, food_item_id) DO UPDATE
SET price = EXCLUDED.price, gram_per_unit = EXCLUDED.gram_per_unit,
    updated_by = EXCLUDED.updated_by;

-- Target kebutuhan G2 Task 4 (spec §5.6; migrasi 000112 tabel ref.akg_group,
-- ref.nutrient_requirement, ref.nutrient_requirement_increment, ref.mpasi_target).

-- name: ListNutrientRequirements :many
SELECT group_key, nutrient_code, value FROM ref.nutrient_requirement
WHERE group_key = sqlc.arg('groupKey');

-- name: ListNutrientRequirementIncrements :many
SELECT condition_key, nutrient_code, value FROM ref.nutrient_requirement_increment
WHERE condition_key = sqlc.arg('conditionKey');

-- name: GetAkgGroupForAge :one
SELECT group_key, label, age_min_months, age_max_months, gender, bb_ref_kg, tb_ref_cm
FROM ref.akg_group
WHERE age_min_months <= sqlc.arg('ageMonths')
  AND (age_max_months IS NULL OR age_max_months >= sqlc.arg('ageMonths'))
  AND (gender = 'u' OR gender = sqlc.arg('gender'))
ORDER BY CASE gender WHEN 'u' THEN 1 ELSE 0 END, age_min_months DESC
LIMIT 1;

-- name: ListMpasiTargets :many
SELECT band, age_min_months, age_max_months, energy_kcal, mmf_min, mdd_min, attribution
FROM ref.mpasi_target ORDER BY age_min_months;

-- Paket formulasi G2 Task 5 (spec §5.6; migrasi 000112 tabel
-- clinical.nutrition_package + nutrition_package_item — item insert/delete-only
-- TANPA touch trigger/row_version; paket punya row_version via trg_touch_row).

-- name: CreateNutritionPackage :exec
INSERT INTO clinical.nutrition_package (company_id, merchant_id, name, kind, notes, created_by,
    target_profile, target_age_months, target_gender)
VALUES (sqlc.arg('companyId'), sqlc.arg('merchantId'), sqlc.arg('name'),
        sqlc.arg('kind'), sqlc.narg('notes'), sqlc.arg('createdBy'),
        sqlc.narg('targetProfile'), sqlc.narg('targetAgeMonths'), sqlc.narg('targetGender'));

-- name: AddPackageItem :exec
INSERT INTO clinical.nutrition_package_item
    (company_id, merchant_id, package_id, food_item_id, grams)
VALUES (sqlc.arg('companyId'), sqlc.arg('merchantId'), sqlc.arg('packageId'),
        sqlc.arg('foodItemId'), sqlc.arg('grams'));

-- name: DeletePackageItems :exec
DELETE FROM clinical.nutrition_package_item WHERE package_id = sqlc.arg('packageId');

-- name: GetNutritionPackage :one
SELECT id, company_id, merchant_id, name, kind, notes, created_by, row_version, created_at, updated_at,
       target_profile, target_age_months, target_gender
FROM clinical.nutrition_package WHERE id = sqlc.arg('id');

-- name: GetNutritionPackageByName :one
SELECT id, company_id, merchant_id, name, kind, notes, created_by, row_version, created_at, updated_at,
       target_profile, target_age_months, target_gender
FROM clinical.nutrition_package
WHERE merchant_id = sqlc.arg('merchantId') AND name = sqlc.arg('name');

-- name: GetNutritionPackageForUpdate :one
SELECT id, company_id, merchant_id, name, kind, notes, created_by, row_version, created_at, updated_at,
       target_profile, target_age_months, target_gender
FROM clinical.nutrition_package WHERE id = sqlc.arg('id') FOR UPDATE;

-- name: UpdateNutritionPackage :exec
UPDATE clinical.nutrition_package
SET name = sqlc.arg('name'), kind = sqlc.arg('kind'), notes = sqlc.narg('notes'),
    target_profile = sqlc.narg('targetProfile'),
    target_age_months = sqlc.narg('targetAgeMonths'),
    target_gender = sqlc.narg('targetGender')
WHERE id = sqlc.arg('id');

-- name: DeleteNutritionPackage :exec
DELETE FROM clinical.nutrition_package WHERE id = sqlc.arg('id');

-- name: ListNutritionPackages :many
SELECT p.id, p.name, p.kind, p.target_profile, p.target_age_months, p.target_gender,
       p.created_at, p.updated_at,
       COALESCE(c.item_count, 0)::int AS item_count,
       COALESCE(c.missing_count, 0)::int AS cost_missing_count,
       c.cost_sum
FROM clinical.nutrition_package p
LEFT JOIN LATERAL (
    SELECT count(i.id)::int AS item_count,
           count(*) FILTER (WHERE pr.price IS NULL OR pr.gram_per_unit IS NULL OR pr.gram_per_unit = 0)::int AS missing_count,
           round(COALESCE(sum(pr.price / pr.gram_per_unit * i.grams), 0), 2)::float8 AS cost_sum
    FROM clinical.nutrition_package_item i
    LEFT JOIN clinical.merchant_food_price pr ON pr.food_item_id = i.food_item_id AND pr.merchant_id = p.merchant_id
    WHERE i.package_id = p.id
) c ON TRUE
WHERE p.merchant_id = sqlc.arg('merchantId')
  AND (sqlc.narg('search')::text IS NULL OR p.name ILIKE '%' || sqlc.narg('search')::text || '%')
  AND (sqlc.narg('kind')::text IS NULL OR p.kind = sqlc.narg('kind')::text)
  AND (sqlc.narg('targetProfile')::text IS NULL OR p.target_profile = sqlc.narg('targetProfile')::text)
ORDER BY
    CASE WHEN sqlc.arg('sort')::text = 'name_asc' THEN p.name END ASC,
    CASE WHEN sqlc.arg('sort')::text = 'name_desc' THEN p.name END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'updated_asc' THEN p.updated_at END ASC,
    p.updated_at DESC, p.id
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountNutritionPackages :one
SELECT count(*) FROM clinical.nutrition_package p
WHERE p.merchant_id = sqlc.arg('merchantId')
  AND (sqlc.narg('search')::text IS NULL OR p.name ILIKE '%' || sqlc.narg('search')::text || '%')
  AND (sqlc.narg('kind')::text IS NULL OR p.kind = sqlc.narg('kind')::text)
  AND (sqlc.narg('targetProfile')::text IS NULL OR p.target_profile = sqlc.narg('targetProfile')::text);

-- name: ListPackageItemsWithPrice :many
SELECT i.food_item_id, fi.code, fi.name, i.grams, pr.price, pr.gram_per_unit
FROM clinical.nutrition_package_item i
JOIN ref.food_item fi ON fi.id = i.food_item_id
LEFT JOIN clinical.merchant_food_price pr
       ON pr.food_item_id = i.food_item_id AND pr.merchant_id = sqlc.arg('merchantId')
WHERE i.package_id = sqlc.arg('packageId')
ORDER BY fi.code;

-- name: ComputePackageItems :many
SELECT v.nutrient_code, SUM(v.value * i.grams / 100.0)::numeric(10,3) AS total_per_portion
FROM clinical.nutrition_package_item i
JOIN ref.food_item fi ON fi.id = i.food_item_id
LEFT JOIN ref.food_nutrient_value v
       ON v.food_item_id = i.food_item_id AND v.source_version = fi.source_version
WHERE i.package_id = sqlc.arg('packageId')
GROUP BY v.nutrient_code;

-- name: ComputePackageMddGroups :many
SELECT DISTINCT fi.mpasi_group
FROM clinical.nutrition_package_item i
JOIN ref.food_item fi ON fi.id = i.food_item_id
WHERE i.package_id = sqlc.arg('packageId') AND fi.mpasi_group IS NOT NULL;

-- name: ComputePackageCost :many
SELECT i.food_item_id, i.grams, p.price, p.gram_per_unit
FROM clinical.nutrition_package_item i
LEFT JOIN clinical.merchant_food_price p
       ON p.food_item_id = i.food_item_id AND p.merchant_id = sqlc.arg('merchantId')
WHERE i.package_id = sqlc.arg('packageId');

-- Preskripsi multi-paket G2 Task 6 (spec §5.2 #11-13, §6; migrasi 000112
-- tabel clinical.nutrition_order_package + _nutrient + _target_override).
-- Baris paket order = snapshot (package_id SET NULL saat paket dihapus;
-- package_name/kind dibekukan saat insert; nutrient = angka beku).

-- name: AddPackageToNutritionOrder :exec
INSERT INTO clinical.nutrition_order_package
    (company_id, merchant_id, order_id, package_id, package_name, kind, servings_per_day)
VALUES (sqlc.arg('companyId'), sqlc.arg('merchantId'), sqlc.arg('orderId'),
        sqlc.narg('packageId'), sqlc.arg('packageName'), sqlc.arg('kind'),
        sqlc.arg('servingsPerDay'));

-- name: GetLatestOrderPackageForOrder :one
SELECT id, company_id, merchant_id, order_id, package_id, package_name, kind, servings_per_day
FROM clinical.nutrition_order_package
WHERE order_id = sqlc.arg('orderId')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: InsertOrderPackageNutrient :copyfrom
INSERT INTO clinical.nutrition_order_package_nutrient
    (order_package_id, nutrient_code, value_per_day)
VALUES (sqlc.arg('orderPackageId'), sqlc.arg('nutrientCode'), sqlc.arg('valuePerDay'));

-- name: ListOrderPackages :many
SELECT op.id, op.package_id, op.package_name, op.kind, op.servings_per_day
FROM clinical.nutrition_order_package op
WHERE op.order_id = sqlc.arg('orderId') ORDER BY op.created_at;

-- name: ListOrderPackageNutrients :many
SELECT opn.order_package_id, opn.nutrient_code, opn.value_per_day
FROM clinical.nutrition_order_package_nutrient opn
JOIN clinical.nutrition_order_package op ON op.id = opn.order_package_id
WHERE op.order_id = sqlc.arg('orderId');

-- name: DeleteOrderPackage :exec
DELETE FROM clinical.nutrition_order_package WHERE id = sqlc.arg('id');

-- Override/exception target per order (D-G2-01/02: reason wajib; UNIQUE
-- (order_id, nutrient_code, kind) → duplikat 409 di handler).

-- name: CreateOrderTargetOverride :one
INSERT INTO clinical.nutrition_order_target_override
    (company_id, merchant_id, order_id, nutrient_code, value, reason, kind, created_by)
VALUES (sqlc.arg('companyId'), sqlc.arg('merchantId'), sqlc.arg('orderId'),
        sqlc.arg('nutrientCode'), sqlc.arg('value'), sqlc.arg('reason'),
        sqlc.arg('kind'), sqlc.arg('createdBy'))
RETURNING id, nutrient_code, value, reason, kind, created_by, created_at;

-- name: DeleteOrderTargetOverride :exec
DELETE FROM clinical.nutrition_order_target_override WHERE id = sqlc.arg('id');

-- name: ListOrderTargetOverrides :many
SELECT nutrient_code, value, reason, kind, created_by, created_at
FROM clinical.nutrition_order_target_override
WHERE order_id = sqlc.arg('orderId') ORDER BY created_at, nutrient_code;
