-- nexqia-api/migrations/000137_auth_event.up.sql
-- Session lifecycle trail (spec 2026-09-15-session-refresh-token R10): one row per
-- login/logout/revoke/expire/reuse/device-limit event. Written only inside a tenant
-- transaction (RLS below); no token, hash or patient data ever lands here. Monthly
-- partitions like core.audit_log (000012) so old partitions can be detached later.
-- No trg_check_tenant_consistency trigger: that function reads NEW.merchant_id and
-- this table has no merchant column (000001:32-43).
CREATE TABLE core.auth_event (
    id          uuid NOT NULL DEFAULT uuid_generate_v7(),
    company_id  uuid NOT NULL,
    user_id     uuid,
    event_type  text NOT NULL CHECK (event_type IN ('login_success','login_failed','logout',
                 'session_revoked','session_expired','refresh_reuse','device_limit_reached')),
    session_id  uuid,
    device_id   text,
    client_ip   inet,
    detail      jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
CREATE INDEX idx_auth_event_company_time ON core.auth_event (company_id, created_at DESC);
CREATE INDEX idx_auth_event_user_time ON core.auth_event (user_id, created_at DESC);
ALTER TABLE core.auth_event ENABLE ROW LEVEL SECURITY;
CREATE POLICY auth_event_isolation ON core.auth_event
    USING (company_id = current_setting('app.current_company_id')::uuid);
SELECT partman.create_parent(
    p_parent_table => 'core.auth_event',
    p_control      => 'created_at',
    p_interval     => '1 month'
);
