-- Bukti serah terima bertanda tangan digital (000134, spec
-- 2026-12-10-inventory-dokumen-bukti §T D-A / R-02).

-- name: InsertHandoverProof :one
INSERT INTO inventory.handover_proof
  (company_id, merchant_id, owner_type, owner_id, doc_no, receiver_name, receiver_user_id, signature, signed_at, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), $9)
RETURNING *;

-- name: GetHandoverProofByOwner :one
SELECT * FROM inventory.handover_proof WHERE owner_type = $1 AND owner_id = $2;

-- name: CountHandoverProofsSince :one
-- HANYA bukti bernomor SBBK (request bahan + mutasi); IMT memakai imt_no.
SELECT count(*) FROM inventory.handover_proof
WHERE merchant_id = $1 AND created_at >= $2 AND owner_type <> 'inter_merchant_transfer';
