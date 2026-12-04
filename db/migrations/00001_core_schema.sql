-- +goose Up

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION set_updated_at()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- 1. Firms (tenant boundary table; isolated via app.current_firm)
CREATE TABLE firms (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    slug TEXT UNIQUE NOT NULL CHECK (slug ~ '^[a-z0-9_]+$'),
    name TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TRIGGER trg_firms_updated_at
    BEFORE UPDATE ON firms
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE firms ENABLE ROW LEVEL SECURITY;
ALTER TABLE firms FORCE ROW LEVEL SECURITY;

CREATE POLICY firms_isolation ON firms
    USING (id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 2. Contacts (core identity, safe-contact controls, CRM lifecycle & Agentcis cross-refs)
CREATE TABLE contacts (
    id                        UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id                   UUID NOT NULL,
    office_name               TEXT,                          -- branch.name ("Sydney Office")

    -- Legacy Agentcis cross-references (idempotent re-imports)
    legacy_agentcis_id        BIGINT,
    legacy_internal_id        TEXT,                          -- "MANDALA:-5577"
    client_identifier         TEXT,

    -- Core identity
    full_name                 TEXT NOT NULL,
    aliases                   TEXT[] NOT NULL DEFAULT '{}',
    dob                       DATE,
    gender                    TEXT,
    country_of_passport       TEXT,                          -- "Nepal"
    passport_number           TEXT,
    country_of_residence      TEXT,                          -- "Australia"
    city                      TEXT,

    -- Contact details & safe-contact controls
    phone_e164                TEXT,                          -- "+61406650266"
    phone_verified_at         TIMESTAMPTZ,
    phone_verification_source TEXT,
    is_shared_number          BOOLEAN NOT NULL DEFAULT FALSE,
    email                     TEXT,
    secondary_email           TEXT,
    preferred_channel         TEXT,                          -- 'sms', 'call', 'email'
    safe_contact_notes        TEXT,

    -- CRM lifecycle & attribution
    status                    TEXT NOT NULL DEFAULT 'Lead',
    source_title              TEXT,                          -- "Office Check-In"
    sub_agent_name            TEXT,
    assignee_id               UUID,
    tags                      TEXT[] NOT NULL DEFAULT '{}',  -- merged & deduped from tag + tags
    interested_services       TEXT[] NOT NULL DEFAULT '{}',
    education_degree_levels   TEXT[] NOT NULL DEFAULT '{}',
    preferred_intake          TEXT,                          -- normalised "-" -> NULL
    lost_reason_id            BIGINT,
    lost_reason_title         TEXT,
    client_portal_status      TEXT,                          -- "De-Activated"

    -- Migration reference (active visa expiries belong on matters/grants)
    legacy_visa_expiry_date   DATE,
    custom_fields             JSONB NOT NULL DEFAULT '{}'::jsonb,

    -- Concurrency & timestamps (populate created_at/updated_at from Agentcis *.actual on import)
    version                   INT NOT NULL DEFAULT 1,
    created_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX uq_contacts_legacy_agentcis
    ON contacts (firm_id, legacy_agentcis_id)
    WHERE legacy_agentcis_id IS NOT NULL;

CREATE INDEX idx_contacts_phone
    ON contacts (firm_id, phone_e164)
    WHERE phone_e164 IS NOT NULL;

CREATE INDEX idx_contacts_email
    ON contacts (firm_id, lower(email))
    WHERE email IS NOT NULL;

CREATE TRIGGER trg_contacts_updated_at
    BEFORE UPDATE ON contacts
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE contacts ENABLE ROW LEVEL SECURITY;
ALTER TABLE contacts FORCE ROW LEVEL SECURITY;

CREATE POLICY contacts_firm_isolation ON contacts
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 3. Isolated storage for raw legacy snapshots (keeps hot tables lean and prevents accidental leaks)
CREATE TABLE legacy_import_records (
    id            UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id       UUID NOT NULL,
    source_system TEXT NOT NULL,                             -- 'agentcis', 'workflow_sheet'
    entity_type   TEXT NOT NULL,                             -- 'contact', 'matter', 'task'
    legacy_id     TEXT NOT NULL,                             -- '5577'
    target_id     UUID NOT NULL,                             -- Mandala UUID (e.g. contacts.id)
    raw_payload   JSONB NOT NULL,
    imported_at   TIMESTAMPTZ NOT NULL DEFAULT now(),

    UNIQUE (firm_id, source_system, entity_type, legacy_id)
);

CREATE INDEX idx_legacy_import_target
    ON legacy_import_records (firm_id, target_id);

ALTER TABLE legacy_import_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE legacy_import_records FORCE ROW LEVEL SECURITY;

CREATE POLICY legacy_import_firm_isolation ON legacy_import_records
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 4. Matters (firm, service type, case reference, stage, restricted-file flags)
CREATE TABLE matters (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id UUID NOT NULL,
    mandala_id TEXT NOT NULL,
    service_type TEXT NOT NULL,
    case_reference TEXT NOT NULL,
    title TEXT NOT NULL,
    stage TEXT NOT NULL,
    is_restricted BOOLEAN NOT NULL DEFAULT false,
    restricted_reason TEXT,
    legacy_source TEXT,
    legacy_record_id TEXT,
    legacy_refs JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (firm_id, mandala_id),
    UNIQUE (firm_id, case_reference)
);

CREATE UNIQUE INDEX idx_matters_legacy_ref ON matters (firm_id, legacy_source, legacy_record_id)
    WHERE legacy_source IS NOT NULL AND legacy_record_id IS NOT NULL;

CREATE TRIGGER trg_matters_updated_at
    BEFORE UPDATE ON matters
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE matters ENABLE ROW LEVEL SECURITY;
ALTER TABLE matters FORCE ROW LEVEL SECURITY;

CREATE POLICY matters_firm_isolation ON matters
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 5. Matter Parties (links contacts to matters with role & authority)
CREATE TABLE matter_parties (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id UUID NOT NULL,
    matter_id UUID NOT NULL REFERENCES matters(id) ON DELETE CASCADE,
    contact_id UUID NOT NULL REFERENCES contacts(id) ON DELETE RESTRICT,
    role TEXT NOT NULL,
    authority_scope TEXT NOT NULL DEFAULT 'none'
        CHECK (authority_scope IN ('full', 'receive_updates', 'billing_only', 'none')),
    is_primary BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (firm_id, matter_id, contact_id, role)
);

CREATE INDEX idx_matter_parties_contact ON matter_parties (firm_id, contact_id);

CREATE TRIGGER trg_matter_parties_updated_at
    BEFORE UPDATE ON matter_parties
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE matter_parties ENABLE ROW LEVEL SECURITY;
ALTER TABLE matter_parties FORCE ROW LEVEL SECURITY;

CREATE POLICY matter_parties_firm_isolation ON matter_parties
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 6. Tasks (reason, owner, next action or waiting state)
CREATE TABLE tasks (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id UUID NOT NULL,
    mandala_id TEXT NOT NULL,
    matter_id UUID NOT NULL REFERENCES matters(id) ON DELETE CASCADE,
    contact_id UUID REFERENCES contacts(id) ON DELETE SET NULL,
    reason TEXT NOT NULL,
    owner TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'open'
        CHECK (status IN ('open', 'waiting', 'completed', 'cancelled')),
    next_action TEXT,
    waiting_on TEXT,
    due_at TIMESTAMPTZ,
    legacy_source TEXT,
    legacy_record_id TEXT,
    legacy_refs JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (firm_id, mandala_id)
);

CREATE INDEX idx_tasks_firm_status_due ON tasks (firm_id, status, due_at);
CREATE INDEX idx_tasks_matter ON tasks (firm_id, matter_id);

CREATE TRIGGER trg_tasks_updated_at
    BEFORE UPDATE ON tasks
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE tasks ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks FORCE ROW LEVEL SECURITY;

CREATE POLICY tasks_firm_isolation ON tasks
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 7. Call Events (caller, direction, outcome, timestamp)
CREATE TABLE call_events (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id UUID NOT NULL,
    matter_id UUID NOT NULL REFERENCES matters(id) ON DELETE CASCADE,
    task_id UUID REFERENCES tasks(id) ON DELETE SET NULL,
    contact_id UUID REFERENCES contacts(id) ON DELETE SET NULL,
    caller TEXT NOT NULL,
    direction TEXT NOT NULL CHECK (direction IN ('outbound', 'inbound')),
    outcome TEXT NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    summary_ref TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_call_events_matter_occurred ON call_events (firm_id, matter_id, occurred_at DESC);

ALTER TABLE call_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE call_events FORCE ROW LEVEL SECURITY;

CREATE POLICY call_events_firm_isolation ON call_events
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 8. Evidence Links (Gmail message / Drive file & version, page/passage, reviewer, verified step)
CREATE TABLE evidence_links (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id UUID NOT NULL,
    matter_id UUID NOT NULL REFERENCES matters(id) ON DELETE CASCADE,
    task_id UUID REFERENCES tasks(id) ON DELETE SET NULL,
    source_type TEXT NOT NULL CHECK (source_type IN ('gmail_message', 'drive_file')),
    external_id TEXT NOT NULL,
    version_tag TEXT,
    location_ref TEXT,
    reviewer TEXT NOT NULL,
    verified_step TEXT NOT NULL,
    verified_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_evidence_links_matter ON evidence_links (firm_id, matter_id);

ALTER TABLE evidence_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE evidence_links FORCE ROW LEVEL SECURITY;

CREATE POLICY evidence_links_firm_isolation ON evidence_links
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 9. Messages (versioned outbound drafts and delivery state)
CREATE TABLE messages (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id UUID NOT NULL,
    matter_id UUID NOT NULL REFERENCES matters(id) ON DELETE CASCADE,
    contact_id UUID NOT NULL REFERENCES contacts(id) ON DELETE RESTRICT,
    task_id UUID REFERENCES tasks(id) ON DELETE SET NULL,
    channel TEXT NOT NULL CHECK (channel IN ('sms', 'calendar_invite', 'email')),
    recipient_name TEXT NOT NULL,
    recipient_address TEXT NOT NULL,
    body TEXT NOT NULL,
    draft_version INTEGER NOT NULL DEFAULT 1 CHECK (draft_version >= 1),
    state TEXT NOT NULL DEFAULT 'draft'
        CHECK (state IN ('draft', 'pending_approval', 'approved', 'queued', 'sent', 'delivered', 'failed', 'unknown', 'cancelled')),
    provider_message_id TEXT,
    created_by TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_messages_matter_state ON messages (firm_id, matter_id, state);

CREATE TRIGGER trg_messages_updated_at
    BEFORE UPDATE ON messages
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE messages ENABLE ROW LEVEL SECURITY;
ALTER TABLE messages FORCE ROW LEVEL SECURITY;

CREATE POLICY messages_firm_isolation ON messages
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- 10. Approvals (bound recipient, number/address, text, channel, entity, version)
CREATE TABLE approvals (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id UUID NOT NULL,
    message_id UUID NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    entity_type TEXT NOT NULL CHECK (entity_type IN ('matter', 'task', 'contact')),
    entity_id UUID NOT NULL,
    bound_version INTEGER NOT NULL CHECK (bound_version >= 1),
    bound_channel TEXT NOT NULL CHECK (bound_channel IN ('sms', 'calendar_invite', 'email')),
    bound_recipient_name TEXT NOT NULL,
    bound_recipient_address TEXT NOT NULL,
    bound_body TEXT NOT NULL,
    bound_body_sha256 TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending'
        CHECK (state IN ('pending', 'approved', 'rejected', 'invalidated', 'consumed')),
    requested_by TEXT NOT NULL,
    approver TEXT,
    decided_at TIMESTAMPTZ,
    invalidated_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_approvals_message_version ON approvals (firm_id, message_id, bound_version);

CREATE TRIGGER trg_approvals_updated_at
    BEFORE UPDATE ON approvals
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

ALTER TABLE approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE approvals FORCE ROW LEVEL SECURITY;

CREATE POLICY approvals_firm_isolation ON approvals
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- Enforce rule: editing a draft invalidates approval and increments draft_version.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION invalidate_message_approval_on_edit()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.body IS DISTINCT FROM OLD.body
       OR NEW.recipient_name IS DISTINCT FROM OLD.recipient_name
       OR NEW.recipient_address IS DISTINCT FROM OLD.recipient_address
       OR NEW.channel IS DISTINCT FROM OLD.channel
       OR NEW.matter_id IS DISTINCT FROM OLD.matter_id THEN
        IF OLD.state IN ('queued', 'sent', 'delivered') THEN
            RAISE EXCEPTION 'cannot edit message content while in state %', OLD.state;
        END IF;

        NEW.draft_version := OLD.draft_version + 1;
        IF OLD.state IN ('pending_approval', 'approved') THEN
            NEW.state := 'draft';
        END IF;

        UPDATE approvals
        SET state = 'invalidated',
            invalidated_reason = 'message draft modified'
        WHERE message_id = OLD.id
          AND firm_id = OLD.firm_id
          AND state IN ('pending', 'approved');
    END IF;

    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_messages_invalidate_approval
    BEFORE UPDATE ON messages
    FOR EACH ROW EXECUTE FUNCTION invalidate_message_approval_on_edit();

-- 11. Audit Receipts (actor, record ID, action, timestamp — never store raw sensitive bodies)
CREATE TABLE audit_receipts (
    id UUID PRIMARY KEY DEFAULT uuidv7(),
    firm_id UUID NOT NULL,
    actor TEXT NOT NULL,
    entity_type TEXT NOT NULL,
    record_id UUID NOT NULL,
    action TEXT NOT NULL,
    version_key TEXT,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_audit_receipts_record ON audit_receipts (firm_id, entity_type, record_id, occurred_at DESC);

-- Audit receipts are append-only for the runtime role.
REVOKE UPDATE, DELETE ON audit_receipts FROM mandala_app;

ALTER TABLE audit_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_receipts FORCE ROW LEVEL SECURITY;

CREATE POLICY audit_receipts_firm_isolation ON audit_receipts
    USING (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid)
    WITH CHECK (firm_id = NULLIF(current_setting('app.current_firm', true), '')::uuid);

-- +goose Down

DROP TABLE IF EXISTS audit_receipts;
DROP TABLE IF EXISTS approvals;
DROP TABLE IF EXISTS messages;
DROP TABLE IF EXISTS evidence_links;
DROP TABLE IF EXISTS call_events;
DROP TABLE IF EXISTS tasks;
DROP TABLE IF EXISTS matter_parties;
DROP TABLE IF EXISTS matters;
DROP TABLE IF EXISTS legacy_import_records;
DROP TABLE IF EXISTS contacts;
DROP TABLE IF EXISTS firms;

DROP FUNCTION IF EXISTS invalidate_message_approval_on_edit();
DROP FUNCTION IF EXISTS set_updated_at();
