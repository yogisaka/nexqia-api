-- Stock ledger queries (plan 2026-10-07-inventory-17a Task 2, spec §4.2–4.5).
-- All inventory.stock_balance / inventory.stock_move writes go through these.

-- name: UpsertMerchantStockSetting :one
INSERT INTO inventory.merchant_setting (merchant_id, company_id)
VALUES ($1, $2)
ON CONFLICT (merchant_id) DO UPDATE SET updated_at = now()
RETURNING stock_locked_until;

-- name: InsertStockBalanceIfAbsent :one
INSERT INTO inventory.stock_balance
    (company_id, merchant_id, location_id, item_id, lot_id, source, status, supplier_id, received_first_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, COALESCE(sqlc.arg(supplier_id)::uuid, NULL), COALESCE(sqlc.arg(received_at)::timestamptz, now()))
ON CONFLICT (location_id, lot_id, source, status, COALESCE(supplier_id, '00000000-0000-0000-0000-000000000000')) DO NOTHING
RETURNING id;

-- name: LockStockBalance :one
SELECT id, quantity FROM inventory.stock_balance
WHERE merchant_id = $1 AND location_id = $2 AND lot_id = $3 AND source = $4 AND status = $5
  AND COALESCE(supplier_id, '00000000-0000-0000-0000-000000000000') = COALESCE(sqlc.arg(supplier_id)::uuid, '00000000-0000-0000-0000-000000000000')
FOR UPDATE;

-- name: AddStockBalanceQuantity :exec
UPDATE inventory.stock_balance SET quantity = quantity + $1, updated_at = now()
WHERE id = $2;

-- name: InsertStockMove :one
INSERT INTO inventory.stock_move
    (company_id, merchant_id, move_date, move_type, location_id, item_id, lot_id,
     source, status, quantity, unit_cost, ref_type, ref_id, reason, override_reason,
     reversal_of, created_by, effective_date)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
RETURNING id;

-- Active (quantity > 0) balance slots of one lot — basis of the inline ops
-- panel defaults (plan 2026-12-07-gudang-p2b-api-mockup-align): a panel that
-- omits location/source/status falls back to the lot's stock_balance slot.
-- name: ListLotActiveBalances :many
SELECT b.location_id, b.source, b.status, SUM(b.quantity)::numeric AS quantity
FROM inventory.stock_balance b
WHERE b.merchant_id = $1 AND b.lot_id = $2 AND b.quantity > 0
GROUP BY b.location_id, b.source, b.status
ORDER BY b.location_id, b.source, b.status;

-- name: FindStockMoveReceipt :one
SELECT id FROM inventory.stock_move
WHERE ref_type = 'goods_receipt' AND ref_id = $1 AND lot_id = $2 AND move_type = 'receipt';

-- name: LockIssuableStock :many
SELECT b.id, b.lot_id, b.source, b.supplier_id, b.quantity, b.received_first_at, l.expiry_date
FROM inventory.stock_balance b
JOIN inventory.lot l ON l.id = b.lot_id
WHERE b.merchant_id = $1 AND b.location_id = $2 AND b.item_id = $3
  AND b.status = 'available' AND b.quantity > 0
  AND NOT l.is_recalled
  AND (l.expiry_date IS NULL OR l.expiry_date >= $4)
ORDER BY b.id
FOR UPDATE OF b;

-- name: GetItemAvgCost :one
SELECT CAST(COALESCE(
    (SELECT avg_cost FROM inventory.item_cost WHERE merchant_id = $1 AND item_id = $2),
    0
) AS numeric) AS avg_cost;

-- name: GetMerchantStockSetting :one
SELECT min_shelf_life_months, min_shelf_life_vaccine_months,
       input_vat_creditable, default_vat_percent
FROM inventory.merchant_setting
WHERE merchant_id = $1;

-- ApplyReceiptMovingAverage updates the moving average cost (spec §4.1.5) in
-- SQL numeric: qty_basis = total purchase balances BEFORE this receipt; the
-- whole computation and the item_cost UPSERT run inside Postgres.
-- Params: company, merchant, item, sqlc.arg('unit_cost')::numeric AS unit_cost, sqlc.arg('base_qty')::numeric AS base_qty.
-- name: ApplyReceiptMovingAverage :one
WITH basis AS (
    SELECT COALESCE(SUM(b.quantity), 0)::numeric AS qty
    FROM inventory.stock_balance b
    WHERE b.merchant_id = $2 AND b.item_id = $3 AND b.source = 'purchase'
), cost AS (
    SELECT COALESCE(
        (SELECT avg_cost FROM inventory.item_cost WHERE merchant_id = $2 AND item_id = $3),
        0)::numeric AS avg
), next AS (
    SELECT CASE WHEN basis.qty + sqlc.arg('base_qty')::numeric = 0 THEN cost.avg
                ELSE ROUND((basis.qty * cost.avg + sqlc.arg('base_qty')::numeric * sqlc.arg('unit_cost')::numeric)
                           / (basis.qty + sqlc.arg('base_qty')::numeric), 6) END AS avg
    FROM basis, cost
)
INSERT INTO inventory.item_cost (company_id, merchant_id, item_id, avg_cost)
SELECT $1, $2, $3, next.avg FROM next
ON CONFLICT (merchant_id, item_id)
DO UPDATE SET avg_cost = EXCLUDED.avg_cost, updated_at = now()
RETURNING avg_cost;

-- ReverseReceiptMovingAverage rolls the average back for a voided receipt
-- (spec §4.1.7): (qty_basis × avg − base_qty × unit_cost) ÷ (qty_basis −
-- base_qty); when the remaining basis reaches 0 the average stays.
-- Params: company, merchant, item, sqlc.arg('unit_cost')::numeric AS unit_cost, sqlc.arg('base_qty')::numeric AS base_qty.
-- name: ReverseReceiptMovingAverage :one
WITH basis AS (
    SELECT COALESCE(SUM(b.quantity), 0)::numeric AS qty
    FROM inventory.stock_balance b
    WHERE b.merchant_id = $2 AND b.item_id = $3 AND b.source = 'purchase'
), cost AS (
    SELECT COALESCE(
        (SELECT avg_cost FROM inventory.item_cost WHERE merchant_id = $2 AND item_id = $3),
        0)::numeric AS avg
), next AS (
    SELECT CASE WHEN basis.qty - sqlc.arg('base_qty')::numeric <= 0 THEN cost.avg
                ELSE ROUND((basis.qty * cost.avg - sqlc.arg('base_qty')::numeric * sqlc.arg('unit_cost')::numeric)
                           / (basis.qty - sqlc.arg('base_qty')::numeric), 6) END AS avg
    FROM basis, cost
)
INSERT INTO inventory.item_cost (company_id, merchant_id, item_id, avg_cost)
SELECT $1, $2, $3, next.avg FROM next
ON CONFLICT (merchant_id, item_id)
DO UPDATE SET avg_cost = EXCLUDED.avg_cost, updated_at = now()
RETURNING avg_cost;

-- §4.1 suppliers (core.supplier, migration 000010 + 000071): company-level
-- (merchant_id NULL) next to merchant-only ones.
-- name: ListSuppliers :many
SELECT * FROM core.supplier
WHERE company_id = $1 AND deleted_at IS NULL
  AND (merchant_id IS NULL OR merchant_id = $2)
ORDER BY code, id;

-- name: GetSupplierByID :one
SELECT * FROM core.supplier WHERE id = $1 AND deleted_at IS NULL;

-- name: InsertSupplier :one
INSERT INTO core.supplier (
    company_id, merchant_id, code, name, pic_name, pic_phone, address, npwp,
    bank_account, credit_limit, lead_time_days, lead_time_cito_days,
    payment_term_days, contract_start_date, contract_end_date, is_active, created_by
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8,
    $9, $10, $11, $12,
    $13, $14, $15, $16, $17
) RETURNING *;

-- name: UpdateSupplier :one
UPDATE core.supplier s SET
    name = COALESCE(sqlc.narg('name')::text, s.name),
    pic_name = COALESCE(sqlc.narg('pic_name')::text, s.pic_name),
    pic_phone = COALESCE(sqlc.narg('pic_phone')::text, s.pic_phone),
    address = COALESCE(sqlc.narg('address')::text, s.address),
    npwp = COALESCE(sqlc.narg('npwp')::text, s.npwp),
    bank_account = COALESCE(sqlc.narg('bank_account')::jsonb, s.bank_account),
    credit_limit = COALESCE(sqlc.narg('credit_limit')::numeric, s.credit_limit),
    lead_time_days = COALESCE(sqlc.narg('lead_time_days')::integer, s.lead_time_days),
    lead_time_cito_days = COALESCE(sqlc.narg('lead_time_cito_days')::integer, s.lead_time_cito_days),
    payment_term_days = COALESCE(sqlc.narg('payment_term_days')::integer, s.payment_term_days),
    contract_start_date = COALESCE(sqlc.narg('contract_start_date')::date, s.contract_start_date),
    contract_end_date = COALESCE(sqlc.narg('contract_end_date')::date, s.contract_end_date),
    is_active = COALESCE(sqlc.narg('is_active')::boolean, s.is_active),
    updated_by = sqlc.arg('updated_by')::uuid
WHERE s.id = sqlc.arg('supplier_id')::uuid
  AND s.row_version = sqlc.arg('expected_row_version')::integer
  AND s.deleted_at IS NULL
RETURNING s.*;

-- name: SoftDeleteSupplier :execrows
UPDATE core.supplier SET deleted_at = now(), deleted_by = sqlc.arg('deleted_by')::uuid,
    updated_by = sqlc.arg('deleted_by')::uuid
WHERE id = sqlc.arg('supplier_id')::uuid AND deleted_at IS NULL;

-- §4.1 goods receipts.
-- name: InsertGoodsReceipt :one
INSERT INTO inventory.goods_receipt (
    company_id, merchant_id, supplier_id, location_id, source, invoice_no,
    invoice_date, received_on, invoice_discount, freight, vat_included,
    vat_percent, note, created_by, receipt_no
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15
) RETURNING *;

-- Daily numbering mirror of CountPurchaseRequestsSince (pola P3b kontrak (a)).
-- name: CountGoodsReceiptsSince :one
SELECT COUNT(*) FROM inventory.goods_receipt
WHERE merchant_id = $1 AND created_at >= $2;

-- name: GetGoodsReceiptByID :one
SELECT * FROM inventory.goods_receipt WHERE id = $1;

-- name: ListGoodsReceipts :many
SELECT * FROM inventory.goods_receipt
WHERE merchant_id = $1
  AND (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('from_date')::date IS NULL OR received_on >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR received_on <= sqlc.narg('to_date'))
  AND (sqlc.narg('q')::text IS NULL OR COALESCE(invoice_no, '') ILIKE '%' || sqlc.narg('q') || '%'
       OR receipt_no ILIKE '%' || sqlc.narg('q') || '%')
ORDER BY received_on DESC, id DESC;

-- name: UpdateGoodsReceiptDraft :one
UPDATE inventory.goods_receipt g SET
    supplier_id = sqlc.narg('supplier_id')::uuid,
    location_id = sqlc.arg('location_id')::uuid,
    source = sqlc.arg('source')::text,
    invoice_no = CASE WHEN sqlc.arg('invoice_no_set')::bool THEN sqlc.narg('invoice_no')::text ELSE g.invoice_no END,
    invoice_date = sqlc.narg('invoice_date')::date,
    received_on = sqlc.arg('received_on')::date,
    invoice_discount = sqlc.arg('invoice_discount')::numeric,
    freight = sqlc.arg('freight')::numeric,
    vat_included = sqlc.arg('vat_included')::boolean,
    vat_percent = sqlc.arg('vat_percent')::numeric,
    note = CASE WHEN sqlc.arg('note_set')::bool THEN sqlc.narg('note')::text ELSE g.note END,
    updated_by = sqlc.arg('updated_by')::uuid
WHERE g.id = sqlc.arg('receipt_id')::uuid
  AND g.status = 'draft'
  AND g.row_version = sqlc.arg('expected_row_version')::integer
RETURNING g.*;

-- name: DeleteGoodsReceiptLines :exec
DELETE FROM inventory.goods_receipt_line WHERE receipt_id = $1;

-- name: InsertGoodsReceiptLine :one
INSERT INTO inventory.goods_receipt_line (
    company_id, merchant_id, receipt_id, item_id, item_unit_id, pack_qty,
    pack_content, bonus_pack_qty, pack_price, line_discount_percent,
    batch_no, expiry_date, short_shelf_life_reason, inspection_note, sort_order
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15
) RETURNING *;

-- name: ListGoodsReceiptLines :many
SELECT * FROM inventory.goods_receipt_line
WHERE receipt_id = $1
ORDER BY sort_order, id;

-- name: CompleteGoodsReceiptLine :one
UPDATE inventory.goods_receipt_line SET
    base_qty = sqlc.arg('base_qty')::numeric,
    unit_cost = sqlc.arg('unit_cost')::numeric,
    hna_ppn_per_pack = sqlc.arg('hna_ppn_per_pack')::numeric,
    lot_id = sqlc.arg('lot_id')::uuid
WHERE id = sqlc.arg('line_id')::uuid
RETURNING *;

-- name: MarkGoodsReceiptPosted :one
UPDATE inventory.goods_receipt SET
    status = 'posted', posted_at = now(), posted_by = sqlc.arg('posted_by')::uuid,
    updated_by = sqlc.arg('posted_by')::uuid
WHERE id = sqlc.arg('receipt_id')::uuid AND status = 'draft'
RETURNING *;

-- name: MarkGoodsReceiptVoid :one
UPDATE inventory.goods_receipt SET
    status = 'void', void_reason = sqlc.arg('void_reason')::text,
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('receipt_id')::uuid AND status = 'posted'
RETURNING *;

-- P7 gate (intent d816550 "clear stale GR PO link"): setelah void, hapus
-- tautan baris GR ke baris PO agar agregasi received_base_qty PO
-- (ListPurchaseOrderComplianceLines) tidak lagi menghitung baris ini.
-- name: ClearGoodsReceiptLinesPOLink :exec
UPDATE inventory.goods_receipt_line
SET purchase_order_line_id = NULL
WHERE receipt_id = $1 AND purchase_order_line_id IS NOT NULL;

-- name: UpsertReceiptLot :one
INSERT INTO inventory.lot (company_id, item_id, batch_no, expiry_date)
VALUES ($1, $2, $3, $4)
ON CONFLICT (item_id, batch_no, COALESCE(expiry_date, DATE '9999-12-31'))
DO UPDATE SET batch_no = EXCLUDED.batch_no
RETURNING *;

-- §4.3–4.5 stock operations API (Task 5).

-- name: GetLotByID :one
SELECT * FROM inventory.lot WHERE id = $1;

-- P3b Task 6 (f): lot plus its item master data and base unit for the
-- recall-report print (recallLotJSON — do NOT reuse lotJSON, other
-- endpoints keep the narrow shape).
-- name: GetLotWithItemByID :one
SELECT l.*, i.code AS item_code, i.name AS item_name, u.code AS unit_code
FROM inventory.lot l
JOIN inventory.item i ON i.id = l.item_id
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
WHERE l.id = $1;

-- P3b Task 6 (f): recalled_at stamps when the lot was recalled (T1 column);
-- unrecalling keeps the previous stamp (print shows blank for old lots).
-- name: UpdateLotRecall :one
UPDATE inventory.lot SET
    is_recalled = $2, recall_note = $3,
    recalled_at = CASE WHEN $2 THEN now() ELSE recalled_at END
WHERE id = $1 RETURNING *;

-- name: NewStockRefID :one
SELECT uuid_generate_v7() AS ref_id;

-- name: GetStockMoveByID :one
SELECT * FROM inventory.stock_move WHERE id = $1;

-- §4.5 opname (stock counts).
-- name: InsertStockCount :one
INSERT INTO inventory.stock_count (company_id, merchant_id, location_id, count_date, created_by)
VALUES ($1, $2, $3, $4, $5) RETURNING *;

-- Snapshot every balance with qty > 0 at the location as a count line.
-- name: SnapshotStockCountLines :execrows
INSERT INTO inventory.stock_count_line (company_id, merchant_id, count_id, balance_id, system_qty)
SELECT $1, $2, $3, b.id, b.quantity
FROM inventory.stock_balance b
WHERE b.merchant_id = $2 AND b.location_id = $4 AND b.quantity > 0
ORDER BY b.id;

-- name: GetStockCountByID :one
SELECT * FROM inventory.stock_count WHERE id = $1;

-- name: ListStockCountLines :many
SELECT cl.id, cl.count_id, cl.balance_id, cl.system_qty, cl.counted_qty, cl.reason,
       i.code AS item_code, i.name AS item_name, l.batch_no, l.expiry_date,
       b.source, b.status
FROM inventory.stock_count_line cl
JOIN inventory.stock_balance b ON b.id = cl.balance_id
JOIN inventory.item i ON i.id = b.item_id
JOIN inventory.lot l ON l.id = b.lot_id
WHERE cl.count_id = $1
ORDER BY cl.id;

-- name: SetStockCountLine :execrows
UPDATE inventory.stock_count_line SET
    counted_qty = sqlc.arg('counted_qty')::numeric,
    reason = sqlc.narg('reason')::text
WHERE count_id = sqlc.arg('count_id')::uuid AND balance_id = sqlc.arg('balance_id')::uuid;

-- name: MarkStockCountPosted :one
UPDATE inventory.stock_count SET
    status = 'posted', posted_at = now(), posted_by = sqlc.arg('posted_by')::uuid
WHERE id = sqlc.arg('count_id')::uuid AND status = 'draft' RETURNING *;

-- name: DeleteStockCount :execrows
DELETE FROM inventory.stock_count WHERE id = $1 AND status = 'draft';

-- Lock one balance row for the count-post comparison and move.
-- name: LockStockCountBalance :one
SELECT id, item_id, lot_id, source, status, quantity
FROM inventory.stock_balance WHERE id = $1 FOR UPDATE;

-- §4.5 min/max per location.
-- name: ListStockLevelsByMerchant :many
SELECT * FROM inventory.stock_level WHERE merchant_id = $1
ORDER BY location_id, item_id;

-- name: DeleteStockLevelsByLocation :exec
DELETE FROM inventory.stock_level WHERE merchant_id = $1 AND location_id = $2;

-- name: InsertStockLevel :one
INSERT INTO inventory.stock_level (company_id, merchant_id, location_id, item_id, min_qty, max_qty)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING *;

-- Upsert satu baris min/max per item×lokasi (bug 2026-12-08: PUT satu baris
-- memakai delete-per-lokasi → min/max barang lain di lokasi itu ikut terhapus).
-- name: UpsertStockLevel :one
INSERT INTO inventory.stock_level (company_id, merchant_id, location_id, item_id, min_qty, max_qty)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (location_id, item_id) DO UPDATE
SET min_qty = EXCLUDED.min_qty, max_qty = EXCLUDED.max_qty
RETURNING *;

-- §4.2/§4.5 merchant inventory settings (all columns).
-- name: GetOrCreateMerchantSettingFull :one
INSERT INTO inventory.merchant_setting (merchant_id, company_id)
VALUES ($1, $2)
ON CONFLICT (merchant_id) DO UPDATE SET updated_at = now()
RETURNING *;

-- name: GetMerchantSetting :one
SELECT * FROM inventory.merchant_setting WHERE merchant_id = $1;

-- P3b Task 6 (a): the three new thresholds follow the COALESCE narg
-- pattern; stock_locked_until is Merge Patch (D15) — sent = replace
-- (null clears the lock), omitted = keep (stock_locked_until_set).
-- name: UpdateMerchantSetting :one
UPDATE inventory.merchant_setting s SET
    near_expiry_months_1 = COALESCE(sqlc.narg('near_expiry_months_1')::smallint, s.near_expiry_months_1),
    near_expiry_months_2 = COALESCE(sqlc.narg('near_expiry_months_2')::smallint, s.near_expiry_months_2),
    min_shelf_life_months = COALESCE(sqlc.narg('min_shelf_life_months')::smallint, s.min_shelf_life_months),
    min_shelf_life_vaccine_months = COALESCE(sqlc.narg('min_shelf_life_vaccine_months')::smallint, s.min_shelf_life_vaccine_months),
    input_vat_creditable = COALESCE(sqlc.narg('input_vat_creditable')::boolean, s.input_vat_creditable),
    default_vat_percent = COALESCE(sqlc.narg('default_vat_percent')::numeric, s.default_vat_percent),
    stock_locked_until = CASE WHEN sqlc.arg('stock_locked_until_set')::bool
        THEN sqlc.narg('stock_locked_until')::date ELSE s.stock_locked_until END,
    idle_days = COALESCE(sqlc.narg('idle_days')::int, s.idle_days),
    fridge_validation_months = COALESCE(sqlc.narg('fridge_validation_months')::int, s.fridge_validation_months),
    opname_interval_days = COALESCE(sqlc.narg('opname_interval_days')::int, s.opname_interval_days),
    updated_by = sqlc.arg('updated_by')::uuid
WHERE s.merchant_id = sqlc.arg('merchant_id')::uuid
RETURNING s.*;

-- §4.6 stock reports (Task 6). Read-only: no balance or move writes.

-- name: ListStockOnHand :many
SELECT b.location_id, b.source, b.status, b.quantity,
       l.batch_no, l.expiry_date, l.is_recalled,
       i.id AS item_id, i.code AS item_code, i.name AS item_name,
       u.code AS base_unit_code,
       COALESCE(ic.avg_cost, 0)::numeric AS avg_cost,
       ROUND(b.quantity * COALESCE(ic.avg_cost, 0), 2)::numeric AS value
FROM inventory.stock_balance b
JOIN inventory.lot l ON l.id = b.lot_id
JOIN inventory.item i ON i.id = b.item_id
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN inventory.item_cost ic ON ic.merchant_id = b.merchant_id AND ic.item_id = b.item_id
WHERE b.merchant_id = $1 AND b.quantity > 0
  AND (sqlc.narg('location_id')::uuid IS NULL OR b.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('item_id')::uuid IS NULL OR b.item_id = sqlc.narg('item_id'))
  AND (sqlc.narg('status')::text IS NULL OR b.status = sqlc.narg('status'))
  AND (sqlc.narg('q')::text IS NULL OR i.code ILIKE '%' || sqlc.narg('q') || '%' OR i.name ILIKE '%' || sqlc.narg('q') || '%')
ORDER BY b.location_id, i.code, l.batch_no, b.id;

-- Paged on-hand rows (plan 2026-12-05-gudang-p1a-api-list-stok Task 1,
-- spec r4 §4.1/§5.1): flat rows for the `{data:[...],meta:{...}}` envelope
-- with chip/drug-class/flag filters. The legacy ListStockOnHand above stays
-- untouched for the old response shape (dual-shape rollout). NULL limit /
-- offset mean unbounded (export path); the list handler always sends ints.
-- name: ListStockOnHandPaged :many
SELECT sb.id, sb.location_id, sb.source, sb.status, sb.quantity AS qty_on_hand,
       l.id AS lot_id, l.batch_no, l.expiry_date, l.is_recalled,
       i.id AS item_id, i.code AS item_code, i.name AS item_name,
       i.item_kind, i.drug_class, i.nie,
       i.is_oot, i.is_high_alert, i.is_lasa,
       i.track_serial, i.track_expiry,
       loc.code AS location_code, loc.name AS location_name,
       u.code AS unit_code,
       COALESCE(ic.avg_cost, 0)::numeric AS unit_cost,
       ROUND(sb.quantity * COALESCE(ic.avg_cost, 0), 2)::numeric AS value,
       sl.min_qty, sl.max_qty,
       lm.last_move_at::timestamptz AS last_move_at
FROM inventory.stock_balance sb
JOIN inventory.lot l ON l.id = sb.lot_id
JOIN inventory.item i ON i.id = sb.item_id
JOIN core.location loc ON loc.id = sb.location_id
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN inventory.item_cost ic ON ic.merchant_id = sb.merchant_id AND ic.item_id = sb.item_id
LEFT JOIN inventory.stock_level sl ON sl.merchant_id = sb.merchant_id
     AND sl.item_id = sb.item_id AND sl.location_id = sb.location_id
LEFT JOIN LATERAL (
    SELECT MAX(m.created_at) AS last_move_at FROM inventory.stock_move m
    WHERE m.merchant_id = sb.merchant_id AND m.location_id = sb.location_id
      AND m.item_id = sb.item_id
) lm ON TRUE
LEFT JOIN LATERAL (
    SELECT SUM(b2.quantity) AS qty FROM inventory.stock_balance b2
    WHERE b2.merchant_id = sb.merchant_id AND b2.location_id = sb.location_id
      AND b2.item_id = sb.item_id AND b2.status = 'available'
) av ON TRUE
WHERE sb.merchant_id = sqlc.arg('merchant_id')::uuid AND sb.quantity > 0
  AND (sqlc.narg('q')::text IS NULL OR i.name ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('item_id')::uuid IS NULL OR sb.item_id = sqlc.narg('item_id'))
  AND (sqlc.narg('location_id')::uuid IS NULL OR sb.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('source')::text IS NULL OR sb.source = sqlc.narg('source'))
  AND (sqlc.narg('status')::text IS NULL OR sb.status = sqlc.narg('status'))
  AND (sqlc.narg('drug_class')::text IS NULL OR i.drug_class = sqlc.narg('drug_class'))
  AND (sqlc.narg('flag_oot')::bool IS NULL OR i.is_oot)
  AND (sqlc.narg('flag_high_alert')::bool IS NULL OR i.is_high_alert)
  AND (sqlc.narg('flag_lasa')::bool IS NULL OR i.is_lasa)
  AND (
    sqlc.narg('chip')::text IS NULL
    OR (sqlc.narg('chip') = 'ed_30' AND l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('chip_date_ed_30')::date)
    OR (sqlc.narg('chip') = 'ed_m1' AND l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('chip_date_ed_m1')::date)
    OR (sqlc.narg('chip') = 'ed_m2' AND l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('chip_date_ed_m2')::date)
    OR (sqlc.narg('chip') = 'below_min' AND sl.min_qty IS NOT NULL AND sl.min_qty > 0
        AND COALESCE(av.qty, 0) < sl.min_qty)
    OR (sqlc.narg('chip') = 'idle'
        AND COALESCE(lm.last_move_at, sb.received_first_at) < now() - make_interval(days => sqlc.arg('idle_days')::int))
  )
ORDER BY i.name, l.expiry_date NULLS LAST, sb.id
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered row count for the on-hand envelope (identical non-chip filters
-- plus the active chip — total follows every filter incl. chip).
-- name: CountStockOnHand :one
SELECT COUNT(*)::bigint
FROM inventory.stock_balance sb
JOIN inventory.lot l ON l.id = sb.lot_id
JOIN inventory.item i ON i.id = sb.item_id
LEFT JOIN inventory.stock_level sl ON sl.merchant_id = sb.merchant_id
     AND sl.item_id = sb.item_id AND sl.location_id = sb.location_id
LEFT JOIN LATERAL (
    SELECT SUM(b2.quantity) AS qty FROM inventory.stock_balance b2
    WHERE b2.merchant_id = sb.merchant_id AND b2.location_id = sb.location_id
      AND b2.item_id = sb.item_id AND b2.status = 'available'
) av ON TRUE
LEFT JOIN LATERAL (
    SELECT MAX(m.created_at) AS last_move_at FROM inventory.stock_move m
    WHERE m.merchant_id = sb.merchant_id AND m.location_id = sb.location_id
      AND m.item_id = sb.item_id
) lm ON TRUE
WHERE sb.merchant_id = sqlc.arg('merchant_id')::uuid AND sb.quantity > 0
  AND (sqlc.narg('q')::text IS NULL OR i.name ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('item_id')::uuid IS NULL OR sb.item_id = sqlc.narg('item_id'))
  AND (sqlc.narg('location_id')::uuid IS NULL OR sb.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('source')::text IS NULL OR sb.source = sqlc.narg('source'))
  AND (sqlc.narg('status')::text IS NULL OR sb.status = sqlc.narg('status'))
  AND (sqlc.narg('drug_class')::text IS NULL OR i.drug_class = sqlc.narg('drug_class'))
  AND (sqlc.narg('flag_oot')::bool IS NULL OR i.is_oot)
  AND (sqlc.narg('flag_high_alert')::bool IS NULL OR i.is_high_alert)
  AND (sqlc.narg('flag_lasa')::bool IS NULL OR i.is_lasa)
  AND (
    sqlc.narg('chip')::text IS NULL
    OR (sqlc.narg('chip') = 'ed_30' AND l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('chip_date_ed_30')::date)
    OR (sqlc.narg('chip') = 'ed_m1' AND l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('chip_date_ed_m1')::date)
    OR (sqlc.narg('chip') = 'ed_m2' AND l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('chip_date_ed_m2')::date)
    OR (sqlc.narg('chip') = 'below_min' AND sl.min_qty IS NOT NULL AND sl.min_qty > 0
        AND COALESCE(av.qty, 0) < sl.min_qty)
    OR (sqlc.narg('chip') = 'idle'
        AND COALESCE(lm.last_move_at, sb.received_first_at) < now() - make_interval(days => sqlc.arg('idle_days')::int))
  );

-- meta.counts buckets: follow the non-chip filters only (never the chip).
-- P3b Task 6 (b): sixth bucket idle = lot/balance without a movement within
-- idle_days (COALESCE(last_move_at, received_first_at) < now − idle_days).
-- name: CountStockOnHandBuckets :one
SELECT
  COUNT(*) FILTER (WHERE l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('ed_30_date')::date)::bigint AS ed_30,
  COUNT(*) FILTER (WHERE l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('ed_m1_date')::date)::bigint AS ed_m1,
  COUNT(*) FILTER (WHERE l.expiry_date IS NOT NULL AND l.expiry_date <= sqlc.arg('ed_m2_date')::date)::bigint AS ed_m2,
  COUNT(*) FILTER (WHERE sl.min_qty IS NOT NULL AND sl.min_qty > 0 AND COALESCE(q.qty, 0) < sl.min_qty)::bigint AS below_min,
  COUNT(*) FILTER (WHERE COALESCE(lm.last_move_at, sb.received_first_at)
                   < now() - make_interval(days => sqlc.arg('idle_days')::int))::bigint AS idle
FROM inventory.stock_balance sb
JOIN inventory.lot l ON l.id = sb.lot_id
JOIN inventory.item i ON i.id = l.item_id
LEFT JOIN inventory.stock_level sl ON sl.merchant_id = sb.merchant_id
     AND sl.item_id = i.id AND sl.location_id = sb.location_id
LEFT JOIN LATERAL (
  SELECT SUM(b2.quantity) AS qty FROM inventory.stock_balance b2
  JOIN inventory.lot l2 ON l2.id = b2.lot_id
  WHERE b2.merchant_id = sb.merchant_id AND l2.item_id = i.id
    AND b2.location_id = sb.location_id AND b2.status = 'available') q ON TRUE
LEFT JOIN LATERAL (
  SELECT MAX(m.created_at) AS last_move_at FROM inventory.stock_move m
  WHERE m.merchant_id = sb.merchant_id AND m.location_id = sb.location_id
    AND m.item_id = sb.item_id
) lm ON TRUE
WHERE sb.merchant_id = sqlc.arg('merchant_id')::uuid AND sb.quantity > 0
  AND (sqlc.narg('q')::text IS NULL OR i.name ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('item_id')::uuid IS NULL OR sb.item_id = sqlc.narg('item_id'))
  AND (sqlc.narg('location_id')::uuid IS NULL OR sb.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('source')::text IS NULL OR sb.source = sqlc.narg('source'))
  AND (sqlc.narg('status')::text IS NULL OR sb.status = sqlc.narg('status'))
  AND (sqlc.narg('drug_class')::text IS NULL OR i.drug_class = sqlc.narg('drug_class'))
  AND (sqlc.narg('flag_oot')::bool IS NULL OR i.is_oot)
  AND (sqlc.narg('flag_high_alert')::bool IS NULL OR i.is_high_alert)
  AND (sqlc.narg('flag_lasa')::bool IS NULL OR i.is_lasa);

-- "out" bucket: item×location levels with min_qty > 0 whose available
-- balance is fully exhausted.
-- name: CountStockLevelsOutOfStock :one
SELECT COUNT(*)::bigint
FROM inventory.stock_level sl
WHERE sl.merchant_id = sqlc.arg('merchant_id')::uuid AND sl.min_qty > 0
  AND COALESCE((SELECT SUM(b.quantity) FROM inventory.stock_balance b
                WHERE b.merchant_id = sl.merchant_id AND b.location_id = sl.location_id
                  AND b.item_id = sl.item_id AND b.status = 'available'), 0) = 0;

-- name: SumStockCardOpening :one
SELECT COALESCE(SUM(m.quantity), 0)::numeric AS opening
FROM inventory.stock_move m
WHERE m.merchant_id = $1 AND m.item_id = $2
  AND (sqlc.narg('location_id')::uuid IS NULL OR m.location_id = sqlc.narg('location_id'))
  AND sqlc.narg('from_date')::date IS NOT NULL
  AND m.move_date < sqlc.narg('from_date')
  AND (sqlc.narg('to_date')::date IS NULL OR m.move_date <= sqlc.narg('to_date'));

-- Stock card moves (plan 2026-12-05-gudang-p1a-api-list-stok Task 2 (a)):
-- the legacy query extended ADDITIVELY with the r4 columns
-- created_by_name / location_name / unit_code / counterpart_location_name;
-- filters and ordering are unchanged. counterpart_location_name is filled
-- only for transfer_out/transfer_in moves (the paired move shares
-- ref_type='transfer' and ref_id).
-- name: ListStockCardMoves :many
SELECT m.id, m.move_date, m.created_at, m.move_type, m.location_id, m.lot_id,
       m.source, m.status, m.quantity, m.unit_cost, m.ref_type, m.ref_id, m.reason,
       l.batch_no, l.expiry_date,
       loc.name AS location_name,
       COALESCE(p.full_name, u.username, '')::text AS created_by_name,
       un.code AS unit_code,
       COALESCE(cp.counterpart_location_name, '')::text AS counterpart_location_name,
       COALESCE(gr.receipt_no, d.destruction_no, '')::text AS doc_no
FROM inventory.stock_move m
JOIN inventory.lot l ON l.id = m.lot_id
JOIN inventory.item i ON i.id = m.item_id
JOIN core.location loc ON loc.id = m.location_id
LEFT JOIN core.app_user u ON u.id = m.created_by
LEFT JOIN core.person p ON p.id = u.person_id
LEFT JOIN inventory.unit un ON un.id = i.base_unit_id
LEFT JOIN inventory.goods_receipt gr ON m.ref_type = 'goods_receipt' AND gr.id = m.ref_id
LEFT JOIN inventory.destruction d ON m.ref_type = 'destruction' AND d.id = m.ref_id
LEFT JOIN LATERAL (
    SELECT loc2.name AS counterpart_location_name
    FROM inventory.stock_move m2
    JOIN core.location loc2 ON loc2.id = m2.location_id
    WHERE m2.ref_type = 'transfer' AND m2.ref_id = m.ref_id AND m2.id <> m.id
    LIMIT 1
) cp ON m.move_type IN ('transfer_out', 'transfer_in')
WHERE m.merchant_id = $1 AND m.item_id = $2
  AND (sqlc.narg('location_id')::uuid IS NULL OR m.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('from_date')::date IS NULL OR m.move_date >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR m.move_date <= sqlc.narg('to_date'))
ORDER BY m.move_date, m.created_at, m.id;

-- Paged card moves for the envelope mode (same filters as above plus the
-- source filter; pagination on moves only — the opening balance stays the
-- un-paged SumStockCardOpening).
-- name: ListStockCardMovesPaged :many
SELECT m.id, m.move_date, m.created_at, m.move_type, m.location_id, m.lot_id,
       m.source, m.status, m.quantity, m.unit_cost, m.ref_type, m.ref_id, m.reason,
       l.batch_no, l.expiry_date,
       loc.name AS location_name,
       COALESCE(p.full_name, u.username, '')::text AS created_by_name,
       un.code AS unit_code,
       COALESCE(cp.counterpart_location_name, '')::text AS counterpart_location_name,
       COALESCE(gr.receipt_no, d.destruction_no, '')::text AS doc_no
FROM inventory.stock_move m
JOIN inventory.lot l ON l.id = m.lot_id
JOIN inventory.item i ON i.id = m.item_id
JOIN core.location loc ON loc.id = m.location_id
LEFT JOIN core.app_user u ON u.id = m.created_by
LEFT JOIN core.person p ON p.id = u.person_id
LEFT JOIN inventory.unit un ON un.id = i.base_unit_id
LEFT JOIN inventory.goods_receipt gr ON m.ref_type = 'goods_receipt' AND gr.id = m.ref_id
LEFT JOIN inventory.destruction d ON m.ref_type = 'destruction' AND d.id = m.ref_id
LEFT JOIN LATERAL (
    SELECT loc2.name AS counterpart_location_name
    FROM inventory.stock_move m2
    JOIN core.location loc2 ON loc2.id = m2.location_id
    WHERE m2.ref_type = 'transfer' AND m2.ref_id = m.ref_id AND m2.id <> m.id
    LIMIT 1
) cp ON m.move_type IN ('transfer_out', 'transfer_in')
WHERE m.merchant_id = $1 AND m.item_id = $2
  AND (sqlc.narg('location_id')::uuid IS NULL OR m.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('from_date')::date IS NULL OR m.move_date >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR m.move_date <= sqlc.narg('to_date'))
  AND (sqlc.narg('source')::text IS NULL OR m.source = sqlc.narg('source'))
ORDER BY m.move_date, m.created_at, m.id
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered move count for the card envelope (identical filters to the paged
-- list — total = jumlah gerakan terfilter).
-- name: CountStockCardMoves :one
SELECT COUNT(*)::bigint
FROM inventory.stock_move m
WHERE m.merchant_id = $1 AND m.item_id = $2
  AND (sqlc.narg('location_id')::uuid IS NULL OR m.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('from_date')::date IS NULL OR m.move_date >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR m.move_date <= sqlc.narg('to_date'))
  AND (sqlc.narg('source')::text IS NULL OR m.source = sqlc.narg('source'));

-- Base-unit code of one item (stock card root field unit_code).
-- name: GetItemUnitCode :one
SELECT u.code AS unit_code
FROM inventory.item i
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
WHERE i.id = $1;

-- Paged min/max stock levels (plan 2026-12-05-gudang-p1a-api-list-stok
-- Task 2 (b), spec r4 §4.2): one row per stock_level (location,item) slot
-- plus balance-only slots without a level. qty_on_hand = total available
-- quantity (0 included). Default shows only rows with saldo; chip=out shows
-- min>0 slots at zero; below_min / chip=below_min filter below-min rows.
-- name: ListStockLevelsPaged :many
WITH slots AS (
    SELECT sl.id, sl.location_id, sl.item_id, sl.min_qty, sl.max_qty
    FROM inventory.stock_level sl
    WHERE sl.merchant_id = sqlc.arg('merchant_id')::uuid
    UNION
    SELECT NULL::uuid, b.location_id, b.item_id, NULL::numeric, NULL::numeric
    FROM inventory.stock_balance b
    WHERE b.merchant_id = sqlc.arg('merchant_id')::uuid
      AND NOT EXISTS (
          SELECT 1 FROM inventory.stock_level sl2
          WHERE sl2.merchant_id = b.merchant_id AND sl2.location_id = b.location_id
            AND sl2.item_id = b.item_id)
),
avail AS (
    SELECT b.location_id, b.item_id, SUM(b.quantity)::numeric AS qty
    FROM inventory.stock_balance b
    WHERE b.merchant_id = sqlc.arg('merchant_id')::uuid AND b.status = 'available'
    GROUP BY b.location_id, b.item_id
)
SELECT x.id, x.location_id, loc.name AS location_name, x.item_id,
       i.code AS item_code, i.name AS item_name, un.code AS unit_code,
       x.min_qty, x.max_qty, COALESCE(av.qty, 0)::numeric AS qty_on_hand
FROM slots x
JOIN core.location loc ON loc.id = x.location_id
JOIN inventory.item i ON i.id = x.item_id
LEFT JOIN inventory.unit un ON un.id = i.base_unit_id
LEFT JOIN avail av ON av.location_id = x.location_id AND av.item_id = x.item_id
WHERE (sqlc.narg('q')::text IS NULL OR i.name ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('location_id')::uuid IS NULL OR x.location_id = sqlc.narg('location_id'))
  AND (NOT sqlc.arg('below_min')::bool
       OR (x.min_qty IS NOT NULL AND x.min_qty > 0 AND COALESCE(av.qty, 0) < x.min_qty))
  AND (
    sqlc.narg('chip')::text IS NULL
    OR (sqlc.narg('chip') = 'below_min' AND x.min_qty IS NOT NULL AND x.min_qty > 0
        AND COALESCE(av.qty, 0) < x.min_qty)
    OR (sqlc.narg('chip') = 'out' AND x.min_qty IS NOT NULL AND x.min_qty > 0
        AND COALESCE(av.qty, 0) = 0)
  )
  AND (
    COALESCE(av.qty, 0) > 0
    OR sqlc.narg('chip') = 'out'
    OR sqlc.narg('chip') = 'below_min'
    OR sqlc.arg('below_min')::bool
  )
ORDER BY i.name, x.location_id, x.item_id
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered slot count for the stock-levels envelope (identical filters to
-- the paged list — total = baris terfilter penuh, Task 1 keputusan).
-- name: CountStockLevels :one
WITH slots AS (
    SELECT sl.id, sl.location_id, sl.item_id, sl.min_qty, sl.max_qty
    FROM inventory.stock_level sl
    WHERE sl.merchant_id = sqlc.arg('merchant_id')::uuid
    UNION
    SELECT NULL::uuid, b.location_id, b.item_id, NULL::numeric, NULL::numeric
    FROM inventory.stock_balance b
    WHERE b.merchant_id = sqlc.arg('merchant_id')::uuid
      AND NOT EXISTS (
          SELECT 1 FROM inventory.stock_level sl2
          WHERE sl2.merchant_id = b.merchant_id AND sl2.location_id = b.location_id
            AND sl2.item_id = b.item_id)
),
avail AS (
    SELECT b.location_id, b.item_id, SUM(b.quantity)::numeric AS qty
    FROM inventory.stock_balance b
    WHERE b.merchant_id = sqlc.arg('merchant_id')::uuid AND b.status = 'available'
    GROUP BY b.location_id, b.item_id
)
SELECT COUNT(*)::bigint
FROM slots x
JOIN core.location loc ON loc.id = x.location_id
JOIN inventory.item i ON i.id = x.item_id
LEFT JOIN avail av ON av.location_id = x.location_id AND av.item_id = x.item_id
WHERE (sqlc.narg('q')::text IS NULL OR i.name ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('location_id')::uuid IS NULL OR x.location_id = sqlc.narg('location_id'))
  AND (NOT sqlc.arg('below_min')::bool
       OR (x.min_qty IS NOT NULL AND x.min_qty > 0 AND COALESCE(av.qty, 0) < x.min_qty))
  AND (
    sqlc.narg('chip')::text IS NULL
    OR (sqlc.narg('chip') = 'below_min' AND x.min_qty IS NOT NULL AND x.min_qty > 0
        AND COALESCE(av.qty, 0) < x.min_qty)
    OR (sqlc.narg('chip') = 'out' AND x.min_qty IS NOT NULL AND x.min_qty > 0
        AND COALESCE(av.qty, 0) = 0)
  )
  AND (
    COALESCE(av.qty, 0) > 0
    OR sqlc.narg('chip') = 'out'
    OR sqlc.narg('chip') = 'below_min'
    OR sqlc.arg('below_min')::bool
  );

-- Bucket counts for the stock-levels meta (follow q/location filters, never
-- the chip / below_min flag — Task 1 pattern).
-- name: CountStockLevelBuckets :one
WITH slots AS (
    SELECT sl.location_id, sl.item_id, sl.min_qty
    FROM inventory.stock_level sl
    WHERE sl.merchant_id = sqlc.arg('merchant_id')::uuid
    UNION
    SELECT b.location_id, b.item_id, NULL::numeric
    FROM inventory.stock_balance b
    WHERE b.merchant_id = sqlc.arg('merchant_id')::uuid
      AND NOT EXISTS (
          SELECT 1 FROM inventory.stock_level sl2
          WHERE sl2.merchant_id = b.merchant_id AND sl2.location_id = b.location_id
            AND sl2.item_id = b.item_id)
),
avail AS (
    SELECT b.location_id, b.item_id, SUM(b.quantity)::numeric AS qty
    FROM inventory.stock_balance b
    WHERE b.merchant_id = sqlc.arg('merchant_id')::uuid AND b.status = 'available'
    GROUP BY b.location_id, b.item_id
)
SELECT
    COUNT(*) FILTER (WHERE x.min_qty IS NOT NULL AND x.min_qty > 0
                     AND COALESCE(av.qty, 0) < x.min_qty)::bigint AS below_min,
    COUNT(*) FILTER (WHERE x.min_qty IS NOT NULL AND x.min_qty > 0
                     AND COALESCE(av.qty, 0) = 0)::bigint AS out_count
FROM slots x
JOIN inventory.item i ON i.id = x.item_id
LEFT JOIN avail av ON av.location_id = x.location_id AND av.item_id = x.item_id
WHERE (sqlc.narg('q')::text IS NULL OR i.name ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('location_id')::uuid IS NULL OR x.location_id = sqlc.narg('location_id'));

-- Paged operations history (plan ... Task 2 (c), spec r4 §4.3): raw stock
-- moves of the operational kinds, newest first. kinds = NULL (all) or a
-- text[] of move_type values.
-- name: ListStockOpsHistoryPaged :many
SELECT m.id, m.move_type AS kind, m.item_id, i.code AS item_code,
       i.name AS item_name, m.location_id, loc.name AS location_name,
       l.expiry_date, un.code AS unit_name,
       m.lot_id, l.batch_no, m.quantity AS qty_delta, m.source, m.reason,
       m.ref_id, m.created_at,
       COALESCE(m.effective_date::timestamptz, m.created_at) AS effective_at,
       COALESCE(p.full_name, u.username, '')::text AS created_by_name
FROM inventory.stock_move m
JOIN inventory.item i ON i.id = m.item_id
JOIN core.location loc ON loc.id = m.location_id
JOIN inventory.lot l ON l.id = m.lot_id
LEFT JOIN core.app_user u ON u.id = m.created_by
LEFT JOIN core.person p ON p.id = u.person_id
LEFT JOIN inventory.unit un ON un.id = i.base_unit_id
WHERE m.merchant_id = $1
  AND (sqlc.narg('kinds')::text[] IS NULL OR m.move_type = ANY (sqlc.narg('kinds')))
  AND (sqlc.narg('item_id')::uuid IS NULL OR m.item_id = sqlc.narg('item_id'))
  AND (sqlc.narg('location_id')::uuid IS NULL OR m.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('source')::text IS NULL OR m.source = sqlc.narg('source'))
  AND (sqlc.narg('ref_id')::uuid IS NULL OR m.ref_id = sqlc.narg('ref_id'))
  AND (sqlc.narg('from_date')::date IS NULL OR m.move_date >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR m.move_date <= sqlc.narg('to_date'))
  AND (sqlc.narg('q')::text IS NULL OR i.name ILIKE '%' || sqlc.narg('q') || '%'
       OR l.batch_no ILIKE '%' || sqlc.narg('q') || '%'
       OR COALESCE(m.reason, '') ILIKE '%' || sqlc.narg('q') || '%')
ORDER BY m.created_at DESC, m.id DESC
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered move count for the ops-history envelope.
-- name: CountStockOpsHistory :one
SELECT COUNT(*)::bigint
FROM inventory.stock_move m
JOIN inventory.item i ON i.id = m.item_id
JOIN inventory.lot l ON l.id = m.lot_id
WHERE m.merchant_id = $1
  AND (sqlc.narg('kinds')::text[] IS NULL OR m.move_type = ANY (sqlc.narg('kinds')))
  AND (sqlc.narg('item_id')::uuid IS NULL OR m.item_id = sqlc.narg('item_id'))
  AND (sqlc.narg('location_id')::uuid IS NULL OR m.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('source')::text IS NULL OR m.source = sqlc.narg('source'))
  AND (sqlc.narg('ref_id')::uuid IS NULL OR m.ref_id = sqlc.narg('ref_id'))
  AND (sqlc.narg('from_date')::date IS NULL OR m.move_date >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR m.move_date <= sqlc.narg('to_date'))
  AND (sqlc.narg('q')::text IS NULL OR i.name ILIKE '%' || sqlc.narg('q') || '%'
       OR l.batch_no ILIKE '%' || sqlc.narg('q') || '%'
       OR COALESCE(m.reason, '') ILIKE '%' || sqlc.narg('q') || '%');

-- name: GetMerchantNearExpiryMonths :one
SELECT near_expiry_months_1, near_expiry_months_2
FROM inventory.merchant_setting
WHERE merchant_id = $1;

-- name: ListNearExpiryTotals :many
SELECT l.expiry_date, SUM(b.quantity)::numeric AS quantity,
       ROUND(SUM(b.quantity * COALESCE(ic.avg_cost, 0)), 2)::numeric AS value
FROM inventory.stock_balance b
JOIN inventory.lot l ON l.id = b.lot_id
LEFT JOIN inventory.item_cost ic ON ic.merchant_id = b.merchant_id AND ic.item_id = b.item_id
WHERE b.merchant_id = $1 AND b.quantity > 0 AND l.expiry_date IS NOT NULL
GROUP BY l.expiry_date
ORDER BY l.expiry_date;

-- name: ListNearExpiryBudContainers :many
-- Opened containers with a live beyond-use date for the near-expiry report
-- (spec 2026-10-20-inventory-17b §7.2 #1): reported in a separate
-- bud_containers list so lot balances are never double-counted.
SELECT oc.id, oc.item_id, i.name AS item_name, l.batch_no,
       oc.remaining_base_qty, oc.bud_at
FROM inventory.opened_container oc
JOIN inventory.item i ON i.id = oc.item_id
JOIN inventory.lot l ON l.id = oc.lot_id
WHERE oc.merchant_id = $1 AND oc.status = 'open' AND oc.remaining_base_qty > 0
ORDER BY oc.bud_at ASC;

-- name: ListStockReorderRows :many
SELECT sl.location_id, sl.item_id, sl.min_qty, sl.max_qty,
       i.code AS item_code, i.name AS item_name,
       COALESCE((SELECT SUM(b.quantity) FROM inventory.stock_balance b
                 WHERE b.merchant_id = sl.merchant_id AND b.location_id = sl.location_id
                   AND b.item_id = sl.item_id AND b.status = 'available'), 0)::numeric AS available_qty
FROM inventory.stock_level sl
JOIN inventory.item i ON i.id = sl.item_id
WHERE sl.merchant_id = $1
ORDER BY sl.location_id, i.code;

-- §gudang P1a Task 3 (plan 2026-12-05-gudang-p1a-api-list-stok): paged
-- goods receipts (dual-shape envelope, legacy query untouched) + stock
-- counts list / detail / last-posted-per-location.

-- Paged goods receipts — filters identical to the legacy list plus the new
-- supplier_id/source/q; date_from/date_to bound received_on (kontrak (a)).
-- name: ListGoodsReceiptsPaged :many
SELECT g.* FROM inventory.goods_receipt g
WHERE g.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR g.status = sqlc.narg('status'))
  AND (sqlc.narg('supplier_id')::uuid IS NULL OR g.supplier_id = sqlc.narg('supplier_id'))
  AND (sqlc.narg('source')::text IS NULL OR g.source = sqlc.narg('source'))
  AND (sqlc.narg('q')::text IS NULL
       OR COALESCE(g.invoice_no, '') ILIKE '%' || sqlc.narg('q') || '%'
       OR g.receipt_no ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('from_date')::date IS NULL OR g.received_on >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR g.received_on <= sqlc.narg('to_date'))
ORDER BY g.received_on DESC, g.id DESC
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered receipt count for the envelope (identical filters to the paged
-- list — filter dibangun SEKALI dipakai List+Count, pola Task 1).
-- name: CountGoodsReceipts :one
SELECT COUNT(*)::bigint
FROM inventory.goods_receipt g
WHERE g.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR g.status = sqlc.narg('status'))
  AND (sqlc.narg('supplier_id')::uuid IS NULL OR g.supplier_id = sqlc.narg('supplier_id'))
  AND (sqlc.narg('source')::text IS NULL OR g.source = sqlc.narg('source'))
  AND (sqlc.narg('q')::text IS NULL
       OR COALESCE(g.invoice_no, '') ILIKE '%' || sqlc.narg('q') || '%'
       OR g.receipt_no ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('from_date')::date IS NULL OR g.received_on >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR g.received_on <= sqlc.narg('to_date'));

-- Enrichment baris list paged goods receipts (kolom yang dirender FE daftar:
-- supplier_name, location_name, line_count, total_amount = Σ pack_qty ×
-- pack_price per receipt — rumus sama dengan penyusunan FE sebelumnya).
-- name: ListGoodsReceiptsEnrich :many
SELECT g.id,
       loc.name AS location_name,
       COALESCE(s.name, '')::text AS supplier_name,
       (SELECT COUNT(*) FROM inventory.goods_receipt_line gl
         WHERE gl.receipt_id = g.id)::int AS line_count,
       COALESCE((SELECT ROUND(SUM(gl.pack_qty * gl.pack_price), 2)
                 FROM inventory.goods_receipt_line gl
                 WHERE gl.receipt_id = g.id), 0)::numeric AS total_amount
FROM inventory.goods_receipt g
JOIN core.location loc ON loc.id = g.location_id
LEFT JOIN core.supplier s ON s.id = g.supplier_id
WHERE g.id = ANY(sqlc.arg('ids')::uuid[]);

-- Paged stock counts (opname) — kontrak (b): no `number` column (skema
-- 000071:182-198); total/variance line counts + NET selisih qty (badge +/−
-- mockup V7) sebagai lateral subselect; created_at untuk jam snapshot.
-- name: ListStockCountsPaged :many
SELECT sc.id, sc.count_date, sc.status, sc.location_id, loc.name AS location_name,
       sc.note, sc.posted_at, sc.created_at,
       COALESCE(pu.full_name, uu.username, '')::text AS posted_by_name,
       (SELECT COUNT(*) FROM inventory.stock_count_line cl
         WHERE cl.count_id = sc.id)::bigint AS total_lines,
       (SELECT COUNT(*) FROM inventory.stock_count_line cl
         WHERE cl.count_id = sc.id AND cl.counted_qty IS NOT NULL
           AND cl.counted_qty <> cl.system_qty)::bigint AS variance_lines,
       (SELECT COALESCE(SUM(cl.counted_qty - cl.system_qty), 0)::numeric
         FROM inventory.stock_count_line cl
         WHERE cl.count_id = sc.id AND cl.counted_qty IS NOT NULL) AS variance_qty
FROM inventory.stock_count sc
JOIN core.location loc ON loc.id = sc.location_id
LEFT JOIN core.app_user uu ON uu.id = sc.posted_by
LEFT JOIN core.person pu ON pu.id = uu.person_id
WHERE sc.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR sc.status = sqlc.narg('status'))
  AND (sqlc.narg('location_id')::uuid IS NULL OR sc.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('from_date')::date IS NULL OR sc.count_date >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR sc.count_date <= sqlc.narg('to_date'))
ORDER BY sc.count_date DESC, sc.id DESC
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered stock-count count for the envelope.
-- name: CountStockCounts :one
SELECT COUNT(*)::bigint
FROM inventory.stock_count sc
WHERE sc.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR sc.status = sqlc.narg('status'))
  AND (sqlc.narg('location_id')::uuid IS NULL OR sc.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('from_date')::date IS NULL OR sc.count_date >= sqlc.narg('from_date'))
  AND (sqlc.narg('to_date')::date IS NULL OR sc.count_date <= sqlc.narg('to_date'));

-- Detail header of one stock count — kontrak (c) root keys + merchant_id
-- (permission check). Names via app_user → person (pola stock_out.sql:219).
-- name: GetStockCountDetail :one
SELECT sc.id, sc.merchant_id, sc.count_date, sc.status, sc.location_id,
       loc.name AS location_name, sc.note, sc.posted_at,
       COALESCE(pc.full_name, uc.username, '')::text AS created_by_name,
       COALESCE(pu.full_name, uu.username, '')::text AS posted_by_name
FROM inventory.stock_count sc
JOIN core.location loc ON loc.id = sc.location_id
LEFT JOIN core.app_user uc ON uc.id = sc.created_by
LEFT JOIN core.person pc ON pc.id = uc.person_id
LEFT JOIN core.app_user uu ON uu.id = sc.posted_by
LEFT JOIN core.person pu ON pu.id = uu.person_id
WHERE sc.id = $1;

-- Detail lines — kontrak (c) line keys; expiring_6m = expiry_date ≤
-- count_date + 6 bulan (NULL expiry → false); unit_code = base unit item.
-- name: ListStockCountDetailLines :many
SELECT cl.id, cl.balance_id, b.item_id, i.code AS item_code, i.name AS item_name,
       un.code AS unit_code, l.batch_no, l.expiry_date, b.source, b.status,
       cl.system_qty, cl.counted_qty, cl.reason,
       (l.expiry_date IS NOT NULL
        AND l.expiry_date <= (sc.count_date + INTERVAL '6 months')::date) AS expiring_6m
FROM inventory.stock_count_line cl
JOIN inventory.stock_count sc ON sc.id = cl.count_id
JOIN inventory.stock_balance b ON b.id = cl.balance_id
JOIN inventory.item i ON i.id = b.item_id
LEFT JOIN inventory.unit un ON un.id = i.base_unit_id
JOIN inventory.lot l ON l.id = b.lot_id
WHERE cl.count_id = $1
ORDER BY cl.id;

-- Kontrak (d): satu baris per lokasi fungsi gudang/apotek merchant, LEFT
-- JOIN lateral opname posted terakhir — lokasi tanpa riwayat tetap muncul
-- dengan last_posted_on NULL (spec §5.5-C:227).
-- name: LastPostedStockCountPerLocation :many
SELECT loc.id AS location_id, loc.name AS location_name,
       last_sc.count_date AS last_posted_on
FROM core.location loc
LEFT JOIN LATERAL (
    SELECT c.count_date FROM inventory.stock_count c
    WHERE c.location_id = loc.id AND c.status = 'posted'
    ORDER BY c.count_date DESC, c.id DESC
    LIMIT 1
) last_sc ON true
WHERE loc.merchant_id = $1
  AND (loc.functions @> ARRAY['warehouse']::text[]
       OR loc.functions @> ARRAY['pharmacy']::text[])
ORDER BY loc.name, loc.id;

-- §gudang P3b (plan 2026-12-06-gudang-p3b-api-kepatuhan Task 2): kolom
-- dokumen cetak GR, Merge Patch, lampiran, hapus draf.

-- Kontrak (b): detail compliance root — nama lokasi/supplier/petugas +
-- nomor PO tertaut (NULL bila bukan dari PO).
-- name: GetGoodsReceiptCompliance :one
SELECT g.receipt_no,
       loc.name AS location_name,
       COALESCE(s.name, '')::text AS supplier_name,
       COALESCE(pc.full_name, uc.username, '')::text AS created_by_name,
       COALESCE(pu.full_name, uu.username, '')::text AS posted_by_name,
       po.po_no
FROM inventory.goods_receipt g
JOIN core.location loc ON loc.id = g.location_id
LEFT JOIN core.supplier s ON s.id = g.supplier_id
LEFT JOIN core.app_user uc ON uc.id = g.created_by
LEFT JOIN core.person pc ON pc.id = uc.person_id
LEFT JOIN core.app_user uu ON uu.id = g.posted_by
LEFT JOIN core.person pu ON pu.id = uu.person_id
LEFT JOIN inventory.purchase_order po ON po.id = g.purchase_order_id
WHERE g.id = sqlc.arg('id')::uuid;

-- Kontrak (b): per-line kolom dokumen; ordered_* / price_diff hanya terisi
-- bila baris tertaut ke purchase_order_line (LEFT JOIN → NULL selain itu).
-- name: ListGoodsReceiptComplianceLines :many
SELECT l.id, i.code AS item_code, i.name AS item_name, i.item_kind AS item_kind,
       un.name AS unit_label,
       pol.pack_qty::numeric AS ordered_pack_qty,
       pol.pack_price::numeric AS ordered_pack_price,
       (l.pack_price - pol.pack_price)::numeric AS price_diff,
       l.inspection_note, l.short_shelf_life_reason
FROM inventory.goods_receipt_line l
JOIN inventory.item i ON i.id = l.item_id
JOIN inventory.item_unit iu ON iu.id = l.item_unit_id
JOIN inventory.unit un ON un.id = iu.unit_id
LEFT JOIN inventory.purchase_order_line pol ON pol.id = l.purchase_order_line_id
WHERE l.receipt_id = sqlc.arg('receipt_id')::uuid
ORDER BY l.sort_order, l.id;

-- SIPA AKTIF milik satu user (kontrak (b): receiver_license petugas penerima;
-- validitas dicek pada tanggal server DB — KEPUTUSAN plan).
-- name: GetActiveSipaByUser :one
SELECT license_number, valid_until FROM core.staff_credential
WHERE user_id = sqlc.arg(user_id)::uuid AND credential_kind = 'sipa'
  AND deleted_at IS NULL AND (valid_until IS NULL OR valid_until >= CURRENT_DATE)
LIMIT 1;

-- Kontrak (e): hapus draf GR (baris + lot draf ter-cascade; hanya status
-- draft yang terhapus → rows 0 berarti bukan draft).
-- name: DeleteGoodsReceiptDraft :execrows
DELETE FROM inventory.goods_receipt
WHERE id = sqlc.arg('id')::uuid AND status = 'draft';

-- Kontrak (d): lampiran dokumen penerimaan (media_link owner_table
-- 'goods_receipt', purpose 'receipt_doc').
-- name: ListGoodsReceiptAttachments :many
SELECT ml.media_id, m.original_filename AS file_name, m.mime_type AS mime,
       m.size_bytes AS size,
       COALESCE(p.full_name, u.username, '')::text AS uploaded_by_name,
       ml.created_at
FROM core.media_link ml
JOIN core.media m ON m.id = ml.media_id
LEFT JOIN core.app_user u ON u.id = m.uploaded_by
LEFT JOIN core.person p ON p.id = u.person_id
WHERE ml.owner_table = 'goods_receipt'
  AND ml.owner_id = sqlc.arg('owner_id')::uuid
  AND ml.purpose = 'receipt_doc'
  AND ml.deleted_at IS NULL AND m.deleted_at IS NULL
ORDER BY ml.created_at, ml.media_id;

-- Satu lampiran GR (izin hapus: dokumen draf ATAU pengunggah = pengguna).
-- name: GetGoodsReceiptAttachment :one
SELECT ml.id, ml.media_id, m.uploaded_by
FROM core.media_link ml
JOIN core.media m ON m.id = ml.media_id
WHERE ml.owner_table = 'goods_receipt'
  AND ml.owner_id = sqlc.arg('owner_id')::uuid
  AND ml.purpose = 'receipt_doc'
  AND ml.media_id = sqlc.arg('media_id')::uuid
  AND ml.deleted_at IS NULL;

-- Kontrak (d): hard delete media_link — UNIQUE(media_id, owner_table,
-- owner_id, purpose) penuh memaksa hard delete agar unggah ulang file sama
-- (dedup checksum) tidak bentrok; objek core.media dibiarkan (dedup bersama).
-- name: DeleteGoodsReceiptAttachment :execrows
DELETE FROM core.media_link
WHERE owner_table = 'goods_receipt' AND owner_id = sqlc.arg('owner_id')::uuid
  AND purpose = 'receipt_doc' AND media_id = sqlc.arg('media_id')::uuid;

-- Lampiran dokumen generik (plan 2026-12-10-inventory-dokumen-bukti Task 6,
-- spec §T D-B/E6–E8): owner_table = tabel dokumen, purpose 'document'.
-- name: ListDocumentAttachments :many
SELECT ml.media_id, m.original_filename AS file_name, m.mime_type AS mime,
       m.size_bytes AS size,
       COALESCE(p.full_name, u.username, '')::text AS uploaded_by_name,
       ml.created_at
FROM core.media_link ml
JOIN core.media m ON m.id = ml.media_id
LEFT JOIN core.app_user u ON u.id = m.uploaded_by
LEFT JOIN core.person p ON p.id = u.person_id
WHERE ml.owner_table = sqlc.arg('owner_table')::text
  AND ml.owner_id = sqlc.arg('owner_id')::uuid
  AND ml.purpose = 'document'
  AND ml.deleted_at IS NULL AND m.deleted_at IS NULL
ORDER BY ml.created_at, ml.media_id;

-- Satu lampiran dokumen generik (izin hapus: pengunggah ATAU draft + izin
-- unggah kind — pola GetGoodsReceiptAttachment).
-- name: GetDocumentAttachmentLink :one
SELECT ml.id, ml.media_id, m.uploaded_by
FROM core.media_link ml
JOIN core.media m ON m.id = ml.media_id
WHERE ml.owner_table = sqlc.arg('owner_table')::text
  AND ml.owner_id = sqlc.arg('owner_id')::uuid
  AND ml.purpose = 'document'
  AND ml.media_id = sqlc.arg('media_id')::uuid
  AND ml.deleted_at IS NULL;

-- Hapus lampiran dokumen generik — pola DeleteGoodsReceiptAttachment dengan
-- owner_table bebas: UNIQUE(media_id, owner_table, owner_id, purpose) penuh
-- (000013:52, tanpa deleted_at) memaksa hard delete agar unggah ulang file
-- sama (dedup checksum) tidak bentrok; objek core.media dibiarkan.
-- name: SoftDeleteDocumentAttachment :exec
DELETE FROM core.media_link
WHERE owner_table = sqlc.arg('owner_table')::text
  AND owner_id = sqlc.arg('owner_id')::uuid
  AND purpose = 'document' AND media_id = sqlc.arg('media_id')::uuid;
