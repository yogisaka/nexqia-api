-- internal/db/queries/cashier_report.sql
-- Laporan kasir: harian, ringkasan, sesi, per-user, buku transaksi (plan-08
-- Task 1, spec 2026-12-23-kasir-rajal-v1 §T.4g/§T.5). Read-only; filter
-- merchant_id eksplisit (RLS tetap jalan). Rentang tanggal = kolom DATE
-- INKLUSIF (BETWEEN). Baris cermin koreksi ikut di-SUM (NET) sehingga
-- pembatalan menetralkan baris aslinya.

-- name: ReportCashDaily :many
-- Paginasi (gelombang pasca-gate #3): rentang bebas bisa banyak metode.
SELECT pl.method_id, m.name AS method_name,
       COALESCE(SUM(pl.amount) FILTER (WHERE pl.direction = 'in'), 0)::numeric AS cash_in,
       COALESCE(SUM(pl.amount) FILTER (WHERE pl.direction = 'out'), 0)::numeric AS cash_out,
       COUNT(*) AS tx_count
FROM operations.payment_line pl
JOIN operations.payment p ON p.id = pl.payment_id
JOIN cashier.payment_method m ON m.id = pl.method_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
GROUP BY pl.method_id, m.name
ORDER BY m.name
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountReportCashDaily :one
-- Pendamping ReportCashDaily: cacah grup metode, filter identik.
SELECT COUNT(DISTINCT pl.method_id) AS count
FROM operations.payment_line pl
JOIN operations.payment p ON p.id = pl.payment_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date;

-- name: ReportCashSummary :one
-- void_count = jumlah KWITANSI dibatalkan (baris cermin pl.reversal_of),
-- BUKAN jumlah baris keluar (cash_out bukan pembatalan).
SELECT COALESCE(SUM(pl.amount) FILTER (WHERE pl.direction = 'in'), 0)::numeric AS total_received,
       COUNT(DISTINCT pl.payment_id) FILTER (WHERE pl.reversal_of IS NOT NULL) AS void_count,
       COUNT(DISTINCT p.id) AS tx_count
FROM operations.payment_line pl
JOIN operations.payment p ON p.id = pl.payment_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date;

-- name: ReportCashSummaryCash :one
-- Empat suku kas laci (rumus spec §T.5); cash_on_hand dihitung handler:
-- opening_float + tunai NET + cash_in NET − setoran NET.
SELECT
    (SELECT COALESCE(SUM(s.opening_float), 0)::numeric
     FROM cashier.cash_session s
     WHERE s.merchant_id = sqlc.arg('merchant_id')::uuid
       AND s.opened_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
    ) AS opening_float_total,
    (SELECT COALESCE(SUM(pl.amount) FILTER (WHERE m.kind = 'cash'), 0)::numeric
     FROM operations.payment_line pl
     JOIN operations.payment p ON p.id = pl.payment_id
     JOIN cashier.payment_method m ON m.id = pl.method_id
     WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
       AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
    ) AS tunai_net,
    (SELECT COALESCE(SUM(cm.amount), 0)::numeric
     FROM cashier.cash_movement cm
     WHERE cm.merchant_id = sqlc.arg('merchant_id')::uuid
       AND cm.kind = 'cash_in'
       AND cm.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
    ) AS cash_in_net,
    (SELECT COALESCE(SUM(cm.amount), 0)::numeric
     FROM cashier.cash_movement cm
     WHERE cm.merchant_id = sqlc.arg('merchant_id')::uuid
       AND cm.kind = 'setoran'
       AND cm.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
    ) AS setoran_net;

-- name: ReportCashSessions :many
SELECT s.id, s.user_id, COALESCE(up.full_name, u.username) AS user_name, s.opened_at, s.closed_at,
       s.opening_float, s.expected_cash, s.counted_cash, s.variance, s.status,
       COALESCE(mv.setoran, 0)::numeric AS setoran
FROM cashier.cash_session s
JOIN core.app_user u ON u.id = s.user_id
LEFT JOIN core.person up ON up.id = u.person_id
LEFT JOIN LATERAL (
    SELECT SUM(amount) AS setoran
    FROM cashier.cash_movement cm
    WHERE cm.session_id = s.id AND cm.kind = 'setoran'
) mv ON true
WHERE s.merchant_id = sqlc.arg('merchant_id')::uuid
  AND s.opened_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
  AND (sqlc.narg('user_id')::uuid IS NULL OR s.user_id = sqlc.narg('user_id')::uuid)
ORDER BY s.opened_at
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountReportCashSessions :one
-- Pendamping ReportCashSessions: cacah sesi, filter identik (LATERAL tidak
-- memengaruhi cacah baris).
SELECT COUNT(*) AS count
FROM cashier.cash_session s
WHERE s.merchant_id = sqlc.arg('merchant_id')::uuid
  AND s.opened_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
  AND (sqlc.narg('user_id')::uuid IS NULL OR s.user_id = sqlc.narg('user_id')::uuid);

-- name: ReportCashPerUser :many
-- Per user dalam rentang payment.tx_day; baris cermin ikut (NET).
-- ORDER BY user_name wajib: paginasi butuh urutan deterministik.
SELECT p.recorded_by AS user_id, COALESCE(up.full_name, u.username) AS user_name,
       COUNT(DISTINCT p.id) AS tx_count,
       COALESCE(SUM(pl.cash_total), 0)::numeric AS cash_total,
       COALESCE(SUM(pl.non_cash_total), 0)::numeric AS non_cash_total
FROM operations.payment p
JOIN core.app_user u ON u.id = p.recorded_by
LEFT JOIN core.person up ON up.id = u.person_id
LEFT JOIN LATERAL (
    SELECT SUM(CASE WHEN m.kind = 'cash' THEN line.amount ELSE 0 END) AS cash_total,
           SUM(CASE WHEN m.kind <> 'cash' THEN line.amount ELSE 0 END) AS non_cash_total
    FROM operations.payment_line line
    JOIN cashier.payment_method m ON m.id = line.method_id
    WHERE line.payment_id = p.id
) pl ON true
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
  AND (sqlc.narg('user_id')::uuid IS NULL OR p.recorded_by = sqlc.narg('user_id')::uuid)
GROUP BY p.recorded_by, COALESCE(up.full_name, u.username)
ORDER BY user_name
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountReportCashPerUser :one
-- Pendamping ReportCashPerUser: cacah kasir aktif, filter identik.
SELECT COUNT(DISTINCT p.recorded_by) AS count
FROM operations.payment p
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
  AND (sqlc.narg('user_id')::uuid IS NULL OR p.recorded_by = sqlc.narg('user_id')::uuid);

-- name: CountPaymentVoidsPerUser :many
-- Jumlah kwitansi yang dibatalkan per voided_by dalam rentang (pendamping
-- ReportCashPerUser, dirikan di handler via map — TANPA N+1).
SELECT v.voided_by, COUNT(*) AS void_count
FROM operations.payment_void v
WHERE v.merchant_id = sqlc.arg('merchant_id')::uuid
  AND v.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
GROUP BY v.voided_by;

-- name: SumCashOutPerUser :many
-- Σ total_received dokumen cash_out per recorded_by dalam rentang.
SELECT p.recorded_by, COALESCE(SUM(p.total_received), 0)::numeric AS refund_total
FROM operations.payment p
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.doc_kind = 'cash_out'
  AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
GROUP BY p.recorded_by;

-- name: ReportCashTransactions :many
-- Buku transaksi: UNION ALL ledger kwitansi/pembatalan/cash-out/setoran/kas
-- masuk. amount SELALU ABS positif; arah (direction) menurut kind (kontrak
-- §T.5). Filter opsional pada envelope; urut recorded_at menurun.
SELECT * FROM (
    SELECT pl.id, p.tx_day, p.recorded_at, 'receipt'::text AS kind,
           p.doc_no, 'in'::text AS direction, ABS(pl.amount)::numeric AS amount,
           pl.method_id, m.name AS method_name, m.kind AS method_kind,
           p.recorded_by AS cashier_id, COALESCE(cp.full_name, cu.username) AS cashier_name,
           per.full_name AS patient_name, per.medical_record_no AS patient_mrn,
           ad.visit_no, pl.reference
    FROM operations.payment_line pl
    JOIN operations.payment p ON p.id = pl.payment_id
    JOIN cashier.payment_method m ON m.id = pl.method_id
    JOIN core.app_user cu ON cu.id = p.recorded_by
    LEFT JOIN core.person cp ON cp.id = cu.person_id
    LEFT JOIN core.person per ON per.id = p.person_id
    LEFT JOIN operations.admission ad ON ad.id = p.admission_id
    WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
      AND p.doc_kind = 'receipt'
      AND pl.reversal_of IS NULL
      AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date

    UNION ALL

    SELECT pl.id, p.tx_day, p.recorded_at, 'receipt_void'::text,
           p.doc_no, 'out'::text, ABS(pl.amount)::numeric,
           pl.method_id, m.name, m.kind,
           p.recorded_by, COALESCE(cp.full_name, cu.username),
           per.full_name, per.medical_record_no,
           ad.visit_no, pl.reference
    FROM operations.payment_line pl
    JOIN operations.payment p ON p.id = pl.payment_id
    JOIN cashier.payment_method m ON m.id = pl.method_id
    JOIN core.app_user cu ON cu.id = p.recorded_by
    LEFT JOIN core.person cp ON cp.id = cu.person_id
    LEFT JOIN core.person per ON per.id = p.person_id
    LEFT JOIN operations.admission ad ON ad.id = p.admission_id
    WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
      AND p.doc_kind = 'receipt'
      AND pl.reversal_of IS NOT NULL
      AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date

    UNION ALL

    SELECT pl.id, p.tx_day, p.recorded_at, 'cash_out'::text,
           p.doc_no,
           CASE WHEN pl.reversal_of IS NULL THEN 'out'::text ELSE 'in'::text END,
           ABS(pl.amount)::numeric,
           pl.method_id, m.name, m.kind,
           p.recorded_by, COALESCE(cp.full_name, cu.username),
           per.full_name, per.medical_record_no,
           ad.visit_no, pl.reference
    FROM operations.payment_line pl
    JOIN operations.payment p ON p.id = pl.payment_id
    JOIN cashier.payment_method m ON m.id = pl.method_id
    JOIN core.app_user cu ON cu.id = p.recorded_by
    LEFT JOIN core.person cp ON cp.id = cu.person_id
    LEFT JOIN core.person per ON per.id = p.person_id
    LEFT JOIN operations.admission ad ON ad.id = p.admission_id
    WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
      AND p.doc_kind = 'cash_out'
      AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date

    UNION ALL

    SELECT cm.id, cm.tx_day, cm.recorded_at,
           CASE WHEN cm.reversal_of IS NULL THEN 'setoran'::text ELSE 'setoran_void'::text END,
           NULL::text,
           CASE WHEN cm.reversal_of IS NULL THEN 'out'::text ELSE 'in'::text END,
           ABS(cm.amount)::numeric,
           NULL::uuid, ''::text, ''::text,
           cm.recorded_by, COALESCE(cp.full_name, cu.username),
           NULL::text, NULL::text,
           NULL::text, cm.reference
    FROM cashier.cash_movement cm
    JOIN core.app_user cu ON cu.id = cm.recorded_by
    LEFT JOIN core.person cp ON cp.id = cu.person_id
    WHERE cm.merchant_id = sqlc.arg('merchant_id')::uuid
      AND cm.kind = 'setoran'
      AND cm.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date

    UNION ALL

    SELECT cm.id, cm.tx_day, cm.recorded_at,
           CASE WHEN cm.reversal_of IS NULL THEN 'cash_in'::text ELSE 'cash_in_void'::text END,
           NULL::text,
           CASE WHEN cm.reversal_of IS NULL THEN 'in'::text ELSE 'out'::text END,
           ABS(cm.amount)::numeric,
           NULL::uuid, ''::text, ''::text,
           cm.recorded_by, COALESCE(cp.full_name, cu.username),
           NULL::text, NULL::text,
           NULL::text, cm.reference
    FROM cashier.cash_movement cm
    JOIN core.app_user cu ON cu.id = cm.recorded_by
    LEFT JOIN core.person cp ON cp.id = cu.person_id
    WHERE cm.merchant_id = sqlc.arg('merchant_id')::uuid
      AND cm.kind = 'cash_in'
      AND cm.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
) ledger
WHERE (sqlc.narg('kind')::text IS NULL
       OR kind = sqlc.narg('kind')::text
       OR (sqlc.narg('kind')::text = 'voids' AND kind LIKE '%void'))
  AND (sqlc.narg('method_id')::uuid IS NULL OR method_id = sqlc.narg('method_id')::uuid)
  AND (sqlc.narg('cashier_id')::uuid IS NULL OR cashier_id = sqlc.narg('cashier_id')::uuid)
ORDER BY recorded_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountCashTransactions :one
-- UNION ALL yang sama TANPA LIMIT, dengan COUNT(*) (filter envelope sama).
SELECT COUNT(*) AS count FROM (
    SELECT pl.id, p.recorded_at, 'receipt'::text AS kind,
           pl.method_id, p.recorded_by AS cashier_id
    FROM operations.payment_line pl
    JOIN operations.payment p ON p.id = pl.payment_id
    WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
      AND p.doc_kind = 'receipt'
      AND pl.reversal_of IS NULL
      AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date

    UNION ALL

    SELECT pl.id, p.recorded_at, 'receipt_void'::text,
           pl.method_id, p.recorded_by
    FROM operations.payment_line pl
    JOIN operations.payment p ON p.id = pl.payment_id
    WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
      AND p.doc_kind = 'receipt'
      AND pl.reversal_of IS NOT NULL
      AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date

    UNION ALL

    SELECT pl.id, p.recorded_at, 'cash_out'::text,
           pl.method_id, p.recorded_by
    FROM operations.payment_line pl
    JOIN operations.payment p ON p.id = pl.payment_id
    WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
      AND p.doc_kind = 'cash_out'
      AND p.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date

    UNION ALL

    SELECT cm.id, cm.recorded_at,
           CASE WHEN cm.reversal_of IS NULL THEN 'setoran'::text ELSE 'setoran_void'::text END,
           NULL::uuid, cm.recorded_by
    FROM cashier.cash_movement cm
    WHERE cm.merchant_id = sqlc.arg('merchant_id')::uuid
      AND cm.kind = 'setoran'
      AND cm.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date

    UNION ALL

    SELECT cm.id, cm.recorded_at,
           CASE WHEN cm.reversal_of IS NULL THEN 'cash_in'::text ELSE 'cash_in_void'::text END,
           NULL::uuid, cm.recorded_by
    FROM cashier.cash_movement cm
    WHERE cm.merchant_id = sqlc.arg('merchant_id')::uuid
      AND cm.kind = 'cash_in'
      AND cm.tx_day BETWEEN sqlc.arg('date_from')::date AND sqlc.arg('date_to')::date
) ledger
WHERE (sqlc.narg('kind')::text IS NULL
       OR kind = sqlc.narg('kind')::text
       OR (sqlc.narg('kind')::text = 'voids' AND kind LIKE '%void'))
  AND (sqlc.narg('method_id')::uuid IS NULL OR method_id = sqlc.narg('method_id')::uuid)
  AND (sqlc.narg('cashier_id')::uuid IS NULL OR cashier_id = sqlc.narg('cashier_id')::uuid);
