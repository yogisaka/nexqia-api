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
    AND (sqlc.narg('region_village_concept_id')::uuid IS NULL OR p.region_village_concept_id = sqlc.narg('region_village_concept_id')::uuid)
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
-- Skrining pemicu_bumil TERAKHIR per PERSON dalam window.
WITH latest AS (
  SELECT DISTINCT ON (adm.person_id) adm.person_id, s.payload
  FROM clinical.nutrition_screening_result s
  JOIN operations.admission adm ON adm.id = s.admission_id
  WHERE adm.merchant_id = sqlc.arg('merchant_id')::uuid
    AND s.instrument = 'pemicu_bumil'
    AND s.calculated_at >= sqlc.arg('window_start')::timestamptz
    AND s.calculated_at <  sqlc.arg('range_end_excl')::timestamptz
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
       OR adm.ward_id = sqlc.narg('unit_id')::uuid);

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
       OR adm.ward_id = sqlc.narg('unit_id')::uuid);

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
       OR adm.ward_id = sqlc.narg('unit_id')::uuid);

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
       OR adm.ward_id = sqlc.narg('unit_id')::uuid);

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
       AND (sqlc.narg('region_village_concept_id')::uuid IS NULL
            OR p.region_village_concept_id = sqlc.narg('region_village_concept_id')::uuid)
)
SELECT to_char(l.m, 'YYYY-MM') AS period,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825 AND l.status ? 'tbu') AS den_tbu_balita,
       count(*) FILTER (WHERE l.rn = 1 AND l.age_days <= 1825
                        AND l.status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_stunting_balita
FROM latest l
GROUP BY l.m
ORDER BY l.m;

-- name: ListGiziUnitBreakdown :many
-- Breakdown per unit (department/ward) — person, den, num stunting balita.
WITH latest AS (
  SELECT DISTINCT ON (a.person_id) a.person_id, a.status, a.age_days, a.admission_id
  FROM clinical.anthropometry a
  JOIN core.person p ON p.id = a.person_id
  WHERE a.merchant_id = sqlc.arg('merchant_id')::uuid
    AND a.measured_at >= sqlc.arg('window_start')::timestamptz
    AND a.measured_at <  sqlc.arg('range_end_excl')::timestamptz
    AND (sqlc.narg('region_village_concept_id')::uuid IS NULL
         OR p.region_village_concept_id = sqlc.narg('region_village_concept_id')::uuid)
    AND (sqlc.narg('unit_id')::uuid IS NULL OR a.admission_id IN (
          SELECT adm.id FROM operations.admission adm
          WHERE adm.department_id = sqlc.narg('unit_id')::uuid OR adm.ward_id = sqlc.narg('unit_id')::uuid))
  ORDER BY a.person_id, a.measured_at DESC
)
SELECT adm.department_id,
       adm.ward_id,
       COALESCE(dep.name, w.name) AS unit_name,
       count(*) AS person_count,
       count(*) FILTER (WHERE l.age_days <= 1825
                        AND l.status->'tbu'->>'code' IN ('stunting','sangat_pendek')) AS num_stunting_balita,
       count(*) FILTER (WHERE l.age_days <= 1825 AND l.status ? 'tbu') AS den_tbu_balita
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
    AND (sqlc.narg('region_village_concept_id')::uuid IS NULL
         OR p.region_village_concept_id = sqlc.narg('region_village_concept_id')::uuid)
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
