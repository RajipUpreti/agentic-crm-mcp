-- +goose Up
-- +goose StatementBegin
ALTER TABLE contacts
    ADD COLUMN IF NOT EXISTS first_name TEXT,
    ADD COLUMN IF NOT EXISTS last_name TEXT,
    ADD COLUMN IF NOT EXISTS street TEXT,
    ADD COLUMN IF NOT EXISTS state TEXT,
    ADD COLUMN IF NOT EXISTS postcode TEXT,
    ADD COLUMN IF NOT EXISTS country TEXT,
    ADD COLUMN IF NOT EXISTS office_legacy_id BIGINT,
    ADD COLUMN IF NOT EXISTS assignee_legacy_id BIGINT,
    ADD COLUMN IF NOT EXISTS visa_subclass TEXT,
    ADD COLUMN IF NOT EXISTS visa_type TEXT,
    ADD COLUMN IF NOT EXISTS visa_verified BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS is_archived BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS sources JSONB NOT NULL DEFAULT 'null'::jsonb,
    ADD COLUMN IF NOT EXISTS source_created_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS source_updated_at TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE contacts
    DROP COLUMN IF EXISTS source_updated_at,
    DROP COLUMN IF EXISTS source_created_at,
    DROP COLUMN IF EXISTS sources,
    DROP COLUMN IF EXISTS is_archived,
    DROP COLUMN IF EXISTS visa_verified,
    DROP COLUMN IF EXISTS visa_type,
    DROP COLUMN IF EXISTS visa_subclass,
    DROP COLUMN IF EXISTS assignee_legacy_id,
    DROP COLUMN IF EXISTS office_legacy_id,
    DROP COLUMN IF EXISTS country,
    DROP COLUMN IF EXISTS postcode,
    DROP COLUMN IF EXISTS state,
    DROP COLUMN IF EXISTS street,
    DROP COLUMN IF EXISTS last_name,
    DROP COLUMN IF EXISTS first_name;
-- +goose StatementEnd
