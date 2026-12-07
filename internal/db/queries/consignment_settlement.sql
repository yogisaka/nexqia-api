-- internal/db/queries/consignment_settlement.sql
-- Setoran konsinyasi (plan 2026-12-05-gudang-p3-api-alur-baru Task 5,
-- spec 2026-12-05-gudang-menu-review-design §4.2, §5.4; migrasi 000124).
-- Stok TIDAK bergerak: settlement hanya dokumen (header + line; `amount`
-- GENERATED ALWAYS AS qty * unit_price STORED — tidak pernah ditulis app).

-- name: CountSettlementsSince :one
SELECT count(*) FROM inventory.consignment_settlement
WHERE merchant_id = $1 AND created_at >= $2;

-- name: InsertConsignmentSettlement :one
INSERT INTO inventory.consignment_settlement (
    company_id, merchant_id, supplier_id, settlement_no,
    period_start, period_end, note, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: InsertConsignmentSettlementLine :exec
INSERT INTO inventory.consignment_settlement_line (
    company_id, merchant_id, settlement_id, item_id, lot_id, qty, unit_price
) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: DeleteConsignmentSettlementLines :exec
DELETE FROM inventory.consignment_settlement_line WHERE settlement_id = $1;

-- Totals dihitung Postgres dari line (SUM qty, SUM qty*unit_price) — satu
-- sumber kebenaran dengan kolom `amount` yang GENERATED.
-- name: RefreshConsignmentSettlementTotals :exec
UPDATE inventory.consignment_settlement s
SET total_qty = t.q, total_amount = t.a
FROM (
    SELECT COALESCE(SUM(l.qty), 0) AS q, COALESCE(SUM(l.qty * l.unit_price), 0) AS a
    FROM inventory.consignment_settlement_line l
    WHERE l.settlement_id = $1
) t
WHERE s.id = $1;

-- Satu settlement aktif per supplier+periode (partial unique
-- consignment_settlement_active_period, status <> 'void'); exclude_id
-- dipakai PATCH agar baris sendiri tidak dihitung bentrok.
-- name: CountSettlementPeriodClash :one
SELECT count(*) FROM inventory.consignment_settlement
WHERE merchant_id = $1 AND supplier_id = $2
  AND period_start = $3 AND period_end = $4
  AND status <> 'void'
  AND (sqlc.narg('exclude_id')::uuid IS NULL OR id <> sqlc.narg('exclude_id')::uuid);

-- name: GetConsignmentSettlement :one
SELECT * FROM inventory.consignment_settlement WHERE id = $1;

-- created_by_name mengikuti keputusan hop 2026-12-07 (chain
-- gudang-menu-review): COALESCE(person.full_name, app_user.username, '').
-- name: GetConsignmentSettlementCreatedByName :one
SELECT COALESCE(p.full_name, u.username, '')::text AS created_by_name,
       sp.name AS supplier_name
FROM inventory.consignment_settlement s
LEFT JOIN core.app_user u ON u.id = s.created_by
LEFT JOIN core.person p ON p.id = u.person_id
JOIN core.supplier sp ON sp.id = s.supplier_id
WHERE s.id = $1;

-- PATCH draf full-replace: settlement_no, created_by, created_at,
-- submitted_at TIDAK disentuh (updated_at/row_version via trg_touch_row).
-- name: UpdateConsignmentSettlementDraft :one
UPDATE inventory.consignment_settlement
SET supplier_id = $2, period_start = $3, period_end = $4, note = $5
WHERE id = $1
RETURNING *;

-- Transisi status satu query: submit mengisi submitted_at, paid mengisi
-- paid_at, void mengisi void_reason; kolom lain dipertahankan lewat nilai
-- existing yang dikirim handler.
-- name: UpdateConsignmentSettlementStatus :one
UPDATE inventory.consignment_settlement
SET status = $2, submitted_at = $3, paid_at = $4, void_reason = $5
WHERE id = $1
RETURNING *;

-- DELETE hanya draf (kontrak Task 5); line ikut via ON DELETE CASCADE.
-- name: DeleteConsignmentSettlement :exec
DELETE FROM inventory.consignment_settlement WHERE id = $1;

-- name: ListConsignmentSettlements :many
SELECT s.id, s.settlement_no, s.supplier_id, sp.name AS supplier_name,
       s.period_start, s.period_end, s.total_qty, s.total_amount, s.status,
       s.submitted_at, s.paid_at, s.created_at
FROM inventory.consignment_settlement s
JOIN core.supplier sp ON sp.id = s.supplier_id
WHERE s.merchant_id = $1
  AND (sqlc.narg('status')::text IS NULL OR sqlc.narg('status')::text = '' OR s.status = sqlc.narg('status')::text)
ORDER BY s.created_at DESC, s.id DESC
LIMIT $2 OFFSET $3;

-- name: CountConsignmentSettlements :one
SELECT count(*) FROM inventory.consignment_settlement s
WHERE s.merchant_id = $1
  AND (sqlc.narg('status')::text IS NULL OR sqlc.narg('status')::text = '' OR s.status = sqlc.narg('status')::text);

-- name: ListConsignmentSettlementLines :many
SELECT l.item_id, i.code AS item_code, i.name AS item_name,
       COALESCE(u.code, '')::text AS unit_code, l.lot_id, lot.batch_no,
       l.qty, l.unit_price, l.amount
FROM inventory.consignment_settlement_line l
JOIN inventory.item i ON i.id = l.item_id
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
LEFT JOIN inventory.lot lot ON lot.id = l.lot_id
WHERE l.settlement_id = $1
ORDER BY l.id;
