-- internal/db/queries/coldchain.sql
-- Cold chain queries (spec 2026-10-20-inventory-17b-procurement-special-cases
-- §7, migration 000083): opened containers with beyond-use dating (BUD), VVM
-- stage logs, vaccine fridges and their temperature logs. Reads and writes
-- stay inside the caller's request transaction (RLS app.current_merchant_id).

-- name: InsertOpenedContainer :one
INSERT INTO inventory.opened_container
    (company_id, merchant_id, item_id, lot_id, location_id, opened_at,
     reconstituted, bud_at, remaining_base_qty, status, note, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'open', $10, $11)
RETURNING *;

-- name: GetOpenedContainerByID :one
SELECT * FROM inventory.opened_container WHERE id = $1;

-- name: ListOpenedContainers :many
SELECT sqlc.embed(oc), i.name AS item_name, l.batch_no
FROM inventory.opened_container oc
JOIN inventory.item i ON i.id = oc.item_id
JOIN inventory.lot l ON l.id = oc.lot_id
WHERE oc.merchant_id = $1
  AND (sqlc.narg('status')::text IS NULL OR oc.status = sqlc.narg('status')::text)
ORDER BY oc.bud_at ASC;

-- name: DecrementOpenedContainer :one
UPDATE inventory.opened_container
SET remaining_base_qty = remaining_base_qty - sqlc.arg('qty')::numeric,
    updated_at = now(),
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('id')::uuid
RETURNING remaining_base_qty;

-- name: SetOpenedContainerStatus :one
UPDATE inventory.opened_container
SET status = sqlc.arg('status')::text,
    updated_at = now(),
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('id')::uuid
RETURNING *;

-- name: InsertVvmLog :one
INSERT INTO inventory.vvm_log
    (company_id, merchant_id, opened_container_id, checked_at, stage, checked_by)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: ListVvmLogs :many
SELECT v.* FROM inventory.vvm_log v
WHERE v.merchant_id = $1
  AND (sqlc.narg('lot_id')::uuid IS NULL OR v.opened_container_id IN (
      SELECT oc.id FROM inventory.opened_container oc WHERE oc.lot_id = sqlc.narg('lot_id')::uuid))
ORDER BY v.checked_at DESC
LIMIT sqlc.arg(row_limit)::integer OFFSET sqlc.arg(row_offset)::integer;

-- name: InsertFridge :one
INSERT INTO inventory.fridge
    (company_id, merchant_id, name, location_id, note, is_active, created_by,
     kind, temp_min, temp_max, validated_at)
VALUES ($1, $2, $3, sqlc.narg('location_id')::uuid, sqlc.narg('note')::text,
        COALESCE(sqlc.narg('is_active')::boolean, true), $4,
        sqlc.arg('kind')::text, sqlc.arg('temp_min')::numeric,
        sqlc.arg('temp_max')::numeric, sqlc.narg('validated_at')::date)
RETURNING *;

-- name: GetFridgeByID :one
SELECT * FROM inventory.fridge WHERE id = $1;

-- name: ListFridges :many
-- Compliance summary per device (plan 2026-12-06-gudang-p3b-api-kepatuhan T4d):
-- per-row limits, latest reading (LATERAL), today's morning/afternoon logs in
-- the merchant timezone, validation overdue vs fridge_validation_months.
SELECT f.*,
       loc.name AS location_name,
       last_log.logged_at AS last_logged_at,
       last_log.temperature AS last_temperature,
       EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
               WHERE m.fridge_id = f.id
                 AND m.logged_at >= sqlc.narg('day_start')::timestamptz
                 AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours') AS logged_morning,
       EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
               WHERE m.fridge_id = f.id
                 AND m.logged_at >= sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours'
                 AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '1 day') AS logged_afternoon,
       (f.validated_at IS NULL OR f.validated_at < sqlc.narg('overdue_cutoff')::date) AS validation_overdue
FROM inventory.fridge f
LEFT JOIN core.location loc ON loc.id = f.location_id
LEFT JOIN LATERAL (
    SELECT t.logged_at, t.temperature
    FROM inventory.fridge_temp_log t
    WHERE t.fridge_id = f.id
    ORDER BY t.logged_at DESC, t.id DESC
    LIMIT 1
) last_log ON true
WHERE f.merchant_id = sqlc.arg('merchant_id')::uuid
ORDER BY f.name, f.id;

-- Paged fridge list for the envelope mode (plan
-- 2026-12-05-gudang-p1a-api-list-stok Task 5): identical filters to the
-- legacy list, plus a name search; NULL limit/offset = unbounded.
-- name: ListFridgesPaged :many
SELECT f.*,
       loc.name AS location_name,
       last_log.logged_at AS last_logged_at,
       last_log.temperature AS last_temperature,
       EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
               WHERE m.fridge_id = f.id
                 AND m.logged_at >= sqlc.narg('day_start')::timestamptz
                 AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours') AS logged_morning,
       EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
               WHERE m.fridge_id = f.id
                 AND m.logged_at >= sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours'
                 AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '1 day') AS logged_afternoon,
       (f.validated_at IS NULL OR f.validated_at < sqlc.narg('overdue_cutoff')::date) AS validation_overdue
FROM inventory.fridge f
LEFT JOIN core.location loc ON loc.id = f.location_id
LEFT JOIN LATERAL (
    SELECT t.logged_at, t.temperature
    FROM inventory.fridge_temp_log t
    WHERE t.fridge_id = f.id
    ORDER BY t.logged_at DESC, t.id DESC
    LIMIT 1
) last_log ON true
WHERE f.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('q')::text IS NULL OR f.name ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('kind')::text IS NULL OR f.kind = sqlc.narg('kind')::text)
  AND (
      sqlc.narg('warning')::text IS NULL
      OR (sqlc.narg('warning')::text = 'out_range'
          AND last_log.temperature IS NOT NULL
          AND (last_log.temperature < f.temp_min OR last_log.temperature > f.temp_max))
      OR (sqlc.narg('warning')::text = 'unlogged_today'
          AND (NOT EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
                           WHERE m.fridge_id = f.id
                             AND m.logged_at >= sqlc.narg('day_start')::timestamptz
                             AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours')
               OR (NOT EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
                               WHERE m.fridge_id = f.id
                                 AND m.logged_at >= sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours'
                                 AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '1 day')
                   AND now() >= sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours')))
      OR (sqlc.narg('warning')::text = 'validation_overdue'
          AND (f.validated_at IS NULL OR f.validated_at < sqlc.narg('overdue_cutoff')::date))
      OR (sqlc.narg('warning')::text = 'any'
          AND (last_log.temperature IS NOT NULL
               AND (last_log.temperature < f.temp_min OR last_log.temperature > f.temp_max)
               OR NOT EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
                              WHERE m.fridge_id = f.id
                                AND m.logged_at >= sqlc.narg('day_start')::timestamptz
                                AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours')
               OR NOT EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
                              WHERE m.fridge_id = f.id
                                AND m.logged_at >= sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours'
                                AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '1 day')
               OR f.validated_at IS NULL
               OR f.validated_at < sqlc.narg('overdue_cutoff')::date))
  )
ORDER BY f.name, f.id
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered fridge count for the envelope (identical filters to the paged
-- list — filter dibangun SEKALI dipakai List+Count, pola incident.go).
-- name: CountFridges :one
SELECT COUNT(*)::bigint
FROM inventory.fridge f
LEFT JOIN LATERAL (
    SELECT t.temperature
    FROM inventory.fridge_temp_log t
    WHERE t.fridge_id = f.id
    ORDER BY t.logged_at DESC, t.id DESC
    LIMIT 1
) last_log ON true
WHERE f.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('q')::text IS NULL OR f.name ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('kind')::text IS NULL OR f.kind = sqlc.narg('kind')::text)
  AND (
      sqlc.narg('warning')::text IS NULL
      OR (sqlc.narg('warning')::text = 'out_range'
          AND last_log.temperature IS NOT NULL
          AND (last_log.temperature < f.temp_min OR last_log.temperature > f.temp_max))
      OR (sqlc.narg('warning')::text = 'unlogged_today'
          AND (NOT EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
                           WHERE m.fridge_id = f.id
                             AND m.logged_at >= sqlc.narg('day_start')::timestamptz
                             AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours')
               OR (NOT EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
                               WHERE m.fridge_id = f.id
                                 AND m.logged_at >= sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours'
                                 AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '1 day')
                   AND now() >= sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours')))
      OR (sqlc.narg('warning')::text = 'validation_overdue'
          AND (f.validated_at IS NULL OR f.validated_at < sqlc.narg('overdue_cutoff')::date))
      OR (sqlc.narg('warning')::text = 'any'
          AND (last_log.temperature IS NOT NULL
               AND (last_log.temperature < f.temp_min OR last_log.temperature > f.temp_max)
               OR NOT EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
                              WHERE m.fridge_id = f.id
                                AND m.logged_at >= sqlc.narg('day_start')::timestamptz
                                AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours')
               OR NOT EXISTS (SELECT 1 FROM inventory.fridge_temp_log m
                              WHERE m.fridge_id = f.id
                                AND m.logged_at >= sqlc.narg('day_start')::timestamptz + INTERVAL '12 hours'
                                AND m.logged_at < sqlc.narg('day_start')::timestamptz + INTERVAL '1 day')
               OR f.validated_at IS NULL
               OR f.validated_at < sqlc.narg('overdue_cutoff')::date))
  );

-- Merge Patch (RFC 7396, D15): <f>_set=true writes the value (NULL allowed
-- for location_id / note / validated_at); false keeps the column untouched.
-- name: UpdateFridge :one
UPDATE inventory.fridge SET
    name = CASE WHEN sqlc.arg('name_set')::bool THEN sqlc.arg('name')::text ELSE name END,
    location_id = CASE WHEN sqlc.arg('location_id_set')::bool THEN sqlc.narg('location_id')::uuid ELSE location_id END,
    note = CASE WHEN sqlc.arg('note_set')::bool THEN sqlc.narg('note')::text ELSE note END,
    is_active = CASE WHEN sqlc.arg('is_active_set')::bool THEN sqlc.arg('is_active')::boolean ELSE is_active END,
    kind = CASE WHEN sqlc.arg('kind_set')::bool THEN sqlc.arg('kind')::text ELSE kind END,
    temp_min = CASE WHEN sqlc.arg('temp_min_set')::bool THEN sqlc.arg('temp_min')::numeric ELSE temp_min END,
    temp_max = CASE WHEN sqlc.arg('temp_max_set')::bool THEN sqlc.arg('temp_max')::numeric ELSE temp_max END,
    validated_at = CASE WHEN sqlc.arg('validated_at_set')::bool THEN sqlc.narg('validated_at')::date ELSE validated_at END,
    updated_at = now(),
    updated_by = sqlc.arg('updated_by')::uuid
WHERE id = sqlc.arg('id')::uuid
RETURNING *;

-- name: InsertFridgeTempLog :one
INSERT INTO inventory.fridge_temp_log
    (company_id, merchant_id, fridge_id, logged_at, temperature, taken_by, note)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: ListFridgeTempLogs :many
-- Additive (plan 2026-12-06-gudang-p3b-api-kepatuhan T4d2): ack state from the
-- insert-only ack table, handler name, and the owning fridge's per-row limits.
SELECT l.*,
       EXISTS (SELECT 1 FROM inventory.fridge_temp_log_ack a WHERE a.log_id = l.id) AS acknowledged,
       COALESCE(p.full_name, u.username) AS created_by_name,
       fr.temp_min, fr.temp_max
FROM inventory.fridge_temp_log l
JOIN inventory.fridge fr ON fr.id = l.fridge_id
LEFT JOIN core.app_user u ON u.id = l.taken_by
LEFT JOIN core.person p ON p.id = u.person_id
WHERE l.merchant_id = $1
  AND (sqlc.narg('from_date')::date IS NULL OR l.logged_at >= sqlc.narg('from_date')::date)
  AND (sqlc.narg('to_date')::date IS NULL OR l.logged_at < sqlc.narg('to_date')::date + INTERVAL '1 day')
ORDER BY l.logged_at DESC;

-- Paged temperature log list for the envelope mode (Task 5): fridge filter
-- plus merchant-timezone day bounds; NULL limit/offset = unbounded.
-- name: ListFridgeTempLogsPaged :many
SELECT l.*,
       EXISTS (SELECT 1 FROM inventory.fridge_temp_log_ack a WHERE a.log_id = l.id) AS acknowledged,
       COALESCE(p.full_name, u.username) AS created_by_name,
       fr.temp_min, fr.temp_max
FROM inventory.fridge_temp_log l
JOIN inventory.fridge fr ON fr.id = l.fridge_id
LEFT JOIN core.app_user u ON u.id = l.taken_by
LEFT JOIN core.person p ON p.id = u.person_id
WHERE l.merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('fridge_id')::uuid IS NULL OR l.fridge_id = sqlc.narg('fridge_id')::uuid)
  AND (sqlc.narg('from_ts')::timestamptz IS NULL OR l.logged_at >= sqlc.narg('from_ts')::timestamptz)
  AND (sqlc.narg('to_ts')::timestamptz IS NULL OR l.logged_at < sqlc.narg('to_ts')::timestamptz)
ORDER BY l.logged_at DESC, l.id DESC
LIMIT sqlc.narg('limit')::int OFFSET sqlc.narg('offset')::int;

-- Filtered temperature log count for the envelope (identical filters to the
-- paged list — filter dibangun SEKALI dipakai List+Count, pola incident.go).
-- name: CountFridgeTempLogs :one
SELECT COUNT(*)::bigint
FROM inventory.fridge_temp_log
WHERE merchant_id = sqlc.arg('merchant_id')::uuid
  AND (sqlc.narg('fridge_id')::uuid IS NULL OR fridge_id = sqlc.narg('fridge_id')::uuid)
  AND (sqlc.narg('from_ts')::timestamptz IS NULL OR logged_at >= sqlc.narg('from_ts')::timestamptz)
  AND (sqlc.narg('to_ts')::timestamptz IS NULL OR logged_at < sqlc.narg('to_ts')::timestamptz);
