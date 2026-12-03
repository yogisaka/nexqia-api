-- internal/db/queries/clinical_form.sql
-- CPPT Fase 1 (spec 2026-10-21-cppt-rajal-fase1-design §4, §6-§8):
-- clinical_form templates/instances, visit diagnoses, nutrition orders.

-- name: ListClinicalFormTemplates :many
SELECT f.id, t.id AS template_id, f.form_type, f.category, f.sections,
       t.code, t.name, t.scope, t.version
FROM core.template_clinical_form f
JOIN core.template t ON t.id = f.template_id
WHERE t.kind = 'clinical_form' AND t.is_active
  AND (t.company_id IS NULL OR t.company_id = $1)
  AND (t.merchant_id IS NULL OR t.merchant_id = $2)
ORDER BY t.code, f.form_type;

-- procedure_taken_id: pengait consent ↔ prosedur (migration 000116 blok E,
-- plan 2026-12-03-cppt-tindakan-consent-api Task 4).
-- name: CreateClinicalFormInstance :one
INSERT INTO clinical_form.form_instance
    (company_id, merchant_id, admission_id, form_type, template_id, template_version,
     form_data, filled_by, addendum_to_id, addendum_reason, procedure_taken_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING *;

-- name: GetClinicalFormInstance :one
SELECT id, company_id, merchant_id, admission_id, form_type, template_id,
       template_version, form_data, status, filled_by, filled_at, signed_by,
       signed_at, signature_hash, counter_signed_by, counter_signed_at,
       addendum_to_id, addendum_reason, created_at, updated_at, deleted_at,
       deleted_by, row_version, procedure_taken_id
FROM clinical_form.form_instance
WHERE id = $1 AND deleted_at IS NULL;

-- name: GetClinicalFormInstanceForUpdate :one
SELECT id, company_id, merchant_id, admission_id, form_type, template_id,
       template_version, form_data, status, filled_by, filled_at, signed_by,
       signed_at, signature_hash, counter_signed_by, counter_signed_at,
       addendum_to_id, addendum_reason, created_at, updated_at, deleted_at,
       deleted_by, row_version, procedure_taken_id
FROM clinical_form.form_instance
WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE;

-- Filter form_type_prefix (opsional, Task 4): mis. 'consent_' untuk rail
-- Consent. Prefix kosong = tanpa filter.
-- name: ListClinicalFormInstancesByAdmission :many
SELECT id, company_id, merchant_id, admission_id, form_type, template_id,
       template_version, form_data, status, filled_by, filled_at, signed_by,
       signed_at, signature_hash, counter_signed_by, counter_signed_at,
       addendum_to_id, addendum_reason, created_at, updated_at, deleted_at,
       deleted_by, row_version
FROM clinical_form.form_instance
WHERE admission_id = $1 AND ($2 OR deleted_at IS NULL)
  AND ($3::text = '' OR form_type LIKE $3::text || '%')
ORDER BY filled_at, id;

-- Nama + kode prosedur untuk print-payload consent (Task 4, spec §6):
-- name = service_item, code = concept (pola ListProceduresByAdmission).
-- name: GetProcedurePrintInfo :one
SELECT si.name AS procedure_name, pc.code AS procedure_code
FROM clinical.procedure_taken p
JOIN core.service_item si ON si.id = p.service_item_id
LEFT JOIN terminology.concept pc ON pc.id = p.procedure_concept_id
WHERE p.id = $1;

-- name: UpdateClinicalFormInstanceDraft :one
UPDATE clinical_form.form_instance
SET form_data = $2
WHERE id = $1 AND status = 'draft' AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteClinicalFormInstance :one
UPDATE clinical_form.form_instance
SET deleted_at = now(), deleted_by = $2
WHERE id = $1 AND status = 'draft' AND deleted_at IS NULL
RETURNING id;

-- name: SignClinicalFormInstance :one
UPDATE clinical_form.form_instance
SET status = 'signed', signed_by = $2, signed_at = $3, signature_hash = $4
WHERE id = $1 AND status = 'draft' AND deleted_at IS NULL
RETURNING *;

-- name: CountersignClinicalFormInstance :one
UPDATE clinical_form.form_instance
SET counter_signed_by = $2, counter_signed_at = $3
WHERE id = $1 AND status = 'signed' AND counter_signed_at IS NULL AND deleted_at IS NULL
RETURNING *;

-- name: ListClinicalFormAddendums :many
SELECT id, company_id, merchant_id, admission_id, form_type, template_id,
       template_version, form_data, status, filled_by, filled_at, signed_by,
       signed_at, signature_hash, counter_signed_by, counter_signed_at,
       addendum_to_id, addendum_reason, created_at, updated_at, deleted_at,
       deleted_by, row_version
FROM clinical_form.form_instance
WHERE addendum_to_id = $1 AND deleted_at IS NULL
ORDER BY filled_at, id;

-- name: CreateVisitDiagnosis :one
INSERT INTO clinical.diagnosis
    (company_id, merchant_id, admission_id, form_instance_id, dx_role, concept_id,
     primary_system, primary_code, primary_display,
     icd10_concept_id, icd10_code, icd10_display, icd10_source, icd10_map_set,
     icd10_chosen_by, icd10_chosen_at, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
RETURNING *;

-- name: ListAdmissionDiagnoses :many
SELECT id, company_id, merchant_id, admission_id, form_instance_id, dx_role,
       concept_id, primary_system, primary_code, primary_display,
       icd10_concept_id, icd10_code, icd10_display, icd10_source, icd10_map_set,
       icd10_chosen_by, icd10_chosen_at, created_at, created_by, row_version
FROM clinical.diagnosis
WHERE admission_id = $1
ORDER BY created_at, id;

-- name: CreateNutritionOrder :one
INSERT INTO clinical.nutrition_order
    (company_id, merchant_id, admission_id, ordering_physician_id, ordered_by,
     diet_type_id, texture, route, calorie_target, restriction_note, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING *;

-- name: ListNutritionOrdersByAdmission :many
SELECT id, company_id, merchant_id, admission_id, ordering_physician_id,
       ordered_by, diet_type_id, texture, route, calorie_target, restriction_note,
       status, started_at, ended_at, created_at, created_by, updated_at,
       updated_by, row_version
FROM clinical.nutrition_order
WHERE admission_id = $1
ORDER BY started_at DESC, id;

-- name: GetNutritionOrder :one
SELECT id, company_id, merchant_id, admission_id, ordering_physician_id,
       ordered_by, diet_type_id, texture, route, calorie_target, restriction_note,
       status, started_at, ended_at, created_at, created_by, updated_at,
       updated_by, row_version
FROM clinical.nutrition_order
WHERE id = $1;

-- name: UpdateNutritionOrder :one
UPDATE clinical.nutrition_order
SET ordering_physician_id = $2, diet_type_id = $3, texture = $4, route = $5,
    calorie_target = $6, restriction_note = $7, status = $8, ended_at = $9,
    updated_by = $10, row_version = row_version + 1
WHERE id = $1 AND row_version = $11
RETURNING *;

-- Katalog diet (Task 1 plan B, spec §9): per-merchant diet catalog.
-- name: ListActiveDietTypes :many
SELECT id, code, name, default_calorie, is_active
FROM core.diet_type
WHERE merchant_id = $1 AND is_active
ORDER BY code;

-- name: CreateDietType :one
INSERT INTO core.diet_type
    (company_id, merchant_id, code, name, default_calorie, created_by)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetDietType :one
SELECT id, company_id, merchant_id, code, name, default_calorie, is_active,
       row_version
FROM core.diet_type
WHERE id = $1;

-- Order list/view with diet join (GET responses carry diet_type_code/name).
-- name: GetNutritionOrderWithDiet :one
SELECT o.id, o.company_id, o.merchant_id, o.admission_id,
       o.ordering_physician_id, o.ordered_by, o.diet_type_id, o.texture,
       o.route, o.calorie_target, o.restriction_note, o.status, o.started_at,
       o.ended_at, o.created_at, o.created_by, o.updated_at, o.updated_by,
       o.row_version, d.code AS diet_type_code, d.name AS diet_type_name
FROM clinical.nutrition_order o
JOIN core.diet_type d ON d.id = o.diet_type_id
WHERE o.id = $1;

-- name: ListNutritionOrdersByAdmissionWithDiet :many
SELECT o.id, o.company_id, o.merchant_id, o.admission_id,
       o.ordering_physician_id, o.ordered_by, o.diet_type_id, o.texture,
       o.route, o.calorie_target, o.restriction_note, o.status, o.started_at,
       o.ended_at, o.created_at, o.created_by, o.updated_at, o.updated_by,
       o.row_version, d.code AS diet_type_code, d.name AS diet_type_name
FROM clinical.nutrition_order o
JOIN core.diet_type d ON d.id = o.diet_type_id
WHERE o.admission_id = $1
ORDER BY o.started_at DESC, o.id;

-- FOR UPDATE lock so a concurrent PATCH cannot slip between the checks and write.
-- name: GetNutritionOrderForUpdate :one
SELECT id, company_id, merchant_id, admission_id, ordering_physician_id,
       ordered_by, diet_type_id, texture, route, calorie_target,
       restriction_note, status, started_at, ended_at, created_at, created_by,
       updated_at, updated_by, row_version
FROM clinical.nutrition_order
WHERE id = $1
FOR UPDATE;

-- Template konten pribadi ("Jadikan template"; plan 2026-11-04-cppt-2a Task 3,
-- spec 2026-11-04-cppt-2a-soap-editor-design §7, migration 000091).
-- name: CreateContentTemplate :one
INSERT INTO clinical_form.content_template
    (company_id, merchant_id, owner_user_id, form_type, name, form_data)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, company_id, merchant_id, owner_user_id, form_type, name,
          form_data, created_at;

-- name: ListContentTemplatesByOwner :many
SELECT id, form_type, name, form_data, created_at
FROM clinical_form.content_template
WHERE owner_user_id = $1 AND form_type = $2
ORDER BY name;

-- name: GetContentTemplate :one
SELECT id, company_id, merchant_id, owner_user_id, form_type, name,
       form_data, created_at
FROM clinical_form.content_template
WHERE id = $1;

-- name: DeleteContentTemplate :one
DELETE FROM clinical_form.content_template
WHERE id = $1
RETURNING id;
