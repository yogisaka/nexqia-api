-- 000121 down: restore the PLAIN UNIQUE (merchant_id, code) constraint.
-- CAVEAT: this fails (23505) if any soft-deleted service item rows share
-- (merchant_id, code) with a live row — created by the partial index era.
-- Clean such duplicates first (best-effort restore to pre-000121 shape).
DROP INDEX IF EXISTS core.uq_service_item_merchant_code_active;

ALTER TABLE core.service_item
    ADD CONSTRAINT service_item_merchant_id_code_key UNIQUE (merchant_id, code);
