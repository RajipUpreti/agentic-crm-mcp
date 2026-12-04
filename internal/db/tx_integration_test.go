package db_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
)

type testOutboxJobArgs struct {
	FirmID     uuid.UUID `json:"firm_id"`
	RecordID   uuid.UUID `json:"record_id"`
	VersionKey string    `json:"version_key"`
}

func (testOutboxJobArgs) Kind() string { return "test_outbox_dispatch" }

func TestRunInTx_Validation(t *testing.T) {
	ctx := context.Background()
	firmID := uuid.New()

	if err := db.RunInTx(ctx, nil, firmID, func(context.Context, pgx.Tx) error { return nil }); err == nil {
		t.Fatal("expected error for nil pool")
	}

	dummyPool := &pgxpool.Pool{}
	if err := db.RunInTx(ctx, dummyPool, uuid.Nil, func(context.Context, pgx.Tx) error { return nil }); !errors.Is(err, db.ErrMissingFirmID) {
		t.Fatalf("RunInTx(uuid.Nil) error = %v, want ErrMissingFirmID", err)
	}
	if err := db.RunInReadOnlyTx(ctx, dummyPool, uuid.Nil, func(context.Context, pgx.Tx) error { return nil }); !errors.Is(err, db.ErrMissingFirmID) {
		t.Fatalf("RunInReadOnlyTx(uuid.Nil) error = %v, want ErrMissingFirmID", err)
	}
	if _, err := db.RunInTxWithResult(ctx, dummyPool, uuid.Nil, func(context.Context, pgx.Tx) (int, error) { return 1, nil }); !errors.Is(err, db.ErrMissingFirmID) {
		t.Fatalf("RunInTxWithResult(uuid.Nil) error = %v, want ErrMissingFirmID", err)
	}
}

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("pool.Ping: %v", err)
	}
	return pool
}

func TestRLSFirmIsolationAndPoolNonLeakage(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()

	legalFirmID := uuid.New()
	consultFirmID := uuid.New()
	queries := sqlc.New()
	prefChannel := pgtype.Text{String: "sms", Valid: true}

	legalContact, err := db.RunInTxWithResult(ctx, pool, legalFirmID, func(ctx context.Context, tx pgx.Tx) (sqlc.Contact, error) {
		return queries.CreateContact(ctx, tx, sqlc.CreateContactParams{
			FirmID:           legalFirmID,
			FullName:         "Legal Client Test",
			Aliases:          []string{"L. Client"},
			PreferredChannel: prefChannel,
			IsSharedNumber:   false,
			CustomFields:     []byte(`{}`),
		})
	})
	if err != nil {
		t.Fatalf("create legal contact: %v", err)
	}
	t.Cleanup(func() {
		_ = db.RunInTx(context.Background(), pool, legalFirmID, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM contacts WHERE id = $1`, legalContact.ID)
			return err
		})
	})

	consultChannel := pgtype.Text{String: "email", Valid: true}
	consultContact, err := db.RunInTxWithResult(ctx, pool, consultFirmID, func(ctx context.Context, tx pgx.Tx) (sqlc.Contact, error) {
		return queries.CreateContact(ctx, tx, sqlc.CreateContactParams{
			FirmID:           consultFirmID,
			FullName:         "Consultancy Client Test",
			Aliases:          []string{},
			PreferredChannel: consultChannel,
			IsSharedNumber:   false,
			CustomFields:     []byte(`{}`),
		})
	})
	if err != nil {
		t.Fatalf("create consultancy contact: %v", err)
	}
	t.Cleanup(func() {
		_ = db.RunInTx(context.Background(), pool, consultFirmID, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM contacts WHERE id = $1`, consultContact.ID)
			return err
		})
	})

	// 1. Direct query without RunInTx must return zero rows under FORCE ROW LEVEL SECURITY.
	var unScopedCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM contacts`).Scan(&unScopedCount); err != nil {
		t.Fatalf("unscoped query failed: %v", err)
	}
	if unScopedCount != 0 {
		t.Fatalf("expected 0 rows without RunInTx, got %d", unScopedCount)
	}

	// 2. Pooled connection reuse must not retain app.current_firm.
	var setting string
	if err := pool.QueryRow(ctx, `SELECT coalesce(current_setting('app.current_firm', true), '')`).Scan(&setting); err != nil {
		t.Fatalf("check current_setting on pool: %v", err)
	}
	if setting != "" {
		t.Fatalf("expected empty app.current_firm on pooled connection, got %q", setting)
	}

	// 3. Query inside legalFirmID sees legalContact and never consultContact.
	legalRows, err := db.RunInTxWithResult(ctx, pool, legalFirmID, func(ctx context.Context, tx pgx.Tx) ([]sqlc.Contact, error) {
		return queries.ListContacts(ctx, tx)
	})
	if err != nil {
		t.Fatalf("list legal contacts: %v", err)
	}
	var sawLegal, sawConsult bool
	for _, c := range legalRows {
		if c.ID == legalContact.ID {
			sawLegal = true
		}
		if c.ID == consultContact.ID {
			sawConsult = true
		}
	}
	if !sawLegal || sawConsult {
		t.Fatalf("RLS isolation failed: sawLegal=%v sawConsult=%v", sawLegal, sawConsult)
	}

	// 4. Cross-firm INSERT inside legalFirmID tx must be rejected by RLS WITH CHECK.
	err = db.RunInTx(ctx, pool, legalFirmID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := queries.CreateContact(ctx, tx, sqlc.CreateContactParams{
			FirmID:           consultFirmID,
			FullName:         "Cross Tenant Write",
			Aliases:          []string{},
			PreferredChannel: prefChannel,
			IsSharedNumber:   false,
			CustomFields:     []byte(`{}`),
		})
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("expected pg error 42501 on cross-firm insert, got %v", err)
	}

	// 5. ReadOnlyTx rejects writes.
	err = db.RunInReadOnlyTx(ctx, pool, legalFirmID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE contacts SET full_name = 'Nope' WHERE id = $1`, legalContact.ID)
		return err
	})
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Fatalf("expected pg error 25006 on RunInReadOnlyTx write, got %v", err)
	}
}

func TestLegacyImportRecordsRLS(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()

	firmA := uuid.New()
	firmB := uuid.New()
	targetID := uuid.New()

	err := db.RunInTx(ctx, pool, firmA, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO legacy_import_records (firm_id, source_system, entity_type, legacy_id, target_id, raw_payload)
			VALUES ($1, 'agentcis', 'contact', '5577', $2, '{"id": 5577}'::jsonb)`,
			firmA, targetID,
		)
		return err
	})
	if err != nil {
		t.Fatalf("insert legacy_import_records: %v", err)
	}
	t.Cleanup(func() {
		_ = db.RunInTx(context.Background(), pool, firmA, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM legacy_import_records WHERE target_id = $1`, targetID)
			return err
		})
	})

	var countB int
	err = db.RunInReadOnlyTx(ctx, pool, firmB, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM legacy_import_records WHERE target_id = $1`, targetID).Scan(&countB)
	})
	if err != nil {
		t.Fatalf("query legacy_import_records as firmB: %v", err)
	}
	if countB != 0 {
		t.Fatalf("expected 0 legacy_import_records visible to firmB, got %d", countB)
	}
}

func TestDraftEditInvalidatesApproval(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	firmID := uuid.New()

	var contactID, matterID, messageID, approvalID uuid.UUID

	err := db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO contacts (firm_id, full_name, phone_e164, preferred_channel)
			VALUES ($1, 'Draft Test Client', '+61400000001', 'sms')
			RETURNING id`, firmID,
		).Scan(&contactID); err != nil {
			return err
		}

		if err := tx.QueryRow(ctx, `
			INSERT INTO matters (firm_id, mandala_id, service_type, case_reference, title, stage)
			VALUES ($1, $2, 'migration_visa', $3, 'Subclass 482 Follow-up', 'active')
			RETURNING id`, firmID, "MND-MAT-"+uuid.NewString()[:8], "CASE-"+uuid.NewString()[:8],
		).Scan(&matterID); err != nil {
			return err
		}

		body := "Hello, please confirm your appointment at 2pm."
		if err := tx.QueryRow(ctx, `
			INSERT INTO messages (firm_id, matter_id, contact_id, channel, recipient_name, recipient_address, body, draft_version, state, created_by)
			VALUES ($1, $2, $3, 'sms', 'Draft Test Client', '+61400000001', $4, 1, 'approved', 'staff_1')
			RETURNING id`, firmID, matterID, contactID, body,
		).Scan(&messageID); err != nil {
			return err
		}

		sum := sha256.Sum256([]byte(body))
		return tx.QueryRow(ctx, `
			INSERT INTO approvals (
				firm_id, message_id, entity_type, entity_id,
				bound_version, bound_channel, bound_recipient_name, bound_recipient_address,
				bound_body, bound_body_sha256, state, requested_by, approver, decided_at
			) VALUES (
				$1, $2, 'matter', $3,
				1, 'sms', 'Draft Test Client', '+61400000001',
				$4, $5, 'approved', 'staff_1', 'lawyer_1', now()
			) RETURNING id`, firmID, messageID, matterID, body, hex.EncodeToString(sum[:]),
		).Scan(&approvalID)
	})
	if err != nil {
		t.Fatalf("setup message & approval: %v", err)
	}
	t.Cleanup(func() {
		_ = db.RunInTx(context.Background(), pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM matters WHERE id = $1`, matterID)
			_, _ = tx.Exec(ctx, `DELETE FROM contacts WHERE id = $1`, contactID)
			return nil
		})
	})

	// Editing message body must bump draft_version, revert message state to 'draft', and invalidate approval.
	var draftVersion int
	var msgState, approvalState string
	err = db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			UPDATE messages SET body = 'Hello, please confirm your appointment at 3pm.'
			WHERE id = $1
			RETURNING draft_version, state`, messageID,
		).Scan(&draftVersion, &msgState); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT state FROM approvals WHERE id = $1`, approvalID).Scan(&approvalState)
	})
	if err != nil {
		t.Fatalf("update message body: %v", err)
	}
	if draftVersion != 2 || msgState != "draft" || approvalState != "invalidated" {
		t.Fatalf("got draftVersion=%d msgState=%q approvalState=%q; want 2, 'draft', 'invalidated'",
			draftVersion, msgState, approvalState)
	}
}

func TestRiverTransactionalOutboxAndAuditAppendOnly(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	firmID := uuid.New()

	riverClient, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	if err != nil {
		t.Fatalf("river.NewClient: %v", err)
	}

	// 1. Rollback atomicity: if RunInTx returns an error, neither domain write nor River job persists.
	rolledBackID := uuid.New()
	sentinel := errors.New("abort tx")
	err = db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO audit_receipts (firm_id, actor, entity_type, record_id, action, version_key)
			VALUES ($1, 'tester', 'message', $2, 'outbox_enqueued', 'v1')`, firmID, rolledBackID,
		); err != nil {
			return err
		}
		if _, err := riverClient.InsertTx(ctx, tx, testOutboxJobArgs{
			FirmID:     firmID,
			RecordID:   rolledBackID,
			VersionKey: "v1",
		}, nil); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}

	var jobCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE args->>'record_id' = $1`, rolledBackID.String()).Scan(&jobCount); err != nil {
		t.Fatalf("query river_job after rollback: %v", err)
	}
	if jobCount != 0 {
		t.Fatalf("expected 0 river_job rows after rollback, got %d", jobCount)
	}

	// 2. Commit atomicity + append-only audit_receipts check.
	committedID := uuid.New()
	var receiptID uuid.UUID
	var jobID int64
	err = db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO audit_receipts (firm_id, actor, entity_type, record_id, action, version_key)
			VALUES ($1, 'tester', 'message', $2, 'outbox_enqueued', 'v1')
			RETURNING id`, firmID, committedID,
		).Scan(&receiptID); err != nil {
			return err
		}
		res, err := riverClient.InsertTx(ctx, tx, testOutboxJobArgs{
			FirmID:     firmID,
			RecordID:   committedID,
			VersionKey: "v1",
		}, nil)
		if err != nil {
			return err
		}
		jobID = res.Job.ID
		return nil
	})
	if err != nil {
		t.Fatalf("commit domain + river job: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM river_job WHERE id = $1`, jobID)
	})

	if err := pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE id = $1`, jobID).Scan(&jobCount); err != nil {
		t.Fatalf("query committed river_job: %v", err)
	}
	if jobCount != 1 {
		t.Fatalf("expected 1 river_job row, got %d", jobCount)
	}

	// Verify mandala_app cannot UPDATE or DELETE audit_receipts.
	err = db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE audit_receipts SET action = 'tampered' WHERE id = $1`, receiptID)
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("expected 42501 permission denied updating audit_receipts, got %v", err)
	}
}
