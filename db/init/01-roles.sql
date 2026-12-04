-- Mandala CRM PostgreSQL role & privilege bootstrap
-- Executed by postgres superuser on initial cluster creation.

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mandala_admin') THEN
        CREATE ROLE mandala_admin WITH
            LOGIN
            NOSUPERUSER
            NOCREATEDB
            NOCREATEROLE
            NOREPLICATION
            PASSWORD 'mandala_admin_dev';
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mandala_app') THEN
        CREATE ROLE mandala_app WITH
            LOGIN
            NOSUPERUSER
            NOCREATEDB
            NOCREATEROLE
            NOREPLICATION
            NOBYPASSRLS
            PASSWORD 'mandala_app_dev';
    END IF;
END
$$;

REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA public TO mandala_admin;
GRANT USAGE ON SCHEMA public TO mandala_app;

-- Grant DML on all tables and sequences created by mandala_admin migrations to mandala_app.
-- Tenant/matter tables remain protected by FORCE ROW LEVEL SECURITY.
ALTER DEFAULT PRIVILEGES FOR ROLE mandala_admin IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO mandala_app;

ALTER DEFAULT PRIVILEGES FOR ROLE mandala_admin IN SCHEMA public
    GRANT USAGE, SELECT ON SEQUENCES TO mandala_app;
