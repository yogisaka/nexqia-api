BEGIN;

-- Farmasi — arsip pindai resep luar (spec farmasi-rajal §R3 resep luar):
-- resep ASLI dari fasilitas lain wajib dipindai & diarsipkan (retensi 5
-- tahun, tidak dapat dihapus) sebelum order eksternal dibuat. Katalog DB —
-- FE hanya mengirim kode.
INSERT INTO core.document_type (code, name, sort_order) VALUES
    ('resep_luar', 'Resep Luar (arsip pindai)', 150)
ON CONFLICT (code) DO NOTHING;

DO $$ BEGIN
    IF (SELECT count(*) FROM core.document_type WHERE code = 'resep_luar') <> 1 THEN
        RAISE EXCEPTION 'seed document_type resep_luar gagal';
    END IF;
END $$;

COMMIT;
