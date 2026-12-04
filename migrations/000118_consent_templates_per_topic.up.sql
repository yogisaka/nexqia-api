-- 000118: Consent per-topik — sections spesifik per varian (plan
-- 2026-12-04-cppt-tindakan-revisi-api Task 5, spec
-- 2026-12-04-cppt-tindakan-revisi-design §4.5; field registry
-- docs/mockups/2026-12-03-consent-23-varian.html PANEL 1-23).
-- Setiap form_type consent (23) mendapat sections = BLOK UMUM (dokter
-- pemberi informasi, penerima informasi split, wakili, tanggal persetujuan
-- datetime, keputusan split) + KEYS SPESIFIK varian + BLOK TTD (ttd pasien,
-- saksi, saksi 2). `keputusan` DIHAPUS untuk 3 varian pernyataan:
-- consent_monitoring_transfusi, consent_penitipan_barang,
-- consent_transportasi. saksi_2_* soft_required = true HANYA untuk
-- consent_dnr & consent_transfusi_darah.
-- Label/kind/opsi = persis panel registry; teks statement = kalimat legal
-- baris "statement" panel varian.
BEGIN;

-- ── 1. consent_tindakan_umum (panel 1) ──────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"diagnosis","label":"Diagnosis","kind":"textarea","soft_required":true},
  {"key":"indikasi","label":"Indikasi","kind":"textarea","soft_required":true},
  {"key":"tindakan_tujuan","label":"Tindakan & tujuan","kind":"textarea","soft_required":true},
  {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"textarea","soft_required":true},
  {"key":"alternatif_risiko","label":"Alternatif & risikonya","kind":"textarea","soft_required":true},
  {"key":"risiko_tidak_dilakukan","label":"Risiko bila tidak dilakukan","kind":"textarea","soft_required":true},
  {"key":"prognosis","label":"Prognosis","kind":"textarea","soft_required":true},
  {"key":"pernyataan_verbatim","label":"Pernyataan pasien/keluarga","kind":"statement","text":"Saya menyatakan telah memahami tertusnya dan manfaat tindakan, risiko dan komplikasi yang mungkin terjadi, serta bahwa keberhasilan tindakan kedokteran bukan keniscayaan. Keputusan ini saya ambil dengan sadar tanpa paksaan dari siapa pun, izin Tuhan YME."},
  {"key":"checklist_risiko","label":"Checklist risiko spesifik","kind":"multiselect","options":[
    {"value":"perdarahan","label":"Perdarahan"},{"value":"infeksi","label":"Infeksi"},
    {"value":"reaksi_obat","label":"Reaksi obat"},{"value":"lainnya","label":"Lainnya"}]},
  {"key":"perkiraan_biaya","label":"Perkiraan biaya","kind":"text"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_tindakan_umum';

-- ── 2. consent_tindakan_prosedur (panel 2) ──────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"kait_prosedur","label":"Kait prosedur","kind":"text","soft_required":true},
  {"key":"diagnosis","label":"Diagnosis","kind":"textarea","soft_required":true},
  {"key":"indikasi","label":"Indikasi","kind":"textarea","soft_required":true},
  {"key":"tindakan_tujuan","label":"Tindakan & tujuan","kind":"textarea","soft_required":true},
  {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"textarea","soft_required":true},
  {"key":"alternatif_risiko","label":"Alternatif & risikonya","kind":"textarea","soft_required":true},
  {"key":"risiko_tidak_dilakukan","label":"Risiko bila tidak dilakukan","kind":"textarea","soft_required":true},
  {"key":"prognosis","label":"Prognosis","kind":"textarea","soft_required":true},
  {"key":"checklist_risiko","label":"Checklist risiko spesifik","kind":"multiselect"},
  {"key":"estimasi_biaya","label":"Estimasi biaya","kind":"text"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_tindakan_prosedur';

-- ── 3. consent_transfusi_darah (panel 3) — saksi 2 wajib ────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"diagnosis","label":"Diagnosis","kind":"textarea","soft_required":true},
  {"key":"indikasi","label":"Indikasi transfusi","kind":"textarea","soft_required":true},
  {"key":"komponen_darah","label":"Komponen darah","kind":"multiselect","soft_required":true,"options":[
    {"value":"darah_tangkai_penuh","label":"Darah tangkai penuh"},{"value":"prc","label":"PRC"},
    {"value":"ffp","label":"FFP"},{"value":"trombosit","label":"Trombosit"},
    {"value":"washed_rbc","label":"Washed RBC"}]},
  {"key":"tata_cara","label":"Tata cara","kind":"textarea"},
  {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"multiselect","options":[
    {"value":"reaksi_febril","label":"Reaksi febril"},{"value":"alergi","label":"Alergi"},
    {"value":"hemolitik","label":"Hemolitik"},{"value":"overload","label":"Overload"},
    {"value":"infeksi_tersumber_darah","label":"Infeksi tersumber darah"}]},
  {"key":"biaya_penanggung","label":"Biaya ditanggung","kind":"multiselect","soft_required":true,"options":[
    {"value":"bpjs","label":"BPJS"},{"value":"umum","label":"Umum"}]},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text","soft_required":true},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_transfusi_darah';

-- ── 4. consent_monitoring_transfusi (panel 4) — tanpa keputusan ─────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"unit_ke","label":"Unit ke","kind":"number"},
  {"key":"ttv","label":"TTV","kind":"vitals"},
  {"key":"reaksi","label":"Reaksi","kind":"multiselect","options":[
    {"value":"tidak_ada","label":"Tidak ada"},{"value":"febril_non_hemolitik","label":"Febril non-hemolitik"},
    {"value":"alergi","label":"Alergi"},{"value":"hemolitik_akut","label":"Hemolitik akut"},
    {"value":"overload","label":"Overload"},{"value":"hipotensi","label":"Hipotensi"}]},
  {"key":"tindak_lanjut","label":"Tindak lanjut","kind":"textarea"},
  {"key":"waktu_selesai","label":"Waktu selesai","kind":"datetime"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_monitoring_transfusi';

-- ── 5. consent_anestesi_lokal (panel 5) ─────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"kait_prosedur","label":"Kait prosedur","kind":"text","soft_required":true},
  {"key":"jenis_anestesi","label":"Jenis anestesi","kind":"select","options":[
    {"value":"infiltrasi_lokal","label":"Infiltrasi lokal"},{"value":"blok_regional","label":"Blok regional"},
    {"value":"sedasi_sadar","label":"Sedasi sadar"}]},
  {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"multiselect","options":[
    {"value":"alergi_anestetik","label":"Alergi anestetik"},{"value":"toksisitas_sistemik","label":"Toksisitas sistemik"},
    {"value":"gagal_blok","label":"Gagal blok"},{"value":"nyeri_tersisa","label":"Nyeri tersisa"}]},
  {"key":"alternatif_risiko","label":"Alternatif & risikonya","kind":"textarea"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_anestesi_lokal';

-- ── 6. consent_dnr (panel 6) — saksi 2 wajib ────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"kapasitas","label":"Kapasitas","kind":"select","soft_required":true,"options":[
    {"value":"cakap","label":"Pasien cakap"},{"value":"tidak_cakap","label":"Tidak cakap (wakili)"}]},
  {"key":"cakupan","label":"Cakupan","kind":"multiselect","soft_required":true,"options":[
    {"value":"cpr","label":"CPR"},{"value":"defibrilasi","label":"Defibrilasi"},{"value":"intubasi","label":"Intubasi"},
    {"value":"ventilasi","label":"Ventilasi"},{"value":"oksigen","label":"Oksigen"},{"value":"antibiotik","label":"Antibiotik"},
    {"value":"ngt","label":"NGT"},{"value":"transfer_icu","label":"Transfer ICU"}]},
  {"key":"diskusi_keluarga","label":"Hasil diskusi keluarga","kind":"textarea","soft_required":true},
  {"key":"masa_berlaku","label":"Masa berlaku","kind":"text"},
  {"key":"tanggal_review","label":"Tanggal review","kind":"datetime"},
  {"key":"pernyataan_verbatim","label":"Pernyataan pasien/keluarga","kind":"statement","text":"Keputusan ini diambil berdasarkan kepentingan terbaik pasien setelah mendapat penjelasan menyeluruh dari dokter pemberi informasi."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text","soft_required":true},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_dnr';

-- ── 7. consent_ventilasi_mekanik (panel 7) ──────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"indikasi","label":"Indikasi","kind":"textarea","soft_required":true},
  {"key":"jenis","label":"Jenis ventilasi","kind":"select","options":[
    {"value":"invasif","label":"Invasif (ETT/trakeostomi)"},{"value":"niv","label":"NIV"}]},
  {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"multiselect","options":[
    {"value":"vap","label":"VAP"},{"value":"barotrauma","label":"Barotrauma"},
    {"value":"trauma_trakeal","label":"Trauma trakeal"},{"value":"ketergantungan","label":"Ketergantungan"}]},
  {"key":"perkiraan_durasi","label":"Perkiraan durasi","kind":"text"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_ventilasi_mekanik';

-- ── 8. consent_kateter (panel 8) ────────────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"jenis","label":"Jenis kateter","kind":"select","soft_required":true,"options":[
    {"value":"kateter_urin","label":"Kateter urin (Foleys)"},{"value":"sentral","label":"Sentral"},
    {"value":"iv","label":"IV"},{"value":"lainnya","label":"Lainnya"}]},
  {"key":"indikasi","label":"Indikasi","kind":"textarea","soft_required":true},
  {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"multiselect","options":[
    {"value":"isk","label":"ISK"},{"value":"infeksi_aliran_darah","label":"Infeksi aliran darah"},
    {"value":"trauma_jalan_masuk","label":"Trauma jalan masuk"},{"value":"blokade","label":"Blokade"}]},
  {"key":"evaluasi_harian","label":"Evaluasi harian","kind":"statement","text":"Kelayakan alat dievaluasi setiap hari dan akan dilepas segera bila tidak ada lagi indikasi."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_kateter';

-- ── 9. consent_restrain (panel 9) ───────────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"indikasi","label":"Indikasi","kind":"multiselect","soft_required":true,"options":[
    {"value":"risiko_jatuh","label":"Risiko jatuh"},{"value":"agitasi","label":"Agitasi/perilaku merusak"},
    {"value":"lepas_alat_vital","label":"Lepas alat vital"},{"value":"gangguan_kesadaran","label":"Gangguan kesadaran"}]},
  {"key":"jenis","label":"Jenis restrain","kind":"select","options":[
    {"value":"ekstremitas","label":"Ekstremitas"},{"value":"badan","label":"Badan"},{"value":"campuran","label":"Campuran"}]},
  {"key":"durasi_jam","label":"Durasi maksimal (jam)","kind":"number","soft_required":true},
  {"key":"evaluasi_setiap","label":"Evaluasi setiap","kind":"select","options":[
    {"value":"1_jam","label":"1 jam"},{"value":"2_jam","label":"2 jam"}]},
  {"key":"hak_pasien","label":"Hak pasien","kind":"statement","text":"Restrain hanya dilakukan atas alasan medis dengan review berkala dan dilepas segera bila indikasi hilang."},
  {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"multiselect","options":[
    {"value":"cedera_kulit","label":"Cedera kulit"},{"value":"gangguan_sirkulasi","label":"Gangguan sirkulasi"},
    {"value":"psikologis","label":"Psikologis"}]},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_restrain';

-- ── 10. consent_ortodonti (panel 10) ────────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"rencana_perawatan","label":"Rencana perawatan","kind":"textarea","soft_required":true},
  {"key":"kepatuhan","label":"Kepatuhan","kind":"statement","text":"Pasien wajib mematuhi penggunaan karet/retainer dan kontrol rutin - kepatuhan menentukan hasil perawatan."},
  {"key":"risiko_komplikasi","label":"Risiko & komplikasi","kind":"multiselect","options":[
    {"value":"nyeri","label":"Nyeri"},{"value":"resorpsi_akar","label":"Resorpsi akar"},
    {"value":"dekalsifikasi_karies","label":"Dekalsifikasi/karies"},{"value":"relapse","label":"Relapse"},
    {"value":"gangguan_tmj","label":"Gangguan TMJ"}]},
  {"key":"alternatif_risiko","label":"Alternatif & risikonya","kind":"textarea"},
  {"key":"estimasi_biaya","label":"Estimasi biaya","kind":"text"},
  {"key":"skema_pembayaran","label":"Skema pembayaran","kind":"text"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_ortodonti';

-- ── 11. penolakan_tindakan (panel 11) ───────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"layanan_ditolak","label":"Layanan yang ditolak","kind":"textarea","soft_required":true},
  {"key":"risiko_menolak","label":"Risiko bila menolak","kind":"textarea","soft_required":true},
  {"key":"alternatif_ditawarkan","label":"Alternatif yang ditawarkan","kind":"textarea"},
  {"key":"diskusi","label":"Diskusi dengan pasien/keluarga","kind":"textarea","soft_required":true},
  {"key":"alasan_penolakan","label":"Alasan penolakan","kind":"textarea","soft_required":true},
  {"key":"pemahaman_pasien","label":"Pemahaman pasien atas risiko","kind":"textarea","soft_required":true},
  {"key":"tanggung_jawab","label":"Tanggung jawab","kind":"statement","text":"Pasien/Keluarga bertanggung jawab penuh atas segala akibat penolakan tindakan/pengobatan ini."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'penolakan_tindakan';

-- ── 12. consent_privasi (panel 12) ──────────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"pilihan_privasi","label":"Pilihan privasi","kind":"multiselect","soft_required":true,"options":[
    {"value":"sembunyikan_nama_lobi","label":"Sembunyikan nama di lobi"},{"value":"jangan_dikunjungi","label":"Jangan dikunjungi tanpa izin"},
    {"value":"informasi_tertentu","label":"Informasi hanya ke tertentu"},{"value":"larang_foto","label":"Larang foto/media"}]},
  {"key":"daftar_orang_boleh_tahu","label":"Daftar orang yang boleh tahu","kind":"textarea"},
  {"key":"masa_berlaku","label":"Masa berlaku","kind":"text"},
  {"key":"konsekuensi_darurat","label":"Konsekuensi darurat","kind":"statement","text":"Dalam kondisi darurat, informasi tetap diberikan kepada tenaga medis penanganan."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_privasi';

-- ── 13. consent_second_opinion (panel 13) ───────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"kerabat_nama","label":"Nama kerabat","kind":"text","soft_required":true},
  {"key":"kerabat_hubungan","label":"Hubungan kerabat","kind":"text"},
  {"key":"kerabat_alamat","label":"Alamat kerabat","kind":"text"},
  {"key":"pernyataan","label":"Pernyataan","kind":"statement","text":"1. Informasi kondisi telah diterima. 2. Meminta kesempatan second opinion. 3. Biaya menjadi tanggung jawab sendiri. 4. Dokter yang dibawa tercantum di atas."},
  {"key":"dokter_tujuan","label":"Dokter tujuan","kind":"text"},
  {"key":"rs_tujuan","label":"Rumah sakit tujuan","kind":"text"},
  {"key":"rekam_dibawa","label":"Rekam medis dibawa","kind":"multiselect","options":[
    {"value":"resume","label":"Resume"},{"value":"hasil_penunjang","label":"Hasil penunjang"},
    {"value":"foto","label":"Foto"}]},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_second_opinion';

-- ── 14. consent_kerohanian (panel 14) ───────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"agama","label":"Agama","kind":"select","soft_required":true,"options":[
    {"value":"islam","label":"Islam"},{"value":"kristen_protestan","label":"Kristen Protestan"},
    {"value":"katolik","label":"Katolik"},{"value":"hindu","label":"Hindu"},
    {"value":"buddha","label":"Buddha"},{"value":"konghucu","label":"Konghucu"}]},
  {"key":"petugas_kerohanian","label":"Petugas kerohanian","kind":"select"},
  {"key":"tanggal_jam","label":"Tanggal & jam","kind":"datetime","soft_required":true},
  {"key":"kebutuhan_khusus","label":"Kebutuhan khusus","kind":"textarea"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_kerohanian';

-- ── 15. consent_vaksin_tidak_halal (panel 15) ───────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"nama_vaksin","label":"Nama vaksin","kind":"text","soft_required":true},
  {"key":"status_halal","label":"Status halal","kind":"textarea","soft_required":true},
  {"key":"alternatif_halal","label":"Alternatif halal","kind":"textarea"},
  {"key":"risiko_tidak_vaksinasi","label":"Risiko tidak vaksinasi","kind":"textarea"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_vaksin_tidak_halal';

-- ── 16. permohonan_rawat_inap (panel 16) ────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"alasan_permohonan","label":"Alasan permohonan","kind":"textarea","soft_required":true},
  {"key":"preferensi_kamar","label":"Preferensi kamar","kind":"select"},
  {"key":"jaminan","label":"Jaminan","kind":"select","options":[
    {"value":"bpjs","label":"BPJS"},{"value":"umum","label":"Umum"},{"value":"asuransi","label":"Asuransi"}]},
  {"key":"estimasi_biaya","label":"Estimasi biaya","kind":"text"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'permohonan_rawat_inap';

-- ── 17. consent_pulang_ats (panel 17) ───────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"kondisi_saat_pulang","label":"Kondisi saat pulang","kind":"textarea","soft_required":true},
  {"key":"tindak_lanjut","label":"Tindak lanjut","kind":"textarea","soft_required":true},
  {"key":"discharge_plan","label":"Discharge plan","kind":"textarea"},
  {"key":"tanda_bahaya","label":"Tanda bahaya","kind":"multiselect"},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_pulang_ats';

-- ── 18. consent_pulang_diri (panel 18) ──────────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"kondisi_medis","label":"Kondisi medis","kind":"textarea","soft_required":true},
  {"key":"risiko_pulang","label":"Risiko pulang","kind":"textarea","soft_required":true},
  {"key":"alternatif_ditawarkan","label":"Alternatif yang ditawarkan","kind":"textarea","soft_required":true},
  {"key":"tindak_lanjut_saran","label":"Saran tindak lanjut","kind":"textarea"},
  {"key":"kapasitas","label":"Kapasitas","kind":"select","soft_required":true,"options":[
    {"value":"cakap","label":"Pasien cakap mengambil keputusan dan memahami risiko"},
    {"value":"tidak_cakap","label":"Tidak cakap (wakili)"}]},
  {"key":"tanggung_jawab","label":"Tanggung jawab","kind":"statement","text":"Pasien/keluarga bertanggung jawab atas segala akibat keputusan pulang ini."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_pulang_diri';

-- ── 19. consent_penolakan_pulang (panel 19) ─────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"alasan_menolak","label":"Alasan menolak","kind":"textarea","soft_required":true},
  {"key":"penjelasan_medis","label":"Penjelasan medis","kind":"textarea","soft_required":true},
  {"key":"solusi_ditawarkan","label":"Solusi yang ditawarkan","kind":"textarea"},
  {"key":"risiko_menetap","label":"Risiko menetap","kind":"multiselect","options":[
    {"value":"biaya_menumpuk","label":"Biaya menumpuk"},{"value":"infeksi_nosokomial","label":"Infeksi nosokomial"},
    {"value":"keterbatasan_bed","label":"Keterbatasan bed/tindakan"}]},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_penolakan_pulang';

-- ── 20. consent_identifikasi_bayi (panel 20) ────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"nama_bayi","label":"Nama bayi","kind":"text","soft_required":true},
  {"key":"tanggal_jam_lahir","label":"Tanggal & jam lahir","kind":"datetime"},
  {"key":"jenis_kelamin","label":"Jenis kelamin","kind":"select","options":[
    {"value":"laki_laki","label":"Laki-laki"},{"value":"perempuan","label":"Perempuan"}]},
  {"key":"berat_panjang","label":"Berat/panjang","kind":"text"},
  {"key":"tanda_khusus","label":"Tanda khusus","kind":"textarea"},
  {"key":"gelang_dipasang","label":"Gelang dipasang","kind":"select","options":[
    {"value":"terpasang","label":"Gelang ibu + bayi terpasang"}]},
  {"key":"pernyataan","label":"Pernyataan","kind":"statement","text":"Identifikasi bayi bersifat tunggal - satu gelang satu bayi, tidak bertukar."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_identifikasi_bayi';

-- ── 21. consent_penitipan_barang (panel 21) — tanpa keputusan ───────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"daftar_barang","label":"Daftar barang","kind":"repeatable","soft_required":true,"fields":[
    {"key":"item","label":"Item","type":"text"},
    {"key":"jumlah","label":"Jumlah","type":"number"},
    {"key":"kondisi","label":"Kondisi","type":"text"}]},
  {"key":"diserahkan_kepada","label":"Diserahkan kepada","kind":"text"},
  {"key":"lokasi_penyimpanan","label":"Lokasi penyimpanan","kind":"text"},
  {"key":"bukti_nomor","label":"Nomor bukti","kind":"text"},
  {"key":"tanggung_jawab","label":"Tanggung jawab","kind":"statement","text":"Barang bernilai dianjurkan disimpan keluarga - pihak RS tidak mengganti kehilangan di luar kelalaian."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_penitipan_barang';

-- ── 22. consent_transportasi (panel 22) — tanpa keputusan ───────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"jenis","label":"Jenis transportasi","kind":"select","soft_required":true,"options":[
    {"value":"ambulans_darurat","label":"Ambulans darurat"},{"value":"ambulans_non_darurat","label":"Ambulans non-darurat"},
    {"value":"taksi_medis","label":"Taksi medis"},{"value":"kendaraan_pribadi","label":"Kendaraan pribadi"}]},
  {"key":"tujuan","label":"Tujuan","kind":"text","soft_required":true},
  {"key":"alasan_medis","label":"Alasan medis","kind":"textarea"},
  {"key":"pendamping","label":"Pendamping","kind":"text"},
  {"key":"biaya_penanggung","label":"Biaya ditanggung","kind":"multiselect","options":[
    {"value":"bpjs","label":"BPJS (sesuai indikasi)"},{"value":"umum","label":"Umum"},
    {"value":"pribadi","label":"Pribadi"}]},
  {"key":"risiko","label":"Risiko","kind":"statement","text":"Bila non-darurat: ada risiko perjalanan tanpa unit gawat darurat."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_transportasi';

-- ── 23. consent_izin_sementara (panel 23) ───────────────────────────────
UPDATE core.template_clinical_form SET sections = '{"sections":[
  {"key":"dokter_pemberi_informasi","label":"Dokter pemberi informasi","kind":"text","widget":"staff","soft_required":true},
  {"key":"penerima_informasi","label":"Penerima informasi","kind":"split","soft_required":true,"options":[{"value":"pasien","label":"Pasien"},{"value":"wakili","label":"Bukan pasien (wakili)"}]},
  {"key":"wakili_nama","label":"Nama wakili","kind":"text"},
  {"key":"wakili_hubungan","label":"Hubungan dengan pasien","kind":"text"},
  {"key":"wakili_alamat","label":"Alamat wakili","kind":"textarea"},
  {"key":"tanggal_persetujuan","label":"Tanggal persetujuan","kind":"datetime","soft_required":true},
  {"key":"keputusan","label":"Keputusan pasien/wakili","kind":"split","soft_required":true,"options":[{"value":"setuju","label":"SETUJU"},{"value":"tidak_setuju","label":"TIDAK SETUJU"}]},
  {"key":"tujuan_keluar","label":"Tujuan keluar","kind":"textarea","soft_required":true},
  {"key":"jam_keluar","label":"Jam keluar","kind":"datetime","soft_required":true},
  {"key":"rencana_kembali","label":"Rencana kembali","kind":"datetime","soft_required":true},
  {"key":"obat_bawaan","label":"Obat bawaan","kind":"textarea"},
  {"key":"tanggung_jawab","label":"Tanggung jawab","kind":"statement","text":"Saya/keluarga bersedia menanggung segala risiko/konsekuensi - selama di luar RS pasien di bawah tanggung jawab keluarga."},
  {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
  {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","widget":"staff","soft_required":true},
  {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
  {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
  {"key":"saksi_2_nama","label":"Nama saksi 2","kind":"text","widget":"staff"},
  {"key":"saksi_2_user_id","label":"ID saksi 2","kind":"text"},
  {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2","kind":"signature"}]}'
WHERE form_type = 'consent_izin_sementara';

COMMIT;
