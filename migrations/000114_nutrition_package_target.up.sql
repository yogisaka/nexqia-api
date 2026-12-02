-- Sasaran paket formulasi (spec 2026-12-02 gizi-g2-ui-revisi §4.1): ketiganya NULL (pakai compute runtime) atau ketiganya terisi.
ALTER TABLE clinical.nutrition_package
    ADD COLUMN target_profile     text,
    ADD COLUMN target_age_months  integer,
    ADD COLUMN target_gender      text,
    ADD CONSTRAINT chk_nutrition_package_target_profile
        CHECK (target_profile IS NULL OR target_profile IN ('dewasa','lansia','bumil','menyusui','balita','anak')),
    ADD CONSTRAINT chk_nutrition_package_target_age
        CHECK (target_age_months IS NULL OR target_age_months BETWEEN 0 AND 1200),
    ADD CONSTRAINT chk_nutrition_package_target_gender
        CHECK (target_gender IS NULL OR target_gender IN ('m','f','u')),
    ADD CONSTRAINT chk_nutrition_package_target_consistency
        CHECK (
            (target_profile IS NULL AND target_age_months IS NULL AND target_gender IS NULL)
            OR (target_profile IS NOT NULL AND target_age_months IS NOT NULL AND target_gender IS NOT NULL)
        );
