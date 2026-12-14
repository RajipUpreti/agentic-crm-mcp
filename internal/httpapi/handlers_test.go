package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mandala-crm/mandala/internal/auth"
)

func TestSwaggerEndpoints(t *testing.T) {
	mux := NewMux(nil, nil, nil, nil, nil)

	// 1. /openapi.json returns valid OpenAPI 3.0.3 JSON containing all Phase 1 paths.
	specReq := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	specRec := httptest.NewRecorder()
	mux.ServeHTTP(specRec, specReq)
	if specRec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json status = %d, want 200", specRec.Code)
	}

	var doc struct {
		OpenAPI string         `json:"openapi"`
		Paths   map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(specRec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal openapi.json: %v", err)
	}
	if doc.OpenAPI != "3.0.3" {
		t.Fatalf("openapi version = %q, want 3.0.3", doc.OpenAPI)
	}
	for _, path := range []string{"/", "/mcp", "/api/contacts", "/api/imports/agentcis/contacts", "/api/approvals/{id}/approve", "/webhooks/clerk", "/webhooks/sms/receipt", "/api/sms/reconcile-unknown"} {
		if _, ok := doc.Paths[path]; !ok {
			t.Fatalf("missing path %q in openapi.json", path)
		}
	}
	importPath := doc.Paths["/api/imports/agentcis/contacts"].(map[string]any)
	importPost := importPath["post"].(map[string]any)
	if _, ok := importPost["responses"].(map[string]any)["201"]; !ok {
		t.Fatal("Agentcis import OpenAPI spec missing 201 response")
	}

	// 2. /docs serves Swagger UI HTML referencing /openapi.json.
	docsReq := httptest.NewRequest(http.MethodGet, "/docs", nil)
	docsRec := httptest.NewRecorder()
	mux.ServeHTTP(docsRec, docsReq)
	if docsRec.Code != http.StatusOK {
		t.Fatalf("GET /docs status = %d, want 200", docsRec.Code)
	}
	if !strings.Contains(docsRec.Body.String(), "/openapi.json") {
		t.Fatal("/docs HTML missing /openapi.json reference")
	}

	// 3. /swagger redirects to /docs.
	swReq := httptest.NewRequest(http.MethodGet, "/swagger", nil)
	swRec := httptest.NewRecorder()
	mux.ServeHTTP(swRec, swReq)
	if swRec.Code != http.StatusMovedPermanently || swRec.Header().Get("Location") != "/docs" {
		t.Fatalf("GET /swagger = (%d, %q), want (301, /docs)", swRec.Code, swRec.Header().Get("Location"))
	}
}

func TestCreateContact_ValidationAndAuth(t *testing.T) {
	mux := NewMux(nil, nil, nil, nil, nil)

	// Unauthenticated request -> 401.
	req := httptest.NewRequest(http.MethodPost, "/api/contacts", strings.NewReader(`{"full_name":"Jane Doe"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /api/contacts status = %d, want 401", rec.Code)
	}
}

func TestSMSReceiptRequiresSystemServicePrincipal(t *testing.T) {
	firmID := uuid.MustParse("01930000-0001-7000-8000-000000000001")
	store := auth.NewTokenStore(map[string]auth.Principal{
		"staff-token": {
			FirmID: firmID,
			Actor:  "staff:test",
			Role:   "staff",
		},
		"system-token": {
			FirmID: firmID,
			Actor:  "system:sms",
			Role:   "system",
		},
	})
	mux := NewMux(nil, store, nil, nil, nil)

	request := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/webhooks/sms/receipt", strings.NewReader("invalid json"))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if got := request("").Code; got != http.StatusUnauthorized {
		t.Fatalf("missing service token status = %d, want 401", got)
	}
	if got := request("staff-token").Code; got != http.StatusForbidden {
		t.Fatalf("staff service token status = %d, want 403", got)
	}
	if got := request("system-token").Code; got != http.StatusBadRequest {
		t.Fatalf("system service token status = %d, want 400 after auth", got)
	}
}

func TestNewMuxFailsClosedWithoutExplicitUserAuthenticator(t *testing.T) {
	store := auth.NewTokenStore(map[string]auth.Principal{
		"legacy-token": {
			FirmID: uuid.MustParse("01930000-0001-7000-8000-000000000001"),
			Actor:  "staff:test",
			Role:   "staff",
		},
	})
	mux := NewMux(nil, store, nil, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/contacts", nil)
	req.Header.Set("Authorization", "Bearer legacy-token")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("legacy bearer without explicit user auth status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}
