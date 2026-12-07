-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conname = 'contacts_preferred_channel_check'
          AND conrelid = 'contacts'::regclass
    ) THEN
        ALTER TABLE contacts
            ADD CONSTRAINT contacts_preferred_channel_check
            CHECK (preferred_channel IS NULL OR preferred_channel IN ('sms', 'call', 'email'));
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE contacts
    DROP CONSTRAINT IF EXISTS contacts_preferred_channel_check;
-- +goose StatementEnd
