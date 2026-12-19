BEGIN;

DROP TABLE IF EXISTS inventory.satusehat_credential;
DROP TABLE IF EXISTS inventory.country;

DROP INDEX IF EXISTS inventory.uq_manufacturer_company_code_active;
ALTER TABLE inventory.manufacturer DROP CONSTRAINT IF EXISTS chk_manufacturer_code;
ALTER TABLE inventory.manufacturer
    DROP COLUMN IF EXISTS is_active,
    DROP COLUMN IF EXISTS note,
    DROP COLUMN IF EXISTS license_valid_until,
    DROP COLUMN IF EXISTS production_license_no,
    DROP COLUMN IF EXISTS nib,
    DROP COLUMN IF EXISTS npwp,
    DROP COLUMN IF EXISTS website,
    DROP COLUMN IF EXISTS email,
    DROP COLUMN IF EXISTS phone,
    DROP COLUMN IF EXISTS address,
    DROP COLUMN IF EXISTS city,
    DROP COLUMN IF EXISTS country,
    DROP COLUMN IF EXISTS code;

COMMIT;
