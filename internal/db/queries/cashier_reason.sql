-- internal/db/queries/cashier_reason.sql
-- Master alasan (9 kategori, 37 seed sistem) + bank (20 seed) kasir
-- (plan-01 Task 4, spec 2026-12-23-kasir-rajal-v1 §T.3).

-- name: SeedReasons :execrows
-- Lazy seed 37 alasan sistem untuk merchant yang belum punya baris
-- (KOREKSI main 26 Des: WAJIB query TERPISAH — CTE INSERT + SELECT dalam SATU
-- statement memakai snapshot yang sama → GET pertama 0 baris).
INSERT INTO cashier.reason (company_id, merchant_id, category, code, name, sort_order, is_system)
SELECT sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid, v.category, v.code, v.name, v.sort_order, true
FROM (VALUES
    ('discount',           'policy',            'Kebijakan klinik',              10),
    ('discount',           'unable_to_pay',     'Pasien kurang mampu',           20),
    ('discount',           'employee',          'Karyawan dan keluarga',         30),
    ('discount',           'program',           'Program atau promo',            40),
    ('discount',           'other',             'Lainnya',                       99),
    ('receipt_void',       'wrong_method',      'Salah metode pembayaran',       10),
    ('receipt_void',       'wrong_amount',      'Salah jumlah',                  20),
    ('receipt_void',       'wrong_patient',     'Salah pasien atau kunjungan',   30),
    ('receipt_void',       'duplicate',         'Pembayaran ganda',              40),
    ('receipt_void',       'other',             'Lainnya',                       99),
    ('refund_request',     'overpayment',       'Kelebihan bayar',               10),
    ('refund_request',     'deposit_return',    'Pengembalian saldo uang muka',  20),
    ('refund_request',     'cancelled_service', 'Layanan dibatalkan',            30),
    ('refund_request',     'other',             'Lainnya',                       99),
    ('refund_reject',      'invalid_account',   'Data rekening tidak valid',     10),
    ('refund_reject',      'not_entitled',      'Bukan hak pasien',              20),
    ('refund_reject',      'duplicate',         'Pengajuan ganda',               30),
    ('refund_reject',      'other',             'Lainnya',                       99),
    ('shift_variance',     'change_shortage',   'Kekurangan kembalian',          10),
    ('shift_variance',     'counting_error',    'Kesalahan hitung',              20),
    ('shift_variance',     'unrecorded',        'Transaksi tidak tercatat',      30),
    ('shift_variance',     'other',             'Lainnya',                       99),
    ('shift_force_close',  'user_inactive',     'User dicabut aksesnya',         10),
    ('shift_force_close',  'user_absent',       'User tidak hadir',              20),
    ('shift_force_close',  'other',             'Lainnya',                       99),
    ('shift_verify_reject','count_mismatch',    'Hitungan tidak cocok',          10),
    ('shift_verify_reject','incomplete',        'Setoran belum lengkap',         20),
    ('shift_verify_reject','other',             'Lainnya',                       99),
    ('line_void',          'wrong_item',        'Salah item atau tarif',         10),
    ('line_void',          'not_performed',     'Tindakan tidak dilakukan',      20),
    ('line_void',          'duplicate_item',    'Item ganda',                    30),
    ('line_void',          'other',             'Lainnya',                       99),
    ('movement_void',      'wrong_amount',      'Jumlah salah ketik',            10),
    ('movement_void',      'wrong_destination', 'Tujuan atau sumber salah',      20),
    ('movement_void',      'wrong_bank',        'Bank tujuan salah',             30),
    ('movement_void',      'duplicate_entry',   'Pencatatan ganda',              40),
    ('movement_void',      'other',             'Lainnya',                       99)
) AS v(category, code, name, sort_order)
WHERE NOT EXISTS (
    SELECT 1 FROM cashier.reason r WHERE r.merchant_id = sqlc.arg('merchant_id')::uuid
)
ON CONFLICT DO NOTHING;

-- name: ListReasons :many
SELECT id, category, code, name, is_active, sort_order, is_system, row_version
FROM cashier.reason
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
ORDER BY category, sort_order, name;

-- name: GetReason :one
SELECT * FROM cashier.reason
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: InsertReason :one
INSERT INTO cashier.reason (company_id, merchant_id, category, code, name, is_active, sort_order, created_by)
VALUES (sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid, sqlc.arg('category')::text, sqlc.arg('code')::text,
        sqlc.arg('name')::text, sqlc.arg('is_active')::boolean, sqlc.arg('sort_order')::integer, sqlc.narg('created_by')::uuid)
RETURNING *;

-- name: UpdateReason :one
UPDATE cashier.reason SET
    category    = COALESCE(sqlc.narg('category')::text, category),
    code        = COALESCE(sqlc.narg('code')::text, code),
    name        = COALESCE(sqlc.narg('name')::text, name),
    is_active   = COALESCE(sqlc.narg('is_active')::boolean, is_active),
    sort_order  = COALESCE(sqlc.narg('sort_order')::integer, sort_order),
    updated_by  = COALESCE(sqlc.narg('updated_by')::uuid, updated_by),
    updated_at  = now(),
    row_version = row_version + 1
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid
  AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- name: DeleteReason :execrows
DELETE FROM cashier.reason
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: ReasonInUse :one
SELECT (
    EXISTS (SELECT 1 FROM operations.payment_allocation a WHERE a.reason_id = sqlc.arg('id')::uuid)
    OR EXISTS (SELECT 1 FROM operations.payment_void v WHERE v.reason_id = sqlc.arg('id')::uuid)
    OR EXISTS (SELECT 1 FROM cashier.cash_session s WHERE s.variance_reason_id = sqlc.arg('id')::uuid)
    OR EXISTS (SELECT 1 FROM cashier.cash_session_event e WHERE e.reason_id = sqlc.arg('id')::uuid)
    OR EXISTS (SELECT 1 FROM cashier.cash_movement m WHERE m.reason_id = sqlc.arg('id')::uuid)
    OR EXISTS (SELECT 1 FROM cashier.refund_request r WHERE r.reason_id = sqlc.arg('id')::uuid OR r.decision_reason_id = sqlc.arg('id')::uuid)
) AS in_use;

-- name: SeedBanks :execrows
-- Lazy seed 20 bank umum (identik Blok K migrasi 000142).
INSERT INTO cashier.bank (company_id, merchant_id, code, name, sort_order, is_system)
SELECT sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid, v.code, v.name, v.sort_order, true
FROM (VALUES
    ('bca',        'BCA',                10),
    ('mandiri',    'Mandiri',            20),
    ('bri',        'BRI',                30),
    ('bni',        'BNI',                40),
    ('cimb_niaga', 'CIMB Niaga',         50),
    ('permata',    'Permata',            60),
    ('danamon',    'Danamon',            70),
    ('btn',        'BTN',                80),
    ('bsi',        'BSI',                90),
    ('muamalat',   'Muamalat',          100),
    ('ocbc_nisp',  'OCBC NISP',         110),
    ('uob',        'UOB',               120),
    ('maybank',    'Maybank',           130),
    ('jago',       'Bank Jago',         140),
    ('seabank',    'Seabank',           150),
    ('bank_neo',   'Bank Neo Commerce', 160),
    ('digibank',   'Digibank by DBS',   170),
    ('sampoerna',  'Bank Sampoerna',    180),
    ('btpn',       'BTPN',              190),
    ('arthagraha', 'Bank Artha Graha',  200)
) AS v(code, name, sort_order)
WHERE NOT EXISTS (
    SELECT 1 FROM cashier.bank b WHERE b.merchant_id = sqlc.arg('merchant_id')::uuid
)
ON CONFLICT DO NOTHING;

-- name: ListBanks :many
SELECT id, code, name, is_active, sort_order, is_system, row_version
FROM cashier.bank
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
ORDER BY sort_order, name;

-- name: GetBank :one
SELECT * FROM cashier.bank
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: InsertBank :one
INSERT INTO cashier.bank (company_id, merchant_id, code, name, is_active, sort_order, created_by)
VALUES (sqlc.arg('company_id')::uuid, sqlc.arg('merchant_id')::uuid, sqlc.arg('code')::text,
        sqlc.arg('name')::text, sqlc.arg('is_active')::boolean, sqlc.arg('sort_order')::integer, sqlc.narg('created_by')::uuid)
RETURNING *;

-- name: UpdateBank :one
UPDATE cashier.bank SET
    code        = COALESCE(sqlc.narg('code')::text, code),
    name        = COALESCE(sqlc.narg('name')::text, name),
    is_active   = COALESCE(sqlc.narg('is_active')::boolean, is_active),
    sort_order  = COALESCE(sqlc.narg('sort_order')::integer, sort_order),
    updated_by  = COALESCE(sqlc.narg('updated_by')::uuid, updated_by),
    updated_at  = now(),
    row_version = row_version + 1
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid
  AND row_version = sqlc.arg('row_version')::integer
RETURNING *;

-- name: DeleteBank :execrows
DELETE FROM cashier.bank
WHERE id = sqlc.arg('id')::uuid
  AND merchant_id = sqlc.arg('merchant_id')::uuid;

-- name: BankInUse :one
SELECT (
    EXISTS (SELECT 1 FROM cashier.refund_request r WHERE r.bank_id = sqlc.arg('id')::uuid)
    OR EXISTS (SELECT 1 FROM cashier.cash_movement s WHERE s.bank_id = sqlc.arg('id')::uuid)
) AS in_use;
