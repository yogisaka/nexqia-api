-- =============================================================================
-- DEV-ONLY — Data demo dashboard Gizi G3 (`/quality/gizi`)
-- =============================================================================
-- Bukan migration. Jalankan MANUAL pada DB development:
--   psql "$DATABASE_URL" -f dev/seed-gizi-demo.sql
-- Idempoten: membersihkan turunan data DEMO (full_name 'DEMO Gizi*',
-- visit_no 'GZDEMO-*') sebelum insert ulang.
-- Target merchant: 'Klinik Sehat' (ubah di bagian 0 bila berbeda).
-- Distribusi yang diharapkan (±): 30 balita (8 stunting, 4 wasting, 6
-- underweight, sisanya normal), 8 ibu hamil (2 KEK), 14 admission
-- (skrining 13/14 = 92,9%), 12 order (10/12 = 83,3% ≤48 jam), 12 episode
-- (11/12 signed = 91,7%).
-- Catatan: band status dihitung trigger dari ref.growth_curve WHO — angka
-- persis dapat bergeser ±1 kasus dari target; itu normal.
-- =============================================================================

BEGIN;

-- 0) Merchant target: yang paling banyak data antropometri (= merchant yang
-- dipakai UI), fallback merchant aktif pertama.
CREATE TEMP TABLE _demo ON COMMIT DROP AS
SELECT m.id AS merchant_id, m.company_id, (SELECT id FROM core.app_user ORDER BY id LIMIT 1) AS user_id,
       (SELECT count(*) FROM clinical.anthropometry a
        WHERE a.merchant_id = m.id
          AND a.person_id NOT IN (SELECT id FROM core.person WHERE full_name LIKE 'DEMO Gizi%')) AS anthro_total
FROM core.merchant m
WHERE m.deleted_at IS NULL AND m.is_active
ORDER BY anthro_total DESC, m.created_at
LIMIT 1;

-- 1) Bersihkan data demo lama (urutan anak → induk; lintas merchant) --------
DELETE FROM clinical_form.form_instance
WHERE admission_id IN (SELECT adm.id FROM operations.admission adm
                       WHERE adm.visit_no LIKE 'GZDEMO-%');
DELETE FROM clinical.nutrition_order
WHERE admission_id IN (SELECT adm.id FROM operations.admission adm
                       WHERE adm.visit_no LIKE 'GZDEMO-%');
DELETE FROM clinical.nutrition_episode
WHERE admission_id IN (SELECT adm.id FROM operations.admission adm
                       WHERE adm.visit_no LIKE 'GZDEMO-%');
DELETE FROM clinical.nutrition_screening_result
WHERE admission_id IN (SELECT adm.id FROM operations.admission adm
                       WHERE adm.visit_no LIKE 'GZDEMO-%');
DELETE FROM operations.admission WHERE visit_no LIKE 'GZDEMO-%';
DELETE FROM clinical.anthropometry
WHERE person_id IN (SELECT id FROM core.person WHERE full_name LIKE 'DEMO Gizi%');
DELETE FROM clinical.nutrition_screening_result
WHERE person_id IN (SELECT id FROM core.person WHERE full_name LIKE 'DEMO Gizi%')
  AND admission_id IS NULL;
DELETE FROM core.person WHERE full_name LIKE 'DEMO Gizi%';
DELETE FROM core.department WHERE code = 'GZDEMO-POLI';

-- 2) Department demo ----------------------------------------------------------
INSERT INTO core.department (company_id, merchant_id, code, name)
SELECT company_id, merchant_id, 'GZDEMO-POLI', 'Poli Gizi (demo)' FROM _demo
RETURNING id;
-- simpan id department ke tabel temporer kedua
CREATE TEMP TABLE _demo_dept ON COMMIT DROP AS
SELECT id AS department_id FROM core.department
WHERE merchant_id = (SELECT merchant_id FROM _demo) AND code = 'GZDEMO-POLI' LIMIT 1;

-- 3) 30 balita (365 hari) + 8 ibu hamil ---------------------------------------
-- wilayah: satu desa per kabupaten (6 kabupaten pertama, kode terurut) bila
-- tersedia, selain itu NULL — agar sebaran kecamatan menyebar, tidak se-kabupaten.
CREATE TEMP TABLE _demo_person ON COMMIT DROP AS
WITH villages AS (
  SELECT DISTINCT ON ((string_to_array(c.code, '.'))[1:2]) c.id
  FROM terminology.concept c
  JOIN terminology.code_system cs ON cs.id = c.code_system_id
  WHERE cs.system_uri = 'http://www.kemendagri.go.id/region/2025'
    AND c.is_active
    AND c.code ~ '^\d{2}\.\d{2}\.\d{2}\.\d{4}$'
  ORDER BY (string_to_array(c.code, '.'))[1:2], c.code
  LIMIT 6
),
pool AS (
  SELECT generate_series(1, 30) AS n
)
SELECT
  'DEMO Gizi Balita ' || p.n                       AS full_name,
  CASE WHEN p.n % 2 = 0 THEN 'female' ELSE 'male' END AS gender,
  CASE WHEN p.n <= 20 AND (SELECT count(*) FROM villages) > 0
       THEN (SELECT id FROM villages ORDER BY id OFFSET ((p.n - 1) % 6) LIMIT 1)
  END                                              AS village_id,
  CASE
    WHEN p.n <= 8  THEN 66 + (p.n % 3)             -- stunting / sangat pendek
    WHEN p.n <= 14 THEN 76 + (p.n % 2)             -- normal
    ELSE 77 - (p.n % 2)                            -- normal
  END                                              AS tb_cm,
  CASE
    WHEN p.n > 8 AND p.n <= 12 THEN 6.8 + (p.n % 3) * 0.1  -- wasting (BB rendah, TB normal)
    WHEN p.n > 12 AND p.n <= 18 THEN 8.0 + (p.n % 3) * 0.1 -- underweight (BB rendah, TB normal)
    ELSE 9.2 + (p.n % 4) * 0.2                             -- normal
  END                                              AS bb_kg
FROM pool p;

INSERT INTO core.person (company_id, full_name, gender, region_village_concept_id)
SELECT d.company_id, full_name, gender, village_id
FROM _demo_person, _demo d;

-- 8 ibu hamil (semua tanpa wilayah — baris belum terpetakan tetap ada)
INSERT INTO core.person (company_id, full_name, gender)
SELECT d.company_id, 'DEMO Gizi Bumil ' || p.n, 'female'
FROM _demo d, generate_series(1, 8) p(n);

-- 4) Pengukuran antropometri balita: 3 titik (5, 3, 1 bulan lalu) -------------
-- Status band dihitung trigger dari ref.growth_curve (bb/tb/umur/gender).
INSERT INTO clinical.anthropometry
  (company_id, merchant_id, person_id, measured_at, gender, age_days, bb_kg, tb_cm)
SELECT d.company_id, d.merchant_id, p.id,
       now() - make_interval(months => off.months),
       CASE dp.gender WHEN 'male' THEN 'laki_laki' ELSE 'perempuan' END,
       365, dp.bb_kg, dp.tb_cm
FROM _demo_person dp
JOIN core.person p ON p.full_name = dp.full_name
CROSS JOIN (VALUES (5), (3), (1)) AS off(months)
CROSS JOIN _demo d;

-- variasi kecil per titik agar sparkline tidak datar
UPDATE clinical.anthropometry a
SET bb_kg = a.bb_kg + 0.3, tb_cm = a.tb_cm + 0.4
FROM _demo_person dp
WHERE a.person_id = (SELECT id FROM core.person WHERE full_name = dp.full_name)
  AND a.measured_at < now() - interval '4 months';

-- 5) 8 ibu hamil: admission + skrining pemicu_bumil (2 KEK, 1 anemia sedang) --
INSERT INTO operations.admission
  (company_id, merchant_id, visit_no, person_id, admission_type, department_id, admission_at)
SELECT d.company_id, d.merchant_id, 'GZDEMO-B' || p.n, p2.id, 'outpatient',
       dd.department_id, now() - interval '25 days'
FROM _demo d, _demo_dept dd, generate_series(1, 8) p(n)
JOIN core.person p2 ON p2.full_name = 'DEMO Gizi Bumil ' || p.n;

INSERT INTO clinical.nutrition_screening_result
  (company_id, merchant_id, person_id, admission_id, instrument, score, max_score,
   interpretation, bands, payload, calculated_at, created_by)
SELECT d.company_id, d.merchant_id, adm.person_id, adm.id, 'pemicu_bumil',
       3, 7, 'sedang', '[]'::jsonb,
       jsonb_build_object(
         'kek', (right(adm.visit_no, 1) IN ('1', '2')),
         'anemia', (right(adm.visit_no, 1) = '5'),
         'anemia_gradasi', CASE WHEN right(adm.visit_no, 1) = '5' THEN 'sedang' ELSE NULL END),
       now() - interval '20 days', d.user_id
FROM operations.admission adm, _demo d
WHERE adm.visit_no LIKE 'GZDEMO-B%';

-- 6) 14 admission balita (visit GZDEMO-*) + skrining MST ----------------------
-- 13/14 skrining ≤24 jam (92,9% — M1 tercapai); Cakupan skrining 13/14 (92,9%).
INSERT INTO operations.admission
  (company_id, merchant_id, visit_no, person_id, admission_type, department_id, admission_at)
SELECT d.company_id, d.merchant_id, 'GZDEMO-V' || p.n, p.id, 'outpatient',
       dd.department_id, now() - make_interval(days => (120 - p.n * 8)::int)
FROM _demo d, _demo_dept dd,
     (SELECT p.id, p.full_name, row_number() OVER (ORDER BY p.id) AS n
      FROM core.person p WHERE p.full_name LIKE 'DEMO Gizi Balita%') p
WHERE p.n <= 14;

INSERT INTO clinical.nutrition_screening_result
  (company_id, merchant_id, person_id, admission_id, instrument, score, max_score,
   interpretation, bands, payload, calculated_at, created_by)
SELECT adm.company_id, adm.merchant_id, adm.person_id, adm.id, 'mst',
       2, 7, 'rendah', '[]'::jsonb, '{}'::jsonb,
       adm.admission_at + interval '2 hours', d.user_id
FROM operations.admission adm, _demo d
WHERE adm.visit_no LIKE 'GZDEMO-%' AND adm.visit_no <> 'GZDEMO-V14';

-- 7) 12 episode (+2 jam) — 11 dengan asuhan_gizi signed -----------------------
INSERT INTO clinical.nutrition_episode
  (company_id, merchant_id, person_id, admission_id, profile, status, started_at, created_by)
SELECT adm.company_id, adm.merchant_id, adm.person_id, adm.id, 'balita', 'active',
       adm.admission_at + interval '2 hours', d.user_id
FROM operations.admission adm, _demo d
WHERE adm.visit_no LIKE 'GZDEMO-%' AND adm.visit_no <> 'GZDEMO-V14';

INSERT INTO clinical_form.form_instance
  (company_id, merchant_id, admission_id, form_type, template_id, template_version,
   form_data, status, filled_by, signed_by, signed_at, signature_hash)
SELECT adm.company_id, adm.merchant_id, adm.id, 'asuhan_gizi',
       t.template_id, t.version, '{}'::jsonb, 'signed', d.user_id, d.user_id,
       adm.admission_at + interval '20 hours', md5(random()::text)
FROM operations.admission adm, _demo d
CROSS JOIN (SELECT tc.template_id, t.version FROM core.template t
            JOIN core.template_clinical_form tc ON tc.template_id = t.id
            WHERE tc.form_type = 'asuhan_gizi'
            ORDER BY t.version DESC LIMIT 1) t
WHERE adm.visit_no LIKE 'GZDEMO-%'
  AND adm.visit_no NOT IN ('GZDEMO-V13', 'GZDEMO-V14');

-- 8) 12 order (+6 jam; 2 di antaranya >48 jam dari asesmen pertama) -----------
-- diet_type demo (company-scoped, idempoten)
INSERT INTO core.diet_type (company_id, merchant_id, code, name)
SELECT d.company_id, d.merchant_id, 'GZDEMO', 'Diet Demo G3' FROM _demo d
WHERE NOT EXISTS (SELECT 1 FROM core.diet_type dt
                  WHERE dt.merchant_id = (SELECT merchant_id FROM _demo) AND dt.code = 'GZDEMO');

INSERT INTO clinical.nutrition_order
  (company_id, merchant_id, admission_id, ordered_by, diet_type_id, created_at, created_by)
SELECT adm.company_id, adm.merchant_id, adm.id, d.user_id,
       (SELECT id FROM core.diet_type WHERE merchant_id = (SELECT merchant_id FROM _demo) AND code = 'GZDEMO'),
       adm.admission_at + CASE WHEN adm.visit_no IN ('GZDEMO-V13', 'GZDEMO-V14')
                               THEN interval '60 hours' ELSE interval '6 hours' END,
       d.user_id
FROM operations.admission adm, _demo d
WHERE adm.visit_no LIKE 'GZDEMO-%' AND adm.visit_no <> 'GZDEMO-V14';

-- 9) Ringkasan hasil (cek cepat di psql) --------------------------------------
SELECT 'person balita'   AS what, count(*) AS n FROM core.person WHERE full_name LIKE 'DEMO Gizi Balita%'
UNION ALL
SELECT 'person bumil',   count(*) FROM core.person WHERE full_name LIKE 'DEMO Gizi Bumil%'
UNION ALL
SELECT 'antropometri',   count(*) FROM clinical.anthropometry
WHERE person_id IN (SELECT id FROM core.person WHERE full_name LIKE 'DEMO Gizi%')
UNION ALL
SELECT 'admission',      count(*) FROM operations.admission WHERE visit_no LIKE 'GZDEMO-%'
UNION ALL
SELECT 'skrining',       count(*) FROM clinical.nutrition_screening_result
WHERE person_id IN (SELECT id FROM core.person WHERE full_name LIKE 'DEMO Gizi%')
UNION ALL
SELECT 'order',          count(*) FROM clinical.nutrition_order
WHERE admission_id IN (SELECT id FROM operations.admission WHERE visit_no LIKE 'GZDEMO-%')
UNION ALL
SELECT 'form signed',    count(*) FROM clinical_form.form_instance
WHERE admission_id IN (SELECT id FROM operations.admission WHERE visit_no LIKE 'GZDEMO-%')
  AND status = 'signed';

COMMIT;

-- Setelah ini: refresh `/quality/gizi` (cache 60 detik) — kartu, sparkline,
-- tren, mini-bar, dan garis target akan terisi sesuai distribusi di atas.
