-- internal/db/queries/quality_indicator.sql
-- Gizi-Stunting G3 (spec 2026-12-02 §5.3/§6.1): agregat on-the-fly indikator
-- mutu & populasi gizi — TANPA tabel read-model (cache in-proc 60s di server).
-- Pola sqlc.arg/sqlc.narg seperti stock_out.sql; pemisah umur balita ≤1825 /
-- anak >1825 hari (domain band 000105); filter unit = department ATAU ward.

-- name: ListActiveQualityIndicators :many
SELECT * FROM quality.indicator WHERE is_active ORDER BY sort_order;

-- name: CountGiziLatestAnthropometry :one
-- Pengukuran TERAKHIR per person dalam window 12 bln; num/den per indikator.
WITH latest AS (
  SELECT DISTINCT ON (a.person_id) a.person_id, a.status, a.age_days, a.measured_at, a.admission_id
  FROM clinical.anthropometry a
  JOIN core.person p ON p.id = a.person_id
  WHERE a.merchant_id = sqlc.arg('merchant_id')::uuid
    AND a.measured_at >= sqlc.arg('window_start')::timestamptz
    AND a.measured_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM terminology.concept vc
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE vc.id = p.region_village_concept_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
    AND (sqlc.narg('unit_id')::uuid IS NULL OR a.admission_id IN (
          SELECT adm.id FROM operations.admission adm
          WHERE adm.department_id = sqlc.narg('unit_id')::uuid OR adm.ward_id = sqlc.narg('unit_id')::uuid))
  ORDER BY a.person_id, a.measured_at DESC
)
SELECT count(*) AS person_count,
       count(*) FILTER (WHERE age_days <= 1825 AND status ? 'tbu') AS den_tbu_balita,
       count(*) FILTER (WHERE age_days > 1825 AND status ? 'tbu') AS den_tbu_anak,
       count(*) FILTER (WHERE age_days <= 1825 AND status ? 'bbtb') AS den_bbtb_balita,
       count(*) FILTER (WHERE age_days <= 1825 AND status ? 'bbu') AS den_bbu_balita,
       count(*) FILTER (WHERE age_days >= 183 AND age_days <= 1795 AND status ? 'lila_cm') AS den_lila,
       count(*) FILTER (WHERE age_days > 1825 AND status ? 'imtu') AS den_imtu,
       count(*) FILTER (WHERE age_days <= 1825 AND status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_stunting_balita,
       count(*) FILTER (WHERE age_days <= 1825 AND status->'tbu'->>'code' = 'sangat_pendek') AS num_stunting_berat,
       count(*) FILTER (WHERE age_days <= 1825 AND status->'bbtb'->>'code' IN ('wasting','wasting_berat')) AS num_wasting,
       count(*) FILTER (WHERE age_days <= 1825 AND status->'bbtb'->>'code' = 'wasting_berat') AS num_wasting_berat,
       count(*) FILTER (WHERE age_days <= 1825 AND status->'bbu'->>'code' IN ('gizi_kurang','gizi_buruk')) AS num_underweight,
       count(*) FILTER (WHERE age_days >= 183 AND age_days <= 1795 AND status->'lila_cm'->>'code' IN ('gizi_kurang','gizi_buruk')) AS num_lila,
       count(*) FILTER (WHERE age_days > 1825 AND status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_pendek_anak,
       count(*) FILTER (WHERE age_days > 1825 AND status->'imtu'->>'code' IN ('kurus','kurus_berat')) AS num_kurus_anak,
       count(*) FILTER (WHERE age_days <= 1825 AND status->'tbu'->>'code' = 'normal') AS num_tbu_normal
FROM latest;

-- name: CountGiziLatestBumil :one
-- Skrining pemicu_bumil TERAKHIR per PERSON dalam window. Filter region/unit
-- ikut P1–P8 (review 2026-12-03 temuan #3) — unit via admission pemicu.
WITH latest AS (
  SELECT DISTINCT ON (adm.person_id) adm.person_id, s.payload
  FROM clinical.nutrition_screening_result s
  JOIN operations.admission adm ON adm.id = s.admission_id
  WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
    AND s.instrument = 'pemicu_bumil'
    AND s.calculated_at >= sqlc.arg('window_start')::timestamptz
    AND s.calculated_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM core.person p
                    JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE p.id = adm.person_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
    AND (sqlc.narg('unit_id')::uuid IS NULL
         OR adm.department_id = sqlc.narg('unit_id')::uuid
         OR adm.ward_id = sqlc.narg('unit_id')::uuid)
  ORDER BY adm.person_id, s.calculated_at DESC
)
SELECT count(*) AS bumil_count,
       count(*) FILTER (WHERE payload->>'kek' = 'true') AS kek,
       count(*) FILTER (WHERE payload->>'anemia' = 'true') AS anemia,
       count(*) FILTER (WHERE payload->>'anemia_gradasi' = 'ringan') AS anemia_ringan,
       count(*) FILTER (WHERE payload->>'anemia_gradasi' = 'sedang') AS anemia_sedang,
       count(*) FILTER (WHERE payload->>'anemia_gradasi' = 'berat') AS anemia_berat
FROM latest;

-- name: CountGiziAdmissionsRange :one
-- C1/C2 + denominator M1: admission dalam range (admission_at), unit filter
-- department ATAU ward (spec §6).
SELECT count(*) AS admission_count,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical.anthropometry a WHERE a.admission_id = adm.id)) AS with_anthropometry,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical.nutrition_screening_result s WHERE s.admission_id = adm.id)) AS with_screening,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical.nutrition_screening_result s
         WHERE s.admission_id = adm.id
           AND s.calculated_at - adm.admission_at <= interval '24 hours')) AS screening_within_24h
FROM operations.admission adm
WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
  AND adm.deleted_at IS NULL
  AND adm.admission_at >= sqlc.arg('range_start')::timestamptz
  AND adm.admission_at <  sqlc.arg('range_end_excl')::timestamptz
  AND (sqlc.narg('unit_id')::uuid IS NULL
       OR adm.department_id = sqlc.narg('unit_id')::uuid
       OR adm.ward_id = sqlc.narg('unit_id')::uuid)
  AND (sqlc.narg('region_code')::text IS NULL
       OR EXISTS (SELECT 1
                  FROM core.person p
                  JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                  JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                  WHERE p.id = adm.person_id
                    AND vc.is_active
                    AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                    AND (vc.code = sqlc.narg('region_code')::text
                         OR vc.code LIKE sqlc.narg('region_code')::text || '.%')));

-- name: CountGiziOrdersRange :one
-- M2: order ≤48 jam sejak asesmen pertama per admission
-- (LEAST(min screening calculated_at, min episode started_at)).
SELECT count(*) AS order_count,
       count(*) FILTER (WHERE fx.first_assess IS NOT NULL
                        AND o.created_at - fx.first_assess <= interval '48 hours') AS order_within_48h
FROM clinical.nutrition_order o
JOIN operations.admission adm ON adm.id = o.admission_id
LEFT JOIN LATERAL (
  SELECT LEAST(
           (SELECT min(s.calculated_at) FROM clinical.nutrition_screening_result s
            WHERE s.admission_id = o.admission_id),
           (SELECT min(e.started_at) FROM clinical.nutrition_episode e
            WHERE e.admission_id = o.admission_id)) AS first_assess
) fx ON true
WHERE o.merchant_id = sqlc.arg('merchant_id')::uuid
  AND o.created_at >= sqlc.arg('range_start')::timestamptz
  AND o.created_at <  sqlc.arg('range_end_excl')::timestamptz
  AND (sqlc.narg('unit_id')::uuid IS NULL
       OR adm.department_id = sqlc.narg('unit_id')::uuid
       OR adm.ward_id = sqlc.narg('unit_id')::uuid)
  AND (sqlc.narg('region_code')::text IS NULL
       OR EXISTS (SELECT 1
                  FROM core.person p
                  JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                  JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                  WHERE p.id = adm.person_id
                    AND vc.is_active
                    AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                    AND (vc.code = sqlc.narg('region_code')::text
                         OR vc.code LIKE sqlc.narg('region_code')::text || '.%')));

-- name: CountGiziEpisodeDocumentation :one
-- M4: episode gizi range dengan ≥1 form asuhan_gizi signed pada admission sama.
SELECT count(*) AS episode_count,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical_form.form_instance fi
         WHERE fi.admission_id = e.admission_id
           AND fi.form_type = 'asuhan_gizi'
           AND fi.status = 'signed'
           AND fi.deleted_at IS NULL)) AS with_signed_asuhan_gizi
FROM clinical.nutrition_episode e
JOIN operations.admission adm ON adm.id = e.admission_id
WHERE e.merchant_id = sqlc.arg('merchant_id')::uuid
  AND e.started_at >= sqlc.arg('range_start')::timestamptz
  AND e.started_at <  sqlc.arg('range_end_excl')::timestamptz
  AND (sqlc.narg('unit_id')::uuid IS NULL
       OR adm.department_id = sqlc.narg('unit_id')::uuid
       OR adm.ward_id = sqlc.narg('unit_id')::uuid)
  AND (sqlc.narg('region_code')::text IS NULL
       OR EXISTS (SELECT 1
                  FROM core.person p
                  JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                  JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                  WHERE p.id = adm.person_id
                    AND vc.is_active
                    AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                    AND (vc.code = sqlc.narg('region_code')::text
                         OR vc.code LIKE sqlc.narg('region_code')::text || '.%')));

-- name: CountGiziAsupanTarget :one
-- M3: order dengan paket snapshot energi+protein ≥90% target AKG
-- (resolveTarget G2 via kolom target package 000114 join ref.akg_group;
-- AKG belum terimport → target NULL → numerator tidak naik, den = snapshot).
WITH pkgnut AS (
  SELECT op.id AS order_package_id, op.order_id,
         max(n.value_per_day) FILTER (WHERE n.nutrient_code = 'energi') AS energi,
         max(n.value_per_day) FILTER (WHERE n.nutrient_code = 'protein') AS protein,
         max(np.target_age_months) AS target_age_months,
         max(np.target_gender) AS target_gender
  FROM clinical.nutrition_order_package op
  JOIN clinical.nutrition_package np ON np.id = op.package_id
  JOIN clinical.nutrition_order_package_nutrient n ON n.order_package_id = op.id
  WHERE np.target_profile IS NOT NULL
  GROUP BY op.id, op.order_id
),
targets AS (
  SELECT pn.*,
         r.value  AS energi_target,
         r2.value AS protein_target
  FROM pkgnut pn
  JOIN ref.akg_group g ON (g.gender = 'u' OR g.gender = pn.target_gender)
       AND g.age_min_months <= pn.target_age_months
       AND (g.age_max_months IS NULL OR g.age_max_months >= pn.target_age_months)
  LEFT JOIN ref.nutrient_requirement r ON r.group_key = g.group_key AND r.nutrient_code = 'energi'
  LEFT JOIN ref.nutrient_requirement r2 ON r2.group_key = g.group_key AND r2.nutrient_code = 'protein'
),
per_order AS (
  SELECT DISTINCT ON (t.order_id) t.order_id, t.energi, t.protein, t.energi_target, t.protein_target
  FROM targets t
  ORDER BY t.order_id, t.energi_target NULLS LAST, t.order_package_id
)
SELECT count(*) FILTER (WHERE po.order_id IS NOT NULL) AS order_with_snapshot,
       count(*) FILTER (WHERE po.order_id IS NOT NULL
                        AND po.energi IS NOT NULL AND po.protein IS NOT NULL
                        AND po.energi_target IS NOT NULL AND po.protein_target IS NOT NULL
                        AND po.energi >= 0.9 * po.energi_target
                        AND po.protein >= 0.9 * po.protein_target) AS order_meeting_target
FROM clinical.nutrition_order o
JOIN operations.admission adm ON adm.id = o.admission_id
LEFT JOIN per_order po ON po.order_id = o.id
WHERE o.merchant_id = sqlc.arg('merchant_id')::uuid
  AND o.created_at >= sqlc.arg('range_start')::timestamptz
  AND o.created_at <  sqlc.arg('range_end_excl')::timestamptz
  AND (sqlc.narg('unit_id')::uuid IS NULL
       OR adm.department_id = sqlc.narg('unit_id')::uuid
       OR adm.ward_id = sqlc.narg('unit_id')::uuid)
  AND (sqlc.narg('region_code')::text IS NULL
       OR EXISTS (SELECT 1
                  FROM core.person p
                  JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                  JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                  WHERE p.id = adm.person_id
                    AND vc.is_active
                    AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                    AND (vc.code = sqlc.narg('region_code')::text
                         OR vc.code LIKE sqlc.narg('region_code')::text || '.%')));

-- name: ListGiziTrendMonthly :many
-- Tren 12 bulan: anchor per bulan b, window = 12 bulan rolling sebelum AKHIR
-- bulan b (inclusive) = [m − 11 bulan, m + 1 bulan); nilai = P1 (stunting
-- balita) pada window itu — konsisten definisi kartu prevalensi.
WITH months AS (
  SELECT generate_series(
           date_trunc('month', sqlc.arg('range_end_excl')::timestamptz) - interval '11 months',
           date_trunc('month', sqlc.arg('range_end_excl')::timestamptz),
           interval '1 month') AS m
),
latest AS (
  SELECT mt.m, a.person_id, a.status, a.age_days,
         row_number() OVER (PARTITION BY mt.m, a.person_id
                            ORDER BY a.measured_at DESC) AS rn
  FROM months mt
  JOIN clinical.anthropometry a ON a.merchant_id = sqlc.arg('merchant_id')::uuid
       AND a.measured_at >= mt.m - interval '11 months'
       AND a.measured_at <  mt.m + interval '1 month'
  JOIN core.person p ON p.id = a.person_id
       AND (sqlc.narg('region_code')::text IS NULL
            OR EXISTS (SELECT 1
                       FROM terminology.concept vc
                       JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                       WHERE vc.id = p.region_village_concept_id
                         AND vc.is_active
                         AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                         AND (vc.code = sqlc.narg('region_code')::text
                              OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
       AND (sqlc.narg('unit_id')::uuid IS NULL OR a.admission_id IN (
             SELECT adm.id FROM operations.admission adm
             WHERE adm.department_id = sqlc.narg('unit_id')::uuid OR adm.ward_id = sqlc.narg('unit_id')::uuid))
)
SELECT to_char(l.m, 'YYYY-MM') AS period,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825 AND l.status ? 'tbu') AS den_tbu_balita,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825 AND l.status ? 'bbtb') AS den_bbtb_balita,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825 AND l.status ? 'bbu') AS den_bbu_balita,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days >= 183 AND l.age_days <= 1795 AND l.status ? 'lila_cm') AS den_lila,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days > 1825 AND l.status ? 'tbu') AS den_tbu_anak,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days > 1825 AND l.status ? 'imtu') AS den_imtu,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825
                        AND l.status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_stunting_balita,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825 AND l.status->'tbu'->>'code' = 'sangat_pendek') AS num_stunting_berat,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825
                        AND l.status->'bbtb'->>'code' IN ('wasting','wasting_berat')) AS num_wasting,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825 AND l.status->'bbtb'->>'code' = 'wasting_berat') AS num_wasting_berat,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825
                        AND l.status->'bbu'->>'code' IN ('gizi_kurang','gizi_buruk')) AS num_underweight,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days >= 183 AND l.age_days <= 1795
                        AND l.status->'lila_cm'->>'code' IN ('gizi_kurang','gizi_buruk')) AS num_lila,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days > 1825
                        AND l.status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_pendek_anak,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days > 1825
                        AND l.status->'imtu'->>'code' IN ('kurus','kurus_berat')) AS num_kurus_anak
FROM latest l
GROUP BY l.m
ORDER BY l.m;

-- name: ListGiziMutuTrend :many
-- Tren bulanan M1–M4 untuk sparkline kartu KPI quality (kontrak 2026-12-03):
-- bucket bulan = bulan acara (admission_at / created_at / started_at) dalam
-- window quality yang SAMA (range_start..range_end_excl) — hanya bulan yang
-- punya aktivitas (baris muncul; den dapat 0 bila bulan beraktivitas di kode
-- lain). Predikat num/den = SALIN persis CountGiziAdmissionsRange (M1),
-- CountGiziOrdersRange (M2), CountGiziAsupanTarget (M3),
-- CountGiziEpisodeDocumentation (M4); filter region/unit + RLS tetap.
-- Timezone bucket mengikuti ListGiziTrendMonthly (date_trunc bulan, tanpa
-- konversi eksplisit).
WITH adm AS (
  SELECT date_trunc('month', adm.admission_at) AS m,
         count(*) FILTER (WHERE EXISTS (
           SELECT 1 FROM clinical.nutrition_screening_result s WHERE s.admission_id = adm.id)) AS den,
         count(*) FILTER (WHERE EXISTS (
           SELECT 1 FROM clinical.nutrition_screening_result s
           WHERE s.admission_id = adm.id
             AND s.calculated_at - adm.admission_at <= interval '24 hours')) AS num
  FROM operations.admission adm
  WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
    AND adm.deleted_at IS NULL
    AND adm.admission_at >= sqlc.arg('range_start')::timestamptz
    AND adm.admission_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('unit_id')::uuid IS NULL
         OR adm.department_id = sqlc.narg('unit_id')::uuid
         OR adm.ward_id = sqlc.narg('unit_id')::uuid)
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM core.person p
                    JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE p.id = adm.person_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
  GROUP BY 1
),
orders AS (
  SELECT date_trunc('month', o.created_at) AS m,
         count(*) AS den,
         count(*) FILTER (WHERE fx.first_assess IS NOT NULL
                          AND o.created_at - fx.first_assess <= interval '48 hours') AS num
  FROM clinical.nutrition_order o
  JOIN operations.admission adm ON adm.id = o.admission_id
  LEFT JOIN LATERAL (
    SELECT LEAST(
             (SELECT min(s.calculated_at) FROM clinical.nutrition_screening_result s
              WHERE s.admission_id = o.admission_id),
             (SELECT min(e.started_at) FROM clinical.nutrition_episode e
              WHERE e.admission_id = o.admission_id)) AS first_assess
  ) fx ON true
  WHERE o.merchant_id = sqlc.arg('merchant_id')::uuid
    AND o.created_at >= sqlc.arg('range_start')::timestamptz
    AND o.created_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('unit_id')::uuid IS NULL
         OR adm.department_id = sqlc.narg('unit_id')::uuid
         OR adm.ward_id = sqlc.narg('unit_id')::uuid)
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM core.person p
                    JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE p.id = adm.person_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
  GROUP BY 1
),
pkgnut AS (
  SELECT op.id AS order_package_id, op.order_id,
         max(n.value_per_day) FILTER (WHERE n.nutrient_code = 'energi') AS energi,
         max(n.value_per_day) FILTER (WHERE n.nutrient_code = 'protein') AS protein,
         max(np.target_age_months) AS target_age_months,
         max(np.target_gender) AS target_gender
  FROM clinical.nutrition_order_package op
  JOIN clinical.nutrition_package np ON np.id = op.package_id
  JOIN clinical.nutrition_order_package_nutrient n ON n.order_package_id = op.id
  WHERE np.target_profile IS NOT NULL
  GROUP BY op.id, op.order_id
),
targets AS (
  SELECT pn.*,
         r.value  AS energi_target,
         r2.value AS protein_target
  FROM pkgnut pn
  JOIN ref.akg_group g ON (g.gender = 'u' OR g.gender = pn.target_gender)
       AND g.age_min_months <= pn.target_age_months
       AND (g.age_max_months IS NULL OR g.age_max_months >= pn.target_age_months)
  LEFT JOIN ref.nutrient_requirement r ON r.group_key = g.group_key AND r.nutrient_code = 'energi'
  LEFT JOIN ref.nutrient_requirement r2 ON r2.group_key = g.group_key AND r2.nutrient_code = 'protein'
),
per_order AS (
  SELECT DISTINCT ON (t.order_id) t.order_id, t.energi, t.protein, t.energi_target, t.protein_target
  FROM targets t
  ORDER BY t.order_id, t.energi_target NULLS LAST, t.order_package_id
),
asupan AS (
  SELECT date_trunc('month', o.created_at) AS m,
         count(*) FILTER (WHERE po.order_id IS NOT NULL) AS den,
         count(*) FILTER (WHERE po.order_id IS NOT NULL
                          AND po.energi IS NOT NULL AND po.protein IS NOT NULL
                          AND po.energi_target IS NOT NULL AND po.protein_target IS NOT NULL
                          AND po.energi >= 0.9 * po.energi_target
                          AND po.protein >= 0.9 * po.protein_target) AS num
  FROM clinical.nutrition_order o
  JOIN operations.admission adm ON adm.id = o.admission_id
  LEFT JOIN per_order po ON po.order_id = o.id
  WHERE o.merchant_id = sqlc.arg('merchant_id')::uuid
    AND o.created_at >= sqlc.arg('range_start')::timestamptz
    AND o.created_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('unit_id')::uuid IS NULL
         OR adm.department_id = sqlc.narg('unit_id')::uuid
         OR adm.ward_id = sqlc.narg('unit_id')::uuid)
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM core.person p
                    JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE p.id = adm.person_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
  GROUP BY 1
),
doc AS (
  SELECT date_trunc('month', e.started_at) AS m,
         count(*) AS den,
         count(*) FILTER (WHERE EXISTS (
           SELECT 1 FROM clinical_form.form_instance fi
           WHERE fi.admission_id = e.admission_id
             AND fi.form_type = 'asuhan_gizi'
             AND fi.status = 'signed'
             AND fi.deleted_at IS NULL)) AS num
  FROM clinical.nutrition_episode e
  JOIN operations.admission adm ON adm.id = e.admission_id
  WHERE e.merchant_id = sqlc.arg('merchant_id')::uuid
    AND e.started_at >= sqlc.arg('range_start')::timestamptz
    AND e.started_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('unit_id')::uuid IS NULL
         OR adm.department_id = sqlc.narg('unit_id')::uuid
         OR adm.ward_id = sqlc.narg('unit_id')::uuid)
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM core.person p
                    JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE p.id = adm.person_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
  GROUP BY 1
)
SELECT to_char(t.m, 'YYYY-MM') AS period,
       t.code,
       t.num,
       t.den
FROM (
  SELECT m, 'asesmen'::text AS code, num, den FROM adm
  UNION ALL SELECT m, 'intervensi', num, den FROM orders
  UNION ALL SELECT m, 'asupan', num, den FROM asupan
  UNION ALL SELECT m, 'dokumentasi', num, den FROM doc
) t
ORDER BY period, code;

-- name: ListGiziSkriningTrend :many
-- Tren bulanan cakupan skrining (C2) untuk sparkline kartu KPI "Cakupan
-- Skrining" populasi (kontrak 2026-12-03): bucket bulan = admission_at pola
-- ListGiziMutuTrend; predikat num/den SALIN PERSIS CountGiziAdmissionsRange
-- (admission ber-skrining gizi ÷ admission bulan itu) — filter region/unit +
-- RLS tetap; timezone bucket pola ListGiziMutuTrend (tanpa konversi eksplisit).
SELECT to_char(date_trunc('month', adm.admission_at), 'YYYY-MM') AS period,
       count(*) AS den,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical.nutrition_screening_result s WHERE s.admission_id = adm.id)) AS num
FROM operations.admission adm
WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
  AND adm.deleted_at IS NULL
  AND adm.admission_at >= sqlc.arg('range_start')::timestamptz
  AND adm.admission_at <  sqlc.arg('range_end_excl')::timestamptz
  AND (sqlc.narg('unit_id')::uuid IS NULL
       OR adm.department_id = sqlc.narg('unit_id')::uuid
       OR adm.ward_id = sqlc.narg('unit_id')::uuid)
  AND (sqlc.narg('region_code')::text IS NULL
       OR EXISTS (SELECT 1
                  FROM core.person p
                  JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                  JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                  WHERE p.id = adm.person_id
                    AND vc.is_active
                    AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                    AND (vc.code = sqlc.narg('region_code')::text
                         OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
GROUP BY 1
ORDER BY 1;

-- name: ListGiziUnitBreakdown :many
-- Breakdown per unit (department/ward) — person + kolom band lengkap (Task 4:
-- nilai per `code` keluarga band sama seperti breakdown wilayah).
WITH latest AS (
  SELECT DISTINCT ON (a.person_id) a.person_id, a.status, a.age_days, a.admission_id
  FROM clinical.anthropometry a
  JOIN core.person p ON p.id = a.person_id
  WHERE a.merchant_id = sqlc.arg('merchant_id')::uuid
    AND a.measured_at >= sqlc.arg('window_start')::timestamptz
    AND a.measured_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM terminology.concept vc
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE vc.id = p.region_village_concept_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
    AND (sqlc.narg('unit_id')::uuid IS NULL OR a.admission_id IN (
          SELECT adm.id FROM operations.admission adm
          WHERE adm.department_id = sqlc.narg('unit_id')::uuid OR adm.ward_id = sqlc.narg('unit_id')::uuid))
  ORDER BY a.person_id, a.measured_at DESC
)
SELECT adm.department_id,
       adm.ward_id,
       COALESCE(dep.name, w.name) AS unit_name,
       count(*) AS person_count,
       count(*) FILTER (WHERE l.age_days <= 1825 AND l.status ? 'tbu') AS den_tbu_balita,
       count(*) FILTER (WHERE l.age_days > 1825 AND l.status ? 'tbu') AS den_tbu_anak,
       count(*) FILTER (WHERE l.age_days <= 1825 AND l.status ? 'bbtb') AS den_bbtb_balita,
       count(*) FILTER (WHERE l.age_days <= 1825 AND l.status ? 'bbu') AS den_bbu_balita,
       count(*) FILTER (WHERE l.age_days >= 183 AND l.age_days <= 1795 AND l.status ? 'lila_cm') AS den_lila,
       count(*) FILTER (WHERE l.age_days > 1825 AND l.status ? 'imtu') AS den_imtu,
       count(*) FILTER (WHERE l.age_days <= 1825
                        AND l.status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_stunting_balita,
       count(*) FILTER (WHERE l.age_days <= 1825 AND l.status->'tbu'->>'code' = 'sangat_pendek') AS num_stunting_berat,
       count(*) FILTER (WHERE l.age_days <= 1825
                        AND l.status->'bbtb'->>'code' IN ('wasting','wasting_berat')) AS num_wasting,
       count(*) FILTER (WHERE l.age_days <= 1825 AND l.status->'bbtb'->>'code' = 'wasting_berat') AS num_wasting_berat,
       count(*) FILTER (WHERE l.age_days <= 1825
                        AND l.status->'bbu'->>'code' IN ('gizi_kurang','gizi_buruk')) AS num_underweight,
       count(*) FILTER (WHERE l.age_days >= 183 AND l.age_days <= 1795
                        AND l.status->'lila_cm'->>'code' IN ('gizi_kurang','gizi_buruk')) AS num_lila,
       count(*) FILTER (WHERE l.age_days > 1825
                        AND l.status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_pendek_anak,
       count(*) FILTER (WHERE l.age_days > 1825
                        AND l.status->'imtu'->>'code' IN ('kurus','kurus_berat')) AS num_kurus_anak,
       count(*) FILTER (WHERE l.age_days <= 1825 AND l.status->'tbu'->>'code' = 'normal') AS num_tbu_normal
FROM latest l
JOIN operations.admission adm ON adm.id = l.admission_id
LEFT JOIN core.department dep ON dep.id = adm.department_id
LEFT JOIN core.ward w ON w.id = adm.ward_id
GROUP BY adm.department_id, adm.ward_id, COALESCE(dep.name, w.name)
ORDER BY person_count DESC, unit_name;

-- name: ListGiziPairMeasurements :many
-- M5: 2 pengukuran TERAKHIR per person dalam window (band risk tbu/bbtb,
-- urut rendah < sedang < tinggi) → membaik/stabil/memburuk di Go.
WITH ranked AS (
  SELECT a.person_id, a.measured_at,
         a.status->'tbu'->>'risk'  AS tbu_risk,
         a.status->'bbtb'->>'risk' AS bbtb_risk,
         row_number() OVER (PARTITION BY a.person_id ORDER BY a.measured_at DESC) AS rn
  FROM clinical.anthropometry a
  JOIN core.person p ON p.id = a.person_id
  WHERE a.merchant_id = sqlc.arg('merchant_id')::uuid
    AND a.measured_at >= sqlc.arg('window_start')::timestamptz
    AND a.measured_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM terminology.concept vc
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE vc.id = p.region_village_concept_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
)
SELECT person_id, measured_at, tbu_risk, bbtb_risk
FROM ranked
WHERE rn <= 2
ORDER BY person_id, measured_at DESC;

-- name: GiziIndicatorFingerprint :one
-- Sidik jari murah sumber data untuk cache in-proc (max timestamp + count).
SELECT COALESCE((SELECT max(measured_at)::text FROM clinical.anthropometry
                 WHERE merchant_id = sqlc.arg('merchant_id')::uuid), '') AS max_measured_at,
       COALESCE((SELECT max(calculated_at)::text FROM clinical.nutrition_screening_result
                 WHERE merchant_id = sqlc.arg('merchant_id')::uuid), '') AS max_screening_at,
       COALESCE((SELECT max(created_at)::text FROM clinical.nutrition_order
                 WHERE merchant_id = sqlc.arg('merchant_id')::uuid), '') AS max_order_created_at,
       (SELECT count(*) FROM clinical.anthropometry
        WHERE merchant_id = sqlc.arg('merchant_id')::uuid) AS anthropometry_count,
       (SELECT count(*) FROM clinical.nutrition_episode
        WHERE merchant_id = sqlc.arg('merchant_id')::uuid) AS episode_count,
       (SELECT count(*) FROM clinical.nutrition_screening_result
        WHERE merchant_id = sqlc.arg('merchant_id')::uuid) AS screening_count,
       (SELECT count(*) FROM clinical.nutrition_order
        WHERE merchant_id = sqlc.arg('merchant_id')::uuid) AS order_count;

-- =====================================================================
-- Task 4 (2026-12-02-gizi-stunting-g3): breakdown wilayah (drill) +
-- breakdown unit per `code` + katalog regions. Level wilayah = jumlah
-- segmen kode ancestor: kabupaten=2, kecamatan=3, desa=4; ancestor
-- dihitung dari kode desa ber-titik pp.kk.nn.dddd (kontrak: format
-- pasti) — untuk kecamatan hasilnya = parent langsung di hierarchy.
-- =====================================================================

-- name: ListRegionConcepts :many
-- Katalog ringkas wilayah (code, label) dari code system Kemendagri;
-- LIKE prefix parent_code, LIMIT 500 (kontrak Task 4).
SELECT c.code, c.display AS label
FROM terminology.concept c
JOIN terminology.code_system cs ON cs.id = c.code_system_id
WHERE cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
  AND c.is_active
  AND (length(c.code) - length(replace(c.code, '.', ''))) = sqlc.arg('dots')::int
  AND (sqlc.narg('parent_code')::text IS NULL OR c.code LIKE sqlc.narg('parent_code')::text || '.%')
ORDER BY c.code
LIMIT 500;

-- name: GetGiziRegionConceptByCode :one
-- Resolve kode wilayah → concept (filter region_code parseGiziFilter).
SELECT c.id, c.code, c.display
FROM terminology.concept c
JOIN terminology.code_system cs ON cs.id = c.code_system_id
WHERE cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
  AND c.code = sqlc.arg('code')::text
  AND c.is_active;

-- name: ListGiziRegionBreakdown :many
-- Terakhir per person (window 12 bln) dikelompokkan per ancestor wilayah
-- pada level diminta; baris belum terpetakan region_code ''.
WITH latest AS (
  SELECT DISTINCT ON (a.person_id) a.person_id, a.status, a.age_days,
         v.code AS village_code
  FROM clinical.anthropometry a
  JOIN core.person p ON p.id = a.person_id
  LEFT JOIN terminology.concept v ON v.id = p.region_village_concept_id
  WHERE a.merchant_id = sqlc.arg('merchant_id')::uuid
    AND a.measured_at >= sqlc.arg('window_start')::timestamptz
    AND a.measured_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('parent_code')::text IS NULL OR v.code LIKE sqlc.narg('parent_code')::text || '.%')
  ORDER BY a.person_id, a.measured_at DESC
),
anc AS (
  SELECT l.status, l.age_days,
         CASE
           WHEN l.village_code IS NULL THEN NULL
           WHEN sqlc.arg('level_segments')::int >= 4 THEN l.village_code
           ELSE array_to_string((string_to_array(l.village_code, '.'))[1:sqlc.arg('level_segments')::int], '.')
         END::text AS region_code
  FROM latest l
),
agg AS (
  SELECT COALESCE(a.region_code, '')::text AS region_code,
         count(*) AS person_count,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status ? 'tbu') AS den_tbu_balita,
         count(*) FILTER (WHERE a.age_days > 1825 AND a.status ? 'tbu') AS den_tbu_anak,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status ? 'bbtb') AS den_bbtb_balita,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status ? 'bbu') AS den_bbu_balita,
         count(*) FILTER (WHERE a.age_days >= 183 AND a.age_days <= 1795 AND a.status ? 'lila_cm') AS den_lila,
         count(*) FILTER (WHERE a.age_days > 1825 AND a.status ? 'imtu') AS den_imtu,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_stunting_balita,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status->'tbu'->>'code' = 'sangat_pendek') AS num_stunting_berat,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status->'bbtb'->>'code' IN ('wasting','wasting_berat')) AS num_wasting,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status->'bbtb'->>'code' = 'wasting_berat') AS num_wasting_berat,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status->'bbu'->>'code' IN ('gizi_kurang','gizi_buruk')) AS num_underweight,
         count(*) FILTER (WHERE a.age_days >= 183 AND a.age_days <= 1795 AND a.status->'lila_cm'->>'code' IN ('gizi_kurang','gizi_buruk')) AS num_lila,
         count(*) FILTER (WHERE a.age_days > 1825 AND a.status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_pendek_anak,
         count(*) FILTER (WHERE a.age_days > 1825 AND a.status->'imtu'->>'code' IN ('kurus','kurus_berat')) AS num_kurus_anak,
         count(*) FILTER (WHERE a.age_days <= 1825 AND a.status->'tbu'->>'code' = 'normal') AS num_tbu_normal
  FROM anc a
  GROUP BY 1
)
SELECT g.region_code,
       COALESCE(c.display, 'Belum terpetakan') AS label,
       g.person_count,
       g.den_tbu_balita, g.den_tbu_anak, g.den_bbtb_balita, g.den_bbu_balita,
       g.den_lila, g.den_imtu,
       g.num_stunting_balita, g.num_stunting_berat, g.num_wasting, g.num_wasting_berat,
       g.num_underweight, g.num_lila, g.num_pendek_anak, g.num_kurus_anak, g.num_tbu_normal,
       (SELECT count(*) FROM terminology.concept c2
        JOIN terminology.code_system cs2 ON cs2.id = c2.code_system_id
         AND cs2.system_uri = 'http://www.kemendagri.go.id/region/2025'
        WHERE c2.is_active AND g.region_code <> ''
          AND c2.code LIKE g.region_code || '.%'
          AND (length(c2.code) - length(replace(c2.code, '.', ''))) = sqlc.arg('level_segments')::int) AS children_count
FROM agg g
LEFT JOIN terminology.concept c ON c.code = g.region_code
  AND c.code_system_id = (SELECT id FROM terminology.code_system
                          WHERE system_uri = 'http://www.kemendagri.go.id/region/2025')
ORDER BY g.person_count DESC;

-- name: ListGiziRegionBumilBreakdown :many
-- Skrining pemicu_bumil terakhir per person, dikelompokkan per wilayah.
WITH latest AS (
  SELECT DISTINCT ON (adm.person_id) adm.person_id, s.payload,
         v.code AS village_code
  FROM clinical.nutrition_screening_result s
  JOIN operations.admission adm ON adm.id = s.admission_id
  LEFT JOIN core.person p ON p.id = adm.person_id
  LEFT JOIN terminology.concept v ON v.id = p.region_village_concept_id
  WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
    AND s.instrument = 'pemicu_bumil'
    AND s.calculated_at >= sqlc.arg('window_start')::timestamptz
    AND s.calculated_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('parent_code')::text IS NULL OR v.code LIKE sqlc.narg('parent_code')::text || '.%')
  ORDER BY adm.person_id, s.calculated_at DESC
),
anc AS (
  SELECT l.payload,
         CASE
           WHEN l.village_code IS NULL THEN NULL
           WHEN sqlc.arg('level_segments')::int >= 4 THEN l.village_code
           ELSE array_to_string((string_to_array(l.village_code, '.'))[1:sqlc.arg('level_segments')::int], '.')
         END::text AS region_code
  FROM latest l
),
agg AS (
  SELECT COALESCE(a.region_code, '')::text AS region_code,
         count(*) AS bumil_count,
         count(*) FILTER (WHERE a.payload->>'kek' = 'true') AS kek,
         count(*) FILTER (WHERE a.payload->>'anemia' = 'true') AS anemia
  FROM anc a
  GROUP BY 1
)
SELECT g.region_code,
       COALESCE(c.display, 'Belum terpetakan') AS label,
       g.bumil_count, g.kek, g.anemia
FROM agg g
LEFT JOIN terminology.concept c ON c.code = g.region_code
  AND c.code_system_id = (SELECT id FROM terminology.code_system
                          WHERE system_uri = 'http://www.kemendagri.go.id/region/2025')
ORDER BY g.bumil_count DESC;

-- name: ListGiziRegionAdmissionBreakdown :many
-- C1/C2 + den M1 per wilayah: admission dalam range, wilayah = region
-- person admission itu.
WITH src AS (
  SELECT adm.id,
         EXISTS (SELECT 1 FROM clinical.anthropometry a WHERE a.admission_id = adm.id) AS with_anthropometry,
         EXISTS (SELECT 1 FROM clinical.nutrition_screening_result s WHERE s.admission_id = adm.id) AS with_screening,
         EXISTS (SELECT 1 FROM clinical.nutrition_screening_result s
                 WHERE s.admission_id = adm.id
                   AND s.calculated_at - adm.admission_at <= interval '24 hours') AS within_24h,
         CASE
           WHEN v.code IS NULL THEN NULL
           WHEN sqlc.arg('level_segments')::int >= 4 THEN v.code
           ELSE array_to_string((string_to_array(v.code, '.'))[1:sqlc.arg('level_segments')::int], '.')
         END::text AS region_code
  FROM operations.admission adm
  LEFT JOIN core.person p ON p.id = adm.person_id
  LEFT JOIN terminology.concept v ON v.id = p.region_village_concept_id
  WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
    AND adm.deleted_at IS NULL
    AND adm.admission_at >= sqlc.arg('range_start')::timestamptz
    AND adm.admission_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('parent_code')::text IS NULL OR v.code LIKE sqlc.narg('parent_code')::text || '.%')
),
agg AS (
  SELECT COALESCE(s.region_code, '')::text AS region_code,
         count(*) AS admission_count,
         count(*) FILTER (WHERE s.with_anthropometry) AS with_anthropometry,
         count(*) FILTER (WHERE s.with_screening) AS with_screening,
         count(*) FILTER (WHERE s.within_24h) AS screening_within_24h
  FROM src s
  GROUP BY 1
)
SELECT g.region_code,
       COALESCE(c.display, 'Belum terpetakan') AS label,
       g.admission_count, g.with_anthropometry, g.with_screening, g.screening_within_24h
FROM agg g
LEFT JOIN terminology.concept c ON c.code = g.region_code
  AND c.code_system_id = (SELECT id FROM terminology.code_system
                          WHERE system_uri = 'http://www.kemendagri.go.id/region/2025')
ORDER BY g.admission_count DESC;

-- name: ListGiziRegionOrderBreakdown :many
-- M2 per wilayah: order ≤48 jam sejak asesmen pertama per admission.
WITH src AS (
  SELECT o.id,
         fx.first_assess IS NOT NULL
           AND o.created_at - fx.first_assess <= interval '48 hours' AS within_48h,
         CASE
           WHEN v.code IS NULL THEN NULL
           WHEN sqlc.arg('level_segments')::int >= 4 THEN v.code
           ELSE array_to_string((string_to_array(v.code, '.'))[1:sqlc.arg('level_segments')::int], '.')
         END::text AS region_code
  FROM clinical.nutrition_order o
  JOIN operations.admission adm ON adm.id = o.admission_id
  LEFT JOIN core.person p ON p.id = adm.person_id
  LEFT JOIN terminology.concept v ON v.id = p.region_village_concept_id
  LEFT JOIN LATERAL (
    SELECT LEAST(
             (SELECT min(s.calculated_at) FROM clinical.nutrition_screening_result s
              WHERE s.admission_id = o.admission_id),
             (SELECT min(e.started_at) FROM clinical.nutrition_episode e
              WHERE e.admission_id = o.admission_id)) AS first_assess
  ) fx ON true
  WHERE o.merchant_id = sqlc.arg('merchant_id')::uuid
    AND o.created_at >= sqlc.arg('range_start')::timestamptz
    AND o.created_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('parent_code')::text IS NULL OR v.code LIKE sqlc.narg('parent_code')::text || '.%')
),
agg AS (
  SELECT COALESCE(s.region_code, '')::text AS region_code,
         count(*) AS order_count,
         count(*) FILTER (WHERE s.within_48h) AS order_within_48h
  FROM src s
  GROUP BY 1
)
SELECT g.region_code,
       COALESCE(c.display, 'Belum terpetakan') AS label,
       g.order_count, g.order_within_48h
FROM agg g
LEFT JOIN terminology.concept c ON c.code = g.region_code
  AND c.code_system_id = (SELECT id FROM terminology.code_system
                          WHERE system_uri = 'http://www.kemendagri.go.id/region/2025')
ORDER BY g.order_count DESC;

-- name: ListGiziRegionEpisodeBreakdown :many
-- M4 per wilayah: episode gizi range dengan ≥1 form asuhan_gizi signed.
WITH src AS (
  SELECT e.id,
         EXISTS (SELECT 1 FROM clinical_form.form_instance fi
                 WHERE fi.admission_id = e.admission_id
                   AND fi.form_type = 'asuhan_gizi'
                   AND fi.status = 'signed'
                   AND fi.deleted_at IS NULL) AS with_signed,
         CASE
           WHEN v.code IS NULL THEN NULL
           WHEN sqlc.arg('level_segments')::int >= 4 THEN v.code
           ELSE array_to_string((string_to_array(v.code, '.'))[1:sqlc.arg('level_segments')::int], '.')
         END::text AS region_code
  FROM clinical.nutrition_episode e
  JOIN operations.admission adm ON adm.id = e.admission_id
  LEFT JOIN core.person p ON p.id = adm.person_id
  LEFT JOIN terminology.concept v ON v.id = p.region_village_concept_id
  WHERE e.merchant_id = sqlc.arg('merchant_id')::uuid
    AND e.started_at >= sqlc.arg('range_start')::timestamptz
    AND e.started_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('parent_code')::text IS NULL OR v.code LIKE sqlc.narg('parent_code')::text || '.%')
),
agg AS (
  SELECT COALESCE(s.region_code, '')::text AS region_code,
         count(*) AS episode_count,
         count(*) FILTER (WHERE s.with_signed) AS with_signed_asuhan_gizi
  FROM src s
  GROUP BY 1
)
SELECT g.region_code,
       COALESCE(c.display, 'Belum terpetakan') AS label,
       g.episode_count, g.with_signed_asuhan_gizi
FROM agg g
LEFT JOIN terminology.concept c ON c.code = g.region_code
  AND c.code_system_id = (SELECT id FROM terminology.code_system
                          WHERE system_uri = 'http://www.kemendagri.go.id/region/2025')
ORDER BY g.episode_count DESC;

-- name: ListGiziUnitBumilBreakdown :many
-- Pemicu_bumil per unit (department/ward admission).
WITH latest AS (
  SELECT DISTINCT ON (adm.person_id) adm.person_id, s.payload,
         adm.department_id, adm.ward_id
  FROM clinical.nutrition_screening_result s
  JOIN operations.admission adm ON adm.id = s.admission_id
  WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
    AND s.instrument = 'pemicu_bumil'
    AND s.calculated_at >= sqlc.arg('window_start')::timestamptz
    AND s.calculated_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('region_code')::text IS NULL
         OR EXISTS (SELECT 1
                    FROM core.person p
                    JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                    JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                    WHERE p.id = adm.person_id
                      AND vc.is_active
                      AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                      AND (vc.code = sqlc.narg('region_code')::text
                           OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
  ORDER BY adm.person_id, s.calculated_at DESC
)
SELECT l.department_id, l.ward_id, COALESCE(w.name, dep.name) AS unit_name,
       count(*) AS bumil_count,
       count(*) FILTER (WHERE l.payload->>'kek' = 'true') AS kek,
       count(*) FILTER (WHERE l.payload->>'anemia' = 'true') AS anemia
FROM latest l
LEFT JOIN core.department dep ON dep.id = l.department_id
LEFT JOIN core.ward w ON w.id = l.ward_id
GROUP BY l.department_id, l.ward_id, COALESCE(w.name, dep.name)
ORDER BY bumil_count DESC, unit_name;

-- name: ListGiziUnitAdmissionBreakdown :many
-- C1/C2 + den M1 per unit.
SELECT adm.department_id,
       adm.ward_id,
       COALESCE(w.name, dep.name) AS unit_name,
       count(*) AS admission_count,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical.anthropometry a WHERE a.admission_id = adm.id)) AS with_anthropometry,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical.nutrition_screening_result s WHERE s.admission_id = adm.id)) AS with_screening,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical.nutrition_screening_result s
         WHERE s.admission_id = adm.id
           AND s.calculated_at - adm.admission_at <= interval '24 hours')) AS screening_within_24h
FROM operations.admission adm
LEFT JOIN core.department dep ON dep.id = adm.department_id
LEFT JOIN core.ward w ON w.id = adm.ward_id
WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
  AND adm.deleted_at IS NULL
  AND adm.admission_at >= sqlc.arg('range_start')::timestamptz
  AND adm.admission_at <  sqlc.arg('range_end_excl')::timestamptz
  AND (sqlc.narg('region_code')::text IS NULL
       OR EXISTS (SELECT 1
                  FROM core.person p
                  JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                  JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                  WHERE p.id = adm.person_id
                    AND vc.is_active
                    AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                    AND (vc.code = sqlc.narg('region_code')::text
                         OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
GROUP BY adm.department_id, adm.ward_id, COALESCE(w.name, dep.name)
ORDER BY admission_count DESC, unit_name;

-- name: ListGiziUnitOrderBreakdown :many
-- M2 per unit.
SELECT adm.department_id,
       adm.ward_id,
       COALESCE(w.name, dep.name) AS unit_name,
       count(*) AS order_count,
       count(*) FILTER (WHERE fx.first_assess IS NOT NULL
                        AND o.created_at - fx.first_assess <= interval '48 hours') AS order_within_48h
FROM clinical.nutrition_order o
JOIN operations.admission adm ON adm.id = o.admission_id
LEFT JOIN core.department dep ON dep.id = adm.department_id
LEFT JOIN core.ward w ON w.id = adm.ward_id
LEFT JOIN LATERAL (
  SELECT LEAST(
           (SELECT min(s.calculated_at) FROM clinical.nutrition_screening_result s
            WHERE s.admission_id = o.admission_id),
           (SELECT min(e.started_at) FROM clinical.nutrition_episode e
            WHERE e.admission_id = o.admission_id)) AS first_assess
) fx ON true
WHERE o.merchant_id = sqlc.arg('merchant_id')::uuid
  AND o.created_at >= sqlc.arg('range_start')::timestamptz
  AND o.created_at <  sqlc.arg('range_end_excl')::timestamptz
  AND (sqlc.narg('region_code')::text IS NULL
       OR EXISTS (SELECT 1
                  FROM core.person p
                  JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                  JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                  WHERE p.id = adm.person_id
                    AND vc.is_active
                    AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                    AND (vc.code = sqlc.narg('region_code')::text
                         OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
GROUP BY adm.department_id, adm.ward_id, COALESCE(w.name, dep.name)
ORDER BY order_count DESC, unit_name;

-- name: ListGiziUnitEpisodeBreakdown :many
-- M4 per unit.
SELECT adm.department_id,
       adm.ward_id,
       COALESCE(w.name, dep.name) AS unit_name,
       count(*) AS episode_count,
       count(*) FILTER (WHERE EXISTS (
         SELECT 1 FROM clinical_form.form_instance fi
         WHERE fi.admission_id = e.admission_id
           AND fi.form_type = 'asuhan_gizi'
           AND fi.status = 'signed'
           AND fi.deleted_at IS NULL)) AS with_signed_asuhan_gizi
FROM clinical.nutrition_episode e
JOIN operations.admission adm ON adm.id = e.admission_id
LEFT JOIN core.department dep ON dep.id = adm.department_id
LEFT JOIN core.ward w ON w.id = adm.ward_id
WHERE e.merchant_id = sqlc.arg('merchant_id')::uuid
  AND e.started_at >= sqlc.arg('range_start')::timestamptz
  AND e.started_at <  sqlc.arg('range_end_excl')::timestamptz
  AND (sqlc.narg('region_code')::text IS NULL
       OR EXISTS (SELECT 1
                  FROM core.person p
                  JOIN terminology.concept vc ON vc.id = p.region_village_concept_id
                  JOIN terminology.code_system cs ON cs.id = vc.code_system_id
                  WHERE p.id = adm.person_id
                    AND vc.is_active
                    AND cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
                    AND (vc.code = sqlc.narg('region_code')::text
                         OR vc.code LIKE sqlc.narg('region_code')::text || '.%')))
GROUP BY adm.department_id, adm.ward_id, COALESCE(w.name, dep.name)
ORDER BY episode_count DESC, unit_name;
