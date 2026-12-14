package db

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errClerkIdentityDeleted = errors.New("db: Clerk identity is deleted")

// ClerkProvisioner provisions firm and user identities from verified Clerk claims.
type ClerkProvisioner struct {
	pool *pgxpool.Pool
}

func NewClerkProvisioner(pool *pgxpool.Pool) ClerkProvisioner {
	return ClerkProvisioner{pool: pool}
}

func (p ClerkProvisioner) ProvisionClerkIdentity(ctx context.Context, clerkOrgID, clerkUserID string) (uuid.UUID, bool, error) {
	if !validClerkID(clerkOrgID, "org_") || !validClerkID(clerkUserID, "user_") {
		return uuid.Nil, false, errors.New("db: invalid Clerk organization or user ID")
	}

	candidateFirmID := uuid.New()
	var firmID uuid.UUID
	err := withClerkIdentityTx(ctx, p.pool, clerkOrgID, clerkUserID, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO firms (id, clerk_org_id, slug, name)
			VALUES ($1, $2, $3, $2)
			ON CONFLICT (clerk_org_id) DO UPDATE SET updated_at = now()
			WHERE firms.deleted_at IS NULL
			RETURNING id`, candidateFirmID, clerkOrgID, "clerk_"+hex.EncodeToString(candidateFirmID[:])).Scan(&firmID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errClerkIdentityDeleted
		}
		if err != nil {
			return fmt.Errorf("db: resolve Clerk organization: %w", err)
		}

		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_firm', $1, true)", firmID.String()); err != nil {
			return fmt.Errorf("db: set app.current_firm: %w", err)
		}

		var userID string
		err = tx.QueryRow(ctx, `
			INSERT INTO users (clerk_user_id)
			VALUES ($1)
			ON CONFLICT (clerk_user_id) DO UPDATE SET updated_at = now()
			WHERE users.deleted_at IS NULL
			RETURNING clerk_user_id`, clerkUserID).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errClerkIdentityDeleted
		}
		if err != nil {
			return fmt.Errorf("db: resolve Clerk user: %w", err)
		}
		return nil
	})
	if errors.Is(err, errClerkIdentityDeleted) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return firmID, true, nil
}

// UpsertClerkOrganization applies a verified organization webhook event.
func UpsertClerkOrganization(ctx context.Context, pool *pgxpool.Pool, clerkOrgID, name, slug string, deleted bool) error {
	if !validClerkID(clerkOrgID, "org_") {
		return errors.New("db: invalid Clerk organization ID")
	}
	name = strings.TrimSpace(name)
	nameProvided := name != ""
	if name == "" {
		name = clerkOrgID
	}
	slug = strings.TrimSpace(slug)
	slugProvided := slug != ""
	slug = normalizedClerkSlug(slug, clerkOrgID)
	candidateFirmID := uuid.New()
	candidateSlug := "clerk_" + hex.EncodeToString(candidateFirmID[:])
	return withClerkIdentityTx(ctx, pool, clerkOrgID, "", func(ctx context.Context, tx pgx.Tx) error {
		var firmID uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO firms (id, clerk_org_id, slug, name, deleted_at)
			VALUES ($1, $2, $3, $4, CASE WHEN $5 THEN now() END)
			ON CONFLICT (clerk_org_id) DO UPDATE SET
				deleted_at = CASE WHEN $5 THEN COALESCE(firms.deleted_at, now()) ELSE firms.deleted_at END
			WHERE firms.deleted_at IS NULL OR $5
			RETURNING id`, candidateFirmID, clerkOrgID, candidateSlug, name, deleted).Scan(&firmID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("db: upsert Clerk organization: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE firms
			SET name = CASE WHEN $4 THEN $2 ELSE name END,
			    slug = CASE WHEN $5 THEN $3 ELSE slug END
			WHERE id = $1 AND (deleted_at IS NULL OR $6)`, firmID, name, slug, nameProvided, slugProvided, deleted); err != nil {
			return fmt.Errorf("db: update Clerk organization profile: %w", err)
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_firm', $1, true)", firmID.String()); err != nil {
			return fmt.Errorf("db: set app.current_firm: %w", err)
		}
		return nil
	})
}

// UpsertClerkUser applies a verified user webhook event.
func UpsertClerkUser(ctx context.Context, pool *pgxpool.Pool, clerkUserID, email, fullName string, deleted bool) error {
	if !validClerkID(clerkUserID, "user_") {
		return errors.New("db: invalid Clerk user ID")
	}
	return withClerkIdentityTx(ctx, pool, "", clerkUserID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO users (clerk_user_id, email, full_name, deleted_at)
			VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), CASE WHEN $4 THEN now() END)
			ON CONFLICT (clerk_user_id) DO UPDATE SET
				email = CASE WHEN $4 THEN users.email ELSE EXCLUDED.email END,
				full_name = CASE WHEN $4 THEN users.full_name ELSE EXCLUDED.full_name END,
				deleted_at = CASE WHEN EXCLUDED.deleted_at IS NOT NULL THEN COALESCE(users.deleted_at, EXCLUDED.deleted_at) ELSE users.deleted_at END
			WHERE users.deleted_at IS NULL OR EXCLUDED.deleted_at IS NOT NULL`, clerkUserID, email, fullName, deleted)
		if err != nil {
			return fmt.Errorf("db: upsert Clerk user: %w", err)
		}
		return nil
	})
}

func withClerkIdentityTx(ctx context.Context, pool *pgxpool.Pool, clerkOrgID, clerkUserID string, fn func(context.Context, pgx.Tx) error) (err error) {
	if pool == nil {
		return errors.New("db: pool is nil")
	}
	if clerkOrgID == "" && clerkUserID == "" {
		return errors.New("db: Clerk organization or user ID is required")
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("db: begin Clerk identity transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			_ = rollbackErr
		}
	}()

	for _, setting := range []struct{ name, value string }{
		{"app.current_clerk_org", clerkOrgID},
		{"app.current_clerk_user", clerkUserID},
	} {
		if setting.value == "" {
			continue
		}
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", setting.name, setting.value); err != nil {
			return fmt.Errorf("db: set Clerk identity scope: %w", err)
		}
	}

	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("db: commit Clerk identity transaction: %w", err)
	}
	return nil
}

func validClerkID(value, prefix string) bool {
	return strings.HasPrefix(value, prefix) && value == strings.TrimSpace(value)
}

func normalizedClerkSlug(slug, clerkOrgID string) string {
	var base strings.Builder
	lastUnderscore := false
	for _, r := range strings.ToLower(strings.TrimSpace(slug)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			base.WriteRune(r)
			lastUnderscore = r == '_'
		} else if !lastUnderscore {
			base.WriteByte('_')
			lastUnderscore = true
		}
	}
	value := strings.Trim(base.String(), "_")
	if value == "" {
		value = "clerk"
	}
	if len(value) > 80 {
		value = value[:80]
	}
	return value + "_" + hex.EncodeToString([]byte(clerkOrgID))
}
