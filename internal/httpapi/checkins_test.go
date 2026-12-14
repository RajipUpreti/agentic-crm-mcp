package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/obs"
)

func TestCheckins_AuthValidationAndOpenAPI(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	metrics := obs.NewMetrics(nil)

	firmID := uuid.MustParse("01930000-0001-7000-8000-000000000001")
	store := auth.NewTokenStore(map[string]auth.Principal{
		"staff-token": {
			FirmID: firmID,
			Actor:  "reception@mandala.example",
			Role:   "staff",
		},
		"kiosk-token": {
			FirmID: firmID,
			Actor:  "kiosk:reception",
			Role:   "kiosk",
		},
		"admin-token": {
			FirmID: firmID,
			Actor:  "admin:organization",
			Role:   "admin",
		},
	})

	mux := NewMux(nil, store, nil, nil, nil, WithObservability(metrics, logger), WithUserAuthMiddleware(auth.TokenMiddleware(store)))

	// 1. Unauthenticated requests -> 401.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/checkins", `{"mode":"in_office","visitor_name":"Test"}`},
		{http.MethodGet, "/api/checkins", ""},
		{http.MethodPost, "/api/checkins/01930000-0001-7000-8000-000000000001/state", `{"state":"in_session"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s status = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/checkins", ""},
		{http.MethodPost, "/api/checkins/01930000-0001-7000-8000-000000000001/state", `{"state":"in_session"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer kiosk-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("kiosk %s %s status = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// An org:admin maps to the internal admin role and must reach each check-in handler.
	for _, tc := range []struct {
		method string
		path   string
		body   string
		want   int
	}{
		{http.MethodGet, "/api/checkins", "", http.StatusInternalServerError},
		{http.MethodPost, "/api/checkins", `{"mode":"invalid","visitor_name":"Admin"}`, http.StatusBadRequest},
		{http.MethodPost, "/api/checkins/not-a-uuid/state", `{"state":"in_session"}`, http.StatusBadRequest},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer admin-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("admin %s %s status = %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}

	// 2. Authenticated validation errors -> 400.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/checkins", `{"mode":"invalid","visitor_name":"Jane"}`},
		{http.MethodPost, "/api/checkins", `{"mode":"in_office","visitor_name":"-"}`},
		{http.MethodPost, "/api/checkins", `{"mode":"online_waiting","visitor_name":"Jane","contact_id":"bad-uuid"}`},
		{http.MethodPost, "/api/checkins", `{"mode":"in_office","visitor_name":"Jane","phone_e164":"0400000001"}`},
		{http.MethodGet, "/api/checkins?mode=bad", ""},
		{http.MethodGet, "/api/checkins?state=bad", ""},
		{http.MethodPost, "/api/checkins/not-a-uuid/state", `{"state":"in_session"}`},
		{http.MethodPost, "/api/checkins/01930000-0001-7000-8000-000000000001/state", `{"state":"bogus"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer staff-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s %s status = %d, want 400 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 3. OpenAPI spec includes check-in paths.
	specReq := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	specRec := httptest.NewRecorder()
	mux.ServeHTTP(specRec, specReq)
	var doc struct {
		Paths map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(specRec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal openapi.json: %v", err)
	}
	for _, p := range []string{"/api/checkins", "/api/checkins/{id}/state"} {
		if _, ok := doc.Paths[p]; !ok {
			t.Fatalf("openapi.json missing path %q", p)
		}
	}

	// 4. Zero PII in logs.
	sensitiveReq := httptest.NewRequest(http.MethodPost, "/api/checkins", strings.NewReader(`{"mode":"bad","visitor_name":"Sensitive Visitor","phone_e164":"+61499888777","email":"secret@example.com"}`))
	sensitiveReq.Header.Set("Authorization", "Bearer staff-token")
	sensitiveRec := httptest.NewRecorder()
	mux.ServeHTTP(sensitiveRec, sensitiveReq)

	logs := logBuf.String()
	for _, pii := range []string{"Sensitive Visitor", "+61499888777", "secret@example.com"} {
		if strings.Contains(logs, pii) {
			t.Fatalf("logs leaked PII %q", pii)
		}
	}
}
