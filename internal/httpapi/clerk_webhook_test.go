package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	svix "github.com/svix/svix-webhooks/v2/go"

	"github.com/mandala-crm/mandala/internal/db"
)

const testClerkWebhookSecret = "whsec_dGVzdC1jbGVyay13ZWJob29rLXNlY3JldA=="

func TestClerkWebhookSvixVerification(t *testing.T) {
	payload := []byte(`{"type":"ping","data":{}}`)
	mux := NewMux(nil, nil, nil, nil, nil, WithClerkWebhookSigningSecret(testClerkWebhookSecret))

	valid := signedClerkWebhookRequest(t, payload, testClerkWebhookSecret, "msg_valid")
	validRec := httptest.NewRecorder()
	mux.ServeHTTP(validRec, valid)
	if validRec.Code != http.StatusNoContent {
		t.Fatalf("valid webhook status = %d, want %d", validRec.Code, http.StatusNoContent)
	}

	invalid := signedClerkWebhookRequest(t, payload, testClerkWebhookSecret, "msg_invalid")
	invalid.Header.Set("svix-signature", "v1,invalid")
	invalidRec := httptest.NewRecorder()
	mux.ServeHTTP(invalidRec, invalid)
	if invalidRec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid webhook status = %d, want %d", invalidRec.Code, http.StatusUnauthorized)
	}

	unconfiguredMux := NewMux(nil, nil, nil, nil, nil)
	unconfigured := httptest.NewRecorder()
	unconfiguredMux.ServeHTTP(unconfigured, signedClerkWebhookRequest(t, payload, testClerkWebhookSecret, "msg_unconfigured"))
	if unconfigured.Code != http.StatusServiceUnavailable {
		t.Fatalf("unset signing secret status = %d, want %d", unconfigured.Code, http.StatusServiceUnavailable)
	}
}

func TestClerkOrganizationCreatedWebhookIsIdempotent(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping Clerk webhook integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("could not create integration database pool")
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatal("could not connect to integration database")
	}

	orgID := "org_" + uuid.NewString()
	userID := "user_" + uuid.NewString()
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		cleanupClerkWebhookIdentity(t, cleanupCtx, pool, orgID, userID)
	})

	event, err := json.Marshal(map[string]any{
		"type": "organization.created",
		"data": map[string]string{"id": orgID, "name": "Webhook Test Organization", "slug": "webhook-test-org"},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := NewMux(pool, nil, nil, nil, nil, WithClerkWebhookSigningSecret(testClerkWebhookSecret))
	for attempt := 0; attempt < 2; attempt++ {
		req := signedClerkWebhookRequest(t, event, testClerkWebhookSecret, "msg_duplicate_org_created")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("organization.created delivery %d status = %d, want %d", attempt+1, rec.Code, http.StatusNoContent)
		}
	}

	firmID, active, err := db.NewClerkProvisioner(pool).ProvisionClerkIdentity(ctx, orgID, userID)
	if err != nil || !active {
		t.Fatalf("JIT resolve after webhook: active=%v err=%v", active, err)
	}
	var firmCount int
	var name, slug string
	if err := db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*), max(name), max(slug) FROM firms WHERE clerk_org_id = $1`, orgID).Scan(&firmCount, &name, &slug)
	}); err != nil {
		t.Fatalf("read provisioned organization: %v", err)
	}
	if firmCount != 1 || name != "Webhook Test Organization" || slug == "" {
		t.Fatalf("duplicate webhook result: count=%d name=%q slug=%q", firmCount, name, slug)
	}
}

func TestClerkWebhookUserAndOrganizationLifecycle(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping Clerk webhook lifecycle integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("could not create integration database pool")
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatal("could not connect to integration database")
	}

	orgID := "org_" + uuid.NewString()
	userID := "user_" + uuid.NewString()
	deletedOrgUserID := "user_" + uuid.NewString()
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		cleanupClerkWebhookIdentity(t, cleanupCtx, pool, orgID, userID)
		cleanupClerkWebhookIdentity(t, cleanupCtx, pool, orgID, deletedOrgUserID)
	})

	mux := NewMux(pool, nil, nil, nil, nil, WithClerkWebhookSigningSecret(testClerkWebhookSecret))
	deliver := func(eventType, messageID string, data map[string]any) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"type": eventType, "data": data})
		if err != nil {
			t.Fatal(err)
		}
		req := signedClerkWebhookRequest(t, payload, testClerkWebhookSecret, messageID)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s webhook status = %d, want %d", eventType, rec.Code, http.StatusNoContent)
		}
	}

	deliver("organization.created", "msg_lifecycle_org_created", map[string]any{
		"id": orgID, "name": "Initial Organization", "slug": "initial-org",
	})
	deliver("organization.updated", "msg_lifecycle_org_updated", map[string]any{
		"id": orgID, "name": "Updated Organization", "slug": "updated-org",
	})
	deliver("user.created", "msg_lifecycle_user_created", map[string]any{
		"id":                       userID,
		"first_name":               "Ada",
		"last_name":                "Lovelace",
		"primary_email_address_id": "email_primary",
		"email_addresses":          []map[string]string{{"id": "email_primary", "email_address": "ada@example.test"}},
	})
	deliver("user.updated", "msg_lifecycle_user_updated", map[string]any{
		"id":                       userID,
		"first_name":               "Augusta",
		"last_name":                "Lovelace",
		"primary_email_address_id": "email_primary",
		"email_addresses":          []map[string]string{{"id": "email_primary", "email_address": "augusta@example.test"}},
	})

	firmID, active, err := db.NewClerkProvisioner(pool).ProvisionClerkIdentity(ctx, orgID, userID)
	if err != nil || !active {
		t.Fatalf("JIT resolve after webhook updates: active=%v err=%v", active, err)
	}
	var organizationName, organizationSlug string
	if err := db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT name, slug FROM firms WHERE clerk_org_id = $1`, orgID).Scan(&organizationName, &organizationSlug)
	}); err != nil {
		t.Fatalf("read updated organization: %v", err)
	}
	if organizationName != "Updated Organization" || !strings.HasPrefix(organizationSlug, "updated_org_") {
		t.Fatalf("organization update result: name=%q slug=%q", organizationName, organizationSlug)
	}

	for attempt := 0; attempt < 2; attempt++ {
		deliver("user.deleted", "msg_lifecycle_user_deleted", map[string]any{"id": userID})
	}
	deliver("user.updated", "msg_lifecycle_stale_user_update", map[string]any{
		"id": userID, "first_name": "Stale", "last_name": "Update",
	})
	var email, fullName string
	var userDeleted bool
	err = db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_clerk_user', $1, true)", userID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT email, full_name, deleted_at IS NOT NULL FROM users WHERE clerk_user_id = $1`, userID).Scan(&email, &fullName, &userDeleted)
	})
	if err != nil {
		t.Fatalf("read deleted user: %v", err)
	}
	if !userDeleted || email != "augusta@example.test" || fullName != "Augusta Lovelace" {
		t.Fatalf("user delete result: deleted=%v email=%q full_name=%q", userDeleted, email, fullName)
	}

	for attempt := 0; attempt < 2; attempt++ {
		deliver("organization.deleted", "msg_lifecycle_org_deleted", map[string]any{"id": orgID})
	}
	deliver("organization.created", "msg_lifecycle_stale_org_create", map[string]any{
		"id": orgID, "name": "Stale Organization", "slug": "stale-org",
	})
	_, active, err = db.NewClerkProvisioner(pool).ProvisionClerkIdentity(ctx, orgID, deletedOrgUserID)
	if err != nil || active {
		t.Fatalf("JIT after organization deletion: active=%v err=%v, want inactive identity", active, err)
	}
	var organizationDeleted bool
	if err := db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT deleted_at IS NOT NULL FROM firms WHERE clerk_org_id = $1`, orgID).Scan(&organizationDeleted)
	}); err != nil {
		t.Fatalf("read deleted organization: %v", err)
	}
	if !organizationDeleted {
		t.Fatal("organization.deleted did not preserve the tombstone")
	}
}

func signedClerkWebhookRequest(t *testing.T, payload []byte, secret, messageID string) *http.Request {
	t.Helper()
	webhook, err := svix.NewWebhook(secret)
	if err != nil {
		t.Fatal(err)
	}
	timestamp := time.Now()
	signature, err := webhook.Sign(messageID, timestamp, payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/webhooks/clerk", bytes.NewReader(payload))
	req.Header.Set("svix-id", messageID)
	req.Header.Set("svix-timestamp", strconv.FormatInt(timestamp.Unix(), 10))
	req.Header.Set("svix-signature", signature)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func cleanupClerkWebhookIdentity(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID, userID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Errorf("begin Clerk webhook cleanup: %v", err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_clerk_user', $1, true)", userID); err != nil {
		t.Errorf("set Clerk user cleanup scope: %v", err)
		return
	}
	if _, err := tx.Exec(ctx, "DELETE FROM users WHERE clerk_user_id = $1", userID); err != nil {
		t.Errorf("delete Clerk webhook test user: %v", err)
		return
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_clerk_org', $1, true)", orgID); err != nil {
		t.Errorf("set Clerk organization cleanup scope: %v", err)
		return
	}
	if _, err := tx.Exec(ctx, "DELETE FROM firms WHERE clerk_org_id = $1", orgID); err != nil {
		t.Errorf("delete Clerk webhook test firm: %v", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		t.Errorf("commit Clerk webhook cleanup: %v", err)
	}
}
