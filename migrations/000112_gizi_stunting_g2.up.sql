BEGIN;

-- G2: terapi nutrisi berbasis pangan lokal (spec §5).

-- 1. ref.nutrient — 24 zat gizi Tabel 3 TKPI 2017 (D-G2-05; spec §5.1.1).
CREATE TABLE ref.nutrient (
    code       text PRIMARY KEY,
    tagname    text,
    name_id    text NOT NULL,
    unit       text NOT NULL CHECK (unit IN ('g','kkal','mg','mcg')),
    decimals   smallint NOT NULL CHECK (decimals BETWEEN 0 AND 2),
    sort_order smallint NOT NULL
);
INSERT INTO ref.nutrient (code, tagname, name_id, unit, decimals, sort_order) VALUES
    ('air','WATER','Air','g',1,10),
    ('energi','ENERC','Energi','kkal',0,20),
    ('protein','PROCNT','Protein','g',1,30),
    ('lemak','FAT','Lemak','g',1,40),
    ('omega3',NULL,'Lemak, omega-3','g',1,50),
    ('omega6',NULL,'Lemak, omega-6','g',1,60),
    ('karbohidrat','CHOCDF','Karbohidrat','g',1,70),
    ('serat_total','FIBC','Serat','g',1,80),
    ('serat_pangan','FIBTG','Serat pangan','g',1,90),
    ('abu','ASH','Abu','g',1,100),
    ('kalsium','CA','Kalsium','mg',0,110),
    ('fosfor','P','Fosfor','mg',0,120),
    ('besi','FE','Besi','mg',1,130),
    ('natrium','NA','Natrium','mg',0,140),
    ('kalium','K','Kalium','mg',1,150),
    ('tembaga','CU','Tembaga','mg',2,160),
    ('seng','ZN','Seng','mg',1,170),
    ('retinol','RETOL','Retinol','mcg',0,180),
    ('beta_karoten','CARTB','β-karoten','mcg',0,190),
    ('karoten_total','CARTOL','Karoten total','mcg',0,200),
    ('thiamin','THIA','Thiamin (B1)','mg',2,210),
    ('riboflavin','RIBF','Riboflavin (B2)','mg',2,220),
    ('niasin','NIA','Niasin','mg',1,230),
    ('vitamin_c','VITC','Vitamin C','mg',0,240)
ON CONFLICT (code) DO NOTHING;
GRANT SELECT ON ref.nutrient TO app_runtime;

-- 2. Edisi katalog global aktif (D-G2-07; partial unique = satu aktif).
CREATE TABLE ref.food_catalog_edition (
    source_version text PRIMARY KEY,
    source_name    text NOT NULL,
    source_url     text,
    attribution    text NOT NULL,
    downloaded_at  date,
    is_active      boolean NOT NULL DEFAULT false,
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX uniq_food_catalog_edition_active
    ON ref.food_catalog_edition (is_active) WHERE is_active;
INSERT INTO ref.food_catalog_edition
    (source_version, source_name, source_url, attribution, downloaded_at, is_active) VALUES
    ('tkpi-2017',
     'Tabel Komposisi Pangan Indonesia 2017',
     'http://www.panganku.org/id-ID/beranda',
     'Tabel Komposisi Pangan Indonesia 2017. Kementerian Kesehatan RI. ISBN 978-602-416-407-2',
     '2026-11-28',
     true)
ON CONFLICT (source_version) DO NOTHING;
GRANT SELECT ON ref.food_catalog_edition TO app_runtime;

-- 3. Item pangan (spec §5.1.3; kode TKPI AR001..QR001; MDD keys topics.tsx:1454-1463).
CREATE TABLE ref.food_item (
    id             uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    code           text NOT NULL,
    source_version text NOT NULL REFERENCES ref.food_catalog_edition(source_version),
    name           text NOT NULL,
    group_code     text NOT NULL CHECK (group_code IN
        ('serealia','umbi_berpati','kacang_biji','sayuran','buah','daging_unggas',
         'ikan_kerang','telur','susu','lemak_minyak','gula_sirup','bumbu','minuman')),
    kind           text NOT NULL CHECK (kind IN ('R','P')),
    bdd_pct        numeric(5,2) NOT NULL CHECK (bdd_pct BETWEEN 0 AND 100),
    source_ref     text,
    name_latin     text,
    name_en        text,
    glossary       text,
    mpasi_group    text CHECK (mpasi_group IN
        ('pokok','nabati','dairy','hewani','telur','sayur_a','buah_lain')),
    CONSTRAINT uniq_food_item_code_version UNIQUE (code, source_version)
);
CREATE INDEX idx_food_item_edisi_nama ON ref.food_item (source_version, lower(name));
CREATE INDEX idx_food_item_edisi_group ON ref.food_item (source_version, group_code);
GRANT SELECT ON ref.food_item TO app_runtime;

-- 4. Nilai zat gizi EAV per 100 g BDD (spec §5.1.4; NULL = tidak dianalisa).
CREATE TABLE ref.food_nutrient_value (
    food_item_id   uuid NOT NULL REFERENCES ref.food_item(id),
    nutrient_code  text NOT NULL REFERENCES ref.nutrient(code),
    value          numeric(10,4),
    value_type     text NOT NULL CHECK (value_type IN ('analytical','imputed','borrowed','presumed')),
    source_version text NOT NULL,
    PRIMARY KEY (food_item_id, nutrient_code, source_version)
);
CREATE INDEX idx_food_nutrient_value_item ON ref.food_nutrient_value (food_item_id);
GRANT SELECT ON ref.food_nutrient_value TO app_runtime;

-- 5. Kelompok AKG 2019 (spec §5.1.5; 21 baris; bb/tb_ref diisi importer akg).
CREATE TABLE ref.akg_group (
    group_key      text PRIMARY KEY,
    label          text NOT NULL,
    age_min_months integer NOT NULL CHECK (age_min_months >= 0),
    age_max_months integer CHECK (age_max_months >= age_min_months),
    gender         text NOT NULL CHECK (gender IN ('m','f','u')),
    bb_ref_kg      numeric(5,1),
    tb_ref_cm      numeric(5,1)
);
INSERT INTO ref.akg_group (group_key, label, age_min_months, age_max_months, gender) VALUES
    ('bayi_0_5','Bayi 0–5 bulan',0,5,'u'),
    ('bayi_6_11','Bayi 6–11 bulan',6,11,'u'),
    ('anak_1_3','Anak 1–3 tahun',12,47,'u'),
    ('anak_4_6','Anak 4–6 tahun',48,83,'u'),
    ('anak_7_9','Anak 7–9 tahun',84,119,'u'),
    ('l_10_12','Laki-laki 10–12 tahun',120,155,'m'),
    ('l_13_15','Laki-laki 13–15 tahun',156,191,'m'),
    ('l_16_18','Laki-laki 16–18 tahun',192,227,'m'),
    ('l_19_29','Laki-laki 19–29 tahun',228,359,'m'),
    ('l_30_49','Laki-laki 30–49 tahun',360,599,'m'),
    ('l_50_64','Laki-laki 50–64 tahun',600,779,'m'),
    ('l_65_80','Laki-laki 65–80 tahun',780,1019,'m'),
    ('l_80_plus','Laki-laki 80+ tahun',1020,NULL,'m'),
    ('p_10_12','Perempuan 10–12 tahun',120,155,'f'),
    ('p_13_15','Perempuan 13–15 tahun',156,191,'f'),
    ('p_16_18','Perempuan 16–18 tahun',192,227,'f'),
    ('p_19_29','Perempuan 19–29 tahun',228,359,'f'),
    ('p_30_49','Perempuan 30–49 tahun',360,599,'f'),
    ('p_50_64','Perempuan 50–64 tahun',600,779,'f'),
    ('p_65_80','Perempuan 65–80 tahun',780,1019,'f'),
    ('p_80_plus','Perempuan 80+ tahun',1020,NULL,'f')
ON CONFLICT (group_key) DO NOTHING;
GRANT SELECT ON ref.akg_group TO app_runtime;

-- 6. Nilai AKG dasar + inkremen kondisi (spec §5.1.6; data via importer akg).
CREATE TABLE ref.nutrient_requirement (
    group_key     text NOT NULL REFERENCES ref.akg_group(group_key),
    nutrient_code text NOT NULL REFERENCES ref.nutrient(code),
    value         numeric(10,3) NOT NULL CHECK (value > 0),
    source_version text NOT NULL DEFAULT 'permenkes-28-2019',
    PRIMARY KEY (group_key, nutrient_code)
);
CREATE TABLE ref.nutrient_requirement_increment (
    condition_key text NOT NULL CHECK (condition_key IN
        ('hamil_t1','hamil_t2','hamil_t3','menyusui_0_6','menyusui_6_12')),
    nutrient_code text NOT NULL REFERENCES ref.nutrient(code),
    value         numeric(10,3) NOT NULL,
    source_version text NOT NULL DEFAULT 'permenkes-28-2019',
    PRIMARY KEY (condition_key, nutrient_code)
);
GRANT SELECT ON ref.nutrient_requirement TO app_runtime;
GRANT SELECT ON ref.nutrient_requirement_increment TO app_runtime;

-- 7. Target MPASI band Buku KIA (D-G2-08; nilai verbatim helpers.tsx:44-60).
CREATE TABLE ref.mpasi_target (
    band           text PRIMARY KEY CHECK (band IN ('6_8','9_11','12_23')),
    age_min_months integer NOT NULL,
    age_max_months integer NOT NULL,
    energy_kcal    integer NOT NULL CHECK (energy_kcal > 0),
    mmf_min        integer NOT NULL CHECK (mmf_min > 0),
    mdd_min        integer NOT NULL CHECK (mdd_min > 0),
    source         text NOT NULL DEFAULT 'bukukia',
    source_version text NOT NULL DEFAULT 'kia-2024',
    attribution    text NOT NULL
);
INSERT INTO ref.mpasi_target
    (band, age_min_months, age_max_months, energy_kcal, mmf_min, mdd_min, attribution) VALUES
    ('6_8',6,8,200,3,5,'Buku KIA 2024 — target MPASI 6–8 bl'),
    ('9_11',9,11,300,4,5,'Buku KIA 2024 — target MPASI 9–11 bl'),
    ('12_23',12,23,550,5,5,'Buku KIA 2024 — target MPASI 12–23 bl')
ON CONFLICT (band) DO NOTHING;
GRANT SELECT ON ref.mpasi_target TO app_runtime;

-- 8. Paket formulasi tenant-private (FR-G2-02; pola tenant 000089:236-242).
CREATE TABLE clinical.nutrition_package (
    id          uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id  uuid NOT NULL REFERENCES core.company(id),
    merchant_id uuid NOT NULL REFERENCES core.merchant(id),
    name        text NOT NULL,
    kind        text NOT NULL CHECK (kind IN ('menu_ranap','pmt','mpasi')),
    notes       text,
    created_by  uuid NOT NULL REFERENCES core.app_user(id),
    row_version integer NOT NULL DEFAULT 1,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT uniq_nutrition_package_name UNIQUE (merchant_id, name)
);
CREATE INDEX idx_nutrition_package_merchant ON clinical.nutrition_package (merchant_id);
CREATE TRIGGER trg_nutrition_package_touch BEFORE UPDATE ON clinical.nutrition_package
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE clinical.nutrition_package ENABLE ROW LEVEL SECURITY;
CREATE POLICY nutrition_package_isolation ON clinical.nutrition_package
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_nutrition_package_tenant_check BEFORE INSERT OR UPDATE ON clinical.nutrition_package
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

CREATE TABLE clinical.nutrition_package_item (
    id           uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id   uuid NOT NULL REFERENCES core.company(id),
    merchant_id  uuid NOT NULL REFERENCES core.merchant(id),
    package_id   uuid NOT NULL REFERENCES clinical.nutrition_package(id) ON DELETE CASCADE,
    food_item_id uuid NOT NULL REFERENCES ref.food_item(id),
    grams        numeric(7,2) NOT NULL CHECK (grams > 0),
    CONSTRAINT uniq_package_item UNIQUE (package_id, food_item_id)
);
CREATE INDEX idx_package_item_package ON clinical.nutrition_package_item (package_id);
ALTER TABLE clinical.nutrition_package_item ENABLE ROW LEVEL SECURITY;
CREATE POLICY package_item_isolation ON clinical.nutrition_package_item
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_package_item_tenant_check BEFORE INSERT OR UPDATE ON clinical.nutrition_package_item
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- 9. Harga item per merchant (D-G2-06; konversi server gram_per_unit → per 100 g).
CREATE TABLE clinical.merchant_food_price (
    id            uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id    uuid NOT NULL REFERENCES core.company(id),
    merchant_id   uuid NOT NULL REFERENCES core.merchant(id),
    food_item_id  uuid NOT NULL REFERENCES ref.food_item(id),
    price         numeric(12,2) NOT NULL CHECK (price > 0),
    gram_per_unit numeric(8,2) NOT NULL CHECK (gram_per_unit > 0),
    updated_by    uuid REFERENCES core.app_user(id),
    row_version   integer NOT NULL DEFAULT 1,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT uniq_merchant_food_price UNIQUE (merchant_id, food_item_id)
);
CREATE TRIGGER trg_merchant_food_price_touch BEFORE UPDATE ON clinical.merchant_food_price
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE clinical.merchant_food_price ENABLE ROW LEVEL SECURITY;
CREATE POLICY merchant_food_price_isolation ON clinical.merchant_food_price
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_merchant_food_price_tenant_check BEFORE INSERT OR UPDATE ON clinical.merchant_food_price
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- 10. Preskripsi multi-paket + snapshot nutrien + snapshot nama/kind
--     (FR-G2-03; angka beku saat simpan; nama paket ikut dibekukan —
--     package_id SET NULL saat paket dihapus, riwayat tetap utuh M:872-875).
CREATE TABLE clinical.nutrition_order_package (
    id               uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id       uuid NOT NULL REFERENCES core.company(id),
    merchant_id      uuid NOT NULL REFERENCES core.merchant(id),
    order_id         uuid NOT NULL REFERENCES clinical.nutrition_order(id) ON DELETE CASCADE,
    package_id       uuid REFERENCES clinical.nutrition_package(id) ON DELETE SET NULL,
    package_name     text NOT NULL,
    kind             text NOT NULL CHECK (kind IN ('menu_ranap','pmt','mpasi')),
    servings_per_day numeric(3,1) NOT NULL CHECK (servings_per_day > 0),
    row_version      integer NOT NULL DEFAULT 1,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_nutrition_order_package_order ON clinical.nutrition_order_package (order_id);
CREATE TRIGGER trg_nutrition_order_package_touch BEFORE UPDATE ON clinical.nutrition_order_package
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE clinical.nutrition_order_package ENABLE ROW LEVEL SECURITY;
CREATE POLICY nutrition_order_package_isolation ON clinical.nutrition_order_package
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_nutrition_order_package_tenant_check BEFORE INSERT OR UPDATE ON clinical.nutrition_order_package
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

CREATE TABLE clinical.nutrition_order_package_nutrient (
    order_package_id uuid NOT NULL REFERENCES clinical.nutrition_order_package(id) ON DELETE CASCADE,
    nutrient_code    text NOT NULL REFERENCES ref.nutrient(code),
    value_per_day    numeric(10,3) NOT NULL,
    PRIMARY KEY (order_package_id, nutrient_code)
);

-- 11. Override/exception target per order — wajib alasan (D-G1-02/D-G2-01).
CREATE TABLE clinical.nutrition_order_target_override (
    id            uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id    uuid NOT NULL REFERENCES core.company(id),
    merchant_id   uuid NOT NULL REFERENCES core.merchant(id),
    order_id      uuid NOT NULL REFERENCES clinical.nutrition_order(id) ON DELETE CASCADE,
    nutrient_code text NOT NULL REFERENCES ref.nutrient(code),
    value         numeric(10,3) NOT NULL CHECK (value > 0),
    reason        text NOT NULL,
    kind          text NOT NULL CHECK (kind IN ('override','exception')),
    created_by    uuid NOT NULL REFERENCES core.app_user(id),
    created_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT uniq_order_target_override UNIQUE (order_id, nutrient_code, kind)
);
ALTER TABLE clinical.nutrition_order_target_override ENABLE ROW LEVEL SECURITY;
CREATE POLICY nutrition_order_target_override_isolation ON clinical.nutrition_order_target_override
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_order_target_override_tenant_check BEFORE INSERT OR UPDATE ON clinical.nutrition_order_target_override
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- 12. Permission granular + grants (spec §5.3; pola 000089:245-261; UUID 0055/0056).
INSERT INTO core.permission (id, code, description, module) VALUES
    ('00000000-0000-0000-0004-000000000055', 'master.food_catalog.view',
     'Melihat katalog pangan (TKPI) dan harga item', 'master'),
    ('00000000-0000-0000-0004-000000000056', 'master.food_price.manage',
     'Mengelola harga pangan per tenant', 'master')
ON CONFLICT DO NOTHING;

INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('master.food_catalog.view','master.food_price.manage')
WHERE r.name = 'Owner' AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code = 'master.food_catalog.view'
WHERE tr.name = 'Dietisien'
ON CONFLICT DO NOTHING;

COMMIT;
