ALTER TABLE clinical.nutrition_package DROP CONSTRAINT IF EXISTS chk_nutrition_package_target_consistency;
ALTER TABLE clinical.nutrition_package DROP CONSTRAINT IF EXISTS chk_nutrition_package_target_gender;
ALTER TABLE clinical.nutrition_package DROP CONSTRAINT IF EXISTS chk_nutrition_package_target_age;
ALTER TABLE clinical.nutrition_package DROP CONSTRAINT IF EXISTS chk_nutrition_package_target_profile;
ALTER TABLE clinical.nutrition_package DROP COLUMN IF EXISTS target_gender;
ALTER TABLE clinical.nutrition_package DROP COLUMN IF EXISTS target_age_months;
ALTER TABLE clinical.nutrition_package DROP COLUMN IF EXISTS target_profile;
