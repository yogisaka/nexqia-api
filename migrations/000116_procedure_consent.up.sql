BEGIN;

-- ── A. Prosedur ──────────────────────────────────────────────────────────
CREATE TABLE clinical.procedure_taken (
    id                       uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id               uuid NOT NULL REFERENCES core.company(id),
    merchant_id              uuid NOT NULL REFERENCES core.merchant(id),
    admission_id             uuid NOT NULL REFERENCES operations.admission(id),
    status                   text NOT NULL DEFAULT 'requested'
                             CHECK (status IN ('requested','in_progress','performed','cancelled')),
    source_table             text,
    source_id                uuid,
    CONSTRAINT chk_procedure_source CHECK ((source_table IS NULL) = (source_id IS NULL)),
    service_item_id          uuid NOT NULL REFERENCES core.service_item(id),
    procedure_concept_id     uuid REFERENCES terminology.concept(id),
    requested_by             uuid NOT NULL,
    requested_at             timestamptz NOT NULL DEFAULT now(),
    performed_by             uuid,
    started_at               timestamptz,
    performed_at             timestamptz,
    cito                     boolean NOT NULL DEFAULT false,
    note                     text,
    cancel_reason            text,
    result_note              text,
    result_note_revisions    jsonb NOT NULL DEFAULT '[]',
    emergency_override_reason text,
    emergency_override_by     uuid,
    emergency_override_at     timestamptz,
    post_info_at              timestamptz,
    post_info_by              uuid,
    tarif_snapshot           text,
    location_id              uuid REFERENCES core.location(id),
    created_at               timestamptz NOT NULL DEFAULT now(),
    created_by               uuid,
    updated_at               timestamptz NOT NULL DEFAULT now(),
    deleted_at               timestamptz,
    row_version              integer NOT NULL DEFAULT 1,
    CONSTRAINT chk_procedure_in_progress CHECK (
        status <> 'in_progress' OR (performed_by IS NOT NULL AND started_at IS NOT NULL)),
    CONSTRAINT chk_procedure_performed CHECK (
        status <> 'performed' OR (performed_by IS NOT NULL AND performed_at IS NOT NULL
                                  AND result_note IS NOT NULL AND result_note <> '')),
    CONSTRAINT chk_procedure_cancelled CHECK (
        status <> 'cancelled' OR (cancel_reason IS NOT NULL AND cancel_reason <> '')),
    CONSTRAINT chk_procedure_override_reason CHECK ((emergency_override_reason IS NULL) = (emergency_override_at IS NULL)),
    CONSTRAINT chk_procedure_override_post CHECK (
        emergency_override_at IS NULL OR (post_info_at IS NOT NULL AND post_info_by IS NOT NULL))
);
CREATE INDEX idx_procedure_taken_admission ON clinical.procedure_taken (admission_id);
CREATE INDEX idx_procedure_taken_worklist  ON clinical.procedure_taken (merchant_id, status) WHERE status = 'requested';
ALTER TABLE clinical.procedure_taken ENABLE ROW LEVEL SECURITY;
CREATE POLICY procedure_taken_isolation ON clinical.procedure_taken
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_procedure_taken_touch BEFORE UPDATE ON clinical.procedure_taken
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_procedure_taken_tenant BEFORE INSERT OR UPDATE ON clinical.procedure_taken
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- ── B. BHP / material ────────────────────────────────────────────────────
CREATE TABLE clinical.material_used (
    id                 uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id         uuid NOT NULL REFERENCES core.company(id),
    merchant_id        uuid NOT NULL REFERENCES core.merchant(id),
    procedure_taken_id uuid NOT NULL REFERENCES clinical.procedure_taken(id),
    item_id            uuid NOT NULL REFERENCES inventory.item(id),
    item_unit_id       uuid REFERENCES inventory.item_unit(id),
    qty_base           numeric(14,3) NOT NULL CHECK (qty_base > 0),
    qty_input          numeric(14,3) NOT NULL CHECK (qty_input > 0),
    unit_cost          numeric(14,3),
    allocations        jsonb NOT NULL DEFAULT '[]',
    location_id        uuid REFERENCES core.location(id),
    note               text,
    created_at         timestamptz NOT NULL DEFAULT now(),
    created_by         uuid NOT NULL,
    updated_at         timestamptz NOT NULL DEFAULT now(),
    deleted_at         timestamptz,
    row_version        integer NOT NULL DEFAULT 1
);
CREATE INDEX idx_material_used_procedure ON clinical.material_used (procedure_taken_id);
ALTER TABLE clinical.material_used ENABLE ROW LEVEL SECURITY;
CREATE POLICY material_used_isolation ON clinical.material_used
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_material_used_touch BEFORE UPDATE ON clinical.material_used
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_material_used_tenant BEFORE INSERT OR UPDATE ON clinical.material_used
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- ── C. Temuan (procedure_finding) — VERBATIM docs/10 §3 + soft delete ───
CREATE TABLE clinical.procedure_finding (
    id                 uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id         uuid NOT NULL REFERENCES core.company(id),
    merchant_id        uuid NOT NULL REFERENCES core.merchant(id),
    procedure_taken_id uuid REFERENCES clinical.procedure_taken(id),   -- NULL kalau is_template
    is_template        boolean NOT NULL DEFAULT false,
    finding_concept_id uuid REFERENCES terminology.concept(id),        -- ICD-10/ICD-9-CM procedure code
    finding_text       text,
    created_at         timestamptz NOT NULL DEFAULT now(),
    created_by         uuid,
    updated_at         timestamptz NOT NULL DEFAULT now(),
    deleted_at         timestamptz,
    row_version        integer NOT NULL DEFAULT 1,
    CONSTRAINT chk_finding_template_no_procedure CHECK (
        (is_template = true AND procedure_taken_id IS NULL) OR
        (is_template = false AND procedure_taken_id IS NOT NULL)
    )
);
CREATE INDEX idx_procedure_finding_procedure ON clinical.procedure_finding (procedure_taken_id)
    WHERE procedure_taken_id IS NOT NULL;
CREATE INDEX idx_procedure_finding_template ON clinical.procedure_finding (merchant_id) WHERE is_template = true;
ALTER TABLE clinical.procedure_finding ENABLE ROW LEVEL SECURITY;
CREATE POLICY procedure_finding_isolation ON clinical.procedure_finding
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_procedure_finding_touch BEFORE UPDATE ON clinical.procedure_finding
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_procedure_finding_tenant_check BEFORE INSERT OR UPDATE ON clinical.procedure_finding
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- ── D. Flag butuh consent per prosedur ───────────────────────────────────
ALTER TABLE core.service_item ADD COLUMN requires_consent boolean NOT NULL DEFAULT false;

-- ── E. Kait consent ↔ prosedur ───────────────────────────────────────────
ALTER TABLE clinical_form.form_instance
    ADD COLUMN procedure_taken_id uuid REFERENCES clinical.procedure_taken(id);
CREATE INDEX idx_form_instance_procedure ON clinical_form.form_instance (procedure_taken_id)
    WHERE procedure_taken_id IS NOT NULL;

-- ── E2. Kategori 'consent' (CHECK kategori diperluas — 000089:16-17) ─────
ALTER TABLE core.template_clinical_form DROP CONSTRAINT template_clinical_form_category_check;
ALTER TABLE core.template_clinical_form ADD CONSTRAINT template_clinical_form_category_check
    CHECK (category IN ('soap','keperawatan','assessment','gizi','resume','handover','consent'));

-- ── F. Izin ──────────────────────────────────────────────────────────────
INSERT INTO core.permission (id, code, description, module) VALUES
    ('00000000-0000-0000-0004-000000000060', 'clinical.procedure.view',    'Melihat tindakan & consent CPPT',              'clinical'),
    ('00000000-0000-0000-0004-000000000061', 'clinical.procedure.request', 'Membuat & membatalkan permintaan tindakan',    'clinical'),
    ('00000000-0000-0000-0004-000000000062', 'clinical.procedure.perform', 'Mengeksekusi tindakan, BHP, override emergensi', 'clinical')
ON CONFLICT DO NOTHING;
-- Matrix (spec §5.1): Owner & Dokter = view+request+perform; Perawat = view+perform;
-- role lain (Bidan/Admin) via Role Matrix manual (catat Known issues di [doc] FE T7).
INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN
    ('clinical.procedure.view','clinical.procedure.request','clinical.procedure.perform')
WHERE r.name IN ('Owner','Dokter') AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;
INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN
    ('clinical.procedure.view','clinical.procedure.perform')
WHERE r.name IN ('Perawat') AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN
    ('clinical.procedure.view','clinical.procedure.request','clinical.procedure.perform')
WHERE tr.name IN ('Dokter','Dokter Spesialis')
ON CONFLICT DO NOTHING;
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN
    ('clinical.procedure.view','clinical.procedure.perform')
WHERE tr.name IN ('Perawat')
ON CONFLICT DO NOTHING;
UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

-- ── G. Seed 23 template consent (4 grup sections) ───────────────────────
-- INSERT core.template DULU sebagai statement TERPISAH — CTE data-modifying yang
-- tidak direferensikan = same-snapshot → baris baru TIDAK terlihat oleh INSERT
-- berikutnya (review 2026-12-03 mayor #3).
INSERT INTO core.template (kind, code, name, description, scope, usage)
SELECT 'clinical_form', t.code, t.name, t.description, 'platform', 'insert' FROM (VALUES
  ('consent_tindakan_umum',      'Persetujuan Tindakan Medis (Umum)',    'Persetujuan umum tindakan medis rawat jalan',        'klinis'),
  ('consent_tindakan_prosedur',  'Persetujuan Tindakan (Per Prosedur)',  'Persetujuan tertulis per prosedur invasif/risiko tinggi', 'klinis'),
  ('consent_transfusi_darah',    'Persetujuan Transfusi Darah',         'Persetujuan transfusi darah (PMK 91/2015)',          'transfusi'),
  ('consent_monitoring_transfusi','Formulir Monitoring Transfusi Darah','Monitoring pasca-transfusi',                          'transfusi'),
  ('consent_anestesi_lokal',     'Persetujuan Anestesi Lokal',          'Persetujuan tindakan dengan anestesi lokal',          'klinis'),
  ('consent_dnr',                'Persetujuan Tidak Resusitasi (DNR)',  'Keputusan tidak melakukan resusitasi',                'klinis'),
  ('consent_ventilasi_mekanik',  'Persetujuan Ventilasi Mekanik',       'Persetujuan ventilasi mekanik (ranap-ready)',         'klinis'),
  ('consent_kateter',            'Persetujuan Pemasangan Kateter',      'Persetujuan pemasangan kateter (ranap-ready)',        'klinis'),
  ('consent_restrain',           'Persetujuan Pemasangan Restrain',     'Persetujuan restrain + observasi (ranap-ready)',      'klinis'),
  ('penolakan_tindakan',         'Penolakan Tindakan/Pengobatan',       'Surat penolakan tindakan (PS-2: diskusi, alasan, pemahaman)', 'penolakan'),
  ('consent_privasi',            'Permintaan Privasi Informasi',        'Permintaan privasi informasi kesehatan pasien',       'administratif'),
  ('consent_second_opinion',     'Permintaan Second Opinion',           'Permintaan pendapat TM/TK lain (Ps 276(f) UU 17/2023)', 'administratif'),
  ('consent_kerohanian',         'Permintaan Pelayanan Kerohanian',     'Permintaan layanan kerohanian',                       'administratif'),
  ('consent_vaksin_tidak_halal', 'Persetujuan Vaksin Tidak Halal',      'Persetujuan penggunaan vaksin tidak halal (informed choice)', 'administratif'),
  ('permohonan_rawat_inap',      'Permohonan Dirawat Inap',             'Permohonan rawat inap atas kehendak pasien (ranap-ready)', 'administratif'),
  ('consent_pulang_ats',         'Pulang Atas Persetujuan Dokter',      'Pernyataan pulang atas persetujuan dokter',           'administratif'),
  ('consent_pulang_diri',        'Pulang di Atas Kehendak Sendiri',     'Pernyataan pulang atas kehendak sendiri',             'administratif'),
  ('consent_penolakan_pulang',   'Penolakan Pulang/Perpindahan RS',     'Pernyataan menolak pulang/perpindahan (ranap-ready)', 'administratif'),
  ('consent_identifikasi_bayi',  'Persetujuan Identifikasi Bayi',       'Persetujuan identifikasi bayi (ranap-ready)',         'administratif'),
  ('consent_penitipan_barang',   'Surat Penitipan Barang',              'Penitipan barang pasien',                             'administratif'),
  ('consent_transportasi',       'Permintaan Kebutuhan Transportasi',   'Permintaan transportasi pasien',                      'administratif'),
  ('consent_izin_sementara',     'Izin Keluar Sementara',               'Izin keluar sementara rumah sakit (ranap-ready)',     'administratif'),
  ('consent_ortodonti',          'Persetujuan Perawatan Ortodonti',     'Persetujuan perawatan ortodonti',                     'klinis')
) AS t(code, name, description, grup)
ON CONFLICT DO NOTHING;

WITH groups(key, sections) AS (VALUES
  ('klinis', '{"sections":[
    {"key":"diagnosis","label":"Diagnosis","kind":"textarea","soft_required":true},
    {"key":"indikasi","label":"Indikasi","kind":"textarea","soft_required":true},
    {"key":"tindakan_tujuan","label":"Tindakan & tujuan","kind":"textarea","soft_required":true},
    {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"textarea","soft_required":true},
    {"key":"alternatif_risiko","label":"Alternatif & risikonya","kind":"textarea","soft_required":true},
    {"key":"risiko_tidak_dilakukan","label":"Risiko bila tidak dilakukan","kind":"textarea","soft_required":true},
    {"key":"prognosis","label":"Prognosis","kind":"textarea","soft_required":true},
    {"key":"checklist_risiko","label":"Checklist risiko spesifik","kind":"multiselect","options":[
      {"value":"perdarahan","label":"Perdarahan"},{"value":"infeksi","label":"Infeksi"},
      {"value":"reaksi_obat","label":"Reaksi obat"},{"value":"lainnya","label":"Lainnya"}]},
    {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
    {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
    {"key":"saksi_2_nama","label":"Nama saksi 2 (opsional)","kind":"text"},
    {"key":"saksi_2_user_id","label":"ID saksi 2 (opsional)","kind":"text"},
    {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2 (opsional)","kind":"signature"}]}'),
  ('transfusi', '{"sections":[
    {"key":"diagnosis","label":"Diagnosis","kind":"textarea","soft_required":true},
    {"key":"indikasi","label":"Indikasi transfusi","kind":"textarea","soft_required":true},
    {"key":"tindakan_tujuan","label":"Produk darah & tujuan","kind":"textarea","soft_required":true},
    {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"textarea","soft_required":true},
    {"key":"alternatif_risiko","label":"Alternatif & risikonya","kind":"textarea","soft_required":true},
    {"key":"risiko_tidak_dilakukan","label":"Risiko bila tidak dilakukan","kind":"textarea","soft_required":true},
    {"key":"prognosis","label":"Prognosis","kind":"textarea","soft_required":true},
    {"key":"checklist_risiko","label":"Checklist risiko transfusi","kind":"multiselect","options":[
      {"value":"reaksi_febril","label":"Reaksi febril"},{"value":"overload","label":"Overload cairan"},
      {"value":"alergi","label":"Alergi"},{"value":"infeksi","label":"Infeksi tersumber darah"}]},
    {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
    {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
    {"key":"saksi_2_nama","label":"Nama saksi 2 (opsional)","kind":"text"},
    {"key":"saksi_2_user_id","label":"ID saksi 2 (opsional)","kind":"text"},
    {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2 (opsional)","kind":"signature"}]}'),
  ('penolakan', '{"sections":[
    {"key":"diagnosis","label":"Diagnosis","kind":"textarea","soft_required":true},
    {"key":"tindakan_ditolak","label":"Tindakan yang ditolak","kind":"textarea","soft_required":true},
    {"key":"diskusi","label":"Diskusi dengan pasien/keluarga","kind":"textarea","soft_required":true},
    {"key":"alasan_penolakan","label":"Alasan penolakan","kind":"textarea","soft_required":true},
    {"key":"pemahaman_pasien","label":"Pemahaman pasien atas risiko","kind":"textarea","soft_required":true},
    {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
    {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
    {"key":"saksi_2_nama","label":"Nama saksi 2 (opsional)","kind":"text"},
    {"key":"saksi_2_user_id","label":"ID saksi 2 (opsional)","kind":"text"},
    {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2 (opsional)","kind":"signature"}]}'),
  ('administratif', '{"sections":[
    {"key":"diagnosis","label":"Keterangan","kind":"textarea","soft_required":true},
    {"key":"tindakan_tujuan","label":"Keperluan","kind":"textarea","soft_required":true},
    {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
    {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
    {"key":"saksi_2_nama","label":"Nama saksi 2 (opsional)","kind":"text"},
    {"key":"saksi_2_user_id","label":"ID saksi 2 (opsional)","kind":"text"},
    {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2 (opsional)","kind":"signature"}]}')
)
INSERT INTO core.template_clinical_form (template_id, form_type, category, sections)
SELECT t.id, v.code, 'consent', g.sections::jsonb
FROM (VALUES
  ('consent_tindakan_umum','klinis'),('consent_tindakan_prosedur','klinis'),
  ('consent_transfusi_darah','transfusi'),('consent_monitoring_transfusi','transfusi'),
  ('consent_anestesi_lokal','klinis'),('consent_dnr','klinis'),
  ('consent_ventilasi_mekanik','klinis'),('consent_kateter','klinis'),
  ('consent_restrain','klinis'),('penolakan_tindakan','penolakan'),
  ('consent_privasi','administratif'),('consent_second_opinion','administratif'),
  ('consent_kerohanian','administratif'),('consent_vaksin_tidak_halal','administratif'),
  ('permohonan_rawat_inap','administratif'),('consent_pulang_ats','administratif'),
  ('consent_pulang_diri','administratif'),('consent_penolakan_pulang','administratif'),
  ('consent_identifikasi_bayi','administratif'),('consent_penitipan_barang','administratif'),
  ('consent_transportasi','administratif'),('consent_izin_sementara','administratif'),
  ('consent_ortodonti','klinis')
) AS v(code, grup)
JOIN groups g ON g.key = v.grup
JOIN core.template t ON t.code = v.code AND t.kind = 'clinical_form'
ON CONFLICT DO NOTHING;

COMMIT;
