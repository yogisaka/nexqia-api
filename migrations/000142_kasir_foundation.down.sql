-- migrations/000142_kasir_foundation.down.sql
BEGIN;

DROP TABLE IF EXISTS operations.deposit, operations.payment_void, operations.payment_allocation,
    operations.payment_line, operations.payment;
DROP TABLE IF EXISTS cashier.refund_request, cashier.cash_movement, cashier.cash_session_event,
    cashier.cash_session, cashier.merchant_setting, cashier.bank, cashier.reason, cashier.payment_method;
DROP SCHEMA IF EXISTS cashier;

DELETE FROM core.role_permission
WHERE permission_id IN (SELECT id FROM core.permission WHERE code IN (
    'cashier.payment.create','cashier.session.manage','cashier.session.verify','cashier.method.manage',
    'cashier.discount.manage','cashier.refund.approve','reporting.cash.view'));
DELETE FROM core.template_role_permission
WHERE permission_id IN (SELECT id FROM core.permission WHERE code IN (
    'cashier.payment.create','cashier.session.manage','cashier.session.verify','cashier.method.manage',
    'cashier.discount.manage','cashier.refund.approve','reporting.cash.view'));
DELETE FROM core.permission WHERE code IN (
    'cashier.payment.create','cashier.session.manage','cashier.session.verify','cashier.method.manage',
    'cashier.discount.manage','cashier.refund.approve','reporting.cash.view');
UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role' AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

COMMIT;
