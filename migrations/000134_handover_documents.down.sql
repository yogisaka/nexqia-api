-- nexqia-api/migrations/000134_handover_documents.down.sql
DROP POLICY IF EXISTS media_imt_document_read ON core.media;
DROP POLICY IF EXISTS media_link_imt_document_read ON core.media_link;
DROP TABLE IF EXISTS inventory.handover_proof;
ALTER TABLE inventory.supplier_return
    DROP COLUMN IF EXISTS ref_invoice_date, DROP COLUMN IF EXISTS ref_invoice_no;
ALTER TABLE inventory.inter_merchant_transfer
    DROP COLUMN IF EXISTS to_phone, DROP COLUMN IF EXISTS to_address,
    DROP COLUMN IF EXISTS from_phone, DROP COLUMN IF EXISTS from_address,
    DROP COLUMN IF EXISTS receive_temp_c, DROP COLUMN IF EXISTS dispatch_temp_c,
    DROP COLUMN IF EXISTS carrier_ref, DROP COLUMN IF EXISTS carrier_name;
ALTER TABLE core.merchant DROP COLUMN IF EXISTS phone, DROP COLUMN IF EXISTS address;
