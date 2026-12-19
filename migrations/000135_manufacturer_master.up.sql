BEGIN;

-- Master pabrik (spec manufaktur-management §5.1): kolom lengkap, backfill kode,
-- lookup negara ISO 3166-1, kredensial SatuSehat per company.

-- Blok A — kolom master pabrik. `code` nullable sementara agar INSERT yang sudah
-- hidup (auto-create pabrik saat impor item) tetap sah selama backfill Blok B.
ALTER TABLE inventory.manufacturer
    ADD COLUMN code                  text,
    ADD COLUMN country               text,
    ADD COLUMN city                  text,
    ADD COLUMN address               text,
    ADD COLUMN phone                 text,
    ADD COLUMN email                 text,
    ADD COLUMN website               text,
    ADD COLUMN npwp                  text,
    ADD COLUMN nib                   text,
    ADD COLUMN production_license_no text,
    ADD COLUMN license_valid_until   date,
    ADD COLUMN note                  text,
    ADD COLUMN is_active             boolean NOT NULL DEFAULT true;

-- Blok B — backfill kode data lama (MFR-0001, MFR-0002, … per company, urut umur
-- data), lalu kunci. CREATE UNIQUE INDEX di dalam transaksi diperbolehkan
-- (pola 000120:84).
WITH ordered AS (
    SELECT id, row_number() OVER (PARTITION BY company_id ORDER BY created_at, id) AS rn
    FROM inventory.manufacturer
)
UPDATE inventory.manufacturer m
SET code = 'MFR-' || lpad(o.rn::text, 4, '0')
FROM ordered o
WHERE o.id = m.id AND m.code IS NULL;

ALTER TABLE inventory.manufacturer
    ALTER COLUMN code SET NOT NULL,
    ADD CONSTRAINT chk_manufacturer_code CHECK (code ~ '^[A-Z0-9_-]{1,32}$');

CREATE UNIQUE INDEX uq_manufacturer_company_code_active
    ON inventory.manufacturer (company_id, code) WHERE deleted_at IS NULL;

-- Blok C — lookup negara global (pola inventory.unit: platform dictionary, tanpa
-- company_id, tanpa RLS — 000067:12-18). Baris datanya diisi Task 2 (skrip).
CREATE TABLE inventory.country (
    id         uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    code       text NOT NULL UNIQUE,
    name       text NOT NULL,
    sort_order integer NOT NULL DEFAULT 0
);

-- Blok D — kredensial SatuSehat per company (satu baris per company). Secret
-- disimpan sebagai pgp_sym_encrypt (pola connect.sql:37); kolom tidak dibaca
-- langsung oleh API — lihat spec §5.3.
CREATE TABLE inventory.satusehat_credential (
    id                      uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id              uuid NOT NULL REFERENCES core.company(id),
    base_url                text NOT NULL,
    client_id               text NOT NULL,
    client_secret_encrypted bytea NOT NULL,
    is_active               boolean NOT NULL DEFAULT true,
    last_tested_at          timestamptz,
    last_test_ok            boolean,
    row_version             integer NOT NULL DEFAULT 1,
    created_at              timestamptz NOT NULL DEFAULT now(),
    created_by              uuid,
    updated_at              timestamptz NOT NULL DEFAULT now(),
    updated_by              uuid,
    UNIQUE (company_id)
);
CREATE TRIGGER trg_satusehat_credential_touch BEFORE UPDATE ON inventory.satusehat_credential
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE inventory.satusehat_credential ENABLE ROW LEVEL SECURITY;
CREATE POLICY satusehat_credential_isolation ON inventory.satusehat_credential
    USING (company_id = current_setting('app.current_company_id')::uuid);

COMMIT;
