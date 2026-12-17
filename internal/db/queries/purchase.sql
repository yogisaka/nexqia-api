-- Procurement queries (plan 2026-10-20-inventory-17b-p1-procurement-core
-- Task 2, spec 2026-10-20-inventory-17b-procurement-special-cases §4.2–4.3,
-- migration 000080_procurement_core): procurement settings, central item
-- list, contract prices, purchase request and purchase order lifecycle.

-- §4.1 procurement settings + central items.

-- name: GetProcurementSetting :one
SELECT * FROM inventory.procurement_setting WHERE company_id = $1;

-- name: UpsertProcurementSetting :one
INSERT INTO inventory.procurement_setting
    (company_id, mode, headquarters_merchant_id, updated_by)
VALUES ($1, $2, $3, $4)
ON CONFLICT (company_id) DO UPDATE SET
    mode = EXCLUDED.mode,
    headquarters_merchant_id = EXCLUDED.headquarters_merchant_id,
    updated_at = now(),
    updated_by = EXCLUDED.updated_by
RETURNING *;

-- name: InsertProcurementCentralItem :one
INSERT INTO inventory.procurement_central_item (company_id, item_id, created_by)
VALUES ($1, $2, $3)
RETURNING *;

-- name: DeleteProcurementCentralItem :exec
DELETE FROM inventory.procurement_central_item WHERE company_id = $1;

-- name: ListProcurementCentralItems :many
SELECT * FROM inventory.procurement_central_item
WHERE company_id = $1
ORDER BY created_at, id;

-- name: IsProcurementCentralItem :one
SELECT EXISTS (
    SELECT 1 FROM inventory.procurement_central_item
    WHERE company_id = $1 AND item_id = $2
) AS is_central;

-- §4.1 contract prices.

-- name: InsertContractPrice :one
INSERT INTO inventory.contract_price (
    company_id, supplier_id, item_id, item_unit_id, kind,
    pack_price, valid_from, valid_until, note, created_by
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10
)
RETURNING *;

-- name: ListContractPrices :many
SELECT * FROM inventory.contract_price
WHERE company_id = $1
ORDER BY supplier_id, item_id, item_unit_id, kind, valid_from DESC;

-- name: DeleteContractPrice :exec
DELETE FROM inventory.contract_price WHERE id = $1 AND company_id = $2;

-- GetEffectiveContractPrice: the price in force on on_date — newest
-- valid_from that started on/before it and has not ended before it.
-- name: GetEffectiveContractPrice :one
SELECT * FROM inventory.contract_price
WHERE company_id = $1 AND supplier_id = $2 AND item_id = $3
  AND item_unit_id = $4 AND kind = $5
  AND valid_from <= $6::date
  AND (valid_until IS NULL OR valid_until >= $6::date)
ORDER BY valid_from DESC
LIMIT 1;

-- §4.1 purchase requests.

-- name: InsertPurchaseRequest :one
INSERT INTO inventory.purchase_request (
    company_id, merchant_id, location_id, pr_no, needed_on, note, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetPurchaseRequestByID :one
SELECT * FROM inventory.purchase_request WHERE id = $1;

-- name: ListPurchaseRequests :many
SELECT * FROM inventory.purchase_request
WHERE merchant_id = $1
ORDER BY created_at DESC;

-- name: UpdatePurchaseRequestDraft :one
UPDATE inventory.purchase_request SET
    location_id = $2,
    needed_on = $3,
    note = $4,
    updated_by = $5
WHERE id = $1 AND row_version = $6
RETURNING *;

-- name: DeletePurchaseRequestLines :exec
DELETE FROM inventory.purchase_request_line WHERE request_id = $1;

-- name: InsertPurchaseRequestLine :one
INSERT INTO inventory.purchase_request_line (
    company_id, merchant_id, request_id, item_id, item_unit_id, pack_qty, note, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: ListPurchaseRequestLines :many
SELECT * FROM inventory.purchase_request_line
WHERE request_id = $1
ORDER BY created_at, id;

-- name: ListPurchaseRequestLinesByIDs :many
SELECT * FROM inventory.purchase_request_line
WHERE request_id = ANY($1::uuid[])
ORDER BY request_id, created_at, id;

-- Plan 2026-12-10-inventory-dokumen-bukti Task 8 (spec R-10): kolom cetak
-- PR — nama lokasi + nama petugas (pemohon/submit/keputusan, COALESCE
-- person.full_name, username; NULL tetap NULL → string|null di JSON).
-- name: ListPurchaseRequestComplianceByIDs :many
SELECT pr.id,
       loc.name AS location_name,
       COALESCE(pc.full_name, uc.username, '')::text AS created_by_name,
       COALESCE(ps.full_name, us.username, '')::text AS submitted_by_name,
       COALESCE(pd.full_name, ud.username, '')::text AS decided_by_name
FROM inventory.purchase_request pr
JOIN core.location loc ON loc.id = pr.location_id
LEFT JOIN core.app_user uc ON uc.id = pr.created_by
LEFT JOIN core.person pc ON pc.id = uc.person_id
LEFT JOIN core.app_user us ON us.id = pr.submitted_by
LEFT JOIN core.person ps ON ps.id = us.person_id
LEFT JOIN core.app_user ud ON ud.id = pr.decided_by
LEFT JOIN core.person pd ON pd.id = ud.person_id
WHERE pr.id = ANY($1::uuid[]);

-- Plan-02 Task 8 (spec R-10): nama barang + satuan per baris PR.
-- name: ListPurchaseRequestComplianceLinesByIDs :many
SELECT l.request_id, l.id,
       i.name AS item_name,
       un.name AS unit_name
FROM inventory.purchase_request_line l
JOIN inventory.item i ON i.id = l.item_id
JOIN inventory.item_unit iu ON iu.id = l.item_unit_id
JOIN inventory.unit un ON un.id = iu.unit_id
WHERE l.request_id = ANY($1::uuid[])
ORDER BY l.request_id, l.created_at, l.id;

-- name: MarkPurchaseRequestSubmitted :one
UPDATE inventory.purchase_request SET
    status = 'submitted', submitted_at = now(), submitted_by = $2, updated_by = $2
WHERE id = $1 AND status = 'draft'
RETURNING *;

-- MarkPurchaseRequestDecided covers approve (rejection_reason NULL), reject
-- (rejection_reason required by chk_pr_rejection) and convert.
-- name: MarkPurchaseRequestDecided :one
UPDATE inventory.purchase_request SET
    status = sqlc.arg('new_status'), decided_at = now(), decided_by = sqlc.arg('decided_by'),
    rejection_reason = COALESCE(sqlc.narg('rejection_reason'), rejection_reason),
    updated_by = sqlc.arg('decided_by')
WHERE id = sqlc.arg('request_id') AND status = sqlc.arg('from_status')
RETURNING *;

-- name: MarkPurchaseRequestCancelled :one
UPDATE inventory.purchase_request SET
    status = 'cancelled', decided_at = now(), decided_by = $2, updated_by = $2
WHERE id = $1 AND status IN ('draft', 'submitted')
RETURNING *;

-- name: CountPurchaseRequestsSince :one
SELECT COUNT(*) FROM inventory.purchase_request
WHERE merchant_id = $1 AND created_at >= $2;

-- §4.1 purchase orders.

-- name: InsertPurchaseOrder :one
INSERT INTO inventory.purchase_order (
    company_id, merchant_id, supplier_id, location_id, request_id, po_no, note, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: GetPurchaseOrderByID :one
SELECT * FROM inventory.purchase_order WHERE id = $1;

-- name: ListPurchaseOrders :many
SELECT * FROM inventory.purchase_order
WHERE merchant_id = $1
ORDER BY created_at DESC;

-- name: UpdatePurchaseOrderDraft :one
UPDATE inventory.purchase_order SET
    supplier_id = $2,
    location_id = $3,
    note = $4,
    updated_by = $5
WHERE id = $1 AND row_version = $6
RETURNING *;

-- name: DeletePurchaseOrderLines :exec
DELETE FROM inventory.purchase_order_line WHERE order_id = $1;

-- name: InsertPurchaseOrderLine :one
INSERT INTO inventory.purchase_order_line (
    company_id, merchant_id, order_id, item_id, item_unit_id,
    pack_qty, pack_content, pack_price, note, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: ListPurchaseOrderLines :many
SELECT * FROM inventory.purchase_order_line
WHERE order_id = $1
ORDER BY created_at, id;

-- name: ListPurchaseOrderLinesByIDs :many
SELECT * FROM inventory.purchase_order_line
WHERE order_id = ANY($1::uuid[])
ORDER BY order_id, created_at, id;

-- name: MarkPurchaseOrderSent :one
UPDATE inventory.purchase_order SET
    status = 'sent', sent_at = now(), sent_by = $2, updated_by = $2
WHERE id = $1 AND status = 'draft'
RETURNING *;

-- name: MarkPurchaseOrderClosed :one
UPDATE inventory.purchase_order SET
    status = 'closed', closed_at = now(), updated_by = $2
WHERE id = $1 AND status IN ('sent', 'partial')
RETURNING *;

-- name: MarkPurchaseOrderCancelled :one
UPDATE inventory.purchase_order po SET
    status = 'cancelled', cancel_reason = $2, updated_by = $3
WHERE po.id = $1
  AND (po.status = 'draft'
       OR (po.status = 'sent' AND NOT EXISTS (
           SELECT 1 FROM inventory.purchase_order_line pol
           WHERE pol.order_id = po.id AND pol.received_base_qty > 0)))
RETURNING *;

-- name: AddPurchaseOrderLineReceived :exec
UPDATE inventory.purchase_order_line
SET received_base_qty = received_base_qty + $1
WHERE id = $2;

-- P7 gate: kunci baris PO sebelum decrement received_base_qty saat void GR
-- (transaksi yang sama dengan void, cegah race dengan GR paralel).
-- name: LockPurchaseOrderLineForUpdate :one
SELECT received_base_qty FROM inventory.purchase_order_line
WHERE id = $1
FOR UPDATE;

-- name: SubPurchaseOrderLineReceived :exec
UPDATE inventory.purchase_order_line
SET received_base_qty = received_base_qty - $1
WHERE id = $2;

-- name: SetPurchaseOrderStatus :one
UPDATE inventory.purchase_order SET status = $2, updated_by = $3
WHERE id = $1
RETURNING *;

-- PO daily numbering mirror of CountPurchaseRequestsSince (KEPUTUSAN).
-- name: CountPurchaseOrdersSince :one
SELECT COUNT(*) FROM inventory.purchase_order
WHERE merchant_id = $1 AND created_at >= $2;

-- P3b T5 (e): root compliance cetak Surat Pesanan — lokasi, supplier
-- (+ alamat untuk cetak "Kepada"), nama pembuat (pola
-- GetGoodsReceiptCompliance stock.sql:918).
-- name: GetPurchaseOrderCompliance :one
SELECT loc.name AS location_name,
       s.name AS supplier_name,
       s.address AS supplier_address,
       COALESCE(pc.full_name, uc.username, '')::text AS created_by_name
FROM inventory.purchase_order po
JOIN core.location loc ON loc.id = po.location_id
JOIN core.supplier s ON s.id = po.supplier_id
LEFT JOIN core.app_user uc ON uc.id = po.created_by
LEFT JOIN core.person pc ON pc.id = uc.person_id
WHERE po.id = sqlc.arg('id')::uuid;

-- P3b T5 (e): per-line kolom cetak SP — barang, label kemasan, total baris
-- (pack_qty × pack_price), jumlah dasar yang sudah diterima dari GR tertaut
-- (0 bila belum ada).
-- name: ListPurchaseOrderComplianceLines :many
SELECT l.id,
       i.code AS item_code,
       i.name AS item_name,
       un.name AS unit_label,
       (l.pack_qty * l.pack_price)::numeric AS line_total,
       COALESCE(gr.received, 0)::numeric AS received_base_qty
FROM inventory.purchase_order_line l
JOIN inventory.item i ON i.id = l.item_id
JOIN inventory.item_unit iu ON iu.id = l.item_unit_id
JOIN inventory.unit un ON un.id = iu.unit_id
LEFT JOIN (
    SELECT grl.purchase_order_line_id AS pol_id, SUM(grl.base_qty) AS received
    FROM inventory.goods_receipt_line grl
    WHERE grl.purchase_order_line_id IS NOT NULL AND grl.base_qty IS NOT NULL
    GROUP BY grl.purchase_order_line_id
) gr ON gr.pol_id = l.id
WHERE l.order_id = sqlc.arg('order_id')::uuid
ORDER BY l.created_at, l.id;

-- P3b T5 (e): has_controlled = ada barang psikotropika/prekursor di PO.
-- name: CountControlledPoItems :one
SELECT COUNT(DISTINCT i.id)
FROM inventory.purchase_order_line l
JOIN inventory.item i ON i.id = l.item_id
WHERE l.order_id = sqlc.arg('order_id')::uuid
  AND i.drug_class IN ('psikotropika', 'prekursor');

-- §4.2 dual-shape paged lists (plan 2026-12-05-gudang-p1b Task 1): the
-- filters below apply ONLY to the ?limit/offset form — the legacy
-- ListPurchaseRequests/ListPurchaseOrders stay untouched. NULL limit means
-- unlimited; NULL offset means 0. `q` matches the document number.
-- name: ListPurchaseRequestsPaged :many
SELECT * FROM inventory.purchase_request
WHERE merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status))
  AND (sqlc.narg(q)::text IS NULL OR pr_no ILIKE '%' || sqlc.narg(q)::text || '%')
ORDER BY created_at DESC, id
LIMIT sqlc.narg(row_limit)::integer OFFSET sqlc.narg(row_offset)::integer;

-- name: CountPurchaseRequests :one
SELECT COUNT(*) FROM inventory.purchase_request
WHERE merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status))
  AND (sqlc.narg(q)::text IS NULL OR pr_no ILIKE '%' || sqlc.narg(q)::text || '%');

-- name: ListPurchaseOrdersPaged :many
SELECT * FROM inventory.purchase_order
WHERE merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status))
  AND (sqlc.narg(supplier_id)::uuid IS NULL OR supplier_id = sqlc.narg(supplier_id))
  AND (sqlc.narg(q)::text IS NULL OR po_no ILIKE '%' || sqlc.narg(q)::text || '%')
ORDER BY created_at DESC, id
LIMIT sqlc.narg(row_limit)::integer OFFSET sqlc.narg(row_offset)::integer;

-- name: CountPurchaseOrders :one
SELECT COUNT(*) FROM inventory.purchase_order
WHERE merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status))
  AND (sqlc.narg(supplier_id)::uuid IS NULL OR supplier_id = sqlc.narg(supplier_id))
  AND (sqlc.narg(q)::text IS NULL OR po_no ILIKE '%' || sqlc.narg(q)::text || '%');

-- §4.1 dual-shape paged lists (plan 2026-12-05-gudang-p1b Task 2): the
-- filters below apply ONLY to the ?limit/offset form — the legacy
-- ListContractPrices/ListProcurementCentralItems stay untouched. NULL limit
-- means unlimited; NULL offset means 0. `active` is DERIVED (no column):
-- contract = valid_until IS NULL OR valid_until >= CURRENT_DATE, central
-- item = inventory.item.is_active. `q` matches item name/code (and the
-- supplier name for contract prices).
-- name: ListContractPricesPaged :many
SELECT cp.*, s.name AS supplier_name, i.code AS item_code, i.name AS item_name,
       (cp.valid_until IS NULL OR cp.valid_until >= CURRENT_DATE) AS active
FROM inventory.contract_price cp
JOIN core.supplier s ON s.id = cp.supplier_id
JOIN inventory.item i ON i.id = cp.item_id
WHERE cp.company_id = sqlc.arg(company_id)
  AND (sqlc.narg(supplier_id)::uuid IS NULL OR cp.supplier_id = sqlc.narg(supplier_id))
  AND (sqlc.narg(q)::text IS NULL
       OR i.name ILIKE '%' || sqlc.narg(q)::text || '%'
       OR i.code ILIKE '%' || sqlc.narg(q)::text || '%'
       OR s.name ILIKE '%' || sqlc.narg(q)::text || '%')
  AND (sqlc.narg(is_active)::boolean IS NULL
       OR (sqlc.narg(is_active)::boolean
           AND (cp.valid_until IS NULL OR cp.valid_until >= CURRENT_DATE))
       OR (NOT sqlc.narg(is_active)::boolean AND cp.valid_until < CURRENT_DATE))
ORDER BY cp.supplier_id, cp.item_id, cp.item_unit_id, cp.kind, cp.valid_from DESC, cp.id
LIMIT sqlc.narg(row_limit)::integer OFFSET sqlc.narg(row_offset)::integer;

-- name: CountContractPrices :one
SELECT COUNT(*) FROM inventory.contract_price cp
JOIN core.supplier s ON s.id = cp.supplier_id
JOIN inventory.item i ON i.id = cp.item_id
WHERE cp.company_id = sqlc.arg(company_id)
  AND (sqlc.narg(supplier_id)::uuid IS NULL OR cp.supplier_id = sqlc.narg(supplier_id))
  AND (sqlc.narg(q)::text IS NULL
       OR i.name ILIKE '%' || sqlc.narg(q)::text || '%'
       OR i.code ILIKE '%' || sqlc.narg(q)::text || '%'
       OR s.name ILIKE '%' || sqlc.narg(q)::text || '%')
  AND (sqlc.narg(is_active)::boolean IS NULL
       OR (sqlc.narg(is_active)::boolean
           AND (cp.valid_until IS NULL OR cp.valid_until >= CURRENT_DATE))
       OR (NOT sqlc.narg(is_active)::boolean AND cp.valid_until < CURRENT_DATE));

-- name: ListProcurementCentralItemsPaged :many
SELECT pci.*, i.code AS item_code, i.name AS item_name, i.is_active AS active
FROM inventory.procurement_central_item pci
JOIN inventory.item i ON i.id = pci.item_id
WHERE pci.company_id = sqlc.arg(company_id)
  AND i.is_active = COALESCE(sqlc.narg(is_active)::boolean, i.is_active)
  AND (sqlc.narg(q)::text IS NULL
       OR i.name ILIKE '%' || sqlc.narg(q)::text || '%'
       OR i.code ILIKE '%' || sqlc.narg(q)::text || '%')
ORDER BY pci.created_at, pci.id
LIMIT sqlc.narg(row_limit)::integer OFFSET sqlc.narg(row_offset)::integer;

-- name: CountProcurementCentralItems :one
SELECT COUNT(*) FROM inventory.procurement_central_item pci
JOIN inventory.item i ON i.id = pci.item_id
WHERE pci.company_id = sqlc.arg(company_id)
  AND i.is_active = COALESCE(sqlc.narg(is_active)::boolean, i.is_active)
  AND (sqlc.narg(q)::text IS NULL
       OR i.name ILIKE '%' || sqlc.narg(q)::text || '%'
       OR i.code ILIKE '%' || sqlc.narg(q)::text || '%');
