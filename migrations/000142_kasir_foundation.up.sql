-- migrations/000142_kasir_foundation.up.sql
-- Kasir Rajal v1 (spec 2026-12-23-kasir-rajal-v1 §T.2): skema cashier (master metode/alasan/bank,
-- setting, sesi kas, event, pergerakan kas laci (setoran/kas masuk), pengajuan pengembalian) + ledger uang pasien di operations
-- + seed master/izin/role. Semua tabel RLS + tenant check; tabel append-only dicabut
-- UPDATE/DELETE-nya dari app_runtime.

BEGIN;

-- Blok A: schema
CREATE SCHEMA IF NOT EXISTS cashier;

-- Blok B: master metode pembayaran (per merchant)
CREATE TABLE cashier.payment_method (
    id          uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id  uuid NOT NULL REFERENCES core.company(id),
    merchant_id uuid NOT NULL REFERENCES core.merchant(id),
    code        text NOT NULL CHECK (code ~ '^[a-z0-9_-]{1,32}$'),
    name        text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 60),
    kind        text NOT NULL CHECK (kind IN ('cash','card_debit','card_credit','transfer','qris','ewallet','other')),
    is_active   boolean NOT NULL DEFAULT true,
    sort_order  integer NOT NULL DEFAULT 100,
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  uuid,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    updated_by  uuid,
    row_version integer NOT NULL DEFAULT 1,
    CONSTRAINT uq_payment_method_code UNIQUE (merchant_id, code),
    CONSTRAINT uq_payment_method_name UNIQUE (merchant_id, name)
);
CREATE UNIQUE INDEX uq_payment_method_cash ON cashier.payment_method (merchant_id) WHERE kind = 'cash';
CREATE INDEX idx_payment_method_list ON cashier.payment_method (merchant_id, sort_order, name);
CREATE TRIGGER trg_payment_method_touch BEFORE UPDATE ON cashier.payment_method FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_audit_cashier_payment_method AFTER INSERT OR UPDATE OR DELETE ON cashier.payment_method FOR EACH ROW EXECUTE FUNCTION core.trg_audit_row();
ALTER TABLE cashier.payment_method ENABLE ROW LEVEL SECURITY;
CREATE POLICY cashier_payment_method_isolation ON cashier.payment_method
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_payment_method_tenant_check BEFORE INSERT OR UPDATE ON cashier.payment_method
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok C: master alasan (9 kategori)
CREATE TABLE cashier.reason (
    id          uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id  uuid NOT NULL REFERENCES core.company(id),
    merchant_id uuid NOT NULL REFERENCES core.merchant(id),
    category    text NOT NULL CHECK (category IN ('discount','receipt_void','refund_request','refund_reject','shift_variance','shift_force_close','shift_verify_reject','line_void','movement_void')),
    code        text NOT NULL CHECK (code ~ '^[a-z0-9_-]{1,32}$'),
    name        text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 120),
    is_active   boolean NOT NULL DEFAULT true,
    sort_order  integer NOT NULL DEFAULT 100,
    is_system   boolean NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  uuid,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    updated_by  uuid,
    row_version integer NOT NULL DEFAULT 1,
    CONSTRAINT uq_reason_code UNIQUE (merchant_id, category, code),
    CONSTRAINT uq_reason_name UNIQUE (merchant_id, category, name)
);
CREATE INDEX idx_reason_list ON cashier.reason (merchant_id, category, sort_order);
CREATE TRIGGER trg_reason_touch BEFORE UPDATE ON cashier.reason FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_audit_cashier_reason AFTER INSERT OR UPDATE OR DELETE ON cashier.reason FOR EACH ROW EXECUTE FUNCTION core.trg_audit_row();
ALTER TABLE cashier.reason ENABLE ROW LEVEL SECURITY;
CREATE POLICY cashier_reason_isolation ON cashier.reason
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_reason_tenant_check BEFORE INSERT OR UPDATE ON cashier.reason
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok D: master bank (per merchant)
CREATE TABLE cashier.bank (
    id          uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id  uuid NOT NULL REFERENCES core.company(id),
    merchant_id uuid NOT NULL REFERENCES core.merchant(id),
    code        text NOT NULL CHECK (code ~ '^[a-z0-9_-]{1,16}$'),
    name        text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 80),
    is_active   boolean NOT NULL DEFAULT true,
    sort_order  integer NOT NULL DEFAULT 100,
    is_system   boolean NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  uuid,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    updated_by  uuid,
    row_version integer NOT NULL DEFAULT 1,
    CONSTRAINT uq_bank_code UNIQUE (merchant_id, code),
    CONSTRAINT uq_bank_name UNIQUE (merchant_id, name)
);
CREATE INDEX idx_bank_list ON cashier.bank (merchant_id, sort_order, name);
CREATE TRIGGER trg_bank_touch BEFORE UPDATE ON cashier.bank FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_audit_cashier_bank AFTER INSERT OR UPDATE OR DELETE ON cashier.bank FOR EACH ROW EXECUTE FUNCTION core.trg_audit_row();
ALTER TABLE cashier.bank ENABLE ROW LEVEL SECURITY;
CREATE POLICY cashier_bank_isolation ON cashier.bank
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_bank_tenant_check BEFORE INSERT OR UPDATE ON cashier.bank
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok E: setting kasir per merchant (pola pharmacy.merchant_setting 000139:135-152)
CREATE TABLE cashier.merchant_setting (
    merchant_id            uuid PRIMARY KEY REFERENCES core.merchant(id), id uuid NOT NULL DEFAULT uuid_generate_v7() UNIQUE, -- id surrogate utk audit (trg_audit_row baca cur_row->>'id')
    company_id             uuid NOT NULL REFERENCES core.company(id),
    close_mode             text NOT NULL DEFAULT 'self' CHECK (close_mode IN ('self','supervisor','threshold')),
    close_threshold_amount numeric(15,2) NOT NULL DEFAULT 10000 CHECK (close_threshold_amount >= 0),
    receipt_layout         text NOT NULL DEFAULT 'full' CHECK (receipt_layout IN ('full','thermal')),
    created_at             timestamptz NOT NULL DEFAULT now(),
    created_by             uuid,
    updated_at             timestamptz NOT NULL DEFAULT now(),
    updated_by             uuid,
    row_version            integer NOT NULL DEFAULT 1
);
CREATE TRIGGER trg_cashier_setting_touch BEFORE UPDATE ON cashier.merchant_setting FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_audit_cashier_setting AFTER INSERT OR UPDATE OR DELETE ON cashier.merchant_setting FOR EACH ROW EXECUTE FUNCTION core.trg_audit_row();
ALTER TABLE cashier.merchant_setting ENABLE ROW LEVEL SECURITY;
CREATE POLICY cashier_setting_isolation ON cashier.merchant_setting
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_cashier_setting_tenant_check BEFORE INSERT OR UPDATE ON cashier.merchant_setting
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok F: sesi kas (shift)
CREATE TABLE cashier.cash_session (
    id                 uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id         uuid NOT NULL REFERENCES core.company(id),
    merchant_id        uuid NOT NULL REFERENCES core.merchant(id),
    user_id            uuid NOT NULL REFERENCES core.app_user(id),
    status             text NOT NULL DEFAULT 'open' CHECK (status IN ('open','pending_verification','closed')),
    opening_float      numeric(15,2) NOT NULL DEFAULT 0 CHECK (opening_float >= 0),
    opened_at          timestamptz NOT NULL DEFAULT now(),
    opened_day         date NOT NULL,
    blind              boolean NOT NULL DEFAULT false,
    close_submitted_at timestamptz,
    counted_cash       numeric(15,2),
    expected_cash      numeric(15,2),
    variance           numeric(15,2) GENERATED ALWAYS AS (counted_cash - expected_cash) STORED,
    variance_reason_id uuid REFERENCES cashier.reason(id),
    verified_by        uuid REFERENCES core.app_user(id),
    verified_at        timestamptz,
    force_closed       boolean NOT NULL DEFAULT false,
    closed_at          timestamptz,
    closed_day         date,
    created_at         timestamptz NOT NULL DEFAULT now(),
    created_by         uuid,
    updated_at         timestamptz NOT NULL DEFAULT now(),
    updated_by         uuid,
    row_version        integer NOT NULL DEFAULT 1,
    CONSTRAINT chk_cash_session_closed CHECK ((status = 'closed') = (closed_at IS NOT NULL)),
    CONSTRAINT chk_cash_session_pending CHECK ((status <> 'pending_verification') OR (counted_cash IS NOT NULL))
);
CREATE UNIQUE INDEX uq_cash_session_active ON cashier.cash_session (merchant_id, user_id) WHERE status <> 'closed';
CREATE INDEX idx_cash_session_report ON cashier.cash_session (merchant_id, status, opened_at);
CREATE INDEX idx_cash_session_user ON cashier.cash_session (user_id);
CREATE TRIGGER trg_cash_session_touch BEFORE UPDATE ON cashier.cash_session FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
CREATE TRIGGER trg_audit_cashier_session AFTER INSERT OR UPDATE OR DELETE ON cashier.cash_session FOR EACH ROW EXECUTE FUNCTION core.trg_audit_row();
ALTER TABLE cashier.cash_session ENABLE ROW LEVEL SECURITY;
CREATE POLICY cashier_session_isolation ON cashier.cash_session
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_cash_session_tenant_check BEFORE INSERT OR UPDATE ON cashier.cash_session
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok G1: event sesi (append-only) — garis waktu buka/setoran/kas masuk/koreksi/X/tutup/verifikasi
CREATE TABLE cashier.cash_session_event (
    id          uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id  uuid NOT NULL REFERENCES core.company(id),
    merchant_id uuid NOT NULL REFERENCES core.merchant(id),
    session_id  uuid NOT NULL REFERENCES cashier.cash_session(id),
    kind        text NOT NULL CHECK (kind IN ('opened','setoran','cash_in','movement_voided','x_report','close_submitted','close_rejected','close_accepted','force_closed')),
    amount      numeric(15,2),
    actor_id    uuid NOT NULL REFERENCES core.app_user(id),
    reason_id   uuid REFERENCES cashier.reason(id),
    note        text,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    tx_day      date NOT NULL
);
CREATE INDEX idx_cash_session_event_list ON cashier.cash_session_event (session_id, occurred_at);
ALTER TABLE cashier.cash_session_event ENABLE ROW LEVEL SECURITY;
CREATE POLICY cashier_session_event_isolation ON cashier.cash_session_event
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_cash_session_event_tenant_check BEFORE INSERT OR UPDATE ON cashier.cash_session_event
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok G2: pergerakan kas laci (append-only) — setoran (laci -> brankas/bank), kas masuk (brankas -> laci),
-- dan baris cermin koreksi. KONVENSI CERMIN: cermin menyalin kind/destination/approved_by dan menegasikan amount.
CREATE TABLE cashier.cash_movement (
    id           uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id   uuid NOT NULL REFERENCES core.company(id),
    merchant_id  uuid NOT NULL REFERENCES core.merchant(id),
    session_id   uuid NOT NULL REFERENCES cashier.cash_session(id),
    kind         text NOT NULL CHECK (kind IN ('setoran','cash_in')),
    amount       numeric(15,2) NOT NULL CHECK (amount <> 0),
    destination  text NOT NULL CHECK (destination IN ('vault','bank')),
    bank_id      uuid REFERENCES cashier.bank(id),
    reference    text,
    note         text,
    approved_by  uuid NOT NULL REFERENCES core.app_user(id),
    reason_id    uuid REFERENCES cashier.reason(id),
    reversal_of  uuid UNIQUE REFERENCES cashier.cash_movement(id),
    request_id   uuid NOT NULL,
    recorded_by  uuid NOT NULL REFERENCES core.app_user(id),
    recorded_at  timestamptz NOT NULL DEFAULT now(),
    tx_day       date NOT NULL,
    CONSTRAINT uq_cash_movement_request UNIQUE (merchant_id, request_id),
    CONSTRAINT chk_movement_sign CHECK ((reversal_of IS NULL) = (amount > 0)),
    CONSTRAINT chk_movement_void_reason CHECK ((reversal_of IS NULL) OR (reason_id IS NOT NULL)),
    CONSTRAINT chk_movement_destination CHECK ((kind <> 'cash_in') OR (destination = 'vault')),
    CONSTRAINT chk_movement_bank CHECK ((destination <> 'bank') OR (bank_id IS NOT NULL))
);
CREATE INDEX idx_cash_movement_session ON cashier.cash_movement (session_id);
CREATE INDEX idx_cash_movement_day ON cashier.cash_movement (merchant_id, tx_day);
ALTER TABLE cashier.cash_movement ENABLE ROW LEVEL SECURITY;
CREATE POLICY cashier_movement_isolation ON cashier.cash_movement
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_cash_movement_tenant_check BEFORE INSERT OR UPDATE ON cashier.cash_movement
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok H: ledger uang pasien (operations) — append-only; koreksi = baris cermin (reversal_of)
CREATE TABLE operations.payment (
    id               uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id       uuid NOT NULL REFERENCES core.company(id),
    merchant_id      uuid NOT NULL REFERENCES core.merchant(id),
    admission_id     uuid REFERENCES operations.admission(id),
    person_id        uuid NOT NULL REFERENCES core.person(id),
    session_id       uuid REFERENCES cashier.cash_session(id),
    touches_cash     boolean NOT NULL DEFAULT false,
    doc_kind         text NOT NULL CHECK (doc_kind IN ('receipt','cash_out','transfer')),
    doc_no           text CHECK (doc_no ~ '^(RT|BK)-[0-9]{8}-[0-9]{4}$'),
    tx_day           date NOT NULL,
    total_received   numeric(15,2) NOT NULL,
    total_tendered   numeric(15,2) NOT NULL,
    total_change     numeric(15,2) NOT NULL DEFAULT 0,
    total_allocated  numeric(15,2) NOT NULL DEFAULT 0,
    deposit_added    numeric(15,2) NOT NULL DEFAULT 0,
    deposit_applied  numeric(15,2) NOT NULL DEFAULT 0,
    discount_amount  numeric(15,2) NOT NULL DEFAULT 0,
    note             text,
    request_id       uuid NOT NULL,
    recorded_by      uuid NOT NULL REFERENCES core.app_user(id),
    recorded_at      timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT uq_payment_doc_no UNIQUE (merchant_id, doc_no),
    CONSTRAINT uq_payment_request UNIQUE (merchant_id, request_id),
    CONSTRAINT chk_payment_doc_kind CHECK ((doc_kind = 'transfer') = (doc_no IS NULL)),
    CONSTRAINT chk_payment_cash_session CHECK ((NOT touches_cash) OR (session_id IS NOT NULL))
);
CREATE INDEX idx_payment_merchant_day ON operations.payment (merchant_id, tx_day);
CREATE INDEX idx_payment_admission ON operations.payment (admission_id);
ALTER TABLE operations.payment ENABLE ROW LEVEL SECURITY;
CREATE POLICY payment_isolation ON operations.payment
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_payment_tenant_check BEFORE INSERT OR UPDATE ON operations.payment
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

CREATE TABLE operations.payment_line (
    id            uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id    uuid NOT NULL REFERENCES core.company(id),
    merchant_id   uuid NOT NULL REFERENCES core.merchant(id),
    payment_id    uuid NOT NULL REFERENCES operations.payment(id),
    session_id    uuid REFERENCES cashier.cash_session(id),
    method_id     uuid NOT NULL REFERENCES cashier.payment_method(id),
    direction     text NOT NULL CHECK (direction IN ('in','out')),
    amount        numeric(15,2) NOT NULL CHECK (amount <> 0),
    -- tendered NOT NULL (spec T.2): baris non-tunai 'in' -> server mengisi tendered = amount; baris 'out' -> 0; cermin menegasikan.
    tendered      numeric(15,2) NOT NULL,
    change_amount numeric(15,2) NOT NULL DEFAULT 0,
    reference     text,
    reversal_of   uuid UNIQUE REFERENCES operations.payment_line(id),
    -- KONVENSI CERMIN (spec T.2): cermin menyalin direction/method_id dan MENEGASIKAN amount, tendered, change_amount.
    CONSTRAINT chk_payment_line_sign CHECK (
        (reversal_of IS NULL AND (((direction = 'in') AND amount > 0 AND change_amount >= 0)
                               OR ((direction = 'out') AND amount < 0 AND change_amount = 0)))
        OR (reversal_of IS NOT NULL AND (((direction = 'in') AND amount < 0 AND change_amount <= 0)
                                      OR ((direction = 'out') AND amount > 0 AND change_amount = 0)))
    ),
    CONSTRAINT chk_payment_line_out CHECK ((direction <> 'out') OR (change_amount = 0)),
    CONSTRAINT chk_payment_line_tendered CHECK ((reversal_of IS NOT NULL) OR tendered >= amount)
);
CREATE INDEX idx_payment_line_payment ON operations.payment_line (payment_id);
CREATE INDEX idx_payment_line_session ON operations.payment_line (session_id);
ALTER TABLE operations.payment_line ENABLE ROW LEVEL SECURITY;
CREATE POLICY payment_line_isolation ON operations.payment_line
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_payment_line_tenant_check BEFORE INSERT OR UPDATE ON operations.payment_line
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

CREATE TABLE operations.payment_allocation (
    id             uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id     uuid NOT NULL REFERENCES core.company(id),
    merchant_id    uuid NOT NULL REFERENCES core.merchant(id),
    payment_id     uuid NOT NULL REFERENCES operations.payment(id),
    admission_id   uuid NOT NULL REFERENCES operations.admission(id),
    account_id     uuid NOT NULL REFERENCES operations.billing_account(id),
    source         text NOT NULL CHECK (source IN ('money','deposit','discount','refund')),
    amount         numeric(15,2) NOT NULL CHECK (amount <> 0),
    discount_type  text CHECK (discount_type IN ('percent','nominal')),
    discount_value numeric(15,2),
    reason_id      uuid REFERENCES cashier.reason(id),
    reversal_of    uuid UNIQUE REFERENCES operations.payment_allocation(id),
    -- KONVENSI CERMIN (spec T.2): cermin menyalin source/discount_type/discount_value/reason_id dan MENEGASIKAN amount.
    CONSTRAINT chk_payment_allocation_sign CHECK (
        (reversal_of IS NULL AND (source <> 'refund') = (amount > 0))
        OR (reversal_of IS NOT NULL AND (source <> 'refund') = (amount < 0))
    ),
    CONSTRAINT chk_payment_allocation_discount CHECK ((source <> 'discount')
        OR (discount_type IS NOT NULL AND discount_value IS NOT NULL AND reason_id IS NOT NULL))
);
CREATE INDEX idx_payment_allocation_admission ON operations.payment_allocation (admission_id);
CREATE INDEX idx_payment_allocation_payment ON operations.payment_allocation (payment_id);
ALTER TABLE operations.payment_allocation ENABLE ROW LEVEL SECURITY;
CREATE POLICY payment_allocation_isolation ON operations.payment_allocation
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_payment_allocation_tenant_check BEFORE INSERT OR UPDATE ON operations.payment_allocation
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

CREATE TABLE operations.payment_void (
    id          uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id  uuid NOT NULL REFERENCES core.company(id),
    merchant_id uuid NOT NULL REFERENCES core.merchant(id),
    payment_id  uuid NOT NULL UNIQUE REFERENCES operations.payment(id),
    reason_id   uuid NOT NULL REFERENCES cashier.reason(id),
    note        text,
    session_id  uuid REFERENCES cashier.cash_session(id),
    voided_by   uuid NOT NULL REFERENCES core.app_user(id),
    voided_at   timestamptz NOT NULL DEFAULT now(),
    tx_day      date NOT NULL
);
ALTER TABLE operations.payment_void ENABLE ROW LEVEL SECURITY;
CREATE POLICY payment_void_isolation ON operations.payment_void
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_payment_void_tenant_check BEFORE INSERT OR UPDATE ON operations.payment_void
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok I: pengajuan pengembalian dana non-tunai (satu baris per pengajuan).
-- TANPA trigger audit: nomor rekening pasien tidak boleh masuk log (AC-28); jejak keputusan ada di kolom decided_*.
CREATE TABLE cashier.refund_request (
    id                  uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id          uuid NOT NULL REFERENCES core.company(id),
    merchant_id         uuid NOT NULL REFERENCES core.merchant(id),
    person_id           uuid NOT NULL REFERENCES core.person(id),
    admission_id        uuid REFERENCES operations.admission(id),
    source              text NOT NULL CHECK (source IN ('credit','deposit')),
    amount              numeric(15,2) NOT NULL CHECK (amount > 0),
    method_id           uuid NOT NULL REFERENCES cashier.payment_method(id),
    bank_id             uuid NOT NULL REFERENCES cashier.bank(id),
    account_number      text NOT NULL CHECK (char_length(account_number) BETWEEN 4 AND 40),
    account_name        text NOT NULL CHECK (char_length(account_name) BETWEEN 1 AND 120),
    reason_id           uuid NOT NULL REFERENCES cashier.reason(id),
    note                text,
    status              text NOT NULL DEFAULT 'requested' CHECK (status IN ('requested','paid','rejected')),
    requested_by        uuid NOT NULL REFERENCES core.app_user(id),
    requested_at        timestamptz NOT NULL DEFAULT now(),
    decided_by          uuid REFERENCES core.app_user(id),
    decided_at          timestamptz,
    decision            text CHECK (decision IN ('paid','rejected')),
    decision_reason_id  uuid REFERENCES cashier.reason(id),
    paid_reference      text,
    payment_id          uuid REFERENCES operations.payment(id),
    request_id          uuid NOT NULL,
    tx_day              date NOT NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    created_by          uuid,
    updated_at          timestamptz NOT NULL DEFAULT now(),
    updated_by          uuid,
    row_version         integer NOT NULL DEFAULT 1,
    CONSTRAINT chk_refund_request_credit CHECK ((source <> 'credit') OR (admission_id IS NOT NULL)),
    CONSTRAINT chk_refund_request_decided CHECK ((status = 'requested') = (decided_at IS NULL)),
    CONSTRAINT chk_refund_request_paid CHECK ((decision <> 'paid') OR (paid_reference IS NOT NULL)),
    CONSTRAINT uq_refund_request_request UNIQUE (merchant_id, request_id)
);
CREATE INDEX idx_refund_request_queue ON cashier.refund_request (merchant_id, status, requested_at);
CREATE TRIGGER trg_refund_request_touch BEFORE UPDATE ON cashier.refund_request FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE cashier.refund_request ENABLE ROW LEVEL SECURITY;
CREATE POLICY cashier_refund_request_isolation ON cashier.refund_request
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_refund_request_tenant_check BEFORE INSERT OR UPDATE ON cashier.refund_request
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok J: uang muka pasien (append-only); saldo = SUM(amount) per pasien per merchant
CREATE TABLE operations.deposit (
    id                uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id        uuid NOT NULL REFERENCES core.company(id),
    merchant_id       uuid NOT NULL REFERENCES core.merchant(id),
    person_id         uuid NOT NULL REFERENCES core.person(id),
    admission_id      uuid REFERENCES operations.admission(id),
    payment_id        uuid REFERENCES operations.payment(id),
    refund_request_id uuid REFERENCES cashier.refund_request(id),
    kind              text NOT NULL CHECK (kind IN ('topup','apply','withdraw_cash','withdraw_transfer','credit_transfer')),
    amount            numeric(15,2) NOT NULL CHECK (amount <> 0),
    reversal_of       uuid UNIQUE REFERENCES operations.deposit(id),
    recorded_at       timestamptz NOT NULL DEFAULT now(),
    tx_day            date NOT NULL,
    CONSTRAINT chk_deposit_sign CHECK (
        (reversal_of IS NULL AND (
            (kind IN ('topup','credit_transfer') AND amount > 0) OR
            (kind IN ('apply','withdraw_cash','withdraw_transfer') AND amount < 0)))
        OR
        (reversal_of IS NOT NULL AND (
            (kind IN ('topup','credit_transfer') AND amount < 0) OR
            (kind IN ('apply','withdraw_cash','withdraw_transfer') AND amount > 0)))
    ),
    CONSTRAINT chk_deposit_apply CHECK ((kind <> 'apply') OR (admission_id IS NOT NULL))
);
CREATE INDEX idx_deposit_person ON operations.deposit (merchant_id, person_id);
ALTER TABLE operations.deposit ENABLE ROW LEVEL SECURITY;
CREATE POLICY deposit_isolation ON operations.deposit
    USING (merchant_id = current_setting('app.current_merchant_id')::uuid);
CREATE TRIGGER trg_deposit_tenant_check BEFORE INSERT OR UPDATE ON operations.deposit
    FOR EACH ROW EXECUTE FUNCTION trg_check_tenant_consistency();

-- Blok K: seed master untuk merchant yang sudah ada (idempoten).
-- Merchant BARU di-seed lazily saat baca pertama (cashier_method.sql / cashier_reason.sql).
INSERT INTO cashier.payment_method (company_id, merchant_id, code, name, kind, sort_order)
SELECT m.company_id, m.id, v.code, v.name, v.kind, v.sort_order
FROM core.merchant m
CROSS JOIN (VALUES
    ('cash',        'Tunai',           'cash',        10),
    ('card_debit',  'Kartu Debit',     'card_debit',  20),
    ('card_credit', 'Kartu Kredit',    'card_credit', 30),
    ('transfer',    'Transfer Bank',   'transfer',    40),
    ('qris',        'QRIS/E-Wallet', 'qris',        50)
) AS v(code, name, kind, sort_order)
WHERE m.deleted_at IS NULL
ON CONFLICT DO NOTHING;

INSERT INTO cashier.reason (company_id, merchant_id, category, code, name, sort_order, is_system)
SELECT m.company_id, m.id, v.category, v.code, v.name, v.sort_order, true
FROM core.merchant m
CROSS JOIN (VALUES
    ('discount',          'policy',           'Kebijakan klinik',              10),
    ('discount',          'unable_to_pay',    'Pasien kurang mampu',           20),
    ('discount',          'employee',         'Karyawan dan keluarga',          30),
    ('discount',          'program',          'Program atau promo',            40),
    ('discount',          'other',            'Lainnya',                        99),
    ('receipt_void',      'wrong_method',     'Salah metode pembayaran',        10),
    ('receipt_void',      'wrong_amount',     'Salah jumlah',                   20),
    ('receipt_void',      'wrong_patient',    'Salah pasien atau kunjungan',    30),
    ('receipt_void',      'duplicate',        'Pembayaran ganda',               40),
    ('receipt_void',      'other',            'Lainnya',                        99),
    ('refund_request',    'overpayment',      'Kelebihan bayar',                10),
    ('refund_request',    'deposit_return',   'Pengembalian saldo uang muka',   20),
    ('refund_request',    'cancelled_service','Layanan dibatalkan',             30),
    ('refund_request',    'other',            'Lainnya',                        99),
    ('refund_reject',     'invalid_account',  'Data rekening tidak valid',      10),
    ('refund_reject',     'not_entitled',     'Bukan hak pasien',               20),
    ('refund_reject',     'duplicate',        'Pengajuan ganda',                30),
    ('refund_reject',     'other',            'Lainnya',                        99),
    ('shift_variance',    'change_shortage',  'Kekurangan kembalian',           10),
    ('shift_variance',    'counting_error',   'Kesalahan hitung',               20),
    ('shift_variance',    'unrecorded',       'Transaksi tidak tercatat',       30),
    ('shift_variance',    'other',            'Lainnya',                        99),
    ('shift_force_close', 'user_inactive',    'User dicabut aksesnya',          10),
    ('shift_force_close', 'user_absent',      'User tidak hadir',               20),
    ('shift_force_close', 'other',            'Lainnya',                        99),
    ('shift_verify_reject','count_mismatch',  'Hitungan tidak cocok',           10),
    ('shift_verify_reject','incomplete',      'Setoran belum lengkap',          20),
    ('shift_verify_reject','other',           'Lainnya',                        99),
    ('line_void',         'wrong_item',       'Salah item atau tarif',          10),
    ('line_void',         'not_performed',    'Tindakan tidak dilakukan',       20),
    ('line_void',         'duplicate_item',   'Item ganda',                     30),
    ('line_void',         'other',            'Lainnya',                        99),
    ('movement_void',     'wrong_amount',     'Jumlah salah ketik',             10),
    ('movement_void',     'wrong_destination','Tujuan atau sumber salah',       20),
    ('movement_void',     'wrong_bank',       'Bank tujuan salah',              30),
    ('movement_void',     'duplicate_entry',  'Pencatatan ganda',               40),
    ('movement_void',     'other',            'Lainnya',                        99)
) AS v(category, code, name, sort_order)
WHERE m.deleted_at IS NULL
ON CONFLICT DO NOTHING;

INSERT INTO cashier.bank (company_id, merchant_id, code, name, sort_order, is_system)
SELECT m.company_id, m.id, v.code, v.name, v.sort_order, true
FROM core.merchant m
CROSS JOIN (VALUES
    ('bca',         'BCA',                10),
    ('mandiri',     'Mandiri',            20),
    ('bri',         'BRI',                30),
    ('bni',         'BNI',                40),
    ('cimb_niaga',  'CIMB Niaga',         50),
    ('permata',     'Permata',            60),
    ('danamon',     'Danamon',            70),
    ('btn',         'BTN',                80),
    ('bsi',         'BSI',                90),
    ('muamalat',    'Muamalat',          100),
    ('ocbc_nisp',   'OCBC NISP',         110),
    ('uob',         'UOB',               120),
    ('maybank',     'Maybank',           130),
    ('jago',        'Bank Jago',         140),
    ('seabank',     'Seabank',           150),
    ('bank_neo',    'Bank Neo Commerce', 160),
    ('digibank',    'Digibank by DBS',   170),
    ('sampoerna',   'Bank Sampoerna',    180),
    ('btpn',        'BTPN',              190),
    ('arthagraha',  'Bank Artha Graha',  200)
) AS v(code, name, sort_order)
WHERE m.deleted_at IS NULL
ON CONFLICT DO NOTHING;

-- Blok L: izin kasir (7) — UUID seri 0004 lanjutan 071-077 (pola 000139:155-162)
INSERT INTO core.permission (id, code, description, module) VALUES
  ('00000000-0000-0000-0004-000000000071', 'cashier.payment.create',  'Menerima pembayaran, uang muka, pembatalan kwitansi, pengembalian tunai', 'cashier'),
  ('00000000-0000-0000-0004-000000000072', 'cashier.session.manage', 'Buka shift, setoran, kas masuk, tutup shift', 'cashier'),
  ('00000000-0000-0000-0004-000000000073', 'cashier.session.verify',  'Verifikasi tutup shift, koreksi pergerakan kas, tutup paksa', 'cashier'),
  ('00000000-0000-0000-0004-000000000074', 'cashier.method.manage',  'Master data kasir: metode, alasan, bank, pengaturan', 'cashier'),
  ('00000000-0000-0000-0004-000000000075', 'cashier.discount.manage', 'Memberikan diskon tagihan', 'cashier'),
  ('00000000-0000-0000-0004-000000000076', 'cashier.refund.approve', 'Menyetujui, membayar, menolak pengembalian dana non-tunai', 'cashier'),
  ('00000000-0000-0000-0004-000000000077', 'reporting.cash.view',    'Laporan kasir', 'reporting')
ON CONFLICT DO NOTHING;

-- Blok M: role template (pola 000139:173-197) — Kasir HANYA bayar + shift
INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('cashier.payment.create','cashier.session.manage')
WHERE tr.name = 'Kasir'
ON CONFLICT DO NOTHING;

INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('cashier.session.verify','cashier.method.manage','cashier.discount.manage','cashier.refund.approve','reporting.cash.view')
WHERE tr.name IN ('Admin Klinik','Admin RS','Manajemen')
ON CONFLICT DO NOTHING;

INSERT INTO core.template_role_permission (template_role_id, permission_id)
SELECT tr.id, p.id
FROM core.template_role tr
JOIN core.template t ON t.id = tr.template_id AND t.scope = 'platform' AND t.kind = 'role'
JOIN core.permission p ON p.code IN ('cashier.payment.create','cashier.session.manage','cashier.session.verify','cashier.method.manage','cashier.discount.manage','cashier.refund.approve','reporting.cash.view')
WHERE tr.name = 'Owner'
ON CONFLICT DO NOTHING;

-- Blok N: role merchant EXISTING by name (pola 000139:199-210)
INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('cashier.payment.create','cashier.session.manage')
WHERE r.name = 'Kasir' AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('cashier.session.verify','cashier.method.manage','cashier.discount.manage','cashier.refund.approve','reporting.cash.view')
WHERE r.name IN ('Admin Klinik','Admin RS','Manajemen') AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

INSERT INTO core.role_permission (role_id, permission_id)
SELECT r.id, p.id FROM core.role r
JOIN core.permission p ON p.code IN ('cashier.payment.create','cashier.session.manage','cashier.session.verify','cashier.method.manage','cashier.discount.manage','cashier.refund.approve','reporting.cash.view')
WHERE r.name = 'Owner' AND r.is_system AND r.deleted_at IS NULL
ON CONFLICT DO NOTHING;

UPDATE core.template SET version = version + 1
WHERE scope = 'platform' AND kind = 'role' AND code IN ('klinik_pratama','klinik_utama','rumah_sakit');

-- Blok O: grant runtime — pola PERSIS 000140:3-7 (000139 dulu lupa USAGE skema: lolos test karena
-- testcontainers berjalan sebagai owner, DB live 42501) + cabut UPDATE/DELETE pada tabel append-only
GRANT USAGE ON SCHEMA cashier TO app_runtime;
ALTER DEFAULT PRIVILEGES IN SCHEMA cashier GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_runtime;
ALTER DEFAULT PRIVILEGES IN SCHEMA cashier GRANT USAGE, SELECT ON SEQUENCES TO app_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA cashier TO app_runtime;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA cashier TO app_runtime;
REVOKE UPDATE, DELETE ON cashier.cash_session_event, cashier.cash_movement FROM app_runtime;
GRANT SELECT, INSERT ON operations.payment, operations.payment_line, operations.payment_allocation,
    operations.payment_void, operations.deposit TO app_runtime;
REVOKE UPDATE, DELETE ON operations.payment, operations.payment_line, operations.payment_allocation,
    operations.payment_void, operations.deposit FROM app_runtime;

COMMIT;
