-- internal/db/queries/cashier_payment.sql
-- Pembayaran kasir + ringkasan + uang muka + nomor harian (plan-03 Task 1,
-- spec 2026-12-23-kasir-rajal-v1 §T.4b/§T.5). Nama query = kontrak plan-04…08.

-- name: ListReceivableAdjustmentsForAdmission :many
SELECT ra.id, ra.amount, ra.reason AS note
FROM operations.receivable_adjustment ra
JOIN operations.receivable r ON r.id = ra.receivable_id
WHERE r.admission_id = sqlc.arg('admission_id')::uuid
  AND ra.kind = 'to_patient'
ORDER BY ra.created_at;

-- name: SumPaymentAllocationsBySource :many
SELECT source, COALESCE(SUM(amount), 0)::numeric AS total
FROM operations.payment_allocation
WHERE admission_id = sqlc.arg('admission_id')::uuid
GROUP BY source;

-- name: SumDepositBalance :one
SELECT COALESCE(SUM(amount), 0)::numeric AS balance
FROM operations.deposit
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND person_id = sqlc.arg('person_id')::uuid;

-- name: SumDepositHeldByRefund :one
SELECT COALESCE(SUM(rr.amount), 0)::numeric AS held
FROM cashier.refund_request rr
WHERE rr.merchant_id = sqlc.arg('merchant_id')::uuid
  AND rr.person_id = sqlc.arg('person_id')::uuid
  AND rr.source = 'deposit'
  AND rr.status = 'requested';

-- name: SumCreditRequested :one
SELECT COALESCE(SUM(rr.amount), 0)::numeric AS held
FROM cashier.refund_request rr
WHERE rr.merchant_id = sqlc.arg('merchant_id')::uuid
  AND rr.person_id = sqlc.arg('person_id')::uuid
  AND rr.source = 'credit'
  AND rr.status = 'requested';

-- name: GetOpenSessionByUser :one
SELECT * FROM cashier.cash_session
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND user_id = sqlc.arg('user_id')::uuid
  AND status = 'open';

-- name: GetPaymentForReplay :one
SELECT * FROM operations.payment
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND request_id = sqlc.arg('request_id')::uuid;

-- name: InsertPayment :one
INSERT INTO operations.payment (
    company_id, merchant_id, admission_id, person_id, session_id, touches_cash,
    doc_kind, doc_no, tx_day, total_received, total_tendered, total_change,
    total_allocated, deposit_added, deposit_applied, discount_amount,
    note, request_id, recorded_by)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.narg('admission_id')::uuid, sqlc.arg('person_id')::uuid,
    sqlc.narg('session_id')::uuid, sqlc.arg('touches_cash')::boolean,
    sqlc.arg('doc_kind')::text, sqlc.narg('doc_no')::text,
    sqlc.arg('tx_day')::date, sqlc.arg('total_received')::numeric,
    sqlc.arg('total_tendered')::numeric, sqlc.arg('total_change')::numeric,
    sqlc.arg('total_allocated')::numeric, sqlc.arg('deposit_added')::numeric,
    sqlc.arg('deposit_applied')::numeric, sqlc.arg('discount_amount')::numeric,
    sqlc.narg('note')::text, sqlc.arg('request_id')::uuid,
    sqlc.arg('recorded_by')::uuid)
RETURNING *;

-- name: InsertPaymentLine :one
INSERT INTO operations.payment_line (
    company_id, merchant_id, payment_id, session_id, method_id, direction,
    amount, tendered, change_amount, reference)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('payment_id')::uuid, sqlc.narg('session_id')::uuid,
    sqlc.arg('method_id')::uuid, sqlc.arg('direction')::text,
    sqlc.arg('amount')::numeric, sqlc.arg('tendered')::numeric,
    sqlc.arg('change_amount')::numeric, sqlc.narg('reference')::text)
RETURNING *;

-- name: InsertPaymentAllocation :one
INSERT INTO operations.payment_allocation (
    company_id, merchant_id, payment_id, admission_id, account_id, source,
    amount, discount_type, discount_value, reason_id)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('payment_id')::uuid, sqlc.arg('admission_id')::uuid,
    sqlc.arg('account_id')::uuid, sqlc.arg('source')::text,
    sqlc.arg('amount')::numeric, sqlc.narg('discount_type')::text,
    sqlc.narg('discount_value')::numeric, sqlc.narg('reason_id')::uuid)
RETURNING *;

-- name: InsertDeposit :one
INSERT INTO operations.deposit (
    company_id, merchant_id, person_id, admission_id, payment_id, kind, amount, tx_day)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('person_id')::uuid, sqlc.narg('admission_id')::uuid,
    sqlc.narg('payment_id')::uuid, sqlc.arg('kind')::text,
    sqlc.arg('amount')::numeric, sqlc.arg('tx_day')::date)
RETURNING *;

-- name: CountPaymentsByDocKindDay :one
SELECT COUNT(*) FROM operations.payment
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND doc_kind = sqlc.arg('doc_kind')::text
  AND tx_day = sqlc.arg('tx_day')::date;

-- name: ListPaymentsByAdmission :many
SELECT * FROM operations.payment
WHERE admission_id = sqlc.arg('admission_id')::uuid
ORDER BY recorded_at;

-- name: ListPaymentLinesByPayment :many
SELECT l.*, pm.name AS method_name, pm.kind AS method_kind
FROM operations.payment_line l
JOIN cashier.payment_method pm ON pm.id = l.method_id
WHERE l.payment_id = sqlc.arg('payment_id')::uuid
ORDER BY l.id;

-- name: ListPaymentAllocationsByPayment :many
SELECT * FROM operations.payment_allocation
WHERE payment_id = sqlc.arg('payment_id')::uuid
ORDER BY id;

-- name: GetChargeWithVoid :many
SELECT ch.*, si.name AS item_name,
       COALESCE(SUM(cs.unit_amount), 0)::numeric AS unit_amount,
       COALESCE(SUM(cs.amount), 0)::numeric AS charge_amount
FROM operations.charge ch
JOIN core.service_item si ON si.id = ch.service_item_id
LEFT JOIN operations.charge_split cs ON cs.charge_id = ch.id
WHERE ch.admission_id = sqlc.arg('admission_id')::uuid
GROUP BY ch.id, si.name
ORDER BY ch.service_date, ch.created_at, ch.id;

-- name: PaymentVoidExists :one
SELECT EXISTS (
    SELECT 1 FROM operations.payment_void WHERE payment_id = sqlc.arg('payment_id')::uuid
) AS voided;

-- name: GetCashierAdmissionContext :one
SELECT a.*, p.full_name AS patient_name, p.medical_record_no AS patient_mrn,
       d.name AS department_name
FROM operations.admission a
JOIN core.person p ON p.id = a.person_id
JOIN core.department d ON d.id = a.department_id
WHERE a.id = sqlc.arg('id')::uuid;

-- name: GetMerchantPerson :one
SELECT id FROM core.person
WHERE id = sqlc.arg('id')::uuid
  AND company_id = sqlc.arg('company_id')::uuid;

-- name: LockDepositBalance :exec
-- Kunci konkurensi saldo uang muka (spec §T.5 — pola empi.sql:14).
SELECT pg_advisory_xact_lock(hashtext('cashier_deposit:' || sqlc.arg('person_id')::uuid::text));

-- ---- plan-06 Task 1: pembatalan kwitansi (baris cermin mirror penuh) ----

-- name: GetPaymentByIDForMerchant :one
SELECT * FROM operations.payment
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: GetPaymentVoidByPayment :one
SELECT * FROM operations.payment_void
WHERE payment_id = sqlc.arg('payment_id')::uuid;

-- name: ListDepositsByPayment :many
SELECT * FROM operations.deposit
WHERE payment_id = sqlc.arg('payment_id')::uuid
ORDER BY recorded_at, id;

-- name: GetPendingDepositRefundByPerson :one
SELECT rr.* FROM cashier.refund_request rr
WHERE rr.merchant_id = sqlc.arg('merchant_id')::uuid
  AND rr.person_id = sqlc.arg('person_id')::uuid
  AND rr.source = 'deposit'
  AND rr.status = 'requested'
LIMIT 1;

-- name: InsertPaymentVoid :one
INSERT INTO operations.payment_void (
    company_id, merchant_id, payment_id, reason_id, note, session_id,
    voided_by, tx_day)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('payment_id')::uuid, sqlc.arg('reason_id')::uuid,
    sqlc.narg('note')::text, sqlc.narg('session_id')::uuid,
    sqlc.arg('voided_by')::uuid, sqlc.arg('tx_day')::date)
RETURNING *;

-- name: InsertPaymentLineReversal :one
INSERT INTO operations.payment_line (
    company_id, merchant_id, payment_id, session_id, method_id, direction,
    amount, tendered, change_amount, reference, reversal_of)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('payment_id')::uuid, sqlc.narg('session_id')::uuid,
    sqlc.arg('method_id')::uuid, sqlc.arg('direction')::text,
    sqlc.arg('amount')::numeric, sqlc.arg('tendered')::numeric,
    sqlc.arg('change_amount')::numeric, sqlc.narg('reference')::text,
    sqlc.arg('reversal_of')::uuid)
RETURNING *;

-- name: InsertPaymentAllocationReversal :one
INSERT INTO operations.payment_allocation (
    company_id, merchant_id, payment_id, admission_id, account_id, source,
    amount, discount_type, discount_value, reason_id, reversal_of)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('payment_id')::uuid, sqlc.arg('admission_id')::uuid,
    sqlc.arg('account_id')::uuid, sqlc.arg('source')::text,
    sqlc.arg('amount')::numeric, sqlc.narg('discount_type')::text,
    sqlc.narg('discount_value')::numeric, sqlc.narg('reason_id')::uuid,
    sqlc.arg('reversal_of')::uuid)
RETURNING *;

-- name: InsertDepositReversal :one
INSERT INTO operations.deposit (
    company_id, merchant_id, person_id, admission_id, payment_id, kind,
    amount, tx_day, reversal_of)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('person_id')::uuid, sqlc.narg('admission_id')::uuid,
    sqlc.narg('payment_id')::uuid, sqlc.arg('kind')::text,
    sqlc.arg('amount')::numeric, sqlc.arg('tx_day')::date,
    sqlc.arg('reversal_of')::uuid)
RETURNING *;

-- ---- plan-06 Task 3: kredit pasien 3 jalur + pengembalian deposit + antrean pengembalian dana ----

-- name: GetRefundRequestForReplay :one
SELECT * FROM cashier.refund_request
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND request_id = sqlc.arg('request_id')::uuid;

-- name: GetRefundRequestByID :one
SELECT * FROM cashier.refund_request
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: InsertRefundRequest :one
INSERT INTO cashier.refund_request (
    company_id, merchant_id, person_id, admission_id, source, amount,
    method_id, bank_id, account_number, account_name, reason_id, note,
    status, requested_by, requested_at, request_id, tx_day)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('person_id')::uuid, sqlc.narg('admission_id')::uuid,
    sqlc.arg('source')::text, sqlc.arg('amount')::numeric,
    sqlc.arg('method_id')::uuid, sqlc.arg('bank_id')::uuid,
    sqlc.arg('account_number')::text, sqlc.arg('account_name')::text,
    sqlc.arg('reason_id')::uuid, sqlc.narg('note')::text,
    'requested', sqlc.arg('requested_by')::uuid,
    sqlc.arg('requested_at')::timestamptz, sqlc.arg('request_id')::uuid,
    sqlc.arg('tx_day')::date)
RETURNING *;

-- name: ListRefundRequests :many
SELECT rr.*, p.full_name AS patient_name, p.medical_record_no AS patient_mrn,
       b.id AS bank_id2, b.name AS bank_name,
       m.id AS method_id2, m.name AS method_name, m.kind AS method_kind
FROM cashier.refund_request rr
JOIN core.person p ON p.id = rr.person_id
LEFT JOIN cashier.bank b ON b.id = rr.bank_id
LEFT JOIN cashier.payment_method m ON m.id = rr.method_id
WHERE rr.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.arg('status')::text = ''
       OR (sqlc.arg('status')::text = 'requested' AND rr.status = 'requested')
       OR (sqlc.arg('status')::text = 'decided' AND rr.status IN ('paid','rejected')))
  AND (sqlc.narg('requested_by')::uuid IS NULL
       OR rr.requested_by = sqlc.narg('requested_by')::uuid)
ORDER BY rr.requested_at DESC
LIMIT sqlc.arg('limit')::bigint OFFSET sqlc.arg('offset')::bigint;

-- name: CountRefundRequests :one
SELECT COUNT(*)
FROM cashier.refund_request rr
WHERE rr.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.arg('status')::text = ''
       OR (sqlc.arg('status')::text = 'requested' AND rr.status = 'requested')
       OR (sqlc.arg('status')::text = 'decided' AND rr.status IN ('paid','rejected')))
  AND (sqlc.narg('requested_by')::uuid IS NULL
       OR rr.requested_by = sqlc.narg('requested_by')::uuid);

-- name: DecideRefundRequest :one
UPDATE cashier.refund_request SET
    status             = sqlc.arg('status')::text,
    decided_by         = sqlc.arg('decided_by')::uuid,
    decided_at         = sqlc.arg('decided_at')::timestamptz,
    decision           = sqlc.arg('decision')::text,
    decision_reason_id = sqlc.narg('decision_reason_id')::uuid,
    paid_reference     = sqlc.narg('paid_reference')::text,
    payment_id         = sqlc.narg('payment_id')::uuid
WHERE id = sqlc.arg('id')::uuid
  AND status = 'requested'
RETURNING *;

-- name: InsertDepositRefund :one
-- Deposit hasil keputusan "dibayar" — seperti InsertDeposit plan-03 TAPI
-- dengan refund_request_id (tautan wajib CHECK tanda withdraw_transfer).
INSERT INTO operations.deposit (
    company_id, merchant_id, person_id, admission_id, payment_id,
    refund_request_id, kind, amount, tx_day)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('person_id')::uuid, sqlc.narg('admission_id')::uuid,
    sqlc.narg('payment_id')::uuid, sqlc.arg('refund_request_id')::uuid,
    sqlc.arg('kind')::text, sqlc.arg('amount')::numeric,
    sqlc.arg('tx_day')::date)
RETURNING *;

-- ---- plan-07 Task 1: payload kwitansi GET /cashier/payments/:id ----

-- name: GetPaymentForReceipt :one
SELECT * FROM operations.payment
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: ListReceiptLines :many
SELECT l.*, m.name AS method_name, m.kind AS method_kind
FROM operations.payment_line l
JOIN cashier.payment_method m ON m.id = l.method_id
WHERE l.payment_id = sqlc.arg('payment_id')::uuid
  AND l.reversal_of IS NULL
ORDER BY l.id;

-- name: ListReceiptCharges :many
-- Rincian tagihan AKTIF kwitansi (plan-07 Task 1): SATU baris per
-- operations.charge aktif, amount = jumlah PENUH baris (SUM charge_split —
-- pola baris aktif summary.charges[] §T.4b; kolom charge.amount tidak ada).
SELECT si.name AS item_name, COALESCE(SUM(cs.amount), 0)::numeric AS amount
FROM operations.charge c
JOIN operations.billing_account b ON b.id = c.account_id
JOIN core.service_item si ON si.id = c.service_item_id
LEFT JOIN operations.charge_split cs ON cs.charge_id = c.id
WHERE b.admission_id = sqlc.arg('admission_id')::uuid
  AND c.status = 'active'
GROUP BY c.id, si.name
ORDER BY c.id;

-- name: GetPaymentVoidForReceipt :one
SELECT voided_at FROM operations.payment_void
WHERE payment_id = sqlc.arg('payment_id')::uuid;

-- name: GetReceiptMerchant :one
SELECT name, address, phone
FROM core.merchant
WHERE id = sqlc.arg('id')::uuid;

-- name: GetReceiptPatient :one
SELECT id, full_name, medical_record_no
FROM core.person
WHERE id = sqlc.arg('id')::uuid;

-- name: GetReceiptAdmission :one
SELECT a.id, a.visit_no, a.admission_at, a.status, d.name AS department
FROM operations.admission a
JOIN core.department d ON d.id = a.department_id
WHERE a.id = sqlc.arg('id')::uuid;

-- name: GetReceiptReasonText :one
-- Teks "Keperluan" Bukti Pengeluaran (plan-07 Task 1, MAYOR-6):
-- (a) cash_out dengan alokasi refund → "<nama alasan>" atau
--     "<nama alasan> — <note payment>";
-- (b) cash_out tanpa alokasi → operations.payment.note apa adanya.
SELECT COALESCE(
    (SELECT r.name || CASE WHEN btrim(COALESCE(p.note, '')) <> ''
                           THEN ' — ' || p.note ELSE '' END
     FROM operations.payment_allocation a
     JOIN cashier.reason r ON r.id = a.reason_id
     JOIN operations.payment p ON p.id = a.payment_id
     WHERE a.payment_id = sqlc.arg('payment_id')::uuid
       AND a.reversal_of IS NULL
       AND a.source = 'refund'
     LIMIT 1),
    (SELECT p2.note FROM operations.payment p2
     WHERE p2.id = sqlc.arg('payment_id')::uuid)
) AS reason_text;
