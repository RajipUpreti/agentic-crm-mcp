package workspace

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mandala-crm/mandala/internal/auth"
)

func TestSearchMessagesValidatesScopeAndReturnsMetadataOnly(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	var jwksRequests atomic.Int32
	var gmailRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jwks":
			jwksRequests.Add(1)
			e := big.NewInt(int64(privateKey.PublicKey.E)).Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]string{{
					"kty": "RSA", "kid": "test-key", "use": "sig", "alg": "RS256",
					"n": base64.RawURLEncoding.EncodeToString(privateKey.PublicKey.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(e),
				}},
			})
		case "/gmail/v1/users/me/messages":
			gmailRequests.Add(1)
			if r.Header.Get("Authorization") != "Bearer google-token" {
				t.Errorf("unexpected provider authorization header")
			}
			if r.URL.Query().Get("q") != "from:example.test private-query-marker" {
				t.Errorf("unexpected Gmail query")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []map[string]string{{"id": "message-1", "threadId": "thread-1"}},
			})
		case "/gmail/v1/users/me/messages/message-1":
			gmailRequests.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "message-1", "threadId": "thread-1", "internalDate": "1767225600000",
				"snippet": "BODY_MARKER",
				"payload": map[string]any{
					"headers": []map[string]string{
						{"name": "Subject", "value": "Synthetic subject"},
						{"name": "From", "value": "sender@example.test"},
					},
					"body": map[string]string{"data": "BODY_MARKER"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	const issuer = "https://connector.example.test"
	const audience = "mandala-crm-test"
	const accessToken = "google-token"
	principal := auth.Principal{
		FirmID: uuid.New(),
		Actor:  "staff:synthetic",
		Role:   "staff",
	}
	client := NewClient(Config{
		JWKSURL:         server.URL + "/jwks",
		Issuer:          issuer,
		Audience:        audience,
		GmailAPIBaseURL: server.URL + "/gmail/v1",
		HTTPClient:      server.Client(),
	})

	for i := 0; i < 2; i++ {
		assertion := signConnectorAssertion(t, privateKey, "test-key", issuer, audience, principal, accessToken)
		results, err := client.SearchMessages(
			context.Background(),
			principal,
			Credentials{Assertion: assertion, AccessToken: accessToken},
			"from:example.test private-query-marker",
			1,
		)
		if err != nil {
			t.Fatalf("SearchMessages: %v", err)
		}
		if len(results) != 1 || results[0].MessageID != "message-1" ||
			results[0].ThreadID != "thread-1" || results[0].Subject != "Synthetic subject" ||
			results[0].From != "sender@example.test" || results[0].Received == "" {
			t.Fatalf("unexpected metadata result: %#v", results)
		}
		encoded, err := json.Marshal(results)
		if err != nil {
			t.Fatalf("json.Marshal results: %v", err)
		}
		if strings.Contains(string(encoded), "BODY_MARKER") || strings.Contains(string(encoded), accessToken) {
			t.Fatalf("result contains message body or access token: %s", encoded)
		}
	}
	if got := jwksRequests.Load(); got != 1 {
		t.Fatalf("JWKS requests = %d, want one cached fetch", got)
	}
	if got := gmailRequests.Load(); got != 4 {
		t.Fatalf("Gmail API requests = %d, want four metadata-only requests", got)
	}

	wrongFirm := principal
	wrongFirm.FirmID = uuid.New()
	assertion := signConnectorAssertion(t, privateKey, "test-key", issuer, audience, principal, accessToken)
	if _, err := client.SearchMessages(context.Background(), wrongFirm,
		Credentials{Assertion: assertion, AccessToken: accessToken}, "safe query", 1); err != ErrInvalidAssertion {
		t.Fatalf("wrong firm error = %v, want ErrInvalidAssertion", err)
	}

	if _, err := client.SearchMessages(context.Background(), principal,
		Credentials{Assertion: assertion, AccessToken: "different-token"}, "safe query", 1); err != ErrInvalidAssertion {
		t.Fatalf("token mismatch error = %v, want ErrInvalidAssertion", err)
	}
	if got := gmailRequests.Load(); got != 4 {
		t.Fatalf("Gmail API requests after rejected assertions = %d, want four", got)
	}
}

func signConnectorAssertion(
	t *testing.T,
	privateKey *rsa.PrivateKey,
	keyID, issuer, audience string,
	principal auth.Principal,
	accessToken string,
) string {
	t.Helper()
	now := time.Now()
	tokenHash := sha256.Sum256([]byte(accessToken))
	header, err := json.Marshal(map[string]string{"alg": "RS256", "kid": keyID, "typ": "JWT"})
	if err != nil {
		t.Fatalf("marshal JWT header: %v", err)
	}
	claims, err := json.Marshal(map[string]any{
		"iss": issuer, "aud": []string{audience}, "sub": "connector-user",
		"firm_id": principal.FirmID.String(), "actor": principal.Actor,
		"scope": gmailReadOnlyScope, "iat": now.Add(-time.Second).Unix(),
		"exp":                        now.Add(4 * time.Minute).Unix(),
		"google_access_token_sha256": hex.EncodeToString(tokenHash[:]),
	})
	if err != nil {
		t.Fatalf("marshal JWT claims: %v", err)
	}
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign connector assertion: %v", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
}
