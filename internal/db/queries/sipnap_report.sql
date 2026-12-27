-- internal/db/queries/sipnap_report.sql
-- Laporan SIPNAP (spec 2026-12-27-sipnap-bulanan §T): read-only agregat inventory.stock_move
-- + pelaporan periode. quantity BERTANDA (negatif = keluar); d = COALESCE(effective_date, move_date).

-- name: SipnapMerchantInfo :one
SELECT m.id, m.company_id, m.name, m.address, m.phone, m.timezone
FROM core.merchant m
WHERE m.id = sqlc.arg('merchant_id')::uuid;

-- name: SipnapSummaryRows :many
-- Halaman item golongan khusus + bucket bertanda per item (TANPA agregat lintas item —
-- totals seluruh item dihitung query terpisah SipnapSummaryTotals agar benar saat halaman kosong).
WITH items AS (
    SELECT i.id AS item_id, i.name, i.drug_class, i.kfa_code, u.name AS unit_name
    FROM inventory.item i
    JOIN inventory.merchant_item mi ON mi.item_id = i.id
        AND mi.merchant_id = sqlc.arg('merchant_id')::uuid AND mi.is_active
    LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
    WHERE i.drug_class IN ('narkotika','psikotropika','prekursor')
      AND i.is_active AND i.deleted_at IS NULL
), mv AS (
    SELECT m.item_id, m.quantity, m.move_type, m.ref_type,
           COALESCE(m.effective_date, m.move_date) AS d,
           (m.ref_type = 'destruction' AND EXISTS (
                SELECT 1 FROM inventory.destruction dd
                WHERE dd.id = m.ref_id AND dd.status = 'posted')) AS posted_destruction
    FROM inventory.stock_move m
    WHERE m.merchant_id = sqlc.arg('merchant_id')::uuid
), agg AS (
    SELECT i.item_id, i.name, i.drug_class, i.kfa_code, i.unit_name,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d < sqlc.arg('start_date')::date), 0) AS opening,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.move_type = 'receipt'), 0) AS in_pbf,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.move_type = 'transfer_in'), 0) AS in_facility,
        COALESCE(-SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.move_type = 'issue' AND mv.ref_type = 'dispense'), 0) AS out_rx,
        COALESCE(-SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.move_type = 'supplier_return'), 0) AS supplier_return,
        COALESCE(-SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND (mv.move_type = 'transfer_out' OR (mv.move_type = 'issue' AND mv.ref_type IS DISTINCT FROM 'dispense'))), 0) AS out_facility,
        COALESCE(-SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.posted_destruction), 0) AS destroyed,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date), 0) AS period_net,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d <= sqlc.arg('end_date')::date), 0) AS closing,
        COUNT(mv.item_id) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date) AS move_count
    FROM items i
    LEFT JOIN mv ON mv.item_id = i.item_id
    GROUP BY i.item_id, i.name, i.drug_class, i.kfa_code, i.unit_name
)
SELECT a.item_id, a.name, a.drug_class, a.kfa_code, a.unit_name,
    a.opening::text AS opening,
    a.in_pbf::text AS in_pbf,
    a.in_facility::text AS in_facility,
    a.out_rx::text AS out_rx,
    a.out_facility::text AS out_facility,
    a.supplier_return::text AS supplier_return,
    a.destroyed::text AS destroyed,
    (a.period_net - a.in_pbf - a.in_facility + a.out_rx + a.out_facility + a.supplier_return + a.destroyed)::text AS adjustment,
    a.closing::text AS closing,
    a.move_count > 0 AS moved
FROM agg a
ORDER BY CASE a.drug_class WHEN 'narkotika' THEN 1 WHEN 'psikotropika' THEN 2 ELSE 3 END, a.name, a.item_id
LIMIT sqlc.arg('lim')::int OFFSET sqlc.arg('off')::int;

-- name: SipnapSummaryTotals :one
-- Total SELURUH item (bukan hanya halaman); CTE identik dengan SipnapSummaryRows.
WITH items AS (
    SELECT i.id AS item_id, i.name, i.drug_class, i.kfa_code, u.name AS unit_name
    FROM inventory.item i
    JOIN inventory.merchant_item mi ON mi.item_id = i.id
        AND mi.merchant_id = sqlc.arg('merchant_id')::uuid AND mi.is_active
    LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
    WHERE i.drug_class IN ('narkotika','psikotropika','prekursor')
      AND i.is_active AND i.deleted_at IS NULL
), mv AS (
    SELECT m.item_id, m.quantity, m.move_type, m.ref_type,
           COALESCE(m.effective_date, m.move_date) AS d,
           (m.ref_type = 'destruction' AND EXISTS (
                SELECT 1 FROM inventory.destruction dd
                WHERE dd.id = m.ref_id AND dd.status = 'posted')) AS posted_destruction
    FROM inventory.stock_move m
    WHERE m.merchant_id = sqlc.arg('merchant_id')::uuid
), agg AS (
    SELECT i.item_id, i.name, i.drug_class, i.kfa_code, i.unit_name,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d < sqlc.arg('start_date')::date), 0) AS opening,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.move_type = 'receipt'), 0) AS in_pbf,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.move_type = 'transfer_in'), 0) AS in_facility,
        COALESCE(-SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.move_type = 'issue' AND mv.ref_type = 'dispense'), 0) AS out_rx,
        COALESCE(-SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.move_type = 'supplier_return'), 0) AS supplier_return,
        COALESCE(-SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND (mv.move_type = 'transfer_out' OR (mv.move_type = 'issue' AND mv.ref_type IS DISTINCT FROM 'dispense'))), 0) AS out_facility,
        COALESCE(-SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date AND mv.posted_destruction), 0) AS destroyed,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date), 0) AS period_net,
        COALESCE(SUM(mv.quantity) FILTER (WHERE mv.d <= sqlc.arg('end_date')::date), 0) AS closing,
        COUNT(mv.item_id) FILTER (WHERE mv.d BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date) AS move_count
    FROM items i
    LEFT JOIN mv ON mv.item_id = i.item_id
    GROUP BY i.item_id, i.name, i.drug_class, i.kfa_code, i.unit_name
)
SELECT COUNT(*)::int AS total_items,
    COALESCE(SUM(a.opening), 0)::text AS t_opening,
    COALESCE(SUM(a.in_pbf), 0)::text AS t_in_pbf,
    COALESCE(SUM(a.in_facility), 0)::text AS t_in_facility,
    COALESCE(SUM(a.out_rx), 0)::text AS t_out_rx,
    COALESCE(SUM(a.out_facility), 0)::text AS t_out_facility,
    COALESCE(SUM(a.supplier_return), 0)::text AS t_supplier_return,
    COALESCE(SUM(a.destroyed), 0)::text AS t_destroyed,
    (COALESCE(SUM(a.period_net), 0) - COALESCE(SUM(a.in_pbf), 0) - COALESCE(SUM(a.in_facility), 0)
       + COALESCE(SUM(a.out_rx), 0) + COALESCE(SUM(a.out_facility), 0)
       + COALESCE(SUM(a.supplier_return), 0) + COALESCE(SUM(a.destroyed), 0))::text AS t_adjustment,
    COALESCE(SUM(a.closing), 0)::text AS t_closing
FROM agg a;

-- name: SipnapMovingItems :one
SELECT COUNT(DISTINCT m.item_id)::int AS moving_items
FROM inventory.stock_move m
JOIN inventory.merchant_item mi ON mi.item_id = m.item_id
    AND mi.merchant_id = sqlc.arg('merchant_id')::uuid AND mi.is_active
JOIN inventory.item i ON i.id = m.item_id
WHERE m.merchant_id = sqlc.arg('merchant_id')::uuid
  AND i.drug_class IN ('narkotika','psikotropika','prekursor')
  AND i.is_active AND i.deleted_at IS NULL
  AND COALESCE(m.effective_date, m.move_date) BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date;

-- name: SipnapSummaryDestructions :many
-- BAP posted per item halaman (No BAP, tanggal, jumlah) — untuk sub-teks sel Pemusnahan.
SELECT m.item_id, d.destruction_no, d.occurred_on, (-SUM(m.quantity))::text AS qty
FROM inventory.stock_move m
JOIN inventory.destruction d ON d.id = m.ref_id AND m.ref_type = 'destruction'
WHERE m.merchant_id = sqlc.arg('merchant_id')::uuid
  AND m.move_type = 'destruction' AND d.status = 'posted'
  AND m.item_id = ANY(sqlc.arg('item_ids')::uuid[])
  AND COALESCE(m.effective_date, m.move_date) BETWEEN sqlc.arg('start_date')::date AND sqlc.arg('end_date')::date
GROUP BY m.item_id, d.id, d.destruction_no, d.occurred_on
ORDER BY d.occurred_on, d.destruction_no;

-- name: SipnapGetSubmission :one
SELECT s.period_year, s.period_month, s.status, s.note, s.submitted_at, s.submitted_by, COALESCE(up.full_name, u.username) AS submitted_by_name
FROM reporting.sipnap_submission s
LEFT JOIN core.app_user u ON u.id = s.submitted_by
LEFT JOIN core.person up ON up.id = u.person_id
WHERE s.merchant_id = sqlc.arg('merchant_id')::uuid
  AND s.period_year = sqlc.arg('year')::int AND s.period_month = sqlc.arg('month')::int;

-- name: SipnapSpecialRows :many
-- Laporan khusus Morfin/Petidin per penyerahan (form resmi SIPNAP): pasien + alamat, dokter +
-- alamat (snapshot), produk, jumlah, dan sisa = saldo item tepat setelah penyerahan baris itu
-- (seluruh riwayat, urutan created_at,id). dm = move dispense terakhir baris ini.
SELECT
    rx.id AS prescription_id,
    rx.prescription_no,
    rx.dispensed_at,
    per.full_name AS patient_name,
    per.medical_record_no,
    per.address AS patient_address,
    COALESCE(btrim(rx.prescriber_snapshot->>'name'), '')::text AS doctor_name,
    COALESCE(btrim(rx.prescriber_snapshot->>'address'), '')::text AS doctor_address,
    i.id AS item_id,
    i.name AS item_name,
    u.name AS unit_name,
    li.quantity::text AS qty,
    CASE WHEN dm.id IS NULL THEN NULL
         ELSE (SELECT COALESCE(SUM(m2.quantity), 0)::text
                 FROM inventory.stock_move m2
                WHERE m2.merchant_id = rx.merchant_id AND m2.item_id = li.item_id
                  AND (m2.created_at, m2.id) <= (dm.created_at, dm.id)) END AS remaining
FROM pharmacy.prescription_item li
JOIN pharmacy.prescription rx ON rx.id = li.prescription_id
JOIN operations.admission ad ON ad.id = rx.admission_id
JOIN core.person per ON per.id = ad.person_id
JOIN inventory.item i ON i.id = li.item_id
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN LATERAL (
    SELECT m3.created_at, m3.id
    FROM inventory.stock_move m3
    WHERE m3.merchant_id = rx.merchant_id AND m3.ref_type = 'dispense' AND m3.ref_id = rx.id
      AND m3.item_id = li.item_id
    ORDER BY m3.created_at DESC, m3.id DESC
    LIMIT 1
) dm ON true
WHERE rx.merchant_id = sqlc.arg('merchant_id')::uuid
  AND li.line_status = 'dispensed'
  AND rx.status = 'dispensed'
  AND rx.dispensed_at >= sqlc.arg('start_ts')::timestamptz AND rx.dispensed_at < sqlc.arg('end_ts')::timestamptz
  AND EXISTS (SELECT 1 FROM inventory.item_ingredient ing
               WHERE ing.item_id = i.id
                 AND (ing.ingredient_name ILIKE 'morfin%' OR ing.ingredient_name ILIKE 'petidin%'))
ORDER BY rx.dispensed_at DESC, rx.prescription_no, li.id
LIMIT sqlc.arg('lim')::int OFFSET sqlc.arg('off')::int;

-- name: SipnapSpecialCount :one
SELECT COUNT(*)::int AS total
FROM pharmacy.prescription_item li
JOIN pharmacy.prescription rx ON rx.id = li.prescription_id
JOIN inventory.item i ON i.id = li.item_id
WHERE rx.merchant_id = sqlc.arg('merchant_id')::uuid
  AND li.line_status = 'dispensed'
  AND rx.status = 'dispensed'
  AND rx.dispensed_at >= sqlc.arg('start_ts')::timestamptz AND rx.dispensed_at < sqlc.arg('end_ts')::timestamptz
  AND EXISTS (SELECT 1 FROM inventory.item_ingredient ing
               WHERE ing.item_id = i.id
                 AND (ing.ingredient_name ILIKE 'morfin%' OR ing.ingredient_name ILIKE 'petidin%'));

-- name: SipnapListSubmissions :many
-- Pelaporan periode dalam jendela [from_year/from_month .. to_year/to_month] (inklusif), terbaru dulu.
SELECT s.period_year, s.period_month, s.status, s.note, s.submitted_at, s.submitted_by, COALESCE(up.full_name, u.username) AS submitted_by_name
FROM reporting.sipnap_submission s
LEFT JOIN core.app_user u ON u.id = s.submitted_by
LEFT JOIN core.person up ON up.id = u.person_id
WHERE s.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (s.period_year > sqlc.arg('from_year')::int
       OR (s.period_year = sqlc.arg('from_year')::int AND s.period_month >= sqlc.arg('from_month')::int))
  AND (s.period_year < sqlc.arg('to_year')::int
       OR (s.period_year = sqlc.arg('to_year')::int AND s.period_month <= sqlc.arg('to_month')::int))
ORDER BY s.period_year DESC, s.period_month DESC;

-- name: SipnapUpsertSubmission :one
-- Satu baris per merchant+periode: timpa status/catatan/pelapor, submitted_at = sekarang.
INSERT INTO reporting.sipnap_submission
    (company_id, merchant_id, period_year, period_month, status, note, submitted_at, submitted_by, created_by, updated_by)
VALUES (sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid, sqlc.arg('year')::int, sqlc.arg('month')::int,
        sqlc.arg('status')::text, sqlc.narg('note')::text, now(), sqlc.arg('user_id')::uuid,
        sqlc.arg('user_id')::uuid, sqlc.arg('user_id')::uuid)
ON CONFLICT (merchant_id, period_year, period_month) DO UPDATE
SET status = EXCLUDED.status,
    note = EXCLUDED.note,
    submitted_at = now(),
    submitted_by = EXCLUDED.submitted_by,
    updated_by = EXCLUDED.updated_by
RETURNING id, company_id, merchant_id, period_year, period_month, status, note, submitted_at, submitted_by;
