-- internal/db/queries/gizi.sql
-- Gizi (nutrition care) endpoints — plan 2026-11-13-gizi-nutrition-care
-- chunk 1 Task 3 (spec 2026-11-13-gizi-nutrition-care-spec §4.1, §5).
-- Tabel: clinical.anthropometry / nutrition_episode / nutrition_profile_change /
-- nutrition_screening_result + ref.growth_* (migration 000097_gizi_fondasi).

-- Admission + person context: handler isi gender/age_days antropometri
-- (zona waktu merchant, pola merchant_day.go) dan cek kepemilikan tenant.
-- name: GetAdmissionForGizi :one
SELECT a.id, a.company_id, a.merchant_id, a.person_id, a.admission_type, a.status,
       p.gender, p.birth_date
FROM operations.admission a
JOIN core.person p ON p.id = a.person_id
WHERE a.id = $1;

-- name: InsertAnthropometry :one
INSERT INTO clinical.anthropometry
    (company_id, merchant_id, person_id, admission_id, measured_at, gender,
     age_days, bb_kg, tb_cm, source_ref, extras, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING id, company_id, merchant_id, person_id, admission_id, measured_at,
          gender, age_days, bb_kg, tb_cm, source_ref, extras,
          zscore_bbu, zscore_tbu, zscore_bbtb, zscore_imtu, zscore_lku, zscore_lila,
          imt, imt_kategori, status, curve_version, created_at, created_by, row_version;

-- name: ListAnthropometryByAdmission :many
SELECT a.id, a.person_id, a.admission_id, a.measured_at, a.gender, a.age_days,
       a.bb_kg, a.tb_cm, a.source_ref, a.extras,
       a.zscore_bbu, a.zscore_tbu, a.zscore_bbtb, a.zscore_imtu, a.zscore_lku,
       a.zscore_lila, a.imt, a.imt_kategori, a.status, a.curve_version,
       a.row_version, p.full_name AS person_name
FROM clinical.anthropometry a
JOIN core.person p ON p.id = a.person_id
WHERE a.admission_id = $1
ORDER BY a.measured_at DESC;

-- name: GetLatestAnthropometryByPerson :one
SELECT id, company_id, merchant_id, person_id, admission_id, measured_at,
       gender, age_days, bb_kg, tb_cm, source_ref, extras,
       zscore_bbu, zscore_tbu, zscore_bbtb, zscore_imtu, zscore_lku, zscore_lila,
       imt, imt_kategori, status, curve_version, created_at, created_by, row_version
FROM clinical.anthropometry
WHERE person_id = $1
ORDER BY measured_at DESC
LIMIT 1;

-- name: CreateNutritionEpisode :one
INSERT INTO clinical.nutrition_episode
    (company_id, merchant_id, person_id, admission_id, profile, risk_override,
     extras, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id, company_id, merchant_id, person_id, admission_id, profile,
          risk_override, status, extras, started_at, closed_at, created_at,
          created_by, updated_at, updated_by, row_version;

-- name: GetActiveNutritionEpisodeByAdmission :one
SELECT id, company_id, merchant_id, person_id, admission_id, profile,
       risk_override, status, extras, started_at, closed_at, created_at,
       created_by, updated_at, updated_by, row_version
FROM clinical.nutrition_episode
WHERE admission_id = $1 AND status = 'active';

-- name: GetNutritionEpisodeByID :one
SELECT id, company_id, merchant_id, person_id, admission_id, profile,
       risk_override, status, extras, started_at, closed_at, created_at,
       created_by, updated_at, updated_by, row_version
FROM clinical.nutrition_episode
WHERE id = $1;

-- Optimistic lock: 0 baris (ErrNoRows) → handler 409 "row_version konflik".
-- name: UpdateNutritionEpisode :one
UPDATE clinical.nutrition_episode
SET profile = $2, extras = $3, risk_override = $4, status = $5,
    closed_at = $6, updated_by = $7, row_version = row_version + 1
WHERE id = $1 AND row_version = $8
RETURNING id, company_id, merchant_id, person_id, admission_id, profile,
          risk_override, status, extras, started_at, closed_at, created_at,
          created_by, updated_at, updated_by, row_version;

-- Guard jalur 1 (FR-GZ-01): tutup episode aktif admission ini. 0 baris sah
-- (belum ada episode aktif); UNIQUE partial index menjamin 1 aktif/admission.
-- name: CloseActiveNutritionEpisodeByAdmission :one
UPDATE clinical.nutrition_episode
SET status = 'closed', closed_at = now(), updated_by = $2, row_version = row_version + 1
WHERE admission_id = $1 AND status = 'active'
RETURNING id;

-- name: InsertNutritionProfileChange :one
INSERT INTO clinical.nutrition_profile_change
    (company_id, merchant_id, person_id, episode_id, from_profile, to_profile, changed_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, company_id, merchant_id, person_id, episode_id, from_profile,
          to_profile, changed_at, changed_by, reverted_at, reverted_by,
          created_at, row_version;

-- name: GetLastUnrevertedProfileChange :one
SELECT id, company_id, merchant_id, person_id, episode_id, from_profile,
       to_profile, changed_at, changed_by, reverted_at, reverted_by,
       created_at, row_version
FROM clinical.nutrition_profile_change
WHERE episode_id = $1 AND reverted_at IS NULL
ORDER BY changed_at DESC
LIMIT 1;

-- name: MarkProfileChangeReverted :one
UPDATE clinical.nutrition_profile_change
SET reverted_at = $2, reverted_by = $3, row_version = row_version + 1
WHERE id = $1
RETURNING id;

-- name: ListProfileChangesByEpisode :many
SELECT c.from_profile, c.to_profile, c.changed_at, c.reverted_at,
       u.username AS changed_by_name
FROM clinical.nutrition_profile_change c
LEFT JOIN core.app_user u ON u.id = c.changed_by
WHERE c.episode_id = $1
ORDER BY c.changed_at DESC;

-- name: ListNutritionEpisodesByPerson :many
SELECT id, company_id, merchant_id, person_id, admission_id, profile,
       risk_override, status, extras, started_at, closed_at, created_at,
       created_by, updated_at, updated_by, row_version
FROM clinical.nutrition_episode
WHERE person_id = $1
ORDER BY started_at DESC;

-- Jumlah kunjungan (admission) person untuk badge riwayat episode.
-- name: CountKunjunganByPerson :one
SELECT count(*) FROM operations.admission
WHERE person_id = $1 AND deleted_at IS NULL;

-- Hasil skrining terbaru PER instrument untuk admission (badge + Tinjau).
-- name: ListLatestNutritionScreeningByAdmission :many
SELECT DISTINCT ON (instrument)
       id, instrument, score, max_score, interpretation, bands, payload, calculated_at
FROM clinical.nutrition_screening_result
WHERE admission_id = $1
ORDER BY instrument, calculated_at DESC;

-- Hook FR-GZ-02 (plan chunk 1 Task 4, spec §5 teknis C): idempoten per
-- (form_instance_id, instrument) — UPDATE dulu; 0 baris → INSERT (persist).
-- row_version naik via trg_touch_row (explicit +1 mengikuti pola UpdateNutritionEpisode).
-- name: UpdateGiziScreeningResultByForm :execrows
UPDATE clinical.nutrition_screening_result
SET score = $2, interpretation = $3, bands = $4, payload = $5,
    episode_id = $6, calculated_at = now(), calculated_by = $7,
    row_version = row_version + 1
WHERE form_instance_id = $1 AND instrument = 'mst';

-- Jalur persist hook (plan chunk 1 Task 6 fix-forward temuan review SEDANG):
-- upsert idempoten per (form_instance_id, instrument) — race create/PATCH
-- hook pada form yang sama tidak lagi membuat baris duplikat (index partial
-- uq_nsr_form_instrument, migration 000100). row_version/updated_at naik via
-- trg_touch_row (tanpa +1 eksplisit di DO UPDATE).
-- name: InsertGiziScreeningResult :one
INSERT INTO clinical.nutrition_screening_result
    (company_id, merchant_id, person_id, admission_id, episode_id,
     form_instance_id, instrument, score, max_score, interpretation,
     bands, payload, calculated_by, created_by)
VALUES ($1, $2, $3, $4, $5, $6, 'mst', $7, 5, $8, $9, $10, $11, $12)
ON CONFLICT (form_instance_id, instrument) WHERE form_instance_id IS NOT NULL
DO UPDATE SET score = EXCLUDED.score, interpretation = EXCLUDED.interpretation,
    bands = EXCLUDED.bands, payload = EXCLUDED.payload, calculated_at = now(),
    calculated_by = EXCLUDED.calculated_by
RETURNING id;

-- Pra-000098 template asuhan_gizi belum ada → count 0 sah.
-- name: CountAsuhanGiziByAdmission :one
SELECT count(*) FROM clinical_form.form_instance
WHERE admission_id = $1 AND form_type = 'asuhan_gizi';

-- Series kurva pertumbuhan (chunk 3 Task 1, FR-GZ-14): baris ref per
-- indikator+gender, x ASC — interpolasi DILARANG, hanya baris tabel.
-- name: ListGrowthCurveByIndicatorGender :many
SELECT x, l, m, s, source_version, source_url
FROM ref.growth_curve
WHERE indicator = $1 AND gender = $2
ORDER BY x ASC;

-- Rules snapshot D5 (chunk 3 Task 2, spec §6): SATU baris per admission
-- (instrument 'rules', tanpa form_instance — di luar index partial
-- uq_nsr_form_instrument 000100). UPDATE dulu; 0 baris → INSERT (pola hook).
-- max_score 10 literal (10 pemicu sejak rules anak plan
-- 2026-11-18-anak-a1-1-be Task 3; tinja_pucat display-only).
-- name: UpdateGiziRulesSnapshot :execrows
UPDATE clinical.nutrition_screening_result
SET score = $2, max_score = 10, interpretation = $3, payload = $4,
    episode_id = $5, calculated_at = now(), calculated_by = $6,
    row_version = row_version + 1
WHERE admission_id = $1 AND instrument = 'rules' AND form_instance_id IS NULL;

-- name: InsertGiziRulesSnapshot :exec
INSERT INTO clinical.nutrition_screening_result
    (company_id, merchant_id, person_id, admission_id, episode_id, instrument,
     score, max_score, interpretation, payload, calculated_by, created_by)
VALUES ($1, $2, $3, $4, $5, 'rules', $6, 10, $7, $8, $9, $9);

-- Hb + warna tinja bumil (chunk 3 Task 2): forms asuhan_gizi admission,
-- terbaru dulu — parsing sections.biokimia/tinja dilakukan di Go
-- (nutrition_risk.go).
-- name: ListAsuhanGiziByAdmission :many
SELECT id, form_data
FROM clinical_form.form_instance
WHERE admission_id = $1 AND form_type = 'asuhan_gizi' AND deleted_at IS NULL
ORDER BY filled_at DESC;

-- Titik pasien: SEMUA pengukuran antropometri person lintas admission,
-- measured_at ASC (kronologis — flag_t bb dan delta bumil butuh urutan naik).
-- name: ListAnthropometryByPerson :many
SELECT measured_at, age_days, bb_kg, tb_cm, extras,
       zscore_bbu, zscore_tbu, zscore_bbtb, zscore_imtu, zscore_lku, zscore_lila,
       imt, imt_kategori, status, curve_version
FROM clinical.anthropometry
WHERE person_id = $1
ORDER BY measured_at ASC;

-- Timeline gizi (chunk 5 Task 1, spec §7): hasil skrining SEMUA instrument
-- (bukan DISTINCT ON per instrument seperti ListLatest… di atas) — feed
-- longitudinal read-only FR-GZ-10, calculated_at DESC.
-- name: ListNutritionScreeningResultsByAdmission :many
SELECT id, instrument, score, max_score, interpretation, bands, payload, calculated_at
FROM clinical.nutrition_screening_result
WHERE admission_id = $1
ORDER BY calculated_at DESC;

-- Timeline gizi: audit perubahan profil episode admission ini (FR-GZ-15),
-- changed_at DESC; reverted_at menyertai baris yang dibatalkan.
-- name: ListProfileChangesByAdmission :many
SELECT c.id, c.from_profile, c.to_profile, c.changed_at, c.reverted_at,
       cu.username AS changed_by_name, ru.username AS reverted_by_name
FROM clinical.nutrition_profile_change c
JOIN clinical.nutrition_episode e ON e.id = c.episode_id
LEFT JOIN core.app_user cu ON cu.id = c.changed_by
LEFT JOIN core.app_user ru ON ru.id = c.reverted_by
WHERE e.admission_id = $1
ORDER BY c.changed_at DESC;

-- Timeline gizi: episode yang sudah ditutup pada admission ini (FR-GZ-15).
-- name: ListClosedEpisodesByAdmission :many
SELECT id, profile, started_at, closed_at
FROM clinical.nutrition_episode
WHERE admission_id = $1 AND closed_at IS NOT NULL
ORDER BY closed_at DESC;

-- Riwayat revisi order diet (plan 2026-11-15-gizi-dewasa-1-be-data Task 2,
-- spec 2026-11-15-gizi-dewasa-revisi-design §4.2/§5; tabel migration 000101).
-- name: InsertNutritionOrderRevision :exec
INSERT INTO clinical.nutrition_order_revision
    (company_id, merchant_id, order_id, row_version, action, note, changed_by)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: ListNutritionOrderRevisions :many
SELECT r.row_version, r.action, r.note, u.username AS changed_by_name, r.changed_at
FROM clinical.nutrition_order_revision r
JOIN clinical.nutrition_order o ON o.id = r.order_id
JOIN core.app_user u ON u.id = r.changed_by
WHERE o.admission_id = $1
ORDER BY r.changed_at DESC;

-- Konteks antropometri bayi kecil (plan 2026-11-19-gizi-balita-1-be Task 2,
-- spec 2026-11-19-gizi-balita-revisi-design §3–§4; tabel migration 000106,
-- UNIQUE (company_id, person_id), tanpa trg_touch_row → UPDATE set updated_at
-- eksplisit; idempoten UPDATE-then-INSERT pola persistGiziStampResult).
-- name: GetPersonGrowthContext :one
SELECT * FROM clinical.person_growth_context
WHERE company_id = $1 AND person_id = $2;

-- name: UpdatePersonGrowthContext :execrows
UPDATE clinical.person_growth_context
SET bbl_kg = $3, usia_gestasi_mgg = $4, source_ref = $5,
    recorded_at = $6, recorded_by = $7, updated_at = now()
WHERE company_id = $1 AND person_id = $2;

-- name: InsertPersonGrowthContext :one
INSERT INTO clinical.person_growth_context
    (company_id, person_id, bbl_kg, usia_gestasi_mgg, source_ref, recorded_at, recorded_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- Rule follow-up gizi (plan 2026-11-27-gizi-stunting-g1-api Task 1, spec §5.3;
-- tabel ref migration 000111, PK (profile, risk_level)).
-- name: GetNutritionFollowupRule :one
SELECT * FROM ref.nutrition_followup_rule
WHERE profile = $1 AND risk_level = $2;

-- Antropometri lengkap SEMUA admission person (plan 2026-11-27 Task 1; kolom
-- persis ListAnthropometryByAdmission, kondisi per-person). Nama membedakan
-- dari ListAnthropometryByPerson (titik kurva, kolom minim, growth_series.go).
-- name: ListAnthropometryFullByPerson :many
SELECT a.id, a.person_id, a.admission_id, a.measured_at, a.gender, a.age_days,
       a.bb_kg, a.tb_cm, a.source_ref, a.extras,
       a.zscore_bbu, a.zscore_tbu, a.zscore_bbtb, a.zscore_imtu, a.zscore_lku,
       a.zscore_lila, a.imt, a.imt_kategori, a.status, a.curve_version,
       a.row_version, p.full_name AS person_name
FROM clinical.anthropometry a
JOIN core.person p ON p.id = a.person_id
WHERE a.person_id = $1
ORDER BY a.measured_at DESC;

-- Konteks lingkungan/WASH person (plan 2026-11-27 Task 1, spec §5.4; tabel
-- migration 000111, UNIQUE (company_id, person_id)).
-- name: CreatePersonEnvironmentContext :exec
INSERT INTO clinical.person_environment_context
    (company_id, person_id, sumber_air_minum, jamban, jamban_penampung,
     kloset_anti_vektor, olah_air_rebus, olah_air_endap_saring,
     olah_air_wadah_aman, ctps_tempat, ctps_air_mengalir, ctps_sabun,
     sampah_tidak_serakan, sampah_tempat_tertutup, sampah_pilah,
     sampah_tidak_bakar, sampah_tidak_buang_sungai, limbah_tidak_genangan,
     limbah_saluran_kedap, limbah_sumur_resapan, source_ref, recorded_at, recorded_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
        $17, $18, $19, $20, $21, $22, $23);

-- name: GetPersonEnvironmentContextByPerson :one
SELECT * FROM clinical.person_environment_context
WHERE company_id = $1 AND person_id = $2;

-- Riwayat diagnosis person lintas admission (plan 2026-11-27 Task 1, spec §6.6;
-- clinical.diagnosis tanpa person_id → JOIN operations.admission).
-- name: ListRecentDiagnosesByPerson :many
SELECT d.admission_id, d.dx_role, d.primary_code, d.primary_display, a.admission_at, a.admission_type, a.discharge_at FROM clinical.diagnosis d JOIN operations.admission a ON a.id = d.admission_id WHERE a.person_id = $1 AND a.deleted_at IS NULL ORDER BY a.admission_at DESC;

-- Display konsep terminologi by id (plan 2026-11-27 Task 2, spec §6.6/§6.2:
-- label trigger "Sos-ek: umum · {pendidikan}" — belum ada lookup konsep
-- by-id sebelumnya; pola JOIN konsep per-query ada di physician.sql/fee.sql).
-- name: GetConceptDisplayByID :one
SELECT c.display FROM terminology.concept c WHERE c.id = $1;

-- Admission TERAKHIR person (plan 2026-11-28-gizi-stunting-g1-review-fixes
-- Task 1, temuan #2): penjamin sos-ek dibaca dari admission terakhir person
-- (max admission_at, deleted_at IS NULL) — BUKAN admission baris-diagnosis
-- teratas. Tanpa admission → 0 baris (ErrNoRows, penjamin null). Pola
-- subquery kunjungan_terakhir :345-347.
-- name: GetLatestAdmissionByPerson :one
SELECT id, company_id, merchant_id, person_id, primary_payer_id
FROM operations.admission
WHERE person_id = $1 AND deleted_at IS NULL
ORDER BY admission_at DESC
LIMIT 1;

-- Worklist follow-up gizi (plan 2026-11-27 Task 4, spec §6.2): SATU baris
-- per person = episode gizi AKTIF terakhir (started_at terbesar) dengan
-- membership: care_episode terkait masih aktif + kind cocok profil
-- (bumil→'kehamilan', lainnya→'gizi'), ATAU tanpa siklus (pra-G1) — episode
-- yang menaut siklus CLOSED tidak tampil. Filter risk/late DITERAPKAN di Go
-- (level dihitung risk engine per-person, bukan kolom SQL); $1 person_id
-- (NULL = semua), $2 q nama/RM ilike, $3 profile ('' = semua). Resolver
-- jatuh tempo 3 anchor (anc/me_reassessment/interval) di gizi_followup.go.
-- name: ListGiziFollowupRows :many
SELECT DISTINCT ON (e.person_id)
       e.id, e.person_id, e.profile, e.risk_override, e.started_at,
       e.admission_id,
       p.full_name, p.medical_record_no, p.birth_date, p.gender,
       p.education_concept_id, p.company_id AS person_company_id,
       ce.id AS cycle_id, ce.kind AS cycle_kind, ce.ordinal_no,
       ce.started_at AS cycle_started_at,
       a.admission_at, a.admission_type, a.discharge_at, a.primary_payer_id,
       (SELECT max(a2.admission_at)::timestamptz FROM operations.admission a2
         WHERE a2.person_id = e.person_id AND a2.deleted_at IS NULL)
       AS kunjungan_terakhir
FROM clinical.nutrition_episode e
JOIN core.person p ON p.id = e.person_id
JOIN operations.admission a ON a.id = e.admission_id
LEFT JOIN operations.care_episode ce ON ce.id = e.care_episode_id
WHERE e.status = 'active'
  AND (e.care_episode_id IS NULL OR ce.status = 'active')
  AND ((e.profile = 'bumil' AND (e.care_episode_id IS NULL OR ce.kind = 'kehamilan'))
    OR (e.profile <> 'bumil' AND (e.care_episode_id IS NULL OR ce.kind = 'gizi')))
  AND ($1::uuid IS NULL OR e.person_id = $1)
  AND ($2::text = '' OR p.full_name ILIKE '%' || $2 || '%'
       OR p.medical_record_no ILIKE '%' || $2 || '%')
  AND ($3::text = '' OR e.profile = $3)
ORDER BY e.person_id, e.started_at DESC, e.created_at DESC;
