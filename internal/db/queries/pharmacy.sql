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

-- ---- Task 2 (order + worklist + detail + resep luar + iterasi) ----

-- Gerbang prescribable: item harus is_prescribable DAN aktif di formularium
-- merchant (merchant_item deleted_at NULL, is_active) — 400 item not
-- prescribable bila tidak ada baris.
-- name: GetPrescribableMerchantItem :one
SELECT mi.item_id,
       i.name AS item_name, i.code AS item_code, i.drug_class,
       i.dosage_form, i.min_fraction, i.is_high_alert, i.is_lasa,
       u.code AS base_unit_code
FROM inventory.merchant_item mi
JOIN inventory.item i ON i.id = mi.item_id
JOIN inventory.unit u ON u.id = i.base_unit_id
WHERE mi.merchant_id = sqlc.arg('merchant_id')::uuid
  AND mi.item_id = sqlc.arg('item_id')::uuid
  AND mi.deleted_at IS NULL AND mi.is_active AND i.is_prescribable;

-- Snapshot penulis resep: nama/SIP/alamat/telepon SAAT order (isi minimum).
-- name: GetPrescriberIdentityByPhysician :one
SELECT du.full_name, du.address, du.phone, ph.sip_number
FROM core.physician ph
JOIN core.person du ON du.id = ph.person_id
WHERE ph.id = sqlc.arg('physician_id')::uuid;

-- name: GetPrescriberIdentityByUser :one
SELECT du.full_name, du.address, du.phone, ph.sip_number
FROM core.app_user u
JOIN core.person du ON du.id = u.person_id
LEFT JOIN core.physician ph ON ph.person_id = u.person_id
WHERE u.id = sqlc.arg('user_id')::uuid;

-- Takeover (Tingkat 3): dokter lain HARUS physician aktif (is_active, belum
-- dihapus) — query terpisah agar makna snapshot order (Task 2) tidak berubah.
-- name: GetActivePhysicianIdentityByUser :one
SELECT du.full_name, du.address, du.phone, ph.sip_number
FROM core.app_user u
JOIN core.person du ON du.id = u.person_id
JOIN core.physician ph ON ph.person_id = u.person_id
WHERE u.id = sqlc.arg('user_id')::uuid
  AND ph.is_active AND ph.deleted_at IS NULL;

-- Nomor harian RX-YYYYMMDD-0001: hitung setelah lockDailySequence rx:<merchantID>.
-- name: CountPrescriptionsByMerchantSince :one
SELECT count(*) FROM pharmacy.prescription
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND created_at >= sqlc.arg('since')::timestamptz;

-- Worklist farmasi: filter status multi / rentang tanggal zona merchant / q /
-- cito / admission_id / arsip narkotika. SQL urut FIFO (created_at ASC) —
-- re-sort problem_flag DESC, is_cito DESC, waiting_minutes DESC dilakukan
-- handler. Flag list (item_count/has_compounded/problem_flag) subquery agar
-- tidak N+1 di handler.
-- name: ListPrescriptionWorklist :many
SELECT p.*,
       pat.full_name AS patient_name,
       pat.medical_record_no AS patient_mrn,
       du.full_name AS prescriber_name,
       (SELECT COUNT(*) FROM pharmacy.prescription_item pi
         WHERE pi.prescription_id = p.id)::integer AS item_count,
       EXISTS (SELECT 1 FROM pharmacy.prescription_item pi
                WHERE pi.prescription_id = p.id AND pi.block_kind = 'racikan') AS has_compounded,
       EXISTS (SELECT 1 FROM pharmacy.prescription_review pr
                WHERE pr.prescription_id = p.id AND pr.result = 'bermasalah'
                  AND pr.resolved IS NOT TRUE) AS problem_flag
FROM pharmacy.prescription p
JOIN operations.admission a ON a.id = p.admission_id
JOIN core.person pat ON pat.id = a.person_id
LEFT JOIN core.app_user u ON u.id = p.prescriber_user_id
LEFT JOIN core.person du ON du.id = u.person_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (cardinality(sqlc.arg('statuses')::text[]) = 0
       OR p.status = ANY(sqlc.arg('statuses')::text[]))
  AND (sqlc.narg('date_from')::timestamptz IS NULL OR p.created_at >= sqlc.narg('date_from')::timestamptz)
  AND (sqlc.narg('date_to')::timestamptz IS NULL OR p.created_at < sqlc.narg('date_to')::timestamptz)
  AND (sqlc.narg('q')::text IS NULL
       OR p.prescription_no ILIKE '%' || sqlc.narg('q')::text || '%'
       OR pat.full_name ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('cito')::boolean IS NULL OR p.is_cito = sqlc.narg('cito')::boolean)
  AND (sqlc.narg('admission_id')::uuid IS NULL OR p.admission_id = sqlc.narg('admission_id')::uuid)
  AND (NOT sqlc.arg('narcotic_archive')::boolean OR p.contains_narcotic)
ORDER BY p.created_at ASC, p.id
LIMIT sqlc.arg('row_limit')::integer OFFSET sqlc.arg('row_offset')::integer;

-- name: CountPrescriptionWorklist :one
SELECT COUNT(*)
FROM pharmacy.prescription p
JOIN operations.admission a ON a.id = p.admission_id
JOIN core.person pat ON pat.id = a.person_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (cardinality(sqlc.arg('statuses')::text[]) = 0
       OR p.status = ANY(sqlc.arg('statuses')::text[]))
  AND (sqlc.narg('date_from')::timestamptz IS NULL OR p.created_at >= sqlc.narg('date_from')::timestamptz)
  AND (sqlc.narg('date_to')::timestamptz IS NULL OR p.created_at < sqlc.narg('date_to')::timestamptz)
  AND (sqlc.narg('q')::text IS NULL
       OR p.prescription_no ILIKE '%' || sqlc.narg('q')::text || '%'
       OR pat.full_name ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('cito')::boolean IS NULL OR p.is_cito = sqlc.narg('cito')::boolean)
  AND (sqlc.narg('admission_id')::uuid IS NULL OR p.admission_id = sqlc.narg('admission_id')::uuid)
  AND (NOT sqlc.arg('narcotic_archive')::boolean OR p.contains_narcotic);

-- Ringkasan tagihan kunjungan utk billing_summary worklist & releaseInfo:
-- bagian pasien vs penjamin atas charge aktif.
-- name: SumAdmissionSplitTotals :one
SELECT COALESCE(SUM(cs.amount) FILTER (WHERE cs.party = 'patient'), 0)::numeric AS patient_total,
       COALESCE(SUM(cs.amount) FILTER (WHERE cs.party = 'payer'), 0)::numeric AS payer_total,
       COUNT(*)::integer AS split_count
FROM operations.charge_split cs
JOIN operations.charge ch ON ch.id = cs.charge_id
WHERE ch.admission_id = sqlc.arg('admission_id')::uuid AND ch.status = 'active';

-- Saldo stok available (satuan dasar) beberapa item di satu lokasi apotek —
-- warnings.stock detail resep. Bacaan saja; penulisan stok tetap issueStock.
-- name: SumStockAvailableByLocation :many
SELECT sb.item_id, COALESCE(SUM(sb.quantity), 0)::numeric AS qty_available
FROM inventory.stock_balance sb
WHERE sb.merchant_id = sqlc.arg('merchant_id')::uuid
  AND sb.location_id = sqlc.arg('location_id')::uuid
  AND sb.status = 'available'
  AND sb.item_id = ANY(sqlc.arg('items')::uuid[])
GROUP BY sb.item_id;

-- ---- Task 3 (pengkajian + verify + tangga penyelesaian) ----

-- Item resep → service item katalog (formularium merchant aktif): dasar harga
-- charge dispense (resolvePrice + capAtHET di server, bukan SQL).
-- name: GetMerchantItemServiceItem :one
SELECT si.* FROM inventory.merchant_item mi
JOIN core.service_item si ON si.id = mi.service_item_id
WHERE mi.merchant_id = sqlc.arg('merchant_id')::uuid
  AND mi.item_id = sqlc.arg('item_id')::uuid
  AND mi.deleted_at IS NULL AND si.deleted_at IS NULL AND si.is_active;

-- Item tuslah/embalase merchant (item_type 'pharmacy_fee', aktif, satu baris).
-- name: GetMerchantServiceItemByType :one
SELECT * FROM core.service_item
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND item_type = sqlc.arg('item_type')::text
  AND deleted_at IS NULL AND is_active
ORDER BY created_at, id
LIMIT 1;

-- Charge dispense resep (source 'dispense'; source_ref = id resep — kolom
-- operations.charge.source_ref bertipe uuid, prescription_no dicatat di note).
-- name: InsertDispenseCharge :one
INSERT INTO operations.charge
    (company_id, merchant_id, account_id, admission_id, service_item_id,
     quantity, service_date, source, source_ref, note, created_by)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('account_id')::uuid, sqlc.arg('admission_id')::uuid,
    sqlc.arg('service_item_id')::uuid, sqlc.arg('quantity')::numeric,
    sqlc.arg('service_date')::date, 'dispense',
    sqlc.arg('source_ref')::uuid, sqlc.narg('note')::text,
    sqlc.arg('created_by')::uuid
)
RETURNING *;

-- Charge aktif milik satu resep (dibaca saat hold/cancel — void saat cancel).
-- name: ListActiveChargesBySourceRef :many
SELECT * FROM operations.charge
WHERE source_ref = sqlc.arg('source_ref')::uuid AND status = 'active'
ORDER BY created_at, id;

-- Transisi dengan field hold (hold/release-hold): nilai NULL membersihkan.
-- name: UpdatePrescriptionHold :one
UPDATE pharmacy.prescription SET
    status      = sqlc.arg('status')::text,
    hold_reason = sqlc.narg('hold_reason')::text,
    hold_at     = sqlc.narg('hold_at')::timestamptz,
    escalate_at = sqlc.narg('escalate_at')::timestamptz,
    updated_by  = sqlc.arg('updated_by')::uuid,
    updated_at  = now(),
    row_version = row_version + 1
WHERE id = sqlc.arg('id')::uuid AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- Alih penulis (takeover): prescriber_user_id + snapshot baru, status target.
-- name: UpdatePrescriptionPrescriber :one
UPDATE pharmacy.prescription SET
    prescriber_user_id  = sqlc.arg('prescriber_user_id')::uuid,
    prescriber_snapshot = sqlc.arg('prescriber_snapshot')::jsonb,
    status              = sqlc.arg('status')::text,
    updated_by          = sqlc.arg('updated_by')::uuid,
    updated_at          = now(),
    row_version         = row_version + 1
WHERE id = sqlc.arg('id')::uuid AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- Edit satu baris resep (approve/koreksi revision, phone cosign): nilai baru
-- via COALESCE (NULL = tidak diubah), line_status selalu 'changed'.
-- name: UpdatePrescriptionItemEdit :one
UPDATE pharmacy.prescription_item SET
    dose        = COALESCE(sqlc.narg('dose')::text, dose),
    route       = COALESCE(sqlc.narg('route')::text, route),
    frequency   = COALESCE(sqlc.narg('frequency')::text, frequency),
    days        = COALESCE(sqlc.narg('days')::integer, days),
    quantity    = COALESCE(sqlc.narg('quantity')::numeric, quantity),
    instruction = COALESCE(sqlc.narg('instruction')::text, instruction),
    line_status = 'changed',
    updated_by  = sqlc.arg('updated_by')::uuid,
    updated_at  = now(),
    row_version = row_version + 1
WHERE id = sqlc.arg('id')::uuid
RETURNING *;

-- Flag blokir tagihan C6 (kapitasi/paket) setelah verify.
-- name: UpdatePrescriptionBillingBlocked :one
UPDATE pharmacy.prescription SET
    billing_blocked_c6 = sqlc.arg('billing_blocked_c6')::boolean,
    updated_by         = sqlc.arg('updated_by')::uuid,
    updated_at         = now(),
    row_version        = row_version + 1
WHERE id = sqlc.arg('id')::uuid
RETURNING *;

-- Berkas pendukung PRB: media_link admission purpose 'berkas_prb' yang
-- menunjuk media tertentu (verify → 400 prb document required bila 0).
-- name: CountAdmissionPrbMedia :one
SELECT count(*) FROM core.media_link
WHERE owner_table = 'admission'
  AND owner_id = sqlc.arg('admission_id')::uuid
  AND purpose = 'berkas_prb'
  AND media_id = sqlc.arg('media_id')::uuid
  AND deleted_at IS NULL;

-- ---- Task 4 (penyiapan → periksa akhir → penyerahan/retur/salinan) ----

-- Tandai line_status satu baris (dispensed / copy_det / copy_nedet).
-- name: UpdatePrescriptionItemLineStatus :one
UPDATE pharmacy.prescription_item SET
    line_status = sqlc.arg('line_status')::text,
    updated_by  = sqlc.arg('updated_by')::uuid,
    updated_at  = now(),
    row_version = row_version + 1
WHERE id = sqlc.arg('id')::uuid
RETURNING *;

-- Salinan resep (copy): seluruh resep keluar → status external + kind
-- external_out dalam satu langkah terkunci row_version.
-- name: UpdatePrescriptionExternal :one
UPDATE pharmacy.prescription SET
    status      = 'external',
    kind        = 'external_out',
    updated_by  = sqlc.arg('updated_by')::uuid,
    updated_at  = now(),
    row_version = row_version + 1
WHERE id = sqlc.arg('id')::uuid AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- Gerakan stok keluar satu resep (ref dispense) per item — SEMUA move
-- dispense (tidak disaring reversal); pembagian sisa open per move dihitung
-- di handler dari Σ move retur (ListReturnMovesByRef).
-- name: ListDispenseMovesByRef :many
SELECT id, item_id, lot_id, source, quantity, unit_cost
FROM inventory.stock_move
WHERE ref_type = 'dispense'
  AND ref_id = sqlc.arg('ref_id')::uuid
  AND item_id = sqlc.arg('item_id')::uuid
  AND move_type = 'issue'
  AND quantity < 0
ORDER BY id;

-- Gerakan retur satu resep per item (MoveType 'reversal', qty POSITIF,
-- ReversalOf = id move dispense asli) — sumber akumulasi retur bertahap.
-- name: ListReturnMovesByRef :many
SELECT id, quantity, reversal_of
FROM inventory.stock_move
WHERE company_id = sqlc.arg('company_id')::uuid
  AND ref_type = 'prescription_return'
  AND ref_id = sqlc.arg('ref_id')::uuid
  AND item_id = sqlc.arg('item_id')::uuid
ORDER BY id;

-- Pemilih kunjungan aktif farmasi (halaman resep luar): rajal berjalan
-- (status 'registered') milik merchant, dicari nama/MRN via q opsional.
-- Bacaan saja — izin endpoint tetap pharmacy.prescription.view.
-- name: ListPharmacyActiveAdmissions :many
SELECT a.id, a.person_id, a.admission_at, a.admission_type,
       p.full_name AS patient_name, p.medical_record_no,
       COALESCE(pay.name, '') AS payer_name
FROM operations.admission a
JOIN core.person p ON p.id = a.person_id
LEFT JOIN core.payer pay ON pay.id = a.primary_payer_id
WHERE a.merchant_id = sqlc.arg('merchant_id')::uuid
  AND a.status = 'registered'
  AND a.deleted_at IS NULL
  AND a.admission_type = 'outpatient'
  AND (sqlc.narg('q')::text IS NULL
       OR p.full_name ILIKE '%' || sqlc.narg('q')::text || '%'
       OR p.medical_record_no ILIKE '%' || sqlc.narg('q')::text || '%')
ORDER BY a.admission_at DESC
LIMIT sqlc.arg('row_limit')::integer OFFSET sqlc.arg('row_offset')::integer;
