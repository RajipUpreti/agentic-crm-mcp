-- +goose Up
-- +goose StatementBegin
ALTER TABLE firms
    ADD COLUMN clerk_org_id TEXT UNIQUE,
    ADD COLUMN deleted_at TIMESTAMPTZ;

CREATE POLICY firms_clerk_org_scope ON firms
    USING (clerk_org_id = NULLIF(current_setting('app.current_clerk_org', true), ''))
    WITH CHECK (clerk_org_id = NULLIF(current_setting('app.current_clerk_org', true), ''));

CREATE TABLE users (
    id              UUID PRIMARY KEY DEFAULT uuidv7(),
    clerk_user_id   TEXT NOT NULL UNIQUE,
    email           TEXT,
    full_name       TEXT,
    deleted_at      TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TRIGGER trg_users_updated_at
    BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE users ENABLE ROW LEVEL SECURITY;
ALTER TABLE users FORCE ROW LEVEL SECURITY;

CREATE POLICY users_clerk_identity_scope ON users
    USING (clerk_user_id = NULLIF(current_setting('app.current_clerk_user', true), ''))
    WITH CHECK (clerk_user_id = NULLIF(current_setting('app.current_clerk_user', true), ''));
-- +goose StatementEnd

-- +goose Down
-- Destructive rollback: removes all Clerk identities and metadata provisioned after this migration.
-- +goose StatementBegin
DROP POLICY IF EXISTS users_clerk_identity_scope ON users;
DROP TRIGGER IF EXISTS trg_users_updated_at ON users;
DROP TABLE IF EXISTS users;

DROP POLICY IF EXISTS firms_clerk_org_scope ON firms;
ALTER TABLE firms
    DROP COLUMN IF EXISTS deleted_at,
    DROP COLUMN IF EXISTS clerk_org_id;
-- +goose StatementEnd