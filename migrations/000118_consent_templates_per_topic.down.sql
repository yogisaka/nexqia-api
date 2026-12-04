-- 000118 down: kembalikan sections 23 varian consent ke 4 grup v1
-- (VERBATIM dari 000116_procedure_consent.up.sql baris 202-262, dipetakan
-- per form_type — 000116 kolom ke-4).
BEGIN;

UPDATE core.template_clinical_form SET sections = '{"sections":[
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
    {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2 (opsional)","kind":"signature"}]}'
WHERE form_type IN ('consent_tindakan_umum','consent_tindakan_prosedur',
  'consent_anestesi_lokal','consent_dnr','consent_ventilasi_mekanik',
  'consent_kateter','consent_restrain','consent_ortodonti');

UPDATE core.template_clinical_form SET sections = '{"sections":[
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
    {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2 (opsional)","kind":"signature"}]}'
WHERE form_type IN ('consent_transfusi_darah','consent_monitoring_transfusi');

UPDATE core.template_clinical_form SET sections = '{"sections":[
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
    {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2 (opsional)","kind":"signature"}]}'
WHERE form_type IN ('penolakan_tindakan');

UPDATE core.template_clinical_form SET sections = '{"sections":[
    {"key":"diagnosis","label":"Keterangan","kind":"textarea","soft_required":true},
    {"key":"tindakan_tujuan","label":"Keperluan","kind":"textarea","soft_required":true},
    {"key":"ttd_pasien","label":"Tanda tangan pasien/wakili","kind":"signature"},
    {"key":"saksi_nama","label":"Nama saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"saksi_user_id","label":"ID saksi (TM/TK)","kind":"text","soft_required":true},
    {"key":"ttd_saksi","label":"Tanda tangan saksi","kind":"signature"},
    {"key":"saksi_2_nama","label":"Nama saksi 2 (opsional)","kind":"text"},
    {"key":"saksi_2_user_id","label":"ID saksi 2 (opsional)","kind":"text"},
    {"key":"ttd_saksi_2","label":"Tanda tangan saksi 2 (opsional)","kind":"signature"}]}'
WHERE form_type IN ('consent_privasi','consent_second_opinion',
  'consent_kerohanian','consent_vaksin_tidak_halal','permohonan_rawat_inap',
  'consent_pulang_ats','consent_pulang_diri','consent_penolakan_pulang',
  'consent_identifikasi_bayi','consent_penitipan_barang',
  'consent_transportasi','consent_izin_sementara');

COMMIT;
