-- name: GetFirm :one
SELECT id, slug, name, created_at, updated_at
FROM firms
WHERE id = $1;

-- name: CreateContact :one
INSERT INTO contacts (
    firm_id,
    full_name,
    aliases,
    phone_e164,
    email,
    preferred_channel,
    is_shared_number,
    custom_fields
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
)
RETURNING *;

-- name: ListContacts :many
SELECT *
FROM contacts
ORDER BY created_at ASC, id ASC;
