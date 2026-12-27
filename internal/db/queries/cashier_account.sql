-- internal/db/queries/cashier_account.sql
-- Kasir Rajal v1 — daftar tagihan kasir (plan-04 Task 1, spec
-- 2026-12-23-kasir-rajal-v1 §T.4f/§T.5): tagihan pasien per kunjungan dengan
-- status bayar derived (overpaid/paid/partial/unpaid), filter tanggal visit_date
-- zona merchant, cari nomor dokumen RT-/BK-, cacah per status.

-- name: ListCashierAccounts :many
WITH due_split AS (
    SELECT ch.admission_id, COALESCE(SUM(cs.amount), 0) AS total
    FROM operations.charge_split cs
    JOIN operations.charge ch ON ch.id = cs.charge_id
    WHERE cs.party = 'patient' AND ch.status = 'active'
    GROUP BY ch.admission_id
),
due_adj AS (
    SELECT r.admission_id, COALESCE(SUM(ra.amount), 0) AS total
    FROM operations.receivable_adjustment ra
    JOIN operations.receivable r ON r.id = ra.receivable_id
    WHERE ra.kind = 'to_patient'
    GROUP BY r.admission_id
),
paid_amt AS (
    SELECT admission_id, COALESCE(SUM(amount), 0) AS total
    FROM operations.payment_allocation
    WHERE admission_id IS NOT NULL
    GROUP BY admission_id
),
calc AS (
    SELECT a.id AS admission_id, a.visit_no, a.status AS admission_status,
           (a.admission_at AT TIME ZONE sqlc.arg('tz')::text)::date AS visit_date,
           a.admission_at AS visit_at,
           p.full_name, p.medical_record_no,
           COALESCE(d.total, 0) + COALESCE(da.total, 0) AS patient_total,
           COALESCE(d.total, 0) + COALESCE(da.total, 0) - COALESCE(paid.total, 0) AS balance,
           COALESCE(paid.total, 0) AS paid_total
    FROM operations.admission a
    JOIN core.person p ON p.id = a.person_id
    LEFT JOIN due_split d ON d.admission_id = a.id
    LEFT JOIN due_adj da ON da.admission_id = a.id
    LEFT JOIN paid_amt paid ON paid.admission_id = a.id
    WHERE a.merchant_id = sqlc.arg(merchant_id)
),
bucketed AS (
    SELECT *, CASE
               WHEN balance < 0 THEN 'overpaid'
               WHEN balance >= 0 AND balance < 1 THEN 'paid'
               WHEN balance >= 1 AND paid_total > 0 THEN 'partial'
               ELSE 'unpaid'
             END AS pay_status
    FROM calc
)
SELECT admission_id, visit_no, visit_date, visit_at, admission_status, full_name, medical_record_no,
       patient_total::numeric(15,2) AS patient_total, balance::numeric(15,2) AS balance, pay_status,
       -- Kwitansi TERAKHIR yang belum dibatalkan (spec §T.4(f) diamend 27 Des,
       -- KEPUTUSAN USER 26 Des 22.30): aksi "Cetak kwitansi" baris lunas daftar.
       (SELECT pay.id FROM operations.payment pay
        WHERE pay.admission_id = bucketed.admission_id
          AND pay.doc_kind = 'receipt'
          AND NOT EXISTS (SELECT 1 FROM operations.payment_void pv WHERE pv.payment_id = pay.id)
        ORDER BY pay.recorded_at DESC, pay.id DESC
        LIMIT 1) AS receipt_payment_id
FROM bucketed
WHERE (sqlc.narg(status)::text IS NULL OR pay_status = sqlc.narg(status))
  AND (sqlc.narg(date_from)::date IS NULL OR visit_date >= sqlc.narg(date_from))
  AND (sqlc.narg(date_to)::date IS NULL OR visit_date <= sqlc.narg(date_to))
  AND (sqlc.narg(search)::text IS NULL OR
       full_name ILIKE '%' || sqlc.narg(search) || '%' OR
       medical_record_no ILIKE '%' || sqlc.narg(search) || '%' OR
       visit_no ILIKE '%' || sqlc.narg(search) || '%' OR
       EXISTS (SELECT 1 FROM operations.payment pay
               WHERE pay.admission_id = bucketed.admission_id
                 AND pay.doc_no ILIKE '%' || sqlc.narg(search) || '%'))
ORDER BY visit_date DESC, admission_id
LIMIT sqlc.arg(row_limit)::integer OFFSET sqlc.arg(row_offset)::integer;

-- name: CountCashierAccounts :many
WITH due_split AS (
    SELECT ch.admission_id, COALESCE(SUM(cs.amount), 0) AS total
    FROM operations.charge_split cs
    JOIN operations.charge ch ON ch.id = cs.charge_id
    WHERE cs.party = 'patient' AND ch.status = 'active'
    GROUP BY ch.admission_id
),
due_adj AS (
    SELECT r.admission_id, COALESCE(SUM(ra.amount), 0) AS total
    FROM operations.receivable_adjustment ra
    JOIN operations.receivable r ON r.id = ra.receivable_id
    WHERE ra.kind = 'to_patient'
    GROUP BY r.admission_id
),
paid_amt AS (
    SELECT admission_id, COALESCE(SUM(amount), 0) AS total
    FROM operations.payment_allocation
    WHERE admission_id IS NOT NULL
    GROUP BY admission_id
),
calc AS (
    SELECT a.id AS admission_id, a.visit_no, a.status AS admission_status,
           (a.admission_at AT TIME ZONE sqlc.arg('tz')::text)::date AS visit_date,
           a.admission_at AS visit_at,
           p.full_name, p.medical_record_no,
           COALESCE(d.total, 0) + COALESCE(da.total, 0) AS patient_total,
           COALESCE(d.total, 0) + COALESCE(da.total, 0) - COALESCE(paid.total, 0) AS balance,
           COALESCE(paid.total, 0) AS paid_total
    FROM operations.admission a
    JOIN core.person p ON p.id = a.person_id
    LEFT JOIN due_split d ON d.admission_id = a.id
    LEFT JOIN due_adj da ON da.admission_id = a.id
    LEFT JOIN paid_amt paid ON paid.admission_id = a.id
    WHERE a.merchant_id = sqlc.arg(merchant_id)
),
bucketed AS (
    SELECT *, CASE
               WHEN balance < 0 THEN 'overpaid'
               WHEN balance >= 0 AND balance < 1 THEN 'paid'
               WHEN balance >= 1 AND paid_total > 0 THEN 'partial'
               ELSE 'unpaid'
             END AS pay_status
    FROM calc
)
SELECT pay_status, COUNT(*)::integer AS total FROM bucketed
WHERE (sqlc.narg(date_from)::date IS NULL OR visit_date >= sqlc.narg(date_from))
  AND (sqlc.narg(date_to)::date IS NULL OR visit_date <= sqlc.narg(date_to))
  AND (sqlc.narg(search)::text IS NULL OR
       full_name ILIKE '%' || sqlc.narg(search) || '%' OR
       medical_record_no ILIKE '%' || sqlc.narg(search) || '%' OR
       visit_no ILIKE '%' || sqlc.narg(search) || '%' OR
       EXISTS (SELECT 1 FROM operations.payment pay
               WHERE pay.admission_id = bucketed.admission_id
                 AND pay.doc_no ILIKE '%' || sqlc.narg(search) || '%'))
GROUP BY pay_status;
