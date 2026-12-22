-- internal/db/queries/pharmacy.sql
-- Farmasi Rajal v1 (spec 2026-12-22-farmasi-rajal-rebaseline): resep, item,
-- pengkajian, event, setting merchant, template resep pribadi dokter.
-- Multi-table queries qualify every column with its table alias.

-- name: CreatePrescription :one
INSERT INTO pharmacy.prescription (
    company_id, merchant_id, admission_id, prescription_no, status, kind,
    is_cito, iter_requested, iter_quota, is_chronic, is_prb, is_discharge_med,
    contains_narcotic, prescriber_user_id, prescriber_snapshot,
    external_origin, external_scan_media_id, external_rx_date,
    apotek_location_id, pharmacy_note, patient_weight_kg,
    copied_from_id, iter_no, created_by, updated_by
) VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid, sqlc.arg('admission_id')::uuid,
    sqlc.arg('prescription_no')::text, sqlc.arg('status')::text, sqlc.arg('kind')::text,
    sqlc.arg('is_cito')::boolean, sqlc.arg('iter_requested')::boolean, sqlc.narg('iter_quota')::integer,
    sqlc.arg('is_chronic')::boolean, sqlc.arg('is_prb')::boolean, sqlc.arg('is_discharge_med')::boolean,
    sqlc.arg('contains_narcotic')::boolean, sqlc.narg('prescriber_user_id')::uuid, sqlc.arg('prescriber_snapshot')::jsonb,
    sqlc.narg('external_origin')::jsonb, sqlc.narg('external_scan_media_id')::uuid, sqlc.narg('external_rx_date')::date,
    sqlc.arg('apotek_location_id')::uuid, sqlc.narg('pharmacy_note')::text, sqlc.narg('patient_weight_kg')::numeric,
    sqlc.narg('copied_from_id')::uuid, sqlc.narg('iter_no')::integer,
    sqlc.arg('created_by')::uuid, sqlc.arg('updated_by')::uuid
)
RETURNING *;

-- name: CreatePrescriptionItem :one
INSERT INTO pharmacy.prescription_item (
    company_id, prescription_id, block_no, block_kind,
    racikan_name, racikan_form, racikan_note,
    item_id, item_snapshot, dose, route, frequency, days, quantity, instruction,
    is_high_alert, is_lasa, created_by, updated_by
) VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('prescription_id')::uuid,
    sqlc.arg('block_no')::integer, sqlc.arg('block_kind')::text,
    sqlc.narg('racikan_name')::text, sqlc.narg('racikan_form')::text, sqlc.narg('racikan_note')::text,
    sqlc.arg('item_id')::uuid, sqlc.arg('item_snapshot')::jsonb,
    sqlc.arg('dose')::text, sqlc.arg('route')::text, sqlc.arg('frequency')::text,
    sqlc.arg('days')::integer, sqlc.arg('quantity')::numeric, sqlc.narg('instruction')::text,
    sqlc.arg('is_high_alert')::boolean, sqlc.arg('is_lasa')::boolean,
    sqlc.arg('created_by')::uuid, sqlc.arg('updated_by')::uuid
)
RETURNING *;

-- name: GetPrescriptionByID :one
SELECT p.*,
       a.visit_no,
       pat.full_name  AS patient_name,
       pat.medical_record_no AS patient_mrn,
       pat.phone      AS patient_phone,
       pat.address    AS patient_address,
       du.full_name   AS prescriber_name,
       du.phone       AS prescriber_phone,
       du.address     AS prescriber_address,
       ph.id          AS physician_id,
       ph.sip_number  AS physician_sip_number
FROM pharmacy.prescription p
JOIN operations.admission a ON a.id = p.admission_id
JOIN core.person pat ON pat.id = a.person_id
LEFT JOIN core.app_user u ON u.id = p.prescriber_user_id
LEFT JOIN core.person du ON du.id = u.person_id
LEFT JOIN core.physician ph ON ph.id = a.physician_id
WHERE p.id = sqlc.arg('id')::uuid;

-- name: ListPrescriptions :many
SELECT p.*,
       a.visit_no,
       pat.full_name AS patient_name
FROM pharmacy.prescription p
JOIN operations.admission a ON a.id = p.admission_id
JOIN core.person pat ON pat.id = a.person_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR p.status = sqlc.narg('status')::text)
  AND (sqlc.narg('date')::date IS NULL OR p.created_at::date = sqlc.narg('date')::date)
  AND (sqlc.narg('q')::text IS NULL
       OR p.prescription_no ILIKE '%' || sqlc.narg('q')::text || '%'
       OR pat.full_name ILIKE '%' || sqlc.narg('q')::text || '%')
ORDER BY p.is_cito DESC, p.created_at DESC
LIMIT sqlc.arg('row_limit')::integer OFFSET sqlc.arg('row_offset')::integer;

-- name: CountPrescriptions :one
SELECT COUNT(*)
FROM pharmacy.prescription p
JOIN operations.admission a ON a.id = p.admission_id
JOIN core.person pat ON pat.id = a.person_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR p.status = sqlc.narg('status')::text)
  AND (sqlc.narg('date')::date IS NULL OR p.created_at::date = sqlc.narg('date')::date)
  AND (sqlc.narg('q')::text IS NULL
       OR p.prescription_no ILIKE '%' || sqlc.narg('q')::text || '%'
       OR pat.full_name ILIKE '%' || sqlc.narg('q')::text || '%');

-- name: ListPrescriptionItems :many
SELECT * FROM pharmacy.prescription_item
WHERE prescription_id = sqlc.arg('prescription_id')::uuid
ORDER BY block_no, id;

-- name: UpsertPrescriptionReview :one
INSERT INTO pharmacy.prescription_review (
    company_id, prescription_id, group_name, item_key,
    result, note, resolved, assessed_by, assessed_at,
    created_by, updated_by
) VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('prescription_id')::uuid,
    sqlc.arg('group_name')::text, sqlc.arg('item_key')::text,
    sqlc.arg('result')::text, sqlc.narg('note')::text, sqlc.narg('resolved')::boolean,
    sqlc.narg('assessed_by')::uuid, sqlc.narg('assessed_at')::timestamptz,
    sqlc.arg('updated_by')::uuid, sqlc.arg('updated_by')::uuid
)
ON CONFLICT (prescription_id, item_key) DO UPDATE SET
    result      = EXCLUDED.result,
    note        = EXCLUDED.note,
    resolved    = EXCLUDED.resolved,
    assessed_by = EXCLUDED.assessed_by,
    assessed_at = EXCLUDED.assessed_at,
    updated_at  = now(),
    updated_by  = EXCLUDED.updated_by,
    row_version = pharmacy.prescription_review.row_version + 1
RETURNING *;

-- name: ListPrescriptionReviews :many
SELECT * FROM pharmacy.prescription_review
WHERE prescription_id = sqlc.arg('prescription_id')::uuid
ORDER BY created_at, id;

-- name: InsertPrescriptionEvent :one
INSERT INTO pharmacy.prescription_event (
    company_id, prescription_id, kind, actor_user_id, payload, created_by
) VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('prescription_id')::uuid,
    sqlc.arg('kind')::text, sqlc.narg('actor_user_id')::uuid,
    sqlc.arg('payload')::jsonb, sqlc.arg('created_by')::uuid
)
RETURNING *;

-- name: ListPrescriptionEvents :many
SELECT e.* FROM pharmacy.prescription_event e
WHERE e.prescription_id = sqlc.arg('prescription_id')::uuid
ORDER BY e.created_at, e.id;

-- name: UpdatePrescriptionStatus :one
UPDATE pharmacy.prescription SET
    status       = sqlc.arg('status')::text,
    updated_by   = sqlc.arg('updated_by')::uuid,
    updated_at   = now(),
    row_version  = row_version + 1
WHERE id = sqlc.arg('id')::uuid AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- name: UpdatePrescriptionDispense :one
UPDATE pharmacy.prescription SET
    status          = 'dispensed',
    dispensed_at    = sqlc.arg('dispensed_at')::timestamptz,
    dispensed_by    = sqlc.arg('dispensed_by')::uuid,
    sipa_snapshot   = sqlc.narg('sipa_snapshot')::text,
    taker_snapshot  = sqlc.arg('taker_snapshot')::jsonb,
    education_note  = sqlc.narg('education_note')::text,
    education_at    = sqlc.narg('education_at')::timestamptz,
    updated_by      = sqlc.arg('updated_by')::uuid,
    updated_at      = now(),
    row_version     = row_version + 1
WHERE id = sqlc.arg('id')::uuid AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- name: UpdatePrescriptionCancel :one
UPDATE pharmacy.prescription SET
    status        = 'cancelled',
    cancelled_at  = sqlc.arg('cancelled_at')::timestamptz,
    cancelled_by  = sqlc.arg('cancelled_by')::uuid,
    cancel_reason = sqlc.arg('cancel_reason')::text,
    cancel_actor  = sqlc.arg('cancel_actor')::text,
    updated_by    = sqlc.arg('cancelled_by')::uuid,
    updated_at    = now(),
    row_version   = row_version + 1
WHERE id = sqlc.arg('id')::uuid AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- Resep aktif satu pasien (kunjungan berjalan): semua status kecuali
-- cancelled/returned — penentu "masih ada obat berjalan" di tab Resep CPPT.
-- name: ListActiveAdmissionPrescriptions :many
SELECT p.*, a.visit_no, pat.full_name AS patient_name
FROM pharmacy.prescription p
JOIN operations.admission a ON a.id = p.admission_id
JOIN core.person pat ON pat.id = a.person_id
WHERE a.person_id = sqlc.arg('person_id')::uuid
  AND p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.status NOT IN ('cancelled','returned')
ORDER BY p.created_at DESC;

-- Lazy create + baca default (release_policy 'trust', hold 30 menit) —
-- INSERT … ON CONFLICT DO NOTHING RETURNING di CTE, fallback SELECT baris existing.
-- name: GetPharmacyMerchantSetting :one
WITH ins AS (
    INSERT INTO pharmacy.merchant_setting (merchant_id, company_id)
    VALUES (sqlc.arg('merchant_id')::uuid, sqlc.arg('company_id')::uuid)
    ON CONFLICT (merchant_id) DO NOTHING
    RETURNING *
)
SELECT * FROM ins
UNION ALL
SELECT * FROM pharmacy.merchant_setting
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
LIMIT 1;

-- name: UpdatePharmacyMerchantSetting :one
UPDATE pharmacy.merchant_setting SET
    release_policy           = COALESCE(sqlc.narg('release_policy')::text, release_policy),
    handover_mode            = COALESCE(sqlc.narg('handover_mode')::text, handover_mode),
    external_rx_max_age_days = COALESCE(sqlc.narg('external_rx_max_age_days')::integer, external_rx_max_age_days),
    allow_external_narcotic  = COALESCE(sqlc.narg('allow_external_narcotic')::boolean, allow_external_narcotic),
    hold_sla_minutes         = COALESCE(sqlc.narg('hold_sla_minutes')::integer, hold_sla_minutes),
    updated_by               = COALESCE(sqlc.narg('updated_by')::uuid, updated_by),
    updated_at               = now(),
    row_version              = row_version + 1
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- name: ListInterventionEvents :many
SELECT e.*,
       p.prescription_no,
       p.merchant_id
FROM pharmacy.prescription_event e
JOIN pharmacy.prescription p ON p.id = e.prescription_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('kind')::text IS NULL OR e.kind = sqlc.narg('kind')::text)
  AND (sqlc.narg('date_from')::timestamptz IS NULL OR e.created_at >= sqlc.narg('date_from')::timestamptz)
  AND (sqlc.narg('date_to')::timestamptz IS NULL OR e.created_at < sqlc.narg('date_to')::timestamptz)
ORDER BY e.created_at DESC, e.id DESC;

-- name: CountInterventions :many
SELECT e.kind,
       date_trunc('day', e.created_at)::date AS event_date,
       COUNT(*)::bigint AS total
FROM pharmacy.prescription_event e
JOIN pharmacy.prescription p ON p.id = e.prescription_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('kind')::text IS NULL OR e.kind = sqlc.narg('kind')::text)
  AND (sqlc.narg('date_from')::timestamptz IS NULL OR e.created_at >= sqlc.narg('date_from')::timestamptz)
  AND (sqlc.narg('date_to')::timestamptz IS NULL OR e.created_at < sqlc.narg('date_to')::timestamptz)
GROUP BY e.kind, date_trunc('day', e.created_at)
ORDER BY event_date DESC, e.kind;

-- name: ListPrescriptionTemplates :many
SELECT t.*,
       (SELECT COUNT(*) FROM pharmacy.prescription_template_item ti
         WHERE ti.template_id = t.id)::integer AS item_count
FROM pharmacy.prescription_template t
WHERE t.company_id = sqlc.arg('company_id')::uuid
  AND t.owner_user_id = sqlc.arg('owner_user_id')::uuid
  AND t.deleted_at IS NULL
ORDER BY t.updated_at DESC, t.id DESC;

-- name: GetPrescriptionTemplateByID :one
SELECT * FROM pharmacy.prescription_template
WHERE id = sqlc.arg('id')::uuid AND deleted_at IS NULL;

-- name: CreatePrescriptionTemplate :one
INSERT INTO pharmacy.prescription_template (
    company_id, owner_user_id, name, note, created_by, updated_by
) VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('owner_user_id')::uuid,
    sqlc.arg('name')::text, sqlc.narg('note')::text,
    sqlc.arg('created_by')::uuid, sqlc.arg('updated_by')::uuid
)
RETURNING *;

-- name: CreatePrescriptionTemplateItem :one
INSERT INTO pharmacy.prescription_template_item (
    company_id, template_id, block_no, block_kind,
    racikan_name, racikan_form, racikan_note,
    item_id, item_snapshot, dose, route, frequency, days, quantity, instruction,
    created_by, updated_by
) VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('template_id')::uuid,
    sqlc.arg('block_no')::integer, sqlc.arg('block_kind')::text,
    sqlc.narg('racikan_name')::text, sqlc.narg('racikan_form')::text, sqlc.narg('racikan_note')::text,
    sqlc.arg('item_id')::uuid, sqlc.arg('item_snapshot')::jsonb,
    sqlc.arg('dose')::text, sqlc.arg('route')::text, sqlc.arg('frequency')::text,
    sqlc.arg('days')::integer, sqlc.arg('quantity')::numeric, sqlc.narg('instruction')::text,
    sqlc.arg('created_by')::uuid, sqlc.arg('updated_by')::uuid
)
RETURNING *;

-- name: ListPrescriptionTemplateItems :many
SELECT * FROM pharmacy.prescription_template_item
WHERE template_id = sqlc.arg('template_id')::uuid
ORDER BY block_no, id;

-- name: SoftDeletePrescriptionTemplate :one
UPDATE pharmacy.prescription_template SET
    deleted_at  = now(),
    deleted_by  = sqlc.arg('deleted_by')::uuid,
    updated_by  = sqlc.arg('deleted_by')::uuid,
    updated_at  = now(),
    row_version = row_version + 1
WHERE id = sqlc.arg('id')::uuid
  AND owner_user_id = sqlc.arg('owner_user_id')::uuid
  AND deleted_at IS NULL
RETURNING *;
