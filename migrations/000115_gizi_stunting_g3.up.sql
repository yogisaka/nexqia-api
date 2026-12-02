-- nexqia-api/migrations/000115_gizi_stunting_g3.up.sql
-- Gizi-Stunting G3: katalog indikator generik (Fase D spec 2026-10-20 §4) + izin.
-- Seed gizi pertama (requirement 2026-12-01 D-G3-01/02/14; spec G3 §5.1).
BEGIN;

CREATE TABLE quality.indicator (
    id               uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    code             text NOT NULL UNIQUE,
    kind             text NOT NULL CHECK (kind IN ('prevalensi','cakupan','mutu','kontinuitas')),
    domain           text NOT NULL CHECK (domain IN ('balita','anak','bumil','semua')),
    label            text NOT NULL,
    numerator_desc   text NOT NULL,
    denominator_desc text NOT NULL,
    window_period    text,
    unit             text NOT NULL DEFAULT 'percent' CHECK (unit IN ('percent','count','composition')),
    target           numeric(5,2),
    direction        text NOT NULL CHECK (direction IN ('higher_better','lower_better','composition')),
    band_source      text,
    legal_ref        text,
    attribution      text,
    sort_order       integer NOT NULL,
    is_active        boolean NOT NULL DEFAULT true,
    created_at       timestamptz NOT NULL DEFAULT now()
);
REVOKE ALL ON quality.indicator FROM app_runtime;
GRANT SELECT ON quality.indicator TO app_runtime;

INSERT INTO quality.indicator (code, kind, domain, label, numerator_desc, denominator_desc, window_period, unit, target, direction, band_source, legal_ref, attribution, sort_order) VALUES
  ('prevalensi_stunting_balita','prevalensi','balita','Stunting balita (TB/U)','Person dengan band TB/U terakhir ∈ {stunting, sangat_pendek}','Person terpantau dengan ≥1 pengukuran TB dalam window','12 bulan rolling','percent',NULL,'lower_better','Permenkes 2/2020 TB/U','Permenkes 2/2020','Program stunting G3',10),
  ('prevalensi_stunting_berat_balita','prevalensi','balita','Stunting berat (TB/U < −3)','Person dengan band TB/U terakhir = sangat_pendek','Person terpantau dengan ≥1 pengukuran TB dalam window','12 bulan rolling','percent',NULL,'lower_better','Permenkes 2/2020 TB/U','Permenkes 2/2020','Program stunting G3',20),
  ('prevalensi_wasting_balita','prevalensi','balita','Wasting balita (BB/TB)','Person dengan band BB/TB terakhir ∈ {wasting, wasting_berat}','Person terpantau dengan ≥1 pengukuran BB+TB dalam window','12 bulan rolling','percent',NULL,'lower_better','Permenkes 2/2020 BB/TB','Permenkes 2/2020','Program stunting G3',30),
  ('prevalensi_wasting_berat_balita','prevalensi','balita','Wasting berat (BB/TB < −3)','Person dengan band BB/TB terakhir = wasting_berat','Person terpantau dengan ≥1 pengukuran BB+TB dalam window','12 bulan rolling','percent',NULL,'lower_better','Permenkes 2/2020 BB/TB','Permenkes 2/2020','Program stunting G3',40),
  ('prevalensi_underweight_balita','prevalensi','balita','Underweight balita (BB/U)','Person dengan band BB/U terakhir ∈ {gizi_kurang, gizi_buruk}','Person terpantau dengan ≥1 pengukuran BB dalam window (≤120 bln)','12 bulan rolling','percent',NULL,'lower_better','Permenkes 2/2020 BB/U','Permenkes 2/2020','Program stunting G3',50),
  ('prevalensi_lila_balita','prevalensi','balita','LiLA balita (6–59 bln)','Person dengan band LiLA terakhir ∈ {gizi_kurang, gizi_buruk} (usia 183–1795 hari)','Person terpantau dengan LiLA terukur dalam window','12 bulan rolling','percent',NULL,'lower_better','Buku KIA (LiLA cm)','Buku KIA 2024','Program stunting G3',60),
  ('prevalensi_pendek_anak','prevalensi','anak','Pendek / stunting (TB/U)','Anak dengan band TB/U terakhir ∈ {stunting, sangat_pendek} (domain anak 61–228 bln)','Anak terpantau dengan ≥1 pengukuran TB dalam window','12 bulan rolling','percent',NULL,'lower_better','Permenkes 2/2020 TB/U anak','Permenkes 2/2020','Program stunting G3',70),
  ('prevalensi_kurus_anak','prevalensi','anak','Kurus (IMT/U)','Anak dengan band IMT/U terakhir ∈ {kurus, kurus_berat}','Anak terpantau dengan ≥1 pengukuran BB+TB dalam window','12 bulan rolling','percent',NULL,'lower_better','Permenkes 2/2020 IMT/U','Permenkes 2/2020','Program stunting G3',80),
  ('prevalensi_kek_bumil','prevalensi','bumil','KEK ibu hamil (LiLA < 23,5 cm)','Bumil dengan payload pemicu_bumil kek=true terakhir','Bumil aktif dengan ≥1 skrining pemicu_bumil dalam window','12 bulan rolling','percent',NULL,'lower_better','Kepdirjen KESPRIM 576/2025','Kepdirjen 576/2025','Program stunting G3',90),
  ('prevalensi_anemia_bumil','prevalensi','bumil','Anemia ibu hamil (Hb per trimester)','Bumil dengan payload pemicu_bumil anemia=true terakhir (gradasi ringan/sedang/berat)','Bumil aktif dengan ≥1 skrining pemicu_bumil dalam window','12 bulan rolling','percent',NULL,'lower_better','WHO anemia (Hb <11 t1/t3, <10,5 t2)','Kepdirjen 576/2025','Program stunting G3',100),
  ('cakupan_antropometri','cakupan','semua','Cakupan pengukuran antropometri','Admission dalam range dengan ≥1 pengukuran antropometri','Semua admission dalam range',NULL,'percent',90.00,'higher_better',NULL,'Permenkes 6/2026','Program stunting G3',110),
  ('cakupan_skrining_gizi','cakupan','semua','Cakupan skrining gizi','Admission dalam range dengan hasil skrining gizi terstruktur','Semua admission dalam range',NULL,'percent',90.00,'higher_better',NULL,'Permenkes 6/2026','Program stunting G3',120),
  ('mutu_ketepatan_asesmen','mutu','semua','Ketepatan asesmen gizi','Skrining gizi terstruktur dibuat ≤24 jam sejak admission_at','Semua admission dengan hasil skrining dalam range',NULL,'percent',90.00,'higher_better',NULL,'Permenkes 6/2026 Pasal 67','PDF 1 butir 4 (Persagi)',130),
  ('mutu_waktu_intervensi','mutu','semua','Ketepatan waktu intervensi','Order gizi dibuat ≤2×24 jam sejak asesmen pertama (screening/episode)','Semua order gizi dalam range',NULL,'percent',90.00,'higher_better',NULL,'Permenkes 6/2026 Pasal 67','PDF 1 butir 4 (Persagi)',140),
  ('mutu_perubahan_asupan','mutu','semua','Perubahan asupan pasien','Preskripsi terukur memenuhi ≥90% target energi+protein AKG (snapshot G2)','Order dengan ≥1 paket snapshot nutrien dalam range',NULL,'percent',80.00,'higher_better','AKG 2019 (Permenkes 28/2019)','Permenkes 6/2026 Pasal 67','Program stunting G3',150),
  ('mutu_kepatuhan_dokumentasi','mutu','semua','Kepatuhan dokumentasi','Episode gizi dengan form asuhan_gizi berstatus signed','Semua episode gizi dalam range',NULL,'percent',90.00,'higher_better',NULL,'Permenkes 6/2026 Pasal 67','PDF 1 butir 4 (Persagi)',160),
  ('mutu_perkembangan_status','mutu','semua','Perkembangan status gizi','Person ≥2 pengukuran: band terakhir membaik/stabil/memburuk vs sebelumnya','Person dengan ≥2 pengukuran dalam window','12 bulan rolling','composition',NULL,'composition','Permenkes 2/2020','Permenkes 6/2026 Pasal 67','Program stunting G3',170),
  ('kontinuitas_followup_gizi','kontinuitas','semua','Kontinuitas follow-up gizi (G1)','Siklus jatuh tempo dalam range dengan kunjungan berikutnya ≤ jatuh tempo','Semua siklus jatuh tempo dalam range',NULL,'percent',90.00,'higher_better','ref.nutrition_followup_rule','Permenkes 6/2026 Pasal 67','Program stunting G3',180)
ON CONFLICT (code) DO NOTHING;

INSERT INTO core.permission (id, code, description, module) VALUES
    ('00000000-0000-0000-0006-000000000004', 'quality.indicator.view', 'Melihat indikator mutu & dashboard gizi', 'quality')
ON CONFLICT DO NOTHING;

INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code = 'quality.indicator.view'
WHERE r.name = 'Owner' AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code = 'quality.indicator.view'
WHERE tr.name IN ('Admin Klinik', 'Admin RS')
ON CONFLICT DO NOTHING;

UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role'
  AND code IN ('klinik_pratama', 'klinik_utama', 'rumah_sakit');

COMMIT;
