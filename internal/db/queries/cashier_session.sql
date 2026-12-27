-- internal/db/queries/cashier_session.sql
-- Sesi kas (shift) + setoran/kas masuk/koreksi + X-report (plan-05 Task 1,
-- spec 2026-12-23-kasir-rajal-v1 §T.4e/§T.5). Nama query = kontrak plan.
-- GetOpenSessionByUser ada di cashier_payment.sql; GetCashierSetting ada di
-- cashier_method.sql — dipanggil dari sqlcgen existing, TIDAK didefinisi ulang.

-- name: InsertCashSession :one
INSERT INTO cashier.cash_session (
    company_id, merchant_id, user_id, status, opening_float, opened_at, opened_day, created_by)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('user_id')::uuid, 'open', sqlc.arg('opening_float')::numeric,
    sqlc.arg('opened_at')::timestamptz, sqlc.arg('opened_day')::date,
    sqlc.arg('created_by')::uuid)
RETURNING *;

-- name: GetCashSessionForUpdate :one
SELECT * FROM cashier.cash_session
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid
FOR UPDATE;

-- name: GetCashSessionByID :one
SELECT * FROM cashier.cash_session
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: ListActiveSessions :many
SELECT * FROM cashier.cash_session
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND status <> 'closed'
ORDER BY opened_at;

-- name: GetActiveSessionByUser :one
-- Sesi BERJALAN milik satu kasir: open ATAU pending_verification — dipakai
-- GET /cashier/sessions/me (known issue 27 Des 2026: sesi pending milik
-- sendiri harus tetap terlihat; guard pembayaran tetap memakai
-- GetOpenSessionByUser yang hanya 'open'). uq_cash_session_active menjamin
-- maksimal satu baris <> closed per (merchant, user) — LIMIT 1 pengaman.
SELECT * FROM cashier.cash_session
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND user_id = sqlc.arg('user_id')::uuid
  AND status IN ('open', 'pending_verification')
ORDER BY opened_at DESC
LIMIT 1;

-- name: ListSessionsByUser :many
SELECT * FROM cashier.cash_session
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND user_id = sqlc.arg('user_id')::uuid
ORDER BY opened_at DESC
LIMIT 100;

-- name: UpdateCashSessionClose :one
UPDATE cashier.cash_session SET
    status              = sqlc.arg('status')::text,
    blind               = sqlc.arg('blind')::boolean,
    close_submitted_at  = sqlc.narg('close_submitted_at')::timestamptz,
    counted_cash        = sqlc.narg('counted_cash')::numeric,
    expected_cash       = sqlc.narg('expected_cash')::numeric,
    variance_reason_id  = sqlc.narg('variance_reason_id')::uuid,
    verified_by         = sqlc.narg('verified_by')::uuid,
    verified_at         = sqlc.narg('verified_at')::timestamptz,
    force_closed        = sqlc.arg('force_closed')::boolean,
    closed_at           = sqlc.narg('closed_at')::timestamptz,
    closed_day          = sqlc.narg('closed_day')::date,
    updated_by          = sqlc.narg('updated_by')::uuid,
    updated_at          = now(),
    row_version         = row_version + 1
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid
RETURNING *;

-- name: UpdateCashSessionReopen :one
UPDATE cashier.cash_session SET
    status              = 'open',
    blind               = false,
    close_submitted_at  = NULL,
    counted_cash        = NULL,
    expected_cash       = NULL,
    variance_reason_id  = NULL,
    updated_by          = sqlc.arg('updated_by')::uuid,
    updated_at          = now(),
    row_version         = row_version + 1
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid
RETURNING *;

-- name: InsertSessionEvent :one
INSERT INTO cashier.cash_session_event (
    company_id, merchant_id, session_id, kind, amount, actor_id, reason_id, note, occurred_at, tx_day)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('session_id')::uuid, sqlc.arg('kind')::text,
    sqlc.narg('amount')::numeric, sqlc.arg('actor_id')::uuid,
    sqlc.narg('reason_id')::uuid, sqlc.narg('note')::text,
    sqlc.arg('occurred_at')::timestamptz, sqlc.arg('tx_day')::date)
RETURNING *;

-- name: ListSessionEvents :many
SELECT * FROM cashier.cash_session_event
WHERE session_id = sqlc.arg('session_id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid
ORDER BY occurred_at;

-- name: InsertCashMovement :one
INSERT INTO cashier.cash_movement (
    company_id, merchant_id, session_id, kind, amount, destination, bank_id,
    reference, note, approved_by, reason_id, reversal_of, request_id,
    recorded_by, recorded_at, tx_day)
VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid,
    sqlc.arg('session_id')::uuid, sqlc.arg('kind')::text,
    sqlc.arg('amount')::numeric, sqlc.arg('destination')::text,
    sqlc.narg('bank_id')::uuid, sqlc.narg('reference')::text,
    sqlc.narg('note')::text, sqlc.arg('approved_by')::uuid,
    sqlc.narg('reason_id')::uuid, sqlc.narg('reversal_of')::uuid,
    sqlc.arg('request_id')::uuid, sqlc.arg('recorded_by')::uuid,
    sqlc.arg('recorded_at')::timestamptz, sqlc.arg('tx_day')::date)
RETURNING *;

-- name: GetCashMovementForReplay :one
SELECT * FROM cashier.cash_movement
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND request_id = sqlc.arg('request_id')::uuid;

-- name: GetCashMovementByID :one
SELECT * FROM cashier.cash_movement
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: ListMovementsBySession :many
SELECT * FROM cashier.cash_movement
WHERE session_id = sqlc.arg('session_id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid
ORDER BY recorded_at;

-- name: SumCashLineNetBySession :one
SELECT COALESCE(SUM(l.amount), 0)::numeric AS net
FROM operations.payment_line l
JOIN operations.payment p ON p.id = l.payment_id
JOIN cashier.payment_method pm ON pm.id = l.method_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.session_id = sqlc.arg('session_id')::uuid
  AND pm.kind = 'cash';

-- name: SumCashInNetBySession :one
SELECT COALESCE(SUM(amount), 0)::numeric AS net
FROM cashier.cash_movement
WHERE session_id = sqlc.arg('session_id')::uuid
  AND kind = 'cash_in';

-- name: SumSetoranNetBySession :one
SELECT COALESCE(SUM(amount), 0)::numeric AS net
FROM cashier.cash_movement
WHERE session_id = sqlc.arg('session_id')::uuid
  AND kind = 'setoran';

-- name: CashXReportByMethod :many
SELECT pm.name AS method, pm.kind,
       COALESCE(SUM(l.amount) FILTER (WHERE l.amount > 0), 0)::numeric AS cash_in,
       COALESCE(SUM(-l.amount) FILTER (WHERE l.amount < 0), 0)::numeric AS cash_out,
       COUNT(DISTINCT l.payment_id)::bigint AS cnt
FROM operations.payment_line l
JOIN operations.payment p ON p.id = l.payment_id
JOIN cashier.payment_method pm ON pm.id = l.method_id
WHERE p.merchant_id = sqlc.arg('merchant_id')::uuid
  AND p.session_id = sqlc.arg('session_id')::uuid
GROUP BY pm.name, pm.kind, pm.sort_order
ORDER BY pm.sort_order;

-- name: CountPaymentsBySession :one
SELECT COUNT(*) FROM operations.payment
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND session_id = sqlc.arg('session_id')::uuid
  AND doc_kind = 'receipt';

-- name: CountVoidsBySession :one
SELECT COUNT(*) FROM operations.payment_void
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND session_id = sqlc.arg('session_id')::uuid;

-- name: CountRefundsBySession :one
SELECT COUNT(*) FROM operations.payment
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND session_id = sqlc.arg('session_id')::uuid
  AND doc_kind = 'cash_out';

-- name: ApproverIsVerifier :one
-- user → role lewat core.user_merchant_role (000004:74); bentuk user→role
-- di-GREP dari migrations/000142* + pola 000139:165-210.
SELECT EXISTS (
    SELECT 1
    FROM core.user_merchant_role ur
    JOIN core.role_permission rp ON rp.role_id = ur.role_id
    JOIN core.permission p ON p.id = rp.permission_id
    WHERE ur.user_id = sqlc.arg('user_id')::uuid
      AND p.code = 'cashier.session.verify'
) AS is_verifier;
