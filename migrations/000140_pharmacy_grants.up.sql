-- grants schema pharmacy + default privileges + existing objects to app_runtime
-- (000139 lupa grant — lolos test karena testcontainers pakai owner; DB live 42501)
GRANT USAGE ON SCHEMA pharmacy TO app_runtime;
ALTER DEFAULT PRIVILEGES IN SCHEMA pharmacy GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_runtime;
ALTER DEFAULT PRIVILEGES IN SCHEMA pharmacy GRANT USAGE, SELECT ON SEQUENCES TO app_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA pharmacy TO app_runtime;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA pharmacy TO app_runtime;
