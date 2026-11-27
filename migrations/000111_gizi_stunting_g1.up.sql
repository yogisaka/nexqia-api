BEGIN;

-- G1: kontinuitas gizi lintas admission (spec §5).
-- 1. care_episode kind 'gizi' (D-G1-01; pola DROP+ADD 000105:11-27).
ALTER TABLE operations.care_episode DROP CONSTRAINT care_episode_kind_check;
ALTER TABLE operations.care_episode
  ADD CONSTRAINT care_episode_kind_check CHECK (kind IN ('kehamilan','gizi'));

-- 2. Link episode gizi -> siklus (nullable, tanpa backfill — spec §5.2).
ALTER TABLE clinical.nutrition_episode
  ADD COLUMN care_episode_id uuid REFERENCES operations.care_episode(id);
CREATE INDEX idx_nutrition_episode_care_episode
  ON clinical.nutrition_episode (care_episode_id);

-- 3. Tabel ref interval follow-up (D-G1-04; 18 baris seed; pola atribusi 000110:7-37).
CREATE TABLE ref.nutrition_followup_rule (
    profile        text NOT NULL CHECK (profile IN ('balita','anak','bumil','menyusui','dewasa','lansia')),
    risk_level     text NOT NULL CHECK (risk_level IN ('rendah','sedang','tinggi')),
    anchor         text NOT NULL DEFAULT 'interval' CHECK (anchor IN ('interval','anc')),
    interval_days  integer,
    source         text NOT NULL,
    source_version text NOT NULL,
    attribution    text NOT NULL,
    source_url     text,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (profile, risk_level),
    CONSTRAINT chk_followup_rule_anchor CHECK (
        (anchor = 'interval' AND interval_days IS NOT NULL AND interval_days > 0)
        OR (anchor = 'anc' AND interval_days IS NULL)
    )
);
INSERT INTO ref.nutrition_followup_rule
    (profile, risk_level, anchor, interval_days, source, source_version, attribution, source_url) VALUES
    ('balita','sedang','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu — evaluasi pertumbuhan (gizi-ibu.txt:223)',NULL),
    ('balita','tinggi','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu — intervensi intensif (gizi-ibu.txt:223; materi-gizi-ibu.txt:204)',NULL),
    ('balita','rendah','interval',28,'bukukia','kia-2024','pemantauan tumbuh kembang bulanan Posyandu/faskes (bukukia-2024.txt:3107-3108)',NULL),
    ('anak','sedang','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu (gizi-ibu.txt:223)',NULL),
    ('anak','tinggi','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu — intervensi intensif (gizi-ibu.txt:223)',NULL),
    ('anak','rendah','interval',28,'bukukia','kia-2024','pemantauan bulanan (bukukia-2024.txt:3107-3108)',NULL),
    ('menyusui','sedang','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu (gizi-ibu.txt:223)',NULL),
    ('menyusui','tinggi','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu (gizi-ibu.txt:223)',NULL),
    ('menyusui','rendah','interval',28,'bukukia','kia-2024','pemantauan bulanan (bukukia-2024.txt:3107-3108)',NULL),
    ('dewasa','sedang','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu (gizi-ibu.txt:223)',NULL),
    ('dewasa','tinggi','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu (gizi-ibu.txt:223)',NULL),
    ('dewasa','rendah','interval',28,'bukukia','kia-2024','pemantauan bulanan (bukukia-2024.txt:3107-3108)',NULL),
    ('lansia','sedang','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu (gizi-ibu.txt:223)',NULL),
    ('lansia','tinggi','interval',14,'persagi-gizi-ibu','gizi-ibu-2026','monitor 2-4 minggu (gizi-ibu.txt:223)',NULL),
    ('lansia','rendah','interval',28,'bukukia','kia-2024','pemantauan bulanan (bukukia-2024.txt:3107-3108)',NULL),
    ('bumil','rendah','anc',NULL,'bukukia','kia-2024','kontinuitas mengikuti jadwal ANC episode kehamilan (bukukia-2024.txt:4166-4200)',NULL),
    ('bumil','sedang','anc',NULL,'bukukia','kia-2024','kontinuitas mengikuti jadwal ANC episode kehamilan (bukukia-2024.txt:4166-4200)',NULL),
    ('bumil','tinggi','anc',NULL,'bukukia','kia-2024','kontinuitas mengikuti jadwal ANC episode kehamilan (bukukia-2024.txt:4166-4200)',NULL)
    ON CONFLICT (profile, risk_level) DO NOTHING;
GRANT SELECT ON ref.nutrition_followup_rule TO app_runtime;

-- 4. WASH person-level sekali isi (D-G1-03/§5.4; value set verbatim Buku KIA
--    "Kesehatan Lingkungan (Diisi oleh keluarga)" bukukia-2024.txt:3920-3989;
--    pola struktur VERBATIM person_growth_context 000106:9-26).
CREATE TABLE clinical.person_environment_context (
    id                      uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id              uuid NOT NULL REFERENCES core.company(id),
    person_id               uuid NOT NULL REFERENCES core.person(id),
    sumber_air_minum        text NOT NULL CHECK (sumber_air_minum IN ('pipa','kran_umum','sumur_terlindungi','mata_air_terlindungi','sungai_mata_air_tak_terlindungi','danau_kolam_tak_terlindungi','air_hujan')),
    jamban                  text NOT NULL CHECK (jamban IN ('sembarangan','jamban_sendiri')),
    jamban_penampung        text CHECK (jamban_penampung IN ('tangki_septik','sistem_pengolahan','cubluk','dibuang_langsung')),
    kloset_anti_vektor      boolean NOT NULL,
    olah_air_rebus          boolean NOT NULL,
    olah_air_endap_saring   boolean NOT NULL,
    olah_air_wadah_aman     boolean NOT NULL,
    ctps_tempat             boolean NOT NULL,
    ctps_air_mengalir       boolean NOT NULL,
    ctps_sabun              boolean NOT NULL,
    sampah_tidak_serakan    boolean NOT NULL,
    sampah_tempat_tertutup  boolean NOT NULL,
    sampah_pilah            boolean NOT NULL,
    sampah_tidak_bakar      boolean NOT NULL,
    sampah_tidak_buang_sungai boolean NOT NULL,
    limbah_tidak_genangan   boolean NOT NULL,
    limbah_saluran_kedap    boolean NOT NULL,
    limbah_sumur_resapan    boolean NOT NULL,
    source_ref              text NOT NULL DEFAULT 'manual',
    recorded_at             timestamptz NOT NULL DEFAULT now(),
    recorded_by             uuid,
    created_at              timestamptz NOT NULL DEFAULT now(),
    updated_at              timestamptz NOT NULL DEFAULT now(),
    UNIQUE (company_id, person_id),
    CONSTRAINT chk_jamban_penampung CHECK (
        jamban = 'sembarangan' OR jamban_penampung IS NOT NULL
    )
);
CREATE INDEX idx_person_environment_context_company_person
    ON clinical.person_environment_context (company_id, person_id);
ALTER TABLE clinical.person_environment_context ENABLE ROW LEVEL SECURITY;
CREATE POLICY person_environment_context_isolation ON clinical.person_environment_context
    USING (company_id = NULLIF(current_setting('app.current_company_id', true), '')::uuid);

COMMIT;
