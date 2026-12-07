-- name: GetFirm :one
SELECT id, slug, name, created_at, updated_at
FROM firms
WHERE id = $1;

-- name: CreateContact :one
INSERT INTO contacts (
    firm_id,
    office_name,
    full_name,
    aliases,
    dob,
    gender,
    country_of_passport,
    passport_number,
    country_of_residence,
    city,
    phone_e164,
    phone_verified_at,
    phone_verification_source,
    is_shared_number,
    email,
    secondary_email,
    preferred_channel,
    safe_contact_notes,
    status,
    source_title,
    sub_agent_name,
    tags,
    interested_services,
    education_degree_levels,
    preferred_intake,
    client_portal_status,
    custom_fields
) VALUES (
    sqlc.arg(firm_id),
    sqlc.narg(office_name),
    sqlc.arg(full_name),
    COALESCE(sqlc.arg(aliases), '{}'::text[]),
    sqlc.narg(dob),
    sqlc.narg(gender),
    sqlc.narg(country_of_passport),
    sqlc.narg(passport_number),
    sqlc.narg(country_of_residence),
    sqlc.narg(city),
    sqlc.narg(phone_e164),
    sqlc.narg(phone_verified_at),
    sqlc.narg(phone_verification_source),
    sqlc.arg(is_shared_number),
    sqlc.narg(email),
    sqlc.narg(secondary_email),
    sqlc.narg(preferred_channel),
    sqlc.narg(safe_contact_notes),
    COALESCE(NULLIF(sqlc.arg(status), ''), 'Lead'),
    sqlc.narg(source_title),
    sqlc.narg(sub_agent_name),
    COALESCE(sqlc.arg(tags), '{}'::text[]),
    COALESCE(sqlc.arg(interested_services), '{}'::text[]),
    COALESCE(sqlc.arg(education_degree_levels), '{}'::text[]),
    sqlc.narg(preferred_intake),
    sqlc.narg(client_portal_status),
    sqlc.arg(custom_fields)
)
RETURNING *;

-- name: SearchContacts :many
SELECT id, firm_id, full_name, phone_e164, email, is_shared_number, preferred_channel
FROM contacts
WHERE firm_id = sqlc.arg(firm_id)
  AND (
      sqlc.arg(search_text)::text = ''
      OR full_name ILIKE '%' || sqlc.arg(search_text)::text || '%'
      OR COALESCE(phone_e164, '') ILIKE '%' || sqlc.arg(search_text)::text || '%'
      OR COALESCE(email, '') ILIKE '%' || sqlc.arg(search_text)::text || '%'
  )
ORDER BY full_name, id
LIMIT sqlc.arg(limit_rows);

-- name: CreateAgentcisContact :one
INSERT INTO contacts (
    firm_id,
    legacy_agentcis_id,
    office_name,
    full_name,
    aliases,
    dob,
    gender,
    country_of_passport,
    passport_number,
    country_of_residence,
    city,
    phone_e164,
    phone_verified_at,
    phone_verification_source,
    is_shared_number,
    email,
    secondary_email,
    preferred_channel,
    safe_contact_notes,
    status,
    source_title,
    sub_agent_name,
    tags,
    interested_services,
    education_degree_levels,
    preferred_intake,
    client_portal_status,
    custom_fields
) VALUES (
    sqlc.arg(firm_id),
    sqlc.arg(legacy_agentcis_id),
    sqlc.narg(office_name),
    sqlc.arg(full_name),
    sqlc.arg(aliases),
    sqlc.narg(dob),
    sqlc.narg(gender),
    sqlc.narg(country_of_passport),
    sqlc.narg(passport_number),
    sqlc.narg(country_of_residence),
    sqlc.narg(city),
    sqlc.narg(phone_e164),
    sqlc.narg(phone_verified_at),
    sqlc.narg(phone_verification_source),
    sqlc.arg(is_shared_number),
    sqlc.narg(email),
    sqlc.narg(secondary_email),
    sqlc.narg(preferred_channel),
    sqlc.narg(safe_contact_notes),
    sqlc.arg(status),
    sqlc.narg(source_title),
    sqlc.narg(sub_agent_name),
    sqlc.arg(tags),
    sqlc.arg(interested_services),
    sqlc.arg(education_degree_levels),
    sqlc.narg(preferred_intake),
    sqlc.narg(client_portal_status),
    sqlc.arg(custom_fields)
)
ON CONFLICT (firm_id, legacy_agentcis_id) WHERE legacy_agentcis_id IS NOT NULL DO NOTHING
RETURNING id;

-- name: UpdateAgentcisContact :one
UPDATE contacts
SET office_name = sqlc.narg(office_name),
    full_name = sqlc.arg(full_name),
    aliases = sqlc.arg(aliases),
    dob = sqlc.narg(dob),
    gender = sqlc.narg(gender),
    country_of_passport = sqlc.narg(country_of_passport),
    passport_number = sqlc.narg(passport_number),
    country_of_residence = sqlc.narg(country_of_residence),
    city = sqlc.narg(city),
    phone_e164 = sqlc.narg(phone_e164),
    phone_verified_at = sqlc.narg(phone_verified_at),
    phone_verification_source = sqlc.narg(phone_verification_source),
    email = sqlc.narg(email),
    secondary_email = sqlc.narg(secondary_email),
    preferred_channel = sqlc.narg(preferred_channel),
    is_shared_number = sqlc.arg(is_shared_number),
    safe_contact_notes = sqlc.narg(safe_contact_notes),
    status = sqlc.arg(status),
    source_title = sqlc.narg(source_title),
    sub_agent_name = sqlc.narg(sub_agent_name),
    tags = sqlc.arg(tags),
    interested_services = sqlc.arg(interested_services),
    education_degree_levels = sqlc.arg(education_degree_levels),
    preferred_intake = sqlc.narg(preferred_intake),
    client_portal_status = sqlc.narg(client_portal_status),
    custom_fields = sqlc.arg(custom_fields),
    version = version + 1
WHERE firm_id = sqlc.arg(firm_id)
  AND legacy_agentcis_id = sqlc.arg(legacy_agentcis_id)
RETURNING id;

-- name: GetAgentcisContactID :one
SELECT id
FROM contacts
WHERE firm_id = sqlc.arg(firm_id)
  AND legacy_agentcis_id = sqlc.arg(legacy_agentcis_id);

-- name: FindAgentcisContactCollision :many
SELECT id
FROM contacts
WHERE firm_id = sqlc.arg(firm_id)
  AND legacy_agentcis_id IS DISTINCT FROM sqlc.arg(legacy_agentcis_id)
  AND (
      (sqlc.narg(phone_e164)::text IS NOT NULL AND phone_e164 = sqlc.narg(phone_e164)::text)
      OR (sqlc.narg(email)::text IS NOT NULL AND lower(email) = lower(sqlc.narg(email)::text))
  )
LIMIT 2;

-- name: CreateLegacyImportBatch :one
INSERT INTO legacy_import_batches (firm_id, source_system, dry_run, created_by)
VALUES (sqlc.arg(firm_id), sqlc.arg(source_system), sqlc.arg(dry_run), sqlc.arg(created_by))
RETURNING *;

-- name: CompleteLegacyImportBatch :one
UPDATE legacy_import_batches
SET status = 'completed',
    created_count = sqlc.arg(created_count),
    updated_or_linked_count = sqlc.arg(updated_or_linked_count),
    conflict_count = sqlc.arg(conflict_count),
    failed_count = sqlc.arg(failed_count),
    duration_ms = sqlc.arg(duration_ms),
    completed_at = now()
WHERE id = sqlc.arg(id)
  AND firm_id = sqlc.arg(firm_id)
RETURNING *;

-- name: UpsertLegacyImportRecord :exec
INSERT INTO legacy_import_records (
    firm_id, source_system, entity_type, legacy_id, target_id, raw_payload, batch_id, state, error_code
) VALUES (
    sqlc.arg(firm_id), sqlc.arg(source_system), sqlc.arg(entity_type), sqlc.arg(legacy_id),
    sqlc.narg(target_id), sqlc.arg(raw_payload), sqlc.arg(batch_id), sqlc.arg(state), sqlc.narg(error_code)
)
ON CONFLICT (firm_id, source_system, entity_type, legacy_id)
DO UPDATE SET target_id = EXCLUDED.target_id,
              raw_payload = EXCLUDED.raw_payload,
              batch_id = EXCLUDED.batch_id,
              state = EXCLUDED.state,
              error_code = EXCLUDED.error_code,
              imported_at = now();

-- name: ListContacts :many
SELECT *
FROM contacts
ORDER BY created_at ASC, id ASC;
