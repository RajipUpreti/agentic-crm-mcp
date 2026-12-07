-- +goose Up
-- +goose StatementBegin
CREATE TABLE client_checkins (
    id              UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id         UUID NOT NULL REFERENCES firms(id),
    contact_id      UUID NULL REFERENCES contacts(id),
    matter_id       UUID NULL REFERENCES matters(id),
    mode            TEXT NOT NULL CHECK (mode IN ('in_office', 'online_waiting')),
    state           TEXT NOT NULL DEFAULT 'checked_in' CHECK (state IN ('checked_in', 'needs_disambiguation', 'in_session', 'completed', 'cancelled')),
    office_name     TEXT NULL,
    channel_label   TEXT NULL,
    visitor_name    TEXT NOT NULL,
    appointment_ref TEXT NULL,
    notes           TEXT NULL,
    checked_in_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    called_at       TIMESTAMPTZ NULL,
    completed_at    TIMESTAMPTZ NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_client_checkins_firm_state_time
    ON client_checkins (firm_id, state, checked_in_at DESC);

CREATE INDEX idx_client_checkins_firm_mode_time
    ON client_checkins (firm_id, mode, checked_in_at DESC);

ALTER TABLE client_checkins ENABLE ROW LEVEL SECURITY;
ALTER TABLE client_checkins FORCE ROW LEVEL SECURITY;

CREATE POLICY client_checkins_firm_isolation ON client_checkins
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP POLICY IF EXISTS client_checkins_firm_isolation ON client_checkins;
DROP TABLE IF EXISTS client_checkins;
-- +goose StatementEnd
