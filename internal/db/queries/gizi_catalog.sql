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
