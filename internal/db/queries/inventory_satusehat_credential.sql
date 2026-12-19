-- Kredensial SatuSehat per COMPANY (manufaktur-management — spec §5.3).
-- Satu baris per company (UNIQUE company_id). Secret disimpan terenkripsi dengan
-- pgp_sym_encrypt memakai kunci dari cfg.IntegrationCredentialKey (pola connect.sql:37);
-- kunci dikirim sebagai parameter query, bukan di-hardcode.

-- name: GetInventorySatusehatCredential :one
-- Dipakai internal (klien KFA + "uji koneksi") untuk memakai secret;
-- TIDAK untuk respons API.
SELECT company_id, base_url, client_id,
       public.pgp_sym_decrypt(client_secret_encrypted, sqlc.arg('credential_key')::text) AS client_secret,
       is_active
  FROM inventory.satusehat_credential
 WHERE company_id = sqlc.arg('company_id')::uuid AND is_active;

-- name: GetInventorySatusehatCredentialStatus :one
-- Tanpa secret — satu-satunya query yang boleh dipakai untuk respons API.
SELECT company_id, base_url, client_id, is_active, last_tested_at, last_test_ok
  FROM inventory.satusehat_credential
 WHERE company_id = sqlc.arg('company_id')::uuid;

-- name: InsertInventorySatusehatCredential :one
-- HANYA dipakai bila client_secret dikirim TIDAK kosong (lihat Task 2 — handler
-- wajib memilih query sesuai ada/tidaknya secret; query ini selalu menulis secret).
INSERT INTO inventory.satusehat_credential (
    company_id, base_url, client_id, client_secret_encrypted, is_active, created_by
) VALUES (
    sqlc.arg('company_id')::uuid, sqlc.arg('base_url')::text, sqlc.arg('client_id')::text,
    pgp_sym_encrypt(sqlc.arg('client_secret')::text, sqlc.arg('credential_key')::text),
    true, sqlc.arg('created_by')::uuid
)
ON CONFLICT (company_id) DO UPDATE
   SET base_url = EXCLUDED.base_url,
       client_id = EXCLUDED.client_id,
       client_secret_encrypted = EXCLUDED.client_secret_encrypted,
       updated_by = EXCLUDED.created_by
 RETURNING *;

-- name: UpdateInventorySatusehatCredentialKeepingSecret :execrows
-- PUT dengan client_secret KOSONG: perbarui base_url + client_id, pertahankan secret.
-- Tidak ber-efek bila baris belum ada (0 baris) — handler menolak kasus itu (Task 2).
UPDATE inventory.satusehat_credential
   SET base_url = sqlc.arg('base_url')::text, client_id = sqlc.arg('client_id')::text,
       updated_by = sqlc.arg('updated_by')::uuid
 WHERE company_id = sqlc.arg('company_id')::uuid;

-- name: MarkInventorySatusehatCredentialTested :exec
-- Hasil "Uji koneksi": hanya dua kolom ini yang ditulis; kredensial TIDAK disimpan.
-- Tidak ber-efek bila baris belum ada (UPDATE 0 baris) — perilaku yang diinginkan.
UPDATE inventory.satusehat_credential
   SET last_tested_at = sqlc.arg('tested_at')::timestamptz,
       last_test_ok   = sqlc.arg('ok')::boolean
 WHERE company_id = sqlc.arg('company_id')::uuid;
