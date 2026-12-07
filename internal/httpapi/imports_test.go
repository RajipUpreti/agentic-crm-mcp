package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mandala-crm/mandala/internal/auth"
)

func TestMapAgentcisContactNormalizesAndValidates(t *testing.T) {
	record := agentcisContactRecord{
		LegacyAgentcisID: 42,
		CreateContactRequest: CreateContactRequest{
			FullName:  "  Jane Client  ",
			Aliases:   []string{" Jane ", "-", "Jane", "J."},
			PhoneE164: stringPointer("+61400000001"),
			DOB:       stringPointer("-"),
			Tags:      []string{" lead ", "lead"},
			CustomFields: map[string]any{
				"source": "agentcis",
			},
		},
	}
	mapped, err := mapAgentcisContact(record)
	if err != nil {
		t.Fatalf("mapAgentcisContact: %v", err)
	}
	if mapped.legacyID.Int64 != 42 || mapped.fullName != "Jane Client" {
		t.Fatalf("unexpected identity mapping: id=%d name=%q", mapped.legacyID.Int64, mapped.fullName)
	}
	if len(mapped.aliases) != 2 || mapped.aliases[0] != "Jane" || mapped.aliases[1] != "J." {
		t.Fatalf("aliases were not normalized: %#v", mapped.aliases)
	}
	if mapped.dob.Valid || len(mapped.tags) != 1 || mapped.tags[0] != "lead" {
		t.Fatalf("optional values were not normalized: dob=%+v tags=%#v", mapped.dob, mapped.tags)
	}
	if string(mapped.customFields) != `{"source":"agentcis"}` {
		t.Fatalf("custom_fields = %s", mapped.customFields)
	}

	record.PhoneE164 = stringPointer("0400000001")
	if _, err := mapAgentcisContact(record); err == nil {
		t.Fatal("expected invalid E.164 phone to be rejected")
	}
	record.PhoneE164 = nil
	record.DOB = stringPointer("2024-02-31")
	if _, err := mapAgentcisContact(record); err == nil {
		t.Fatal("expected invalid date to be rejected")
	}
}

func TestPhase2EndpointAuthorizationAndValidation(t *testing.T) {
	firmID := uuid.MustParse("01930000-0001-7000-8000-000000000001")
	store := auth.NewTokenStore(map[string]auth.Principal{
		"staff-token":  {FirmID: firmID, Actor: "staff:test", Role: "staff"},
		"lawyer-token": {FirmID: firmID, Actor: "lawyer:test", Role: "lawyer"},
		"kiosk-token":  {FirmID: firmID, Actor: "kiosk:test", Role: "kiosk"},
	})
	mux := NewMux(nil, store, nil, nil, nil)

	request := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if got := request(http.MethodPost, "/api/imports/agentcis/contacts", "", `{"contacts":[{}]}`).Code; got != http.StatusUnauthorized {
		t.Fatalf("unauthenticated import status = %d, want 401", got)
	}
	if got := request(http.MethodPost, "/api/imports/agentcis/contacts", "staff-token", `{"contacts":[{}]}`).Code; got != http.StatusForbidden {
		t.Fatalf("staff import status = %d, want 403", got)
	}
	if got := request(http.MethodPost, "/api/imports/agentcis/contacts", "lawyer-token", `{"contacts":[]}`).Code; got != http.StatusBadRequest {
		t.Fatalf("empty import status = %d, want 400", got)
	}
	if got := request(http.MethodPost, "/api/imports/agentcis/contacts", "lawyer-token", strings.Repeat("x", maxImportBodyBytes+1)).Code; got != http.StatusBadRequest {
		t.Fatalf("oversized import status = %d, want 400", got)
	}
	if got := request(http.MethodGet, "/api/contacts?limit=0", "staff-token", "").Code; got != http.StatusBadRequest {
		t.Fatalf("invalid contact limit status = %d, want 400", got)
	}
	if got := request(http.MethodGet, "/api/contacts", "kiosk-token", "").Code; got != http.StatusForbidden {
		t.Fatalf("kiosk contact search status = %d, want 403", got)
	}
	if got := request(http.MethodGet, "/api/checkins", "kiosk-token", "").Code; got != http.StatusForbidden {
		t.Fatalf("kiosk check-in listing status = %d, want 403", got)
	}
	if got := request(http.MethodPost, "/api/checkins", "kiosk-token", `{"mode":"in_office","visitor_name":"Test","contact_id":"01930000-0001-7000-8000-000000000001"}`).Code; got != http.StatusBadRequest {
		t.Fatalf("kiosk direct contact link status = %d, want 400", got)
	}
}

func stringPointer(value string) *string {
	return &value
}
