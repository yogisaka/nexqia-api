-- Stock outbound value flows (plan 2026-10-20-inventory-17b-p2 Task 2, spec
-- 2026-10-20-inventory-17b-procurement-special-cases §5, migration 000081):
-- supplier returns, destructions and inter-merchant transfers. All balance
-- writes still go through applyStockMove (stock_ledger.go); these queries only
-- touch the P2 document tables and lock allocation candidates.

-- §5.2 #1 supplier returns.

-- name: InsertSupplierReturn :one
INSERT INTO inventory.supplier_return (
    company_id, merchant_id, supplier_id, return_no, reason, note, created_by,
    ref_invoice_no, ref_invoice_date
) VALUES ($1, $2, $3, $4, $5, $6, $7,
    sqlc.narg('ref_invoice_no')::text, sqlc.narg('ref_invoice_date')::date)
RETURNING *;

-- name: GetSupplierReturnByID :one
SELECT * FROM inventory.supplier_return WHERE id = $1;

-- name: ListSupplierReturns :many
SELECT * FROM inventory.supplier_return
WHERE merchant_id = $1
ORDER BY created_at DESC, id DESC;

-- name: UpdateSupplierReturnDraft :one
UPDATE inventory.supplier_return SET
    supplier_id = sqlc.arg('supplier_id')::uuid,
    reason = sqlc.arg('reason')::text,
    note = CASE WHEN sqlc.arg(note_set)::bool THEN sqlc.narg(note)::text ELSE note END,
    -- R-04a: acuan faktur asal — diubah hanya bila flag set (Merge Patch).
    ref_invoice_no = CASE WHEN sqlc.arg(ref_no_set)::bool
        THEN sqlc.narg(ref_invoice_no)::text ELSE ref_invoice_no END,
    ref_invoice_date = CASE WHEN sqlc.arg(ref_date_set)::bool
        THEN sqlc.narg(ref_invoice_date)::date ELSE ref_invoice_date END,
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('return_id')::uuid
  AND status = 'draft'
  AND row_version = sqlc.arg('expected_row_version')::integer
RETURNING *;

-- name: DeleteSupplierReturnLines :exec
DELETE FROM inventory.supplier_return_line WHERE return_id = $1;

-- name: InsertSupplierReturnLine :one
INSERT INTO inventory.supplier_return_line (
    company_id, merchant_id, return_id, item_id, lot_id, source,
    base_qty, unit_cost, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: ListSupplierReturnLines :many
-- Kolom cetak Surat Jalan Retur (R-04a, plan-02 Task 7): nama barang, bets,
-- ED, satuan dasar (u.code) dan golongan — pola ListDestructionComplianceLines.
SELECT l.*, i.name AS item_name, lot.batch_no, lot.expiry_date,
       u.code AS unit_name, i.drug_class
FROM inventory.supplier_return_line l
JOIN inventory.item i ON i.id = l.item_id
JOIN inventory.lot lot ON lot.id = l.lot_id
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
WHERE l.return_id = $1
ORDER BY l.created_at, l.id;

-- R-04a: kop Surat Jalan Retur — supplier tujuan + alamat dan petugas
-- pembuat (nama lengkap). SIPA aktif diambil handler lewat
-- GetActiveSipaByUser (pola issued_by_license material_request.go).
-- name: GetSupplierReturnDetail :one
SELECT s.name AS supplier_name,
       s.address AS supplier_address,
       COALESCE(p.full_name, u.username, '')::text AS created_by_name
FROM inventory.supplier_return r
JOIN core.supplier s ON s.id = r.supplier_id
LEFT JOIN core.app_user u ON u.id = r.created_by
LEFT JOIN core.person p ON p.id = u.person_id
WHERE r.id = sqlc.arg('id')::uuid;

-- name: MarkSupplierReturnPosted :one
UPDATE inventory.supplier_return SET
    status = 'posted', posted_at = now(), posted_by = sqlc.arg('posted_by')::uuid,
    updated_by = sqlc.arg('posted_by')::uuid
WHERE id = sqlc.arg('return_id')::uuid AND status = 'draft'
RETURNING *;

-- name: MarkSupplierReturnVoid :one
UPDATE inventory.supplier_return SET
    status = 'void', void_reason = sqlc.arg('void_reason')::text,
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('return_id')::uuid AND status = 'posted'
RETURNING *;

-- name: CountSupplierReturnsSince :one
SELECT COUNT(*) FROM inventory.supplier_return
WHERE merchant_id = $1 AND created_at >= $2;

-- Prefill for a return line: the unit cost of the latest receipt move of the
-- lot (spec §5.2 #1). 0 when the lot was never received.
-- name: LastReceiptUnitCost :one
SELECT unit_cost FROM inventory.stock_move
WHERE lot_id = $1 AND move_type = 'receipt'
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- Return allocation candidates: every available balance row of the merchant
-- for one lot+source, oldest receipt first (spec §5.2 #1 — returns have no
-- location, stock is drawn across locations). All rows are locked.
-- name: LockAvailableByLot :many
SELECT id, location_id, quantity, received_first_at
FROM inventory.stock_balance
WHERE merchant_id = $1 AND lot_id = $2 AND source = $3 AND status = 'available'
ORDER BY received_first_at, id
FOR UPDATE;

-- §5.2 #2 destructions.

-- name: InsertDestruction :one
INSERT INTO inventory.destruction (
    company_id, merchant_id, location_id, occurred_on, destruction_no,
    method, witnesses, note, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: GetDestructionByID :one
SELECT * FROM inventory.destruction WHERE id = $1;

-- name: ListDestructions :many
SELECT * FROM inventory.destruction
WHERE merchant_id = $1
ORDER BY created_at DESC, id DESC;

-- name: UpdateDestructionDraft :one
UPDATE inventory.destruction SET
    location_id = sqlc.arg('location_id')::uuid,
    occurred_on = sqlc.arg('occurred_on')::date,
    method = sqlc.arg('method')::text,
    witnesses = sqlc.arg('witnesses')::jsonb,
    note = CASE WHEN sqlc.arg(note_set)::bool THEN sqlc.narg(note)::text ELSE note END,
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('destruction_id')::uuid
  AND status = 'draft'
  AND row_version = sqlc.arg('expected_row_version')::integer
RETURNING *;

-- name: DeleteDestructionLines :exec
DELETE FROM inventory.destruction_line WHERE destruction_id = $1;

-- name: InsertDestructionLine :one
INSERT INTO inventory.destruction_line (
    company_id, merchant_id, destruction_id, item_id, lot_id, source,
    from_status, base_qty, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: ListDestructionLines :many
SELECT * FROM inventory.destruction_line
WHERE destruction_id = $1
ORDER BY created_at, id;

-- name: MarkDestructionPosted :one
UPDATE inventory.destruction SET
    status = 'posted', posted_at = now(), posted_by = sqlc.arg('posted_by')::uuid,
    updated_by = sqlc.arg('posted_by')::uuid
WHERE id = sqlc.arg('destruction_id')::uuid AND status = 'draft'
RETURNING *;

-- name: MarkDestructionVoid :one
UPDATE inventory.destruction SET
    status = 'void', void_reason = sqlc.arg('void_reason')::text,
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('destruction_id')::uuid AND status = 'posted'
RETURNING *;

-- Hapus draf pemusnahan (baris ter-cascade lewat FK ON DELETE CASCADE);
-- hanya status draft yang terhapus → rows 0 berarti bukan draft.
-- name: DeleteDestructionDraft :execrows
DELETE FROM inventory.destruction
WHERE id = sqlc.arg('id')::uuid AND status = 'draft';

-- name: CountDestructionsSince :one
SELECT COUNT(*) FROM inventory.destruction
WHERE merchant_id = $1 AND created_at >= $2;

-- P3b T5 (a): jumlah jenis narkotika berbeda di satu Surat Pesanan
-- (lebih dari satu → 400 fields.lines). Param text[] agar handler
-- mengirim id item sebagai string.
-- name: CountNarcoticKinds :one
SELECT COUNT(DISTINCT id) FROM inventory.item
WHERE drug_class = 'narkotika' AND id::text = ANY(sqlc.arg('items')::text[]);

-- P3b T5 (c): root compliance berita acara — nama lokasi + petugas
-- buat/post (pola GetGoodsReceiptCompliance, stock.sql).
-- name: GetDestructionCompliance :one
SELECT loc.name AS location_name,
       COALESCE(pc.full_name, uc.username, '')::text AS created_by_name,
       COALESCE(pu.full_name, uu.username, '')::text AS posted_by_name
FROM inventory.destruction d
JOIN core.location loc ON loc.id = d.location_id
LEFT JOIN core.app_user uc ON uc.id = d.created_by
LEFT JOIN core.person pc ON pc.id = uc.person_id
LEFT JOIN core.app_user uu ON uu.id = d.posted_by
LEFT JOIN core.person pu ON pu.id = uu.person_id
WHERE d.id = sqlc.arg('id')::uuid;

-- P3b T5 (c): per-line kolom dokumen — barang, satuan dasar, bets, ED,
-- harga satuan dari gerakan penerimaan terakhir lot (0 bila tidak ada).
-- name: ListDestructionComplianceLines :many
SELECT l.id,
       i.code AS item_code,
       i.name AS item_name,
       bu.code AS unit_code,
       lot.batch_no,
       lot.expiry_date,
       COALESCE(sm.unit_cost, 0)::numeric AS unit_cost
FROM inventory.destruction_line l
JOIN inventory.item i ON i.id = l.item_id
JOIN inventory.lot lot ON lot.id = l.lot_id
JOIN inventory.unit bu ON bu.id = i.base_unit_id
LEFT JOIN LATERAL (
    SELECT sm.unit_cost FROM inventory.stock_move sm
    WHERE sm.lot_id = l.lot_id AND sm.move_type = 'receipt'
    ORDER BY sm.created_at DESC, sm.id DESC
    LIMIT 1
) sm ON true
WHERE l.destruction_id = sqlc.arg('destruction_id')::uuid
ORDER BY l.created_at, l.id;

-- §5.2 #4 inter-merchant transfers (company-level documents).

-- Draf IMT (000130): sent_by diisi saat kirim (MarkInterMerchantTransferSent),
-- bukan saat create. to_location_id opsional (000133): penerima menentukan
-- lokasi masuk saat POST /receive. Kolom kurir/resi/suhu/alamat (000134,
-- spec §T D-D): handler mengirim narg — NULL = kosong.
-- name: InsertInterMerchantTransfer :one
INSERT INTO inventory.inter_merchant_transfer (
    company_id, from_merchant_id, to_merchant_id, from_location_id,
    to_location_id, imt_no, note, created_by,
    carrier_name, carrier_ref, dispatch_temp_c,
    from_address, from_phone, to_address, to_phone
) VALUES (
    $1, $2, $3, $4, COALESCE(sqlc.narg('to_location_id')::uuid, NULL), $5, $6, $7,
    sqlc.narg('carrier_name')::text, sqlc.narg('carrier_ref')::text,
    sqlc.narg('dispatch_temp_c')::numeric(4,1),
    sqlc.narg('from_address')::text, sqlc.narg('from_phone')::text,
    sqlc.narg('to_address')::text, sqlc.narg('to_phone')::text
)
RETURNING *;

-- name: GetInterMerchantTransferByID :one
SELECT * FROM inventory.inter_merchant_transfer WHERE id = $1;

-- name: ListInterMerchantTransfers :many
SELECT * FROM inventory.inter_merchant_transfer
WHERE company_id = $1
  AND (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status'))
ORDER BY sent_at DESC, id DESC;

-- name: InsertInterMerchantTransferLine :one
INSERT INTO inventory.inter_merchant_transfer_line (
    company_id, inter_transfer_id, item_id, lot_id, source, status,
    base_qty, unit_cost, serial_nos, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, sqlc.arg('serial_nos')::jsonb, $9)
RETURNING *;

-- name: ListInterMerchantTransferLines :many
SELECT * FROM inventory.inter_merchant_transfer_line
WHERE inter_transfer_id = $1
ORDER BY created_at, id;

-- name: MarkInterMerchantTransferReceived :one
UPDATE inventory.inter_merchant_transfer SET
    status = 'received', received_at = now(),
    received_by = sqlc.arg('received_by')::uuid,
    received_on = sqlc.arg('received_on')::date,
    receive_temp_c = COALESCE(sqlc.narg('receive_temp_c')::numeric, receive_temp_c),
    to_location_id = COALESCE(sqlc.narg('to_location_id')::uuid, to_location_id),
    updated_by = sqlc.arg('received_by')::uuid
WHERE id = sqlc.arg('transfer_id')::uuid AND status = 'sent'
RETURNING *;

-- Kolom pengiriman (000134): body send opsional — narg NULL = pertahankan
-- nilai lama (COALESCE), terisi = timpa.
-- name: MarkInterMerchantTransferSent :one
UPDATE inventory.inter_merchant_transfer SET
    status = 'sent', sent_at = now(),
    sent_by = sqlc.arg('sent_by')::uuid,
    updated_by = sqlc.arg('sent_by')::uuid,
    carrier_name   = COALESCE(sqlc.narg('carrier_name')::text, carrier_name),
    carrier_ref    = COALESCE(sqlc.narg('carrier_ref')::text, carrier_ref),
    dispatch_temp_c = COALESCE(sqlc.narg('dispatch_temp_c')::numeric(4,1), dispatch_temp_c),
    from_address   = COALESCE(sqlc.narg('from_address')::text, from_address),
    from_phone     = COALESCE(sqlc.narg('from_phone')::text, from_phone),
    to_address     = COALESCE(sqlc.narg('to_address')::text, to_address),
    to_phone       = COALESCE(sqlc.narg('to_phone')::text, to_phone)
WHERE id = sqlc.arg('transfer_id')::uuid AND status = 'draft'
RETURNING *;

-- E2 PATCH /inter-merchant-transfers/:id/shipping (000134): field pengiriman
-- diizinkan pada status draft ATAU sent (selain itu handler → 409). Nilai
-- narg NULL = pertahankan.
-- name: UpdateInterMerchantTransferShipping :one
UPDATE inventory.inter_merchant_transfer SET
    carrier_name   = COALESCE(sqlc.narg('carrier_name')::text, carrier_name),
    carrier_ref    = COALESCE(sqlc.narg('carrier_ref')::text, carrier_ref),
    dispatch_temp_c = COALESCE(sqlc.narg('dispatch_temp_c')::numeric(4,1), dispatch_temp_c),
    from_address   = COALESCE(sqlc.narg('from_address')::text, from_address),
    from_phone     = COALESCE(sqlc.narg('from_phone')::text, from_phone),
    to_address     = COALESCE(sqlc.narg('to_address')::text, to_address),
    to_phone       = COALESCE(sqlc.narg('to_phone')::text, to_phone),
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('transfer_id')::uuid AND status IN ('draft', 'sent')
RETURNING *;

-- dispatch_temp_c hanya sah bila ada baris cold-chain (storage_temp <> 'room',
-- spec §T D-E E1): EXISTS di sisi SQL agar handler tidak query per baris.
-- name: InterMerchantTransferHasColdChain :one
SELECT EXISTS(
    SELECT 1
    FROM inventory.inter_merchant_transfer_line l
    JOIN inventory.item i ON i.id = l.item_id
    WHERE l.inter_transfer_id = sqlc.arg('transfer_id')::uuid
      AND i.storage_temp <> 'room'
)::bool AS has_cold_chain;

-- Nama lengkap pembuat kirim (D-F): COALESCE(person.full_name, username),
-- pola GetGoodsReceiptCompliance stock.sql.
-- name: GetUserFullName :one
SELECT COALESCE(p.full_name, u.username, '')::text AS full_name
FROM core.app_user u
LEFT JOIN core.person p ON p.id = u.person_id
WHERE u.id = sqlc.arg('user_id')::uuid;

-- Jumlah lampiran dokumen IMT (D-F; core.media_link — 0 sebelum plan-02 Task 6).
-- name: CountInterMerchantTransferAttachments :one
SELECT count(*)::bigint FROM core.media_link
WHERE owner_table = 'inter_merchant_transfer'
  AND owner_id = sqlc.arg('owner_id')::uuid
  AND purpose = 'document'
  AND deleted_at IS NULL;

-- Detail per baris untuk DETAIL IMT (D-F): nama barang, bets, ED, satuan
-- dasar, kelas & penyimpanan (join inventory.item/lot/unit).
-- name: ListInterMerchantTransferLineDetails :many
SELECT l.id, l.base_qty, l.serial_nos,
       i.name AS item_name, i.drug_class, i.storage_temp,
       lot.batch_no, lot.expiry_date,
       u.name AS unit_name
FROM inventory.inter_merchant_transfer_line l
JOIN inventory.item i ON i.id = l.item_id
JOIN inventory.lot lot ON lot.id = l.lot_id
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
WHERE l.inter_transfer_id = sqlc.arg('transfer_id')::uuid
ORDER BY l.created_at, l.id;

-- name: DeleteInterMerchantTransferDraft :execrows
DELETE FROM inventory.inter_merchant_transfer
WHERE id = sqlc.arg('id')::uuid AND status = 'draft';

-- HPP pengirim dihitung ulang saat kirim (bukan saat create draf).
-- name: UpdateInterMerchantTransferLineCost :exec
UPDATE inventory.inter_merchant_transfer_line SET unit_cost = sqlc.arg('unit_cost')
WHERE id = sqlc.arg('line_id')::uuid;

-- name: MarkInterMerchantTransferCancelled :one
UPDATE inventory.inter_merchant_transfer SET
    status = 'cancelled', updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('transfer_id')::uuid AND status = 'sent'
RETURNING *;

-- name: CountInterMerchantTransfersSince :one
SELECT COUNT(*) FROM inventory.inter_merchant_transfer
WHERE company_id = $1 AND created_at >= $2;

-- §5.2 #3 lot recall report (company-wide; the handler re-pins
-- app.current_merchant_id per merchant because stock_balance / stock_move RLS
-- pin rows to the session merchant).

-- All non-empty balances of one lot across the company. id is an internal
-- dedup key (the handler re-pins app.current_merchant_id per merchant; on
-- connections where RLS is not enforced the loop would double-count).
-- name: ListRecallBalances :many
SELECT b.id, b.merchant_id, m.name AS merchant_name, b.location_id,
       loc.name AS location_name, b.status, b.quantity
FROM inventory.stock_balance b
JOIN core.merchant m ON m.id = b.merchant_id
JOIN core.location loc ON loc.id = b.location_id
WHERE b.company_id = $1 AND b.lot_id = $2 AND b.quantity > 0
ORDER BY m.name, loc.name, b.status, b.id;

-- Latest 500 issue moves of one lot across the company. patient_name is only
-- filled when the move references an admission; NULL otherwise. id is an
-- internal dedup key (see ListRecallBalances).
-- name: ListRecallUsages :many
SELECT mv.id, mv.created_at AS moved_at, m.name AS merchant_name,
       loc.name AS location_name, mv.move_type, mv.quantity,
       COALESCE(p.full_name, u.username, '')::text AS created_by_name,
       COALESCE(CASE WHEN mv.ref_type = 'admission' THEN per.full_name END, '')::text AS patient_name
FROM inventory.stock_move mv
JOIN core.merchant m ON m.id = mv.merchant_id
JOIN core.location loc ON loc.id = mv.location_id
LEFT JOIN core.app_user u ON u.id = mv.created_by
LEFT JOIN core.person p ON p.id = u.person_id
LEFT JOIN operations.admission ad ON mv.ref_type = 'admission' AND ad.id = mv.ref_id
LEFT JOIN core.person per ON per.id = ad.person_id
WHERE mv.company_id = $1 AND mv.lot_id = $2 AND mv.move_type = 'issue'
ORDER BY mv.created_at DESC, mv.id DESC
LIMIT 500;

-- §5.2 #5 stock on hand filtered to one required balance status.
-- name: ListStockOnHandByStatus :many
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
WHERE b.merchant_id = $1 AND b.quantity > 0 AND b.status = sqlc.arg('status')::text
  AND (sqlc.narg('location_id')::uuid IS NULL OR b.location_id = sqlc.narg('location_id'))
  AND (sqlc.narg('item_id')::uuid IS NULL OR b.item_id = sqlc.narg('item_id'))
  AND (sqlc.narg('q')::text IS NULL OR i.code ILIKE '%' || sqlc.narg('q') || '%' OR i.name ILIKE '%' || sqlc.narg('q') || '%')
ORDER BY b.location_id, i.code, l.batch_no, b.id;

-- §gudang P1a Task 4 (plan 2026-12-05-gudang-p1a-api-list-stok): paged
-- supplier returns / destructions / inter-merchant transfers for the
-- dual-shape envelope (legacy queries above stay untouched). `source` filters
-- documents that HAVE at least one line with that source (EXISTS, kontrak).

-- Paged supplier returns — legacy filters (merchant) plus status, q
-- (return_no) and source (EXISTS on return lines). Kolom mockup V10
-- (2026-12-05-gudang-menu-review-shot-v12b): Baris = jumlah baris retur,
-- Nilai = SUM(base_qty * unit_cost) (cast ::numeric agar sqlc → pgtype.Numeric,
-- bukan interface{}).
-- name: ListSupplierReturnsPaged :many
SELECT r.*,
       s.name AS supplier_name,
       (SELECT COUNT(*)::int FROM inventory.supplier_return_line rl
        WHERE rl.return_id = r.id) AS line_count,
       (SELECT COALESCE(SUM(rl.base_qty * rl.unit_cost), 0)::numeric
        FROM inventory.supplier_return_line rl
        WHERE rl.return_id = r.id) AS total_value
FROM inventory.supplier_return r
JOIN core.supplier s ON s.id = r.supplier_id
WHERE r.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR r.status = sqlc.narg('status'))
  AND (sqlc.narg('q')::text IS NULL
       OR COALESCE(r.return_no, '') ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('source')::text IS NULL OR EXISTS (
        SELECT 1 FROM inventory.supplier_return_line rl
        WHERE rl.return_id = r.id AND rl.source = sqlc.narg('source')))
ORDER BY r.created_at DESC, r.id DESC
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered supplier-return count (identical filters to the paged list —
-- filter built once, reused by list + count).
-- name: CountSupplierReturns :one
SELECT COUNT(*)::bigint
FROM inventory.supplier_return r
WHERE r.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR r.status = sqlc.narg('status'))
  AND (sqlc.narg('q')::text IS NULL
       OR COALESCE(r.return_no, '') ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('source')::text IS NULL OR EXISTS (
        SELECT 1 FROM inventory.supplier_return_line rl
        WHERE rl.return_id = r.id AND rl.source = sqlc.narg('source')));

-- Paged destructions — legacy filters plus status, q (destruction_no) and
-- source (EXISTS on destruction lines). Kolom mockup V11
-- (2026-12-05-gudang-menu-review-shot-v12b :7690): Item · Lot = baris PERTAMA
-- (nama item + bets + ED, LATERAL urut created_at), Qty = base_qty baris
-- pertama + kode satuan dasar, agregat line_count (cast ::numeric agar sqlc
-- → pgtype.Numeric).
-- name: ListDestructionsPaged :many
SELECT d.*,
       (SELECT COUNT(*)::int FROM inventory.destruction_line dl
        WHERE dl.destruction_id = d.id) AS line_count,
       fl.item_name AS first_item_name,
       fl.batch_no AS first_batch_no,
       fl.expiry_date AS first_expiry_date,
       fl.base_qty AS first_base_qty,
       fl.unit_code AS first_unit_code
FROM inventory.destruction d
LEFT JOIN LATERAL (
  SELECT dl.base_qty, i.name AS item_name, lb.batch_no, lb.expiry_date,
         u.code AS unit_code
  FROM inventory.destruction_line dl
  JOIN inventory.item i ON i.id = dl.item_id
  JOIN inventory.lot lb ON lb.id = dl.lot_id
  LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
  WHERE dl.destruction_id = d.id
  ORDER BY dl.created_at, dl.id
  LIMIT 1
) fl ON true
WHERE d.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR d.status = sqlc.narg('status'))
  AND (sqlc.narg('q')::text IS NULL
       OR COALESCE(d.destruction_no, '') ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('source')::text IS NULL OR EXISTS (
        SELECT 1 FROM inventory.destruction_line dl
        WHERE dl.destruction_id = d.id AND dl.source = sqlc.narg('source')))
ORDER BY d.created_at DESC, d.id DESC
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered destruction count (identical filters to the paged list).
-- name: CountDestructions :one
SELECT COUNT(*)::bigint
FROM inventory.destruction d
WHERE d.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR d.status = sqlc.narg('status'))
  AND (sqlc.narg('q')::text IS NULL
       OR COALESCE(d.destruction_no, '') ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('source')::text IS NULL OR EXISTS (
        SELECT 1 FROM inventory.destruction_line dl
        WHERE dl.destruction_id = d.id AND dl.source = sqlc.narg('source')));

-- Paged inter-merchant transfers — legacy filters (company) plus status and
-- q (imt_no). Kolom mockup V10b (2026-12-05-gudang-menu-review-shot-v12b):
-- Asal → Tujuan (nama merchant), Pengirim/Waktu kirim/Diterima (nama user +
-- sent_at), Item = line_count (cast ::numeric pada agregat).
-- name: ListInterMerchantTransfersPaged :many
SELECT t.*,
       fm.name AS from_merchant_name,
       tm.name AS to_merchant_name,
       COALESCE(ps.full_name, us.username, '')::text AS sent_by_name,
       COALESCE(pr.full_name, ur.username, '')::text AS received_by_name,
       (SELECT COUNT(*)::int FROM inventory.inter_merchant_transfer_line tl
        WHERE tl.inter_transfer_id = t.id) AS line_count
FROM inventory.inter_merchant_transfer t
JOIN core.merchant fm ON fm.id = t.from_merchant_id
JOIN core.merchant tm ON tm.id = t.to_merchant_id
LEFT JOIN core.app_user us ON us.id = t.sent_by
LEFT JOIN core.person ps ON ps.id = us.person_id
LEFT JOIN core.app_user ur ON ur.id = t.received_by
LEFT JOIN core.person pr ON pr.id = ur.person_id
WHERE t.company_id = sqlc.arg('company_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR t.status = sqlc.narg('status'))
  AND (sqlc.narg('q')::text IS NULL
       OR COALESCE(t.imt_no, '') ILIKE '%' || sqlc.narg('q') || '%')
ORDER BY t.sent_at DESC, t.id DESC
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered inter-merchant-transfer count (identical filters).
-- name: CountInterMerchantTransfers :one
SELECT COUNT(*)::bigint
FROM inventory.inter_merchant_transfer t
WHERE t.company_id = sqlc.arg('company_id')::uuid
  AND (sqlc.narg('status')::text IS NULL OR t.status = sqlc.narg('status'))
  AND (sqlc.narg('q')::text IS NULL
       OR COALESCE(t.imt_no, '') ILIKE '%' || sqlc.narg('q') || '%');
