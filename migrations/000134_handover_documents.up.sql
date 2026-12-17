-- nexqia-api/migrations/000134_handover_documents.up.sql
-- Spec 2026-12-10-inventory-dokumen-bukti §T D-D (R-00, R-01, R-02, R-04a).

-- (A) Master merchant: alamat & telepon opsional (R-00a).
ALTER TABLE core.merchant ADD COLUMN address text, ADD COLUMN phone text;

-- (B) Kirim antar unit: kurir/resi/suhu + snapshot alamat (R-01a).
ALTER TABLE inventory.inter_merchant_transfer
    ADD COLUMN carrier_name text,
    ADD COLUMN carrier_ref text,
    ADD COLUMN dispatch_temp_c numeric(4,1) CHECK (dispatch_temp_c BETWEEN -50 AND 50),
    ADD COLUMN receive_temp_c  numeric(4,1) CHECK (receive_temp_c  BETWEEN -50 AND 50),
    ADD COLUMN from_address text,
    ADD COLUMN from_phone text,
    ADD COLUMN to_address text,
    ADD COLUMN to_phone text;

-- (C) Retur supplier: acuan faktur asal (R-04a).
ALTER TABLE inventory.supplier_return
    ADD COLUMN ref_invoice_no text,
    ADD COLUMN ref_invoice_date date;

-- (D) Bukti serah terima bertanda tangan digital (D-A). Insert-only (tidak pernah di-UPDATE).
CREATE TABLE inventory.handover_proof (
    id                uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id        uuid NOT NULL REFERENCES core.company(id),
    merchant_id       uuid NOT NULL REFERENCES core.merchant(id),
    owner_type        text NOT NULL CHECK (owner_type IN ('inter_merchant_transfer','material_request','stock_transfer')),
    owner_id          uuid NOT NULL,
    doc_no            text NOT NULL,
    receiver_name     text NOT NULL CHECK (char_length(receiver_name) BETWEEN 3 AND 100),
    receiver_user_id  uuid,
    signature         jsonb NOT NULL,
    signed_at         timestamptz NOT NULL DEFAULT now(),
    created_by        uuid NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    row_version       integer NOT NULL DEFAULT 1,
    CONSTRAINT uq_handover_owner UNIQUE (owner_type, owner_id)
);
CREATE UNIQUE INDEX handover_proof_doc_no_unique
    ON inventory.handover_proof (merchant_id, doc_no);
ALTER TABLE inventory.handover_proof ENABLE ROW LEVEL SECURITY;
-- Policy COMPANY-level (pola inter_merchant_transfer 000081:125-126): bukti serah terima
-- dibaca pengirim DAN penerima lintas merchant dalam satu company (E10; R-03 salinan
-- "Rangkap — pengirim"; R-13 cetak massal pengirim). Handler tetap memvalidasi izin from/to.
CREATE POLICY handover_proof_isolation ON inventory.handover_proof
    USING (company_id = current_setting('app.current_company_id')::uuid);
CREATE TRIGGER trg_handover_proof_touch BEFORE UPDATE ON inventory.handover_proof
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_handover_proof_tenant BEFORE INSERT OR UPDATE ON inventory.handover_proof
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- (E) Lampiran dokumen IMT terlihat KEDUA PIHAK (R-02c): policy permissive TAMBAHAN pada
-- core.media_link — hanya SELECT, purpose 'document', owner inter_merchant_transfer,
-- merchant konteks = from ATAU to. Policy lama tetap berlaku untuk semua owner lain
-- (permissive = OR; INSERT/UPDATE/DELETE tidak berubah).
CREATE POLICY media_link_imt_document_read ON core.media_link
    FOR SELECT USING (
        purpose = 'document'
        AND owner_table = 'inter_merchant_transfer'
        AND deleted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM inventory.inter_merchant_transfer t
            WHERE t.id = core.media_link.owner_id
              AND (t.from_merchant_id = current_setting('app.current_merchant_id')::uuid
                   OR t.to_merchant_id = current_setting('app.current_merchant_id')::uuid)
        )
    );

-- (F) core.media sendiri ber-RLS merchant-level (000013:36-37) — join list/unduh lampiran
-- IMT difilter RLS media. Policy permissive TAMBAHAN (hanya SELECT) agar BERKAS lampiran
-- IMT terbaca kedua pihak (subquery kena RLS media_link: link IMT dokumen terlihat via
-- policy (E); t.id kena RLS IMT company-level — tidak ada siklus policy).
CREATE POLICY media_imt_document_read ON core.media
    FOR SELECT USING (
        EXISTS (
            SELECT 1
            FROM core.media_link ml
            JOIN inventory.inter_merchant_transfer t ON t.id = ml.owner_id
            WHERE ml.media_id = core.media.id
              AND ml.purpose = 'document'
              AND ml.owner_table = 'inter_merchant_transfer'
              AND ml.deleted_at IS NULL
              AND (t.from_merchant_id = current_setting('app.current_merchant_id')::uuid
                   OR t.to_merchant_id = current_setting('app.current_merchant_id')::uuid)
        )
    );
