-- nexqia-api/migrations/000137_auth_event.down.sql
DELETE FROM partman.part_config WHERE parent_table = 'core.auth_event';
DROP TABLE IF EXISTS core.auth_event CASCADE;
