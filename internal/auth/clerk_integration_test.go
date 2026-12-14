package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	clerkhttp "github.com/clerk/clerk-sdk-go/v2/http"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mandala-crm/mandala/internal/db"
)

func TestClerkMiddlewareJITProvisioningIsConcurrentAndTenantScoped(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping Clerk provisioning integration test")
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

	orgA := testClerkID("org_")
	orgB := testClerkID("org_")
	userID := testClerkID("user_")
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		tx, err := pool.Begin(cleanupCtx)
		if err != nil {
			t.Errorf("begin Clerk test cleanup: %v", err)
			return
		}
		defer tx.Rollback(cleanupCtx)
		if _, err := tx.Exec(cleanupCtx, "SELECT set_config('app.current_clerk_user', $1, true)", userID); err != nil {
			t.Errorf("set Clerk user cleanup scope: %v", err)
			return
		}
		if _, err := tx.Exec(cleanupCtx, "DELETE FROM users WHERE clerk_user_id = $1", userID); err != nil {
			t.Errorf("delete Clerk test user: %v", err)
			return
		}
		for _, orgID := range []string{orgA, orgB} {
			if _, err := tx.Exec(cleanupCtx, "SELECT set_config('app.current_clerk_org', $1, true)", orgID); err != nil {
				t.Errorf("set Clerk organization cleanup scope: %v", err)
				return
			}
			if _, err := tx.Exec(cleanupCtx, "DELETE FROM firms WHERE clerk_org_id = $1", orgID); err != nil {
				t.Errorf("delete Clerk test firm: %v", err)
				return
			}
		}
		if err := tx.Commit(cleanupCtx); err != nil {
			t.Errorf("commit Clerk test cleanup: %v", err)
		}
	})

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: mustMarshalPKIXPublicKey(t, &privateKey.PublicKey),
	})
	middleware, err := newClerkMiddleware(
		"sk_test_placeholder",
		"https://app.example.test",
		db.NewClerkProvisioner(pool),
		clerkhttp.JSONWebKey(string(publicKey)),
	)
	if err != nil {
		t.Fatal(err)
	}
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := FromContext(r.Context())
		if !ok {
			http.Error(w, "missing principal", http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Test-Firm-ID", principal.FirmID.String())
		w.WriteHeader(http.StatusNoContent)
	}))

	serve := func(token string) (int, uuid.UUID) {
		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		firmID, _ := uuid.Parse(rec.Header().Get("X-Test-Firm-ID"))
		return rec.Code, firmID
	}
	tokenA := signedSessionTokenWithSubjectExpiry(t, privateKey, userID, orgA, "org:member", "https://app.example.test", time.Now().Add(5*time.Minute))
	const parallelRequests = 4
	type result struct {
		status int
		firmID uuid.UUID
	}
	results := make(chan result, parallelRequests)
	var wait sync.WaitGroup
	for i := 0; i < parallelRequests; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			status, firmID := serve(tokenA)
			results <- result{status: status, firmID: firmID}
		}()
	}
	wait.Wait()
	close(results)
	var firmA uuid.UUID
	for result := range results {
		if result.status != http.StatusNoContent {
			t.Fatalf("concurrent first-auth status = %d, want %d", result.status, http.StatusNoContent)
		}
		if firmA == uuid.Nil {
			firmA = result.firmID
		} else if result.firmID != firmA {
			t.Fatalf("concurrent JIT returned firms %s and %s", firmA, result.firmID)
		}
	}

	tokenB := signedSessionTokenWithSubjectExpiry(t, privateKey, userID, orgB, "org:member", "https://app.example.test", time.Now().Add(5*time.Minute))
	statusB, firmB := serve(tokenB)
	if statusB != http.StatusNoContent {
		t.Fatalf("second organization status = %d, want %d", statusB, http.StatusNoContent)
	}
	if firmA == uuid.Nil || firmB == uuid.Nil || firmA == firmB {
		t.Fatalf("organizations resolved to non-distinct firms: %s and %s", firmA, firmB)
	}
}

func testClerkID(prefix string) string {
	return prefix + strings.ReplaceAll(uuid.NewString(), "-", "")
}
