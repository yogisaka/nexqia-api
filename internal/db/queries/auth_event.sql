-- internal/db/queries/auth_event.sql
-- core.auth_event (spec 2026-09-15-session-refresh-token R10)

-- name: CreateAuthEvent :exec
INSERT INTO core.auth_event
    (company_id, user_id, event_type, session_id, device_id, client_ip, detail)
VALUES ($1, $2, $3, $4, $5, $6, $7);
