package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	clerkhttp "github.com/clerk/clerk-sdk-go/v2/http"
	"github.com/google/uuid"
)

type testClerkIdentityProvisioner struct {
	firmID uuid.UUID
	active bool
	orgID  string
	userID string
	err    error
}

func (p *testClerkIdentityProvisioner) ProvisionClerkIdentity(_ context.Context, clerkOrgID, clerkUserID string) (uuid.UUID, bool, error) {
	p.orgID = clerkOrgID
	p.userID = clerkUserID
	return p.firmID, p.active, p.err
}

func TestClerkMiddlewareVerifiesAndMapsSessionClaims(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	firmID := uuid.New()
	publicKey := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: mustMarshalPKIXPublicKey(t, &privateKey.PublicKey),
	})
	provisioner := &testClerkIdentityProvisioner{firmID: firmID, active: true}
	middleware, err := newClerkMiddleware(
		"sk_test_placeholder",
		"https://app.example.test",
		provisioner,
		clerkhttp.JSONWebKey(string(publicKey)),
	)
	if err != nil {
		t.Fatal(err)
	}

	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := ClerkIdentityFromContext(r.Context())
		if !ok {
			t.Fatal("verified Clerk identity missing from request context")
		}
		principal, ok := FromContext(r.Context())
		if !ok {
			t.Fatal("firm-scoped principal missing from request context")
		}
		if identity.UserID != "user_example" || identity.OrganizationID != "org_example" || identity.OrganizationRole != "org:lawyer" {
			t.Errorf("unexpected Clerk identity: %+v", identity)
		}
		if principal.Actor != identity.UserID || principal.FirmID != firmID ||
			principal.Role != "lawyer" || !principal.CanViewRestricted {
			t.Errorf("unexpected mapped principal: %+v", principal)
		}
		if provisioner.orgID != identity.OrganizationID || provisioner.userID != identity.UserID {
			t.Errorf("provisioner IDs = (%q, %q), want verified claims", provisioner.orgID, provisioner.userID)
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	token := signedSessionToken(t, privateKey, "org_example", "org:lawyer")
	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-User-Id", "user_attacker")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("valid Clerk session status = %d, want %d", rec.Code, http.StatusNoContent)
	}

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, "/protected", nil))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d, want %d", unauthenticated.Code, http.StatusUnauthorized)
	}
}

func TestClerkMiddlewareRejectsInvalidSignatureAndUnmappedRole(t *testing.T) {
	trustedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: mustMarshalPKIXPublicKey(t, &trustedKey.PublicKey),
	})
	provisioner := &testClerkIdentityProvisioner{firmID: uuid.New(), active: true}
	middleware, err := newClerkMiddleware(
		"sk_test_placeholder",
		"https://app.example.test",
		provisioner,
		clerkhttp.JSONWebKey(string(publicKey)),
	)
	if err != nil {
		t.Fatal(err)
	}
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	untrustedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	invalidSignature := httptest.NewRequest(http.MethodGet, "/protected", nil)
	invalidSignature.Header.Set("Authorization", "Bearer "+signedSessionToken(t, untrustedKey, "org_example", "org:staff"))
	invalidSignatureRec := httptest.NewRecorder()
	handler.ServeHTTP(invalidSignatureRec, invalidSignature)
	if invalidSignatureRec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid signature status = %d, want %d", invalidSignatureRec.Code, http.StatusUnauthorized)
	}

	wrongParty := httptest.NewRequest(http.MethodGet, "/protected", nil)
	wrongParty.Header.Set("Authorization", "Bearer "+signedSessionTokenWithParty(t, trustedKey, "org_example", "org:staff", "https://attacker.example"))
	wrongPartyRec := httptest.NewRecorder()
	handler.ServeHTTP(wrongPartyRec, wrongParty)
	if wrongPartyRec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong authorized party status = %d, want %d", wrongPartyRec.Code, http.StatusUnauthorized)
	}

	unmappedRole := httptest.NewRequest(http.MethodGet, "/protected", nil)
	unmappedRole.Header.Set("Authorization", "Bearer "+signedSessionToken(t, trustedKey, "org_example", "org:unknown"))
	unmappedRoleRec := httptest.NewRecorder()
	handler.ServeHTTP(unmappedRoleRec, unmappedRole)
	if unmappedRoleRec.Code != http.StatusForbidden {
		t.Fatalf("unmapped role status = %d, want %d", unmappedRoleRec.Code, http.StatusForbidden)
	}

	missingOrganization := httptest.NewRequest(http.MethodGet, "/protected", nil)
	missingOrganization.Header.Set("Authorization", "Bearer "+signedSessionToken(t, trustedKey, "", "org:staff"))
	missingOrganizationRec := httptest.NewRecorder()
	handler.ServeHTTP(missingOrganizationRec, missingOrganization)
	if missingOrganizationRec.Code != http.StatusForbidden {
		t.Fatalf("missing organization status = %d, want %d", missingOrganizationRec.Code, http.StatusForbidden)
	}
}

func TestClerkMiddlewareRejectsExpiredSession(t *testing.T) {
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
		&testClerkIdentityProvisioner{firmID: uuid.New(), active: true},
		clerkhttp.JSONWebKey(string(publicKey)),
	)
	if err != nil {
		t.Fatal(err)
	}
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	token := signedSessionTokenWithPartyExpiry(
		t,
		privateKey,
		"org_example",
		"org:staff",
		"https://app.example.test",
		time.Now().Add(-time.Minute),
	)
	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired session status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestRequireOrgAdminRequiresVerifiedActiveAdminRole(t *testing.T) {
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
		&testClerkIdentityProvisioner{firmID: uuid.New(), active: true},
		clerkhttp.JSONWebKey(string(publicKey)),
	)
	if err != nil {
		t.Fatal(err)
	}
	handler := middleware(RequireOrgAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := FromContext(r.Context())
		if !ok || principal.Role != "admin" {
			t.Errorf("org:admin principal = %+v, want internal admin role", principal)
		}
		w.WriteHeader(http.StatusNoContent)
	})))

	request := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/org/admin", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	if got := request(signedSessionToken(t, privateKey, "org_example", "org:admin")).Code; got != http.StatusNoContent {
		t.Fatalf("org:admin status = %d, want %d", got, http.StatusNoContent)
	}
	if got := request(signedSessionToken(t, privateKey, "org_example", "org:member")).Code; got != http.StatusForbidden {
		t.Fatalf("org:member status = %d, want %d", got, http.StatusForbidden)
	}
	if got := request("").Code; got != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want %d", got, http.StatusUnauthorized)
	}
}

func signedSessionToken(t *testing.T, key *rsa.PrivateKey, organizationID, organizationRole string) string {
	return signedSessionTokenWithParty(t, key, organizationID, organizationRole, "https://app.example.test")
}

func signedSessionTokenWithParty(t *testing.T, key *rsa.PrivateKey, organizationID, organizationRole, authorizedParty string) string {
	return signedSessionTokenWithPartyExpiry(t, key, organizationID, organizationRole, authorizedParty, time.Now().Add(5*time.Minute))
}

func signedSessionTokenWithPartyExpiry(t *testing.T, key *rsa.PrivateKey, organizationID, organizationRole, authorizedParty string, expiresAt time.Time) string {
	return signedSessionTokenWithSubjectExpiry(t, key, "user_example", organizationID, organizationRole, authorizedParty, expiresAt)
}

func signedSessionTokenWithSubjectExpiry(t *testing.T, key *rsa.PrivateKey, subject, organizationID, organizationRole, authorizedParty string, expiresAt time.Time) string {
	t.Helper()
	now := time.Now().Unix()
	header, err := json.Marshal(map[string]string{"alg": "RS256", "kid": "test-key", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := json.Marshal(map[string]any{
		"iss":      "https://example.clerk.accounts.dev",
		"sub":      subject,
		"sid":      "sess_example",
		"iat":      now,
		"exp":      expiresAt.Unix(),
		"azp":      authorizedParty,
		"org_id":   organizationID,
		"org_role": organizationRole,
	})
	if err != nil {
		t.Fatal(err)
	}

	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func mustMarshalPKIXPublicKey(t *testing.T, key *rsa.PublicKey) []byte {
	t.Helper()
	encoded, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}
