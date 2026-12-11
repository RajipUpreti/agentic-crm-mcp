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

CREATE UNIQUE INDEX IF NOT EXISTS uq_contacts_legacy_agentcis
    ON contacts (firm_id, legacy_agentcis_id)
    WHERE legacy_agentcis_id IS NOT NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- Columns and the legacy index predate this compatibility migration; keep them intact on rollback.
SELECT 1;
-- +goose StatementEnd
