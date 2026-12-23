-- migrations/000139_pharmacy_prescription.up.sql
-- Farmasi Rajal v1 (spec 2026-12-22-farmasi-rajal-rebaseline): skema pharmacy —
-- resep, item, pengkajian, event, setting merchant, template resep + seed izin/role.

BEGIN;

-- Blok A: schema
CREATE SCHEMA IF NOT EXISTS pharmacy;

-- Blok B: pharmacy.prescription (tanpa kolom delete — retensi ≥5 th, AC-22)
CREATE TABLE pharmacy.prescription (
    id                 uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id         uuid NOT NULL REFERENCES core.company(id),
    merchant_id        uuid NOT NULL REFERENCES core.merchant(id),
    admission_id       uuid NOT NULL REFERENCES operations.admission(id),
    prescription_no    text NOT NULL,
    status             text NOT NULL DEFAULT 'ordered' CHECK (status IN
      ('ordered','revision_requested','on_hold','verified','prepared','ready','blocked_c6','dispensed','cancelled','returned','external')),
    kind               text NOT NULL DEFAULT 'internal' CHECK (kind IN ('internal','external_in','external_out')),
    is_cito            boolean NOT NULL DEFAULT false,
    iter_requested     boolean NOT NULL DEFAULT false,
    iter_quota         integer,
    is_chronic         boolean NOT NULL DEFAULT false,
    is_prb             boolean NOT NULL DEFAULT false,
    is_discharge_med   boolean NOT NULL DEFAULT false,
    contains_narcotic  boolean NOT NULL DEFAULT false,
    prescriber_user_id uuid REFERENCES core.app_user(id),
    prescriber_snapshot jsonb NOT NULL,
    external_origin    jsonb,
    external_scan_media_id uuid REFERENCES core.media(id),
    external_rx_date   date,
    apotek_location_id uuid NOT NULL REFERENCES core.location(id),
    pharmacy_note      text,
    patient_weight_kg  numeric(6,2),
    copied_from_id     uuid REFERENCES pharmacy.prescription(id),
    iter_no            integer,
    billing_blocked_c6 boolean NOT NULL DEFAULT false,
    hold_reason        text,
    hold_at            timestamptz,
    escalate_at        timestamptz,
    dispensed_at       timestamptz,
    dispensed_by       uuid,
    sipa_snapshot      text,
    taker_snapshot     jsonb,
    education_note     text,
    education_at       timestamptz,
    cancelled_at       timestamptz,
    cancelled_by       uuid,
    cancel_reason      text,
    cancel_actor       text CHECK (cancel_actor IN ('patient','physician')),
    created_at timestamptz NOT NULL DEFAULT now(), created_by uuid,
    updated_at timestamptz NOT NULL DEFAULT now(), updated_by uuid,
    row_version integer NOT NULL DEFAULT 1,
    CONSTRAINT uq_prescription_no UNIQUE (merchant_id, prescription_no)
);
CREATE INDEX idx_prescription_merchant_status ON pharmacy.prescription (merchant_id, status, created_at);
CREATE INDEX idx_prescription_admission ON pharmacy.prescription (admission_id);
CREATE INDEX idx_prescription_cito ON pharmacy.prescription (merchant_id, is_cito) WHERE status IN ('ordered','revision_requested','verified','prepared');
CREATE TRIGGER trg_prescription_touch BEFORE UPDATE ON pharmacy.prescription FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE pharmacy.prescription ENABLE ROW LEVEL SECURITY;
CREATE POLICY prescription_isolation ON pharmacy.prescription
    USING (company_id = current_setting('app.current_company_id')::uuid);

-- Blok C: pharmacy.prescription_item (blok R/ + racikan; tanpa delete)
CREATE TABLE pharmacy.prescription_item (
    id                uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id        uuid NOT NULL REFERENCES core.company(id),
    prescription_id   uuid NOT NULL REFERENCES pharmacy.prescription(id),
    block_no          integer NOT NULL,
    block_kind        text NOT NULL CHECK (block_kind IN ('non_racikan','racikan')),
    racikan_name      text,
    racikan_form      text CHECK (racikan_form IN ('sirup','non_sirup')),
    racikan_note      text,
    item_id           uuid NOT NULL REFERENCES inventory.item(id),
    item_snapshot     jsonb NOT NULL,
    dose              text NOT NULL,
    route             text NOT NULL,
    frequency         text NOT NULL,
    days              integer NOT NULL,
    quantity          numeric(18,4) NOT NULL,
    instruction       text,
    is_high_alert     boolean NOT NULL DEFAULT false,
    is_lasa           boolean NOT NULL DEFAULT false,
    line_status       text NOT NULL DEFAULT 'pending' CHECK (line_status IN ('pending','approved','changed','rejected','dispensed','copy_det','copy_nedet')),
    substituted_from_item_id uuid REFERENCES inventory.item(id),
    substitution_reason text,
    created_at timestamptz NOT NULL DEFAULT now(), created_by uuid,
    updated_at timestamptz NOT NULL DEFAULT now(), updated_by uuid,
    row_version integer NOT NULL DEFAULT 1
);
CREATE INDEX idx_prescription_item_rx ON pharmacy.prescription_item (prescription_id, block_no);
CREATE TRIGGER trg_prescription_item_touch BEFORE UPDATE ON pharmacy.prescription_item FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE pharmacy.prescription_item ENABLE ROW LEVEL SECURITY;
CREATE POLICY prescription_item_isolation ON pharmacy.prescription_item
    USING (company_id = current_setting('app.current_company_id')::uuid);

-- Blok D: pharmacy.prescription_review
CREATE TABLE pharmacy.prescription_review (
    id              uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id      uuid NOT NULL REFERENCES core.company(id),
    prescription_id uuid NOT NULL REFERENCES pharmacy.prescription(id),
    group_name      text NOT NULL CHECK (group_name IN ('administrasi','farmasetik','klinis','skrining')),
    item_key        text NOT NULL,
    result          text NOT NULL DEFAULT 'pending' CHECK (result IN ('pending','sesuai','bermasalah')),
    note            text,
    resolved        boolean,
    assessed_by     uuid,
    assessed_at     timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(), created_by uuid,
    updated_at timestamptz NOT NULL DEFAULT now(), updated_by uuid,
    row_version integer NOT NULL DEFAULT 1,
    CONSTRAINT uq_review_rx_key UNIQUE (prescription_id, item_key)
);
CREATE TRIGGER trg_prescription_review_touch BEFORE UPDATE ON pharmacy.prescription_review FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE pharmacy.prescription_review ENABLE ROW LEVEL SECURITY;
CREATE POLICY prescription_review_isolation ON pharmacy.prescription_review
    USING (company_id = current_setting('app.current_company_id')::uuid);

-- Blok D2: pharmacy.prescription_event (append-only)
CREATE TABLE pharmacy.prescription_event (
    id              uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id      uuid NOT NULL REFERENCES core.company(id),
    prescription_id uuid NOT NULL REFERENCES pharmacy.prescription(id),
    kind            text NOT NULL CHECK (kind IN ('received','assessment_submitted','allergy_block_override','revision_requested','revision_decided','phone_cosign','takeover','hold','hold_released','escalated','prepared','double_check','dispensed','cancelled','returned','copy_issued','charge_created','charge_voided','iter_created')),
    actor_user_id   uuid,
    payload         jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(), created_by uuid
);
CREATE INDEX idx_prescription_event_rx ON pharmacy.prescription_event (prescription_id, created_at);
ALTER TABLE pharmacy.prescription_event ENABLE ROW LEVEL SECURITY;
CREATE POLICY prescription_event_isolation ON pharmacy.prescription_event
    USING (company_id = current_setting('app.current_company_id')::uuid);

-- Blok E: pharmacy.merchant_setting (pola 000071:16-31 — WAJIB company_id + RLS + tenant check) + seed izin & role
CREATE TABLE pharmacy.merchant_setting (
    merchant_id uuid PRIMARY KEY REFERENCES core.merchant(id),
    company_id  uuid NOT NULL REFERENCES core.company(id),
    release_policy text NOT NULL DEFAULT 'trust' CHECK (release_policy IN ('pay_first','trust')),
    handover_mode text NOT NULL DEFAULT 'both' CHECK (handover_mode IN ('internal','external','both')),
    external_rx_max_age_days integer NOT NULL DEFAULT 0 CHECK (external_rx_max_age_days BETWEEN 0 AND 7),
    allow_external_narcotic boolean NOT NULL DEFAULT false,
    hold_sla_minutes integer NOT NULL DEFAULT 30,
    created_at timestamptz NOT NULL DEFAULT now(), created_by uuid,
    updated_at timestamptz NOT NULL DEFAULT now(), updated_by uuid,
    row_version integer NOT NULL DEFAULT 1
);
CREATE TRIGGER trg_pharmacy_setting_touch BEFORE UPDATE ON pharmacy.merchant_setting FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE pharmacy.merchant_setting ENABLE ROW LEVEL SECURITY;
CREATE POLICY pharmacy_setting_isolation ON pharmacy.merchant_setting
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_pharmacy_setting_tenant_check BEFORE INSERT OR UPDATE ON pharmacy.merchant_setting
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Seed izin (id, code, description, module) — pola 000071:215-219; UUID seri 0004 65-70 (grep bentrok dulu)
INSERT INTO core.permission (id, code, description, module) VALUES
  ('00000000-0000-0000-0004-000000000065', 'pharmacy.prescription.view',    'Lihat resep dan worklist farmasi', 'pharmacy'),
  ('00000000-0000-0000-0004-000000000066', 'pharmacy.prescription.create',  'Menulis resep (tab Resep CPPT) dan template resep', 'pharmacy'),
  ('00000000-0000-0000-0004-000000000067', 'pharmacy.prescription.manage',  'Pengkajian resep s.d. penyerahan', 'pharmacy'),
  ('00000000-0000-0000-0004-000000000068', 'pharmacy.prescription.dispense','Penyerahan obat ke pasien', 'pharmacy'),
  ('00000000-0000-0000-0004-000000000069', 'pharmacy.prescription.return',  'Retur obat farmasi', 'pharmacy'),
  ('00000000-0000-0000-0004-000000000070', 'pharmacy.setting.manage',       'Pengaturan farmasi merchant', 'pharmacy')
ON CONFLICT DO NOTHING;

-- Role Apoteker BARU via platform role template (pola 000051:87-110)
INSERT INTO core.template_role (template_id, name, description, requires_physician_data, sort_order)
SELECT t.id, 'Apoteker', 'Apoteker farmasi: pengkajian resep s.d. penyerahan obat.', false, v.sort_order
FROM core.template t
JOIN (VALUES ('klinik_pratama',6), ('klinik_utama',7), ('rumah_sakit',8)) AS v(template_code, sort_order)
  ON v.template_code = t.code
WHERE t.scope = 'platform' AND t.kind = 'role'
ON CONFLICT DO NOTHING;

-- Izin Apoteker (5 — tanpa create) di template role (pola 000123:53-57)
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('pharmacy.prescription.view','pharmacy.prescription.manage','pharmacy.prescription.dispense','pharmacy.prescription.return','pharmacy.setting.manage')
WHERE tr.name = 'Apoteker'
ON CONFLICT DO NOTHING;

-- Dokter (template) create+view
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('pharmacy.prescription.create','pharmacy.prescription.view')
WHERE tr.name IN ('Dokter','Dokter Spesialis')
ON CONFLICT DO NOTHING;

INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('pharmacy.prescription.view','pharmacy.prescription.create','pharmacy.prescription.manage','pharmacy.prescription.dispense','pharmacy.prescription.return','pharmacy.setting.manage')
WHERE tr.name IN ('Admin Klinik','Admin RS')
ON CONFLICT DO NOTHING;

-- Role EXISTING merchant by name (pola 000071:220-224)
INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('pharmacy.prescription.view','pharmacy.prescription.create','pharmacy.prescription.manage','pharmacy.prescription.dispense','pharmacy.prescription.return','pharmacy.setting.manage')
WHERE r.name IN ('Owner','Admin Klinik','Admin RS') AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('pharmacy.prescription.create','pharmacy.prescription.view')
WHERE r.name = 'Dokter' AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

-- Bump versi template role (pola 000071:232-233)
UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role' AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

-- Blok F: pharmacy.prescription_template (+item) — template resep pribadi dokter (v1, AC-45)
CREATE TABLE pharmacy.prescription_template (
    id            uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id    uuid NOT NULL REFERENCES core.company(id),
    owner_user_id uuid NOT NULL REFERENCES core.app_user(id),
    name          text NOT NULL,
    note          text,
    created_at timestamptz NOT NULL DEFAULT now(), created_by uuid,
    updated_at timestamptz NOT NULL DEFAULT now(), updated_by uuid,
    deleted_at    timestamptz,
    deleted_by    uuid,
    row_version   integer NOT NULL DEFAULT 1,
    CONSTRAINT chk_template_soft_delete CHECK (
        (deleted_at IS NULL AND deleted_by IS NULL) OR
        (deleted_at IS NOT NULL AND deleted_by IS NOT NULL)
    )
);
CREATE INDEX idx_template_owner ON pharmacy.prescription_template (company_id, owner_user_id) WHERE deleted_at IS NULL;
CREATE TRIGGER trg_template_touch BEFORE UPDATE ON pharmacy.prescription_template FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE pharmacy.prescription_template ENABLE ROW LEVEL SECURITY;
CREATE POLICY template_isolation ON pharmacy.prescription_template
    USING (company_id = current_setting('app.current_company_id')::uuid);

CREATE TABLE pharmacy.prescription_template_item (
    id            uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id    uuid NOT NULL REFERENCES core.company(id),
    template_id   uuid NOT NULL REFERENCES pharmacy.prescription_template(id),
    block_no      integer NOT NULL,
    block_kind    text NOT NULL CHECK (block_kind IN ('non_racikan','racikan')),
    racikan_name  text,
    racikan_form  text CHECK (racikan_form IN ('sirup','non_sirup')),
    racikan_note  text,
    item_id       uuid NOT NULL REFERENCES inventory.item(id),
    item_snapshot jsonb NOT NULL,
    dose          text NOT NULL,
    route         text NOT NULL,
    frequency     text NOT NULL,
    days          integer NOT NULL,
    quantity      numeric(18,4) NOT NULL,
    instruction   text,
    created_at timestamptz NOT NULL DEFAULT now(), created_by uuid,
    updated_at timestamptz NOT NULL DEFAULT now(), updated_by uuid,
    row_version   integer NOT NULL DEFAULT 1
);
CREATE INDEX idx_template_item ON pharmacy.prescription_template_item (template_id, block_no);
ALTER TABLE pharmacy.prescription_template_item ENABLE ROW LEVEL SECURITY;
CREATE POLICY template_item_isolation ON pharmacy.prescription_template_item
    USING (company_id = current_setting('app.current_company_id')::uuid);

COMMIT;
