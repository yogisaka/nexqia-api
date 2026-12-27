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
