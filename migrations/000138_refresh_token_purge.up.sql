-- nexqia-api/migrations/000138_refresh_token_purge.up.sql
-- Batched cleanup for core.refresh_token (spec 2026-09-15-session-refresh-token R6).
-- The table is RLS-protected and the purge worker runs on the plain pool without a
-- tenant GUC, so the DELETE lives in a SECURITY DEFINER function (precedents:
-- platform.suspend_company 000040, core.purge_emails 000052). The newest row of each
-- (user_id, device_id) is never deleted: core.user_device_seen (000052:99-107) reads
-- "has this user ever had a session on this device" from this table, so deleting the
-- last row would make a returning device look new and trigger a false alert.
CREATE FUNCTION core.purge_expired_refresh_tokens(p_batch int)
RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER SET search_path = core, pg_temp AS $$
DECLARE
    v_deleted integer;
BEGIN
    WITH victim AS (
        SELECT rt.id
        FROM core.refresh_token rt
        WHERE rt.expires_at < now() - interval '7 days'
          AND rt.issued_at < (
              SELECT MAX(newest.issued_at)
              FROM core.refresh_token newest
              WHERE newest.user_id = rt.user_id AND newest.device_id = rt.device_id
          )
        LIMIT GREATEST(p_batch, 1)
    )
    DELETE FROM core.refresh_token rt
    USING victim
    WHERE rt.id = victim.id;
    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END;
$$;
REVOKE ALL ON FUNCTION core.purge_expired_refresh_tokens(int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION core.purge_expired_refresh_tokens(int) TO app_runtime;
