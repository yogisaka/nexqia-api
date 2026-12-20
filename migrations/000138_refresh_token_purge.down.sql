-- nexqia-api/migrations/000138_refresh_token_purge.down.sql
DROP FUNCTION IF EXISTS core.purge_expired_refresh_tokens(int);
