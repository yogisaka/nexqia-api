-- Query master pabrik (manufaktur-management — spec §5.1/§5.2).
-- Entitas: manufacturer.* + country_name (lookup) + item_count (P-MM-01:
-- item yang BELUM dihapus, is_active item tidak diperhitungkan).

-- name: ListInventoryManufacturers :many
SELECT m.*,
       c.name AS country_name,
       (SELECT COUNT(*) FROM inventory.item i
         WHERE i.manufacturer_id = m.id AND i.deleted_at IS NULL) AS item_count
  FROM inventory.manufacturer m
  LEFT JOIN inventory.country c ON c.code = m.country
 WHERE m.company_id = sqlc.arg('company_id')::uuid AND m.deleted_at IS NULL
   AND (sqlc.narg('q')::text IS NULL
        OR m.name ILIKE '%' || sqlc.narg('q')::text || '%'
        OR m.code ILIKE '%' || sqlc.narg('q')::text || '%')
   AND (sqlc.narg('status')::text IS NULL
        OR (sqlc.narg('status')::text = 'active' AND m.is_active)
        OR (sqlc.narg('status')::text = 'inactive' AND NOT m.is_active))
 ORDER BY lower(m.name)
 LIMIT sqlc.arg('row_limit')::integer OFFSET sqlc.arg('row_offset')::integer;

-- name: CountInventoryManufacturers :one
SELECT COUNT(*)
  FROM inventory.manufacturer m
 WHERE m.company_id = sqlc.arg('company_id')::uuid AND m.deleted_at IS NULL
   AND (sqlc.narg('q')::text IS NULL
        OR m.name ILIKE '%' || sqlc.narg('q')::text || '%'
        OR m.code ILIKE '%' || sqlc.narg('q')::text || '%')
   AND (sqlc.narg('status')::text IS NULL
        OR (sqlc.narg('status')::text = 'active' AND m.is_active)
        OR (sqlc.narg('status')::text = 'inactive' AND NOT m.is_active));

-- name: GetInventoryManufacturerByID :one
SELECT m.*,
       c.name AS country_name,
       (SELECT COUNT(*) FROM inventory.item i
         WHERE i.manufacturer_id = m.id AND i.deleted_at IS NULL) AS item_count
  FROM inventory.manufacturer m
  LEFT JOIN inventory.country c ON c.code = m.country
 WHERE m.id = $1 AND m.deleted_at IS NULL;

-- name: CreateInventoryManufacturer :one
INSERT INTO inventory.manufacturer (company_id, code, name, country, city, address,
                                    phone, email, website, npwp, nib,
                                    production_license_no, license_valid_until, note,
                                    is_active, created_by)
VALUES (sqlc.arg('company_id')::uuid, sqlc.arg('code')::text, sqlc.arg('name')::text,
        sqlc.narg('country')::text, sqlc.narg('city')::text, sqlc.narg('address')::text,
        sqlc.narg('phone')::text, sqlc.narg('email')::text, sqlc.narg('website')::text,
        sqlc.narg('npwp')::text, sqlc.narg('nib')::text,
        sqlc.narg('production_license_no')::text,
        sqlc.narg('license_valid_until')::date, sqlc.narg('note')::text,
        sqlc.arg('is_active')::boolean, sqlc.arg('created_by')::uuid)
RETURNING *;

-- name: MaxManufacturerCodeSeq :one
-- Kode otomatis MFR-%04d: nomor terpakai tertinggi per company (baris hidup).
SELECT COALESCE(MAX(substring(code from '^MFR-([0-9]+)$')::bigint), 0)::bigint
  FROM inventory.manufacturer
 WHERE company_id = sqlc.arg('company_id')::uuid AND deleted_at IS NULL;

-- PATCH pabrik (spec §5.2). Satu query utuh, SEMUA kolom selalu ditulis.
-- Handler yang membedakan "tidak dikirim" vs "null": baca baris dulu, untuk field
-- yang TIDAK hadir di body → pakai nilai lama, field yang null eksplisit → NULL,
-- lalu kirim hasil gabungan ke query ini. Dengan begitu row_version naik TEPAT 1
-- per PATCH dan tidak ada query per-kolom yang saling menaikkan versi.
-- JANGAN pakai COALESCE(narg, kolom) (pola inventory_category.sql:44-53 — itulah
-- yang membuat field tak bisa dikosongkan). expected_row_version = optimistic
-- concurrency (pola UpdateInventoryCategory).
-- name: UpdateInventoryManufacturer :one
UPDATE inventory.manufacturer
   SET updated_by            = sqlc.arg('updated_by')::uuid,
       row_version           = row_version + 1,
       code                  = sqlc.arg('code')::text,
       name                  = sqlc.arg('name')::text,
       country               = sqlc.narg('country')::text,
       city                  = sqlc.narg('city')::text,
       address               = sqlc.narg('address')::text,
       phone                 = sqlc.narg('phone')::text,
       email                 = sqlc.narg('email')::text,
       website               = sqlc.narg('website')::text,
       npwp                  = sqlc.narg('npwp')::text,
       nib                   = sqlc.narg('nib')::text,
       production_license_no = sqlc.narg('production_license_no')::text,
       license_valid_until   = sqlc.narg('license_valid_until')::date,
       note                  = sqlc.narg('note')::text,
       is_active             = sqlc.arg('is_active')::boolean
 WHERE id = sqlc.arg('manufacturer_id')::uuid
   AND row_version = sqlc.arg('expected_row_version')::integer
   AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteInventoryManufacturer :execrows
UPDATE inventory.manufacturer
   SET deleted_at = now(), deleted_by = sqlc.arg('deleted_by')::uuid
 WHERE id = sqlc.arg('manufacturer_id')::uuid AND deleted_at IS NULL;

-- name: CountItemsUsingManufacturer :one
-- "Dipakai item" (P-MM-01): item yang BELUM dihapus; is_active item TIDAK diperhitungkan.
SELECT COUNT(*) FROM inventory.item
 WHERE manufacturer_id = sqlc.arg('manufacturer_id')::uuid AND deleted_at IS NULL;

-- Get-or-create untuk impor CSV (spec §5.6; auto-create pabrik saat impor item).
-- `id` tetap dari pemanggil; `code` diisi otomatis di SQL karena kolom kini NOT NULL
-- (migrasi 000135) — kode terisi di SQL; pemanggil impor item hanya berubah di (c).
-- Partial unique index uq_manufacturer_company_name_active (000120:84) menuntut
-- klausa WHERE deleted_at IS NULL di ON CONFLICT; konflik → DO NOTHING tanpa row
-- (pemanggil menangani ErrNoRows dengan GetInventoryManufacturerByName).
-- name: GetOrCreateInventoryManufacturer :one
INSERT INTO inventory.manufacturer (id, company_id, name, created_by, code)
SELECT sqlc.arg('id')::uuid, sqlc.arg('company_id')::uuid,
       sqlc.arg('name')::text, sqlc.arg('created_by')::uuid,
       'MFR-' || lpad((COALESCE(MAX(substring(code from '^MFR-([0-9]+)$')::bigint), 0) + 1)::text, 4, '0')
  FROM inventory.manufacturer
 WHERE company_id = sqlc.arg('company_id')::uuid AND deleted_at IS NULL
ON CONFLICT (company_id, name) WHERE deleted_at IS NULL DO NOTHING
RETURNING id;

-- name: GetInventoryManufacturerByName :one
SELECT * FROM inventory.manufacturer
 WHERE company_id = sqlc.arg('company_id')::uuid
   AND lower(name) = lower(sqlc.arg('name')::text)
   AND deleted_at IS NULL;

-- name: GetInventoryManufacturerByCode :one
SELECT * FROM inventory.manufacturer WHERE company_id = sqlc.arg('company_id')::uuid AND code = sqlc.arg('code')::text AND deleted_at IS NULL;

-- name: GetInventoryCountryByCode :one
SELECT * FROM inventory.country WHERE code = sqlc.arg('code')::text;

-- name: ListInventoryCountries :many
-- Daftar negara untuk Combobox FE (spec §5.2 GET /inventory/countries).
SELECT code, name FROM inventory.country ORDER BY sort_order, name;

-- Ekspor CSV 14 kolom (urutan = template impor). Semua pabrik hidup, tanpa filter.
-- name: ListInventoryManufacturersExport :many
SELECT m.id, m.code, m.name, m.country, m.city, m.address, m.phone, m.email,
       m.website, m.npwp, m.nib, m.production_license_no, m.license_valid_until,
       m.note, m.is_active
  FROM inventory.manufacturer m
 WHERE m.company_id = sqlc.arg('company_id')::uuid AND m.deleted_at IS NULL
 ORDER BY lower(m.name);

-- Impor mode "update" pada pabrik yang sudah terdaftar: menulis SEMUA kolom.
-- Handler yang menggabungkan (kolom kosong di CSV = nilai lama), sama seperti PATCH.
-- name: UpdateInventoryManufacturerFromImport :one
UPDATE inventory.manufacturer
   SET updated_by            = sqlc.arg('updated_by')::uuid,
       row_version           = row_version + 1,
       code                  = sqlc.arg('code')::text,
       name                  = sqlc.arg('name')::text,
       country               = sqlc.narg('country')::text,
       city                  = sqlc.narg('city')::text,
       address               = sqlc.narg('address')::text,
       phone                 = sqlc.narg('phone')::text,
       email                 = sqlc.narg('email')::text,
       website               = sqlc.narg('website')::text,
       npwp                  = sqlc.narg('npwp')::text,
       nib                   = sqlc.narg('nib')::text,
       production_license_no = sqlc.narg('production_license_no')::text,
       license_valid_until   = sqlc.narg('license_valid_until')::date,
       note                  = sqlc.narg('note')::text,
       is_active             = sqlc.arg('is_active')::boolean
 WHERE id = sqlc.arg('manufacturer_id')::uuid
   AND company_id = sqlc.arg('company_id')::uuid
   AND deleted_at IS NULL
RETURNING *;
