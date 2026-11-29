BEGIN;

-- Bersihkan grants & permission G2 (pola 000089.down.sql:11-25).
DELETE FROM core.role_permission
WHERE permission_id IN (SELECT id FROM core.permission WHERE code IN
    ('master.food_catalog.view','master.food_price.manage'));
DELETE FROM core.template_role_permission
WHERE permission_id IN (SELECT id FROM core.permission WHERE code IN
    ('master.food_catalog.view','master.food_price.manage'));
DELETE FROM core.permission
WHERE code IN ('master.food_catalog.view','master.food_price.manage');

DROP TABLE IF EXISTS clinical.nutrition_order_target_override;
DROP TABLE IF EXISTS clinical.nutrition_order_package_nutrient;
DROP TABLE IF EXISTS clinical.nutrition_order_package;
DROP TABLE IF EXISTS clinical.merchant_food_price;
DROP TABLE IF EXISTS clinical.nutrition_package_item;
DROP TABLE IF EXISTS clinical.nutrition_package;
DROP TABLE IF EXISTS ref.mpasi_target;
DROP TABLE IF EXISTS ref.nutrient_requirement_increment;
DROP TABLE IF EXISTS ref.nutrient_requirement;
DROP TABLE IF EXISTS ref.akg_group;
DROP TABLE IF EXISTS ref.food_nutrient_value;
DROP TABLE IF EXISTS ref.food_item;
DROP TABLE IF EXISTS ref.food_catalog_edition;
DROP TABLE IF EXISTS ref.nutrient;

COMMIT;
