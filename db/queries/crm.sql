-- name: UpsertFirm :one
INSERT INTO firms (id, slug, name)
VALUES ($1, $2, $3)
ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name
RETURNING *;

-- name: ListQueueTasks :many
SELECT
    t.id AS task_id,
    t.mandala_id AS task_mandala_id,
    t.reason,
    t.owner,
    t.status,
    t.next_action,
    t.waiting_on,
    t.due_at,
    m.id AS matter_id,
    m.mandala_id AS matter_mandala_id,
    m.case_reference,
    m.title AS matter_title,
    m.stage AS matter_stage,
    m.service_type,
    m.is_restricted,
    c.id AS contact_id,
    c.full_name AS contact_name,
    c.phone_e164,
    c.is_shared_number,
    c.preferred_channel,
    c.safe_contact_notes
FROM tasks t
JOIN matters m ON m.id = t.matter_id AND m.firm_id = t.firm_id
LEFT JOIN contacts c ON c.id = t.contact_id AND c.firm_id = t.firm_id
WHERE t.status = ANY(sqlc.arg(statuses)::text[])
  AND (sqlc.arg(allow_restricted)::boolean OR m.is_restricted = false)
ORDER BY t.due_at ASC NULLS LAST, t.created_at ASC
LIMIT sqlc.arg(limit_rows);

-- name: GetMatterByID :one
SELECT *
FROM matters
WHERE id = $1;

-- name: GetTaskByID :one
SELECT *
FROM tasks
WHERE id = $1;

-- name: GetContactByID :one
SELECT *
FROM contacts
WHERE id = $1;

-- name: GetContactByLegacyAgentcisID :one
SELECT id
FROM contacts
WHERE firm_id = sqlc.arg(firm_id)
  AND legacy_agentcis_id = sqlc.arg(legacy_agentcis_id);

-- name: UpsertAgentcisContact :one
INSERT INTO contacts (
    firm_id,
    legacy_agentcis_id,
    legacy_internal_id,
    client_identifier,
    first_name,
    last_name,
    full_name,
    aliases,
    dob,
    gender,
    country_of_passport,
    passport_number,
    country_of_residence,
    phone_verified_at,
    phone_verification_source,
    is_shared_number,
    phone_e164,
    email,
    secondary_email,
    preferred_channel,
    safe_contact_notes,
    street,
    city,
    state,
    postcode,
    country,
    status,
    office_legacy_id,
    office_name,
    assignee_legacy_id,
    source_title,
    sub_agent_name,
    visa_subclass,
    visa_type,
    legacy_visa_expiry_date,
    visa_verified,
    is_archived,
    tags,
    interested_services,
    education_degree_levels,
    preferred_intake,
    client_portal_status,
    custom_fields,
    sources,
    source_created_at,
    source_updated_at
) VALUES (
    sqlc.arg(firm_id),
    sqlc.arg(legacy_agentcis_id),
    sqlc.narg(legacy_internal_id),
    sqlc.narg(client_identifier),
    sqlc.narg(first_name),
    sqlc.narg(last_name),
    sqlc.arg(full_name),
    sqlc.arg(aliases),
    sqlc.narg(dob),
    sqlc.narg(gender),
    sqlc.narg(country_of_passport),
    sqlc.narg(passport_number),
    sqlc.narg(country_of_residence),
    sqlc.narg(phone_verified_at),
    sqlc.narg(phone_verification_source),
    sqlc.arg(is_shared_number),
    sqlc.narg(phone_e164),
    sqlc.narg(email),
    sqlc.narg(secondary_email),
    sqlc.narg(preferred_channel),
    sqlc.narg(safe_contact_notes),
    sqlc.narg(street),
    sqlc.narg(city),
    sqlc.narg(state),
    sqlc.narg(postcode),
    sqlc.narg(country),
    sqlc.arg(status),
    sqlc.narg(office_legacy_id),
    sqlc.narg(office_name),
    sqlc.narg(assignee_legacy_id),
    sqlc.narg(source_title),
    sqlc.narg(sub_agent_name),
    sqlc.narg(visa_subclass),
    sqlc.narg(visa_type),
    sqlc.narg(legacy_visa_expiry_date),
    sqlc.arg(visa_verified),
    sqlc.arg(is_archived),
    sqlc.arg(tags),
    sqlc.arg(interested_services),
    sqlc.arg(education_degree_levels),
    sqlc.narg(preferred_intake),
    sqlc.narg(client_portal_status),
    sqlc.arg(custom_fields),
    sqlc.arg(sources),
    sqlc.narg(source_created_at),
    sqlc.narg(source_updated_at)
)
ON CONFLICT (firm_id, legacy_agentcis_id) WHERE legacy_agentcis_id IS NOT NULL
DO UPDATE SET
    legacy_internal_id = EXCLUDED.legacy_internal_id,
    client_identifier = EXCLUDED.client_identifier,
    first_name = EXCLUDED.first_name,
    last_name = EXCLUDED.last_name,
    full_name = EXCLUDED.full_name,
    aliases = EXCLUDED.aliases,
    dob = EXCLUDED.dob,
    gender = EXCLUDED.gender,
    country_of_passport = EXCLUDED.country_of_passport,
    passport_number = EXCLUDED.passport_number,
    country_of_residence = EXCLUDED.country_of_residence,
    phone_verified_at = EXCLUDED.phone_verified_at,
    phone_verification_source = EXCLUDED.phone_verification_source,
    is_shared_number = EXCLUDED.is_shared_number,
    phone_e164 = EXCLUDED.phone_e164,
    email = EXCLUDED.email,
    secondary_email = EXCLUDED.secondary_email,
    preferred_channel = EXCLUDED.preferred_channel,
    safe_contact_notes = EXCLUDED.safe_contact_notes,
    street = EXCLUDED.street,
    city = EXCLUDED.city,
    state = EXCLUDED.state,
    postcode = EXCLUDED.postcode,
    country = EXCLUDED.country,
    status = EXCLUDED.status,
    office_legacy_id = EXCLUDED.office_legacy_id,
    office_name = EXCLUDED.office_name,
    assignee_legacy_id = EXCLUDED.assignee_legacy_id,
    source_title = EXCLUDED.source_title,
    sub_agent_name = EXCLUDED.sub_agent_name,
    visa_subclass = EXCLUDED.visa_subclass,
    visa_type = EXCLUDED.visa_type,
    legacy_visa_expiry_date = EXCLUDED.legacy_visa_expiry_date,
    visa_verified = EXCLUDED.visa_verified,
    is_archived = EXCLUDED.is_archived,
    tags = EXCLUDED.tags,
    interested_services = EXCLUDED.interested_services,
    education_degree_levels = EXCLUDED.education_degree_levels,
    preferred_intake = EXCLUDED.preferred_intake,
    client_portal_status = EXCLUDED.client_portal_status,
    custom_fields = EXCLUDED.custom_fields,
    sources = EXCLUDED.sources,
    source_created_at = EXCLUDED.source_created_at,
    source_updated_at = EXCLUDED.source_updated_at,
    version = contacts.version + 1
RETURNING id, (xmax = 0) AS created;

-- name: InsertCallEvent :one
INSERT INTO call_events (
    firm_id,
    matter_id,
    task_id,
    contact_id,
    caller,
    direction,
    outcome,
    occurred_at,
    summary_ref
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9
)
RETURNING *;

-- name: UpdateTaskAfterCall :one
UPDATE tasks
SET status = $2,
    next_action = $3,
    waiting_on = $4,
    due_at = $5
WHERE id = $1
RETURNING *;

-- name: CreateMessageDraft :one
INSERT INTO messages (
    firm_id,
    matter_id,
    contact_id,
    task_id,
    channel,
    recipient_name,
    recipient_address,
    body,
    draft_version,
    state,
    created_by
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, 1, 'draft', $9
)
RETURNING *;

-- name: UpdateMessageDraft :one
UPDATE messages
SET channel = $2,
    recipient_name = $3,
    recipient_address = $4,
    body = $5
WHERE id = $1
RETURNING *;

-- name: GetMessageByID :one
SELECT *
FROM messages
WHERE id = $1;

-- name: MarkMessagePendingApproval :one
UPDATE messages
SET state = 'pending_approval'
WHERE id = $1
  AND draft_version = $2
  AND state = 'draft'
RETURNING *;

-- name: CreateApproval :one
INSERT INTO approvals (
    firm_id,
    message_id,
    entity_type,
    entity_id,
    bound_version,
    bound_channel,
    bound_recipient_name,
    bound_recipient_address,
    bound_body,
    bound_body_sha256,
    state,
    requested_by
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'pending', $11
)
RETURNING *;

-- name: GetApprovalByID :one
SELECT *
FROM approvals
WHERE id = $1;

-- name: ApproveBoundApproval :one
UPDATE approvals
SET state = 'approved',
    approver = $2,
    decided_at = now()
WHERE id = $1
  AND state = 'pending'
RETURNING *;

-- name: MarkMessageApproved :one
UPDATE messages
SET state = 'approved'
WHERE id = $1
  AND draft_version = $2
  AND state = 'pending_approval'
RETURNING *;

-- name: MarkMessageQueued :one
UPDATE messages
SET state = 'queued'
WHERE id = $1
  AND draft_version = $2
  AND state = 'approved'
RETURNING *;

-- name: MarkMessageDispatchResult :one
UPDATE messages
SET state = $2,
    provider_message_id = COALESCE(sqlc.narg(provider_message_id), provider_message_id)
WHERE id = $1
RETURNING *;

-- name: ConsumeApproval :one
UPDATE approvals
SET state = 'consumed'
WHERE id = $1
  AND state = 'approved'
RETURNING *;

-- name: GetMessageByProviderID :one
SELECT *
FROM messages
WHERE provider_message_id = $1;

-- name: ListUnknownMessages :many
SELECT *
FROM messages
WHERE state = 'unknown'
ORDER BY updated_at ASC
LIMIT $1;

-- name: InsertAuditReceipt :one
INSERT INTO audit_receipts (
    firm_id,
    actor,
    entity_type,
    record_id,
    action,
    version_key,
    metadata
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
)
RETURNING *;


-- name: CreateClientCheckin :one
INSERT INTO client_checkins (
    firm_id,
    contact_id,
    matter_id,
    mode,
    state,
    office_name,
    channel_label,
    visitor_name,
    appointment_ref,
    notes
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10
)
RETURNING *;

-- name: ListActiveClientCheckins :many
SELECT c.*
FROM client_checkins c
WHERE c.firm_id = sqlc.arg(firm_id)
  AND (
      sqlc.arg(allow_restricted)::boolean
      OR c.matter_id IS NULL
      OR EXISTS (
          SELECT 1
          FROM matters m
          WHERE m.id = c.matter_id
            AND m.firm_id = c.firm_id
            AND m.is_restricted = false
      )
  )
  AND (sqlc.narg(mode)::text IS NULL OR c.mode = sqlc.narg(mode)::text)
  AND (sqlc.narg(state)::text IS NULL OR c.state = sqlc.narg(state)::text)
ORDER BY c.checked_in_at DESC, c.id DESC
LIMIT sqlc.arg(limit_rows);

-- name: GetClientCheckinByID :one
SELECT *
FROM client_checkins
WHERE id = sqlc.arg(id)
  AND firm_id = sqlc.arg(firm_id);

-- name: TransitionClientCheckinState :one
UPDATE client_checkins
SET state = $3,
    contact_id = COALESCE(sqlc.narg(contact_id)::uuid, contact_id),
    called_at = CASE WHEN $3 = 'in_session' AND called_at IS NULL THEN now() ELSE called_at END,
    completed_at = CASE WHEN $3 IN ('completed', 'cancelled') AND completed_at IS NULL THEN now() ELSE completed_at END,
    updated_at = now()
WHERE id = $1
  AND firm_id = $2
RETURNING *;

-- name: FindContactsByPhoneOrEmail :many
SELECT id
FROM contacts
WHERE firm_id = $1
  AND (
    (sqlc.narg(phone_e164)::text IS NOT NULL AND phone_e164 = sqlc.narg(phone_e164)::text)
    OR (sqlc.narg(email)::text IS NOT NULL AND lower(email) = lower(sqlc.narg(email)::text))
  )
LIMIT 5;

-- name: SearchMatters :many
SELECT id, mandala_id, case_reference, title, stage, service_type, is_restricted
FROM matters
WHERE firm_id = sqlc.arg(firm_id)
  AND (sqlc.arg(allow_restricted)::boolean OR is_restricted = false)
  AND (
      sqlc.arg(search_text)::text = ''
      OR mandala_id ILIKE '%' || sqlc.arg(search_text)::text || '%'
      OR case_reference ILIKE '%' || sqlc.arg(search_text)::text || '%'
      OR title ILIKE '%' || sqlc.arg(search_text)::text || '%'
  )
ORDER BY case_reference, id
LIMIT sqlc.arg(limit_rows);

-- name: UpdateTaskStatus :one
UPDATE tasks
SET status = sqlc.arg(status),
    next_action = COALESCE(sqlc.narg(next_action), next_action),
    waiting_on = COALESCE(sqlc.narg(waiting_on), waiting_on),
    due_at = COALESCE(sqlc.narg(due_at), due_at),
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND firm_id = sqlc.arg(firm_id)
RETURNING *;
