-- internal/db/queries/material_request.sql
-- inventory.material_request + _line (migration 000117, spec
-- 2026-12-04-cppt-tindakan-revisi-design §4.3): requests bahan tindakan
-- otomatis dari kit + notifikasi gudang.

-- name: CreateMaterialRequest :one
INSERT INTO inventory.material_request
    (company_id, merchant_id, procedure_taken_id, admission_id,
     origin_location_id, target_location_id, requested_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: CreateMaterialRequestLine :one
INSERT INTO inventory.material_request_line
    (company_id, merchant_id, material_request_id, item_id, quantity, unit_id, kit_line_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetMaterialRequest :one
SELECT * FROM inventory.material_request WHERE id = $1;

-- name: ListMaterialRequestsByAdmission :many
SELECT * FROM inventory.material_request
WHERE admission_id = $1
ORDER BY requested_at DESC;

-- ListMaterialRequestsByMerchant — statuses null = semua status (status bisa
-- koma-ganda di handler); default urut requested_at naik (plan Task 4).
-- Kolom tampilan: nama pasien + no. RM (tanpa data klinis lain), nama
-- prosedur + cito, nama lokasi asal/tujuan.
-- name: ListMaterialRequestsByMerchant :many
SELECT r.*,
       p.full_name       AS patient_name,
       p.medical_record_no AS patient_rm,
       si.name           AS procedure_name,
       pt.cito           AS cito,
       lo.name           AS origin_location_name,
       lt.name           AS target_location_name
FROM inventory.material_request r
JOIN operations.admission a ON a.id = r.admission_id
JOIN core.person p ON p.id = a.person_id
JOIN clinical.procedure_taken pt ON pt.id = r.procedure_taken_id
JOIN core.service_item si ON si.id = pt.service_item_id
JOIN core.location lo ON lo.id = r.origin_location_id
JOIN core.location lt ON lt.id = r.target_location_id
WHERE r.merchant_id = $1
  AND (sqlc.narg('statuses')::text[] IS NULL OR r.status = ANY(sqlc.narg('statuses')::text[]))
  AND (sqlc.narg('admission_id')::uuid IS NULL OR r.admission_id = sqlc.narg('admission_id')::uuid)
ORDER BY r.requested_at, r.id;

-- name: ListMaterialRequestLines :many
SELECT * FROM inventory.material_request_line
WHERE material_request_id = $1
ORDER BY created_at, id;

-- ListMaterialRequestLinesWithItem — lines with display names (plan Task 4
-- respons: item_name + unit_name per baris).
-- name: ListMaterialRequestLinesWithItem :many
SELECT rl.*, i.name AS item_name, u.name AS unit_name
FROM inventory.material_request_line rl
JOIN inventory.item i ON i.id = rl.item_id
JOIN inventory.item_unit iu ON iu.id = rl.unit_id
JOIN inventory.unit u ON u.id = iu.unit_id
WHERE rl.material_request_id = $1
ORDER BY rl.created_at, rl.id;

-- SetMaterialRequestNote — catatan request manual (kolom note diisi setelah
-- create karena helper Task 2 tidak membawa note).
-- name: SetMaterialRequestNote :execrows
UPDATE inventory.material_request SET note = sqlc.arg('note')::text
WHERE id = sqlc.arg('id')::uuid;

-- ListAvailableLotsFEFO — saldo available satu item di satu lokasi urut FEFO
-- (ED ASC NULLS LAST, lalu FIFO received_first_at, konsinyasi terakhir, id),
-- terkunci FOR UPDATE (spec §13 K9: alokasi BACA saldo tanpa menulis move;
-- applyStockMove memindahkan lot terpilih sesudahnya).
-- name: ListAvailableLotsFEFO :many
SELECT b.id, b.lot_id, b.source, b.supplier_id, b.quantity, b.received_first_at, l.expiry_date
FROM inventory.stock_balance b
JOIN inventory.lot l ON l.id = b.lot_id
WHERE b.merchant_id = $1 AND b.location_id = $2 AND b.item_id = $3
  AND b.status = 'available' AND b.quantity > 0
  AND NOT l.is_recalled
ORDER BY l.expiry_date ASC NULLS LAST, b.received_first_at ASC NULLS LAST,
         (b.source = 'consignment') ASC, b.id
FOR UPDATE OF b;

-- UpdateMaterialRequestStatus — one guarded transition: only applies when the
-- current status still equals expected_status; actor columns are filled by
-- the transition the caller performs (NULL narg = kolom tidak diubah).
-- name: UpdateMaterialRequestStatus :one
UPDATE inventory.material_request SET
    status = sqlc.arg('status')::text,
    prepared_by  = COALESCE(sqlc.narg('prepared_by')::uuid,  prepared_by),
    prepared_at  = COALESCE(sqlc.narg('prepared_at')::timestamptz, prepared_at),
    issued_by    = COALESCE(sqlc.narg('issued_by')::uuid,    issued_by),
    issued_at    = COALESCE(sqlc.narg('issued_at')::timestamptz, issued_at),
    received_by  = COALESCE(sqlc.narg('received_by')::uuid,  received_by),
    received_at  = COALESCE(sqlc.narg('received_at')::timestamptz, received_at),
    cancelled_by = COALESCE(sqlc.narg('cancelled_by')::uuid, cancelled_by),
    cancelled_at = COALESCE(sqlc.narg('cancelled_at')::timestamptz, cancelled_at),
    cancelled_reason = COALESCE(sqlc.narg('cancelled_reason')::text, cancelled_reason),
    note = COALESCE(sqlc.narg('note')::text, note)
WHERE id = sqlc.arg('id')::uuid
  AND status = sqlc.arg('expected_status')::text
RETURNING *;

-- ListActiveMaterialRequestsByProcedure — requests an order-cancel cascade
-- may still cancel (requested/preparing/ready).
-- name: ListActiveMaterialRequestsByProcedure :many
SELECT * FROM inventory.material_request
WHERE procedure_taken_id = $1
  AND status IN ('requested', 'preparing', 'ready')
ORDER BY requested_at;

-- §4.1 dual-shape paged list (plan 2026-12-05-gudang-p1b Task 3): the
-- filters below apply ONLY to the ?limit/offset form — the legacy
-- ListMaterialRequestsByMerchant stays untouched (it already honours the
-- comma status list). NULL limit means unlimited; NULL offset means 0.
-- `unit_location_id` = requesting unit (target_location_id); `q` matches the
-- patient name / medical record no / procedure name.
-- name: ListMaterialRequestsByMerchantPaged :many
SELECT r.*,
       p.full_name       AS patient_name,
       p.medical_record_no AS patient_rm,
       si.name           AS procedure_name,
       pt.cito           AS cito,
       lo.name           AS origin_location_name,
       lt.name           AS target_location_name
FROM inventory.material_request r
JOIN operations.admission a ON a.id = r.admission_id
JOIN core.person p ON p.id = a.person_id
JOIN clinical.procedure_taken pt ON pt.id = r.procedure_taken_id
JOIN core.service_item si ON si.id = pt.service_item_id
JOIN core.location lo ON lo.id = r.origin_location_id
JOIN core.location lt ON lt.id = r.target_location_id
WHERE r.merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(status)::text IS NULL OR r.status = sqlc.narg(status))
  AND (sqlc.narg(unit_location_id)::uuid IS NULL OR r.target_location_id = sqlc.narg(unit_location_id)::uuid)
  AND (sqlc.narg(q)::text IS NULL OR p.full_name ILIKE '%' || sqlc.narg(q)::text || '%'
       OR p.medical_record_no ILIKE '%' || sqlc.narg(q)::text || '%'
       OR si.name ILIKE '%' || sqlc.narg(q)::text || '%')
ORDER BY r.requested_at, r.id
LIMIT sqlc.narg(row_limit)::integer OFFSET sqlc.narg(row_offset)::integer;

-- CountMaterialRequestsByMerchant — total = filtered row count (paged form).
-- name: CountMaterialRequestsByMerchant :one
SELECT COUNT(*) FROM inventory.material_request r
JOIN operations.admission a ON a.id = r.admission_id
JOIN core.person p ON p.id = a.person_id
JOIN clinical.procedure_taken pt ON pt.id = r.procedure_taken_id
JOIN core.service_item si ON si.id = pt.service_item_id
WHERE r.merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(status)::text IS NULL OR r.status = sqlc.narg(status))
  AND (sqlc.narg(unit_location_id)::uuid IS NULL OR r.target_location_id = sqlc.narg(unit_location_id)::uuid)
  AND (sqlc.narg(q)::text IS NULL OR p.full_name ILIKE '%' || sqlc.narg(q)::text || '%'
       OR p.medical_record_no ILIKE '%' || sqlc.narg(q)::text || '%'
       OR si.name ILIKE '%' || sqlc.narg(q)::text || '%');

-- CountMaterialRequestsByStatus — meta.counts: ONE query returning the count
-- of EVERY status value of the table CHECK (migration 000117:65-66: requested,
-- preparing, ready, issued, received, cancelled, returned). Follows the q and
-- unit_location_id filters but NOT the active status filter (counter stays
-- stable while a chip filters the rows).
-- name: CountMaterialRequestsByStatus :one
SELECT
  COUNT(*) FILTER (WHERE r.status = 'requested')  AS requested,
  COUNT(*) FILTER (WHERE r.status = 'preparing')  AS preparing,
  COUNT(*) FILTER (WHERE r.status = 'ready')      AS ready,
  COUNT(*) FILTER (WHERE r.status = 'issued')     AS issued,
  COUNT(*) FILTER (WHERE r.status = 'received')   AS received,
  COUNT(*) FILTER (WHERE r.status = 'cancelled')  AS cancelled,
  COUNT(*) FILTER (WHERE r.status = 'returned')   AS returned
FROM inventory.material_request r
JOIN operations.admission a ON a.id = r.admission_id
JOIN core.person p ON p.id = a.person_id
JOIN clinical.procedure_taken pt ON pt.id = r.procedure_taken_id
JOIN core.service_item si ON si.id = pt.service_item_id
WHERE r.merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(unit_location_id)::uuid IS NULL OR r.target_location_id = sqlc.narg(unit_location_id)::uuid)
  AND (sqlc.narg(q)::text IS NULL OR p.full_name ILIKE '%' || sqlc.narg(q)::text || '%'
       OR p.medical_record_no ILIKE '%' || sqlc.narg(q)::text || '%'
       OR si.name ILIKE '%' || sqlc.narg(q)::text || '%');

-- ListIssuedLotsByRef — lot yang diserahkan saat issue (plan-02 Task 1, D-E
-- E4): baris stock_move transfer_out beraf material_request, join lot + item
-- + satuan dasar item (inventory.item hanya menyimpan base_unit_id; nama
-- satuan = inventory.unit.code, migrasi 000067:60/68).
-- name: ListIssuedLotsByRef :many
SELECT sm.item_id, i.name AS item_name, l.batch_no, l.expiry_date,
       u.code AS unit_name, sm.quantity, i.drug_class
FROM inventory.stock_move sm
JOIN inventory.lot l ON l.id = sm.lot_id
JOIN inventory.item i ON i.id = sm.item_id
LEFT JOIN inventory.unit u ON u.id = i.base_unit_id
WHERE sm.merchant_id = $1 AND sm.ref_type = 'material_request'
  AND sm.ref_id = $2 AND sm.move_type = 'transfer_out'
ORDER BY sm.created_at, sm.id;

-- MarkNotificationReadByReference — mark the gudang notification(s) of one
-- business reference as read.
-- name: MarkNotificationReadByReference :execrows
UPDATE core.notification SET is_read = true
WHERE reference_table = $1 AND reference_id = $2 AND NOT is_read;
