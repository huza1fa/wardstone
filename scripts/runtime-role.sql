-- Grants the least the running service needs. Run it as the database owner
-- after every "wardstone migrate", then point WARDSTONE_DATABASE_URL at this
-- role. Running it again is safe.
--
--   psql "$WARDSTONE_MIGRATION_DATABASE_URL" -v ON_ERROR_STOP=1 -f scripts/runtime-role.sql
--   psql "$WARDSTONE_MIGRATION_DATABASE_URL" -c '\password wardstone_runtime'
--
-- The role cannot change the schema, or update, delete, or truncate evidence,
-- messages, proposals, and audit events.
DO $$
DECLARE
    target text := quote_ident(current_schema());
    item text;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'wardstone_runtime') THEN
        CREATE ROLE wardstone_runtime LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE;
    END IF;
    EXECUTE format('REVOKE ALL ON ALL TABLES IN SCHEMA %s FROM wardstone_runtime', target);
    EXECUTE format('GRANT USAGE ON SCHEMA %s TO wardstone_runtime', target);
    EXECUTE format('GRANT SELECT, INSERT ON ALL TABLES IN SCHEMA %s TO wardstone_runtime', target);
    EXECUTE format('REVOKE INSERT ON %s.schema_migrations FROM wardstone_runtime', target);
    FOREACH item IN ARRAY ARRAY['investigations', 'jobs', 'approvals', 'executions', 'message_deliveries',
        'workflow_runs', 'workflow_steps', 'test_group_state'] LOOP
        EXECUTE format('GRANT UPDATE ON %s.%I TO wardstone_runtime', target, item);
    END LOOP;
END;
$$;
