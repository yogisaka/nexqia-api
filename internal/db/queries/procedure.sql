-- clinical.procedure_taken core handlers (plan
-- 2026-12-03-cppt-tindakan-consent-api Task 2, spec §5.2–§5.4).
-- Material/finding/photo extra routes live in Task 3.

-- Consent gate (plan literal 1:1).
-- name: ProcedureHasSignedConsent :one
SELECT EXISTS (
  SELECT 1 FROM clinical_form.form_instance f
  WHERE f.procedure_taken_id = $1 AND f.status = 'signed'
    AND f.form_type LIKE 'consent_%' AND f.deleted_at IS NULL
) AS has;

-- consent_status derivation (none|draft|signed, spec §5.4).
-- name: ProcedureHasAnyConsent :one
SELECT EXISTS (
  SELECT 1 FROM clinical_form.form_instance f
  WHERE f.procedure_taken_id = $1 AND f.deleted_at IS NULL
    AND f.form_type LIKE 'consent_%'
) AS has;

-- name: ListProcedureConsentStatuses :many
SELECT f.procedure_taken_id,
       bool_or(f.status = 'signed') AS has_signed,
       count(*) > 0 AS has_any
FROM clinical_form.form_instance f
WHERE f.procedure_taken_id = ANY($1::uuid[]) AND f.deleted_at IS NULL
  AND f.form_type LIKE 'consent_%'
GROUP BY f.procedure_taken_id;

-- Read-model exec rows (spec §5.4): all statuses, order created_at DESC.
-- name: ListProceduresByAdmission :many
SELECT p.*, si.name AS service_item_name, si.requires_consent,
       pc.code AS concept_code, pc.display AS concept_display
FROM clinical.procedure_taken p
JOIN core.service_item si ON si.id = p.service_item_id
LEFT JOIN terminology.concept pc ON pc.id = p.procedure_concept_id
WHERE p.admission_id = $1 AND p.deleted_at IS NULL
ORDER BY p.created_at DESC;

-- name: GetProcedureTaken :one
SELECT * FROM clinical.procedure_taken WHERE id = $1 AND deleted_at IS NULL;

-- FOR UPDATE so a concurrent transition cannot slip between check and write.
-- name: GetProcedureTakenForUpdate :one
SELECT * FROM clinical.procedure_taken WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE;

-- name: CreateProcedureTaken :one
INSERT INTO clinical.procedure_taken (
    company_id, merchant_id, admission_id, service_item_id,
    procedure_concept_id, requested_by, requested_at, cito, note,
    tarif_snapshot, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $6)
RETURNING *;

-- requested → in_progress (spec §5.2).
-- name: StartProcedureTaken :one
UPDATE clinical.procedure_taken
SET status = 'in_progress', performed_by = $2,
    started_at = COALESCE($3, now())
WHERE id = $1
RETURNING *;

-- in_progress → performed (result_note required, checked in handler).
-- name: CompleteProcedureTaken :one
UPDATE clinical.procedure_taken
SET status = 'performed', performed_at = COALESCE($2, now()), result_note = $3
WHERE id = $1
RETURNING *;

-- requested → cancelled (cancel_reason required, checked in handler).
-- name: CancelProcedureTaken :one
UPDATE clinical.procedure_taken
SET status = 'cancelled', cancel_reason = $2
WHERE id = $1
RETURNING *;

-- requested → in_progress via emergency override (spec §5.2 last row):
-- override fields + post_info + performed_by/at in one write.
-- name: EmergencyOverrideProcedureTaken :one
UPDATE clinical.procedure_taken
SET status = 'in_progress',
    performed_by = $2,
    started_at = COALESCE($3, now()),
    emergency_override_reason = $4,
    emergency_override_by = $2,
    emergency_override_at = now(),
    post_info_at = $5,
    post_info_by = $6
WHERE id = $1
RETURNING *;

-- PATCH result_note: append revision {at,by,prev,next} (FR-TC-09).
-- name: PatchProcedureResultNote :one
UPDATE clinical.procedure_taken
SET result_note = $2,
    result_note_revisions = result_note_revisions || sqlc.arg('result_note_revisions')::jsonb
WHERE id = $1
RETURNING *;

-- PATCH post info (only when emergency_override_at IS NOT NULL, handler-checked).
-- name: PatchProcedurePostInfo :one
UPDATE clinical.procedure_taken
SET post_info_at = $2, post_info_by = $3
WHERE id = $1
RETURNING *;

-- ── List enrichment (batched, anti-N+1) ──────────────────────────────────

-- name: ListMaterialsByProcedureIDs :many
SELECT m.*, i.name AS item_name, u.code AS unit_code, l.name AS location_name,
       (m.qty_base * COALESCE(m.unit_cost, 0))::text AS line_total
FROM clinical.material_used m
JOIN inventory.item i ON i.id = m.item_id
LEFT JOIN inventory.item_unit iu ON iu.id = m.item_unit_id
LEFT JOIN inventory.unit u ON u.id = iu.unit_id
LEFT JOIN core.location l ON l.id = m.location_id
WHERE m.procedure_taken_id = ANY($1::uuid[]) AND m.deleted_at IS NULL
ORDER BY m.created_at, m.id;

-- name: ListFindingsByProcedureIDs :many
SELECT * FROM clinical.procedure_finding
WHERE procedure_taken_id = ANY($1::uuid[]) AND deleted_at IS NULL
ORDER BY created_at, id;

-- photos = core.media_link owner procedure_taken purpose procedure_photo.
-- name: ListProcedurePhotos :many
SELECT ml.owner_id, ml.media_id, m.storage_key
FROM core.media_link ml
JOIN core.media m ON m.id = ml.media_id
WHERE ml.owner_table = 'procedure_taken'
  AND ml.purpose = 'procedure_photo'
  AND ml.owner_id = ANY($1::uuid[])
  AND ml.deleted_at IS NULL AND m.deleted_at IS NULL
ORDER BY ml.created_at, ml.id;

-- Concept code/display for the ProcedureDTO service_item block.
-- name: GetConceptCodeDisplay :one
SELECT code, display FROM terminology.concept WHERE id = $1;

-- ── Task 3: material (BHP), finding, foto, timeline ───────────────────────

-- name: CreateMaterialUsed :one
INSERT INTO clinical.material_used (
    company_id, merchant_id, procedure_taken_id, item_id, item_unit_id,
    qty_base, qty_input, allocations, location_id, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, sqlc.arg('allocations')::jsonb, $8, $9)
RETURNING *;

-- unit_cost = weighted average over the FEFO allocations; allocations snapshot.
-- name: UpdateMaterialUsedCost :one
UPDATE clinical.material_used SET unit_cost = $2, allocations = sqlc.arg('allocations')::jsonb
WHERE id = $1
RETURNING *;

-- FOR UPDATE so a concurrent delete cannot double-reverse.
-- name: GetMaterialUsedForUpdate :one
SELECT * FROM clinical.material_used WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE;

-- name: SoftDeleteMaterialUsed :exec
UPDATE clinical.material_used SET deleted_at = now() WHERE id = $1;

-- Original issue moves of one material_used row (delete = reversal per
-- allocation; matched by lot/source — stock_move has no supplier dimension,
-- it lives on stock_balance).
-- name: ListStockMovesByRef :many
SELECT id, lot_id, source, status, quantity, unit_cost
FROM inventory.stock_move
WHERE ref_type = $1 AND ref_id = $2
ORDER BY created_at, id;

-- name: CreateProcedureFinding :one
INSERT INTO clinical.procedure_finding (
    company_id, merchant_id, procedure_taken_id, is_template, finding_text,
    created_by)
VALUES ($1, $2, $3, false, $4, $5)
RETURNING *;

-- name: ListProcedureFindings :many
SELECT * FROM clinical.procedure_finding
WHERE procedure_taken_id = $1 AND deleted_at IS NULL
ORDER BY created_at, id;

-- Timeline loop (plan kontrak): one row per non-deleted procedure of the
-- admission, chronological by requested_at.
-- name: ListProcedureTimeline :many
SELECT id, status, cito, requested_at, started_at, performed_at,
       service_item_id, procedure_concept_id
FROM clinical.procedure_taken
WHERE admission_id = $1 AND deleted_at IS NULL
ORDER BY requested_at;
