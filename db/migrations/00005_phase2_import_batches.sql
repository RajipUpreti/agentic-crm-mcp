-- +goose Up
-- +goose StatementBegin
CREATE TABLE legacy_import_batches (
    id                       UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id                  UUID NOT NULL REFERENCES firms(id),
    source_system            TEXT NOT NULL CHECK (source_system IN ('agentcis', 'workflow_sheet')),
    dry_run                  BOOLEAN NOT NULL DEFAULT false,
    status                   TEXT NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'completed', 'failed')),
    created_count            INTEGER NOT NULL DEFAULT 0 CHECK (created_count >= 0),
    updated_or_linked_count  INTEGER NOT NULL DEFAULT 0 CHECK (updated_or_linked_count >= 0),
    conflict_count           INTEGER NOT NULL DEFAULT 0 CHECK (conflict_count >= 0),
    failed_count             INTEGER NOT NULL DEFAULT 0 CHECK (failed_count >= 0),
    duration_ms              BIGINT NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    created_by               TEXT NOT NULL,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at             TIMESTAMPTZ
);

ALTER TABLE legacy_import_records
    ALTER COLUMN target_id DROP NOT NULL,
    ADD COLUMN batch_id UUID REFERENCES legacy_import_batches(id),
    ADD COLUMN state TEXT NOT NULL DEFAULT 'imported'
        CHECK (state IN ('imported', 'conflict', 'failed')),
    ADD COLUMN error_code TEXT;

CREATE INDEX idx_legacy_import_batches_firm_created
    ON legacy_import_batches (firm_id, created_at DESC);

CREATE INDEX idx_legacy_import_records_batch
    ON legacy_import_records (firm_id, batch_id)
    WHERE batch_id IS NOT NULL;

ALTER TABLE legacy_import_batches ENABLE ROW LEVEL SECURITY;
ALTER TABLE legacy_import_batches FORCE ROW LEVEL SECURITY;

CREATE POLICY legacy_import_batches_firm_isolation ON legacy_import_batches
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP POLICY IF EXISTS legacy_import_batches_firm_isolation ON legacy_import_batches;
DROP INDEX IF EXISTS idx_legacy_import_records_batch;
ALTER TABLE legacy_import_records
    DROP COLUMN IF EXISTS error_code,
    DROP COLUMN IF EXISTS state,
    DROP COLUMN IF EXISTS batch_id,
    ALTER COLUMN target_id SET NOT NULL;
DROP TABLE IF EXISTS legacy_import_batches;
-- +goose StatementEnd
