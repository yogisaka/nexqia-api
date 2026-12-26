-- internal/db/queries/cashier_method.sql
-- Master metode pembayaran + setting kasir (plan-01 Task 3, spec 2026-12-23-kasir-rajal-v1 §T.4a).

-- name: SeedPaymentMethods :execrows
-- Lazy seed 5 metode default untuk merchant yang belum punya baris (KOREKSI main 26 Des: WAJIB query TERPISAH — CTE INSERT + SELECT dalam SATU statement memakai snapshot yang sama).
INSERT INTO cashier.payment_method (company_id, merchant_id, code, name, kind, sort_order)
SELECT sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid, v.code, v.name, v.kind, v.sort_order
FROM (VALUES
    ('cash',        'Tunai',           'cash',        10),
    ('card_debit',  'Kartu Debit',     'card_debit',  20),
    ('card_credit', 'Kartu Kredit',    'card_credit', 30),
    ('transfer',    'Transfer Bank',   'transfer',    40),
    ('qris',        'QRIS/E-Wallet', 'qris',        50)
) AS v(code, name, kind, sort_order)
WHERE NOT EXISTS (
    SELECT 1 FROM cashier.payment_method pm WHERE pm.merchant_id = sqlc.arg('merchant_id')::uuid
)
ON CONFLICT DO NOTHING;

-- name: ListPaymentMethods :many
SELECT id, company_id, merchant_id, code, name, kind, is_active, sort_order, row_version
FROM cashier.payment_method
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
ORDER BY sort_order, name;

-- name: GetPaymentMethod :one
SELECT * FROM cashier.payment_method
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: InsertPaymentMethod :one
INSERT INTO cashier.payment_method (company_id, merchant_id, code, name, kind, is_active, sort_order, created_by)
VALUES (sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid, sqlc.arg('code')::text, sqlc.arg('name')::text,
        sqlc.arg('kind')::text, sqlc.arg('is_active')::boolean, sqlc.arg('sort_order')::integer, sqlc.narg('created_by')::uuid)
RETURNING *;

-- name: UpdatePaymentMethod :one
UPDATE cashier.payment_method SET
    code        = COALESCE(sqlc.narg('code')::text, code),
    name        = COALESCE(sqlc.narg('name')::text, name),
    kind        = COALESCE(sqlc.narg('kind')::text, kind),
    is_active   = COALESCE(sqlc.narg('is_active')::boolean, is_active),
    sort_order  = COALESCE(sqlc.narg('sort_order')::integer, sort_order),
    updated_by  = COALESCE(sqlc.narg('updated_by')::uuid, updated_by),
    updated_at  = now(),
    row_version = row_version + 1
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid
  AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- name: DeletePaymentMethod :execrows
DELETE FROM cashier.payment_method
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: PaymentMethodInUse :one
SELECT (
    EXISTS (SELECT 1 FROM operations.payment_line l WHERE l.method_id = sqlc.arg('id')::uuid)
    OR EXISTS (SELECT 1 FROM cashier.refund_request r WHERE r.method_id = sqlc.arg('id')::uuid)
) AS in_use;

-- name: GetCashierSetting :one
-- Lazy create + baca default (self / 10000.00 / full) — pola GetPharmacyMerchantSetting (pharmacy.sql:192-203).
WITH ins AS (
    INSERT INTO cashier.merchant_setting (merchant_id, company_id)
    VALUES (sqlc.arg('merchant_id')::uuid, sqlc.arg('company_id')::uuid)
    ON CONFLICT (merchant_id) DO NOTHING
    RETURNING *
)
SELECT * FROM ins
UNION ALL
SELECT * FROM cashier.merchant_setting
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
LIMIT 1;

-- name: UpdateCashierSetting :one
UPDATE cashier.merchant_setting SET
    close_mode             = COALESCE(sqlc.narg('close_mode')::text, close_mode),
    close_threshold_amount = COALESCE(sqlc.narg('close_threshold_amount')::numeric, close_threshold_amount),
    receipt_layout         = COALESCE(sqlc.narg('receipt_layout')::text, receipt_layout),
    updated_by             = COALESCE(sqlc.narg('updated_by')::uuid, updated_by),
    updated_at             = now(),
    row_version            = row_version + 1
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND row_version = sqlc.arg('row_version')::integer
RETURNING *;
