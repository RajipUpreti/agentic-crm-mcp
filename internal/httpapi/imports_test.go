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

func TestMapAgentcisContactNormalizesAndValidates(t *testing.T) {
	record := agentcisContactRecord{
		LegacyAgentcisID: 42,
		FirstName:        stringPointer(" Jane "),
		LastName:         stringPointer(" Client "),
		Address: agentcisAddress{
			Street: stringPointer("  Main Street "),
			City:   stringPointer(" Sydney "),
		},
		CreateContactRequest: CreateContactRequest{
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
	if mapped.firstName.String != "Jane" || mapped.lastName.String != "Client" || mapped.street.String != "Main Street" || mapped.city.String != "Sydney" {
		t.Fatalf("cleaned Agentcis fields were not normalized: %+v", mapped)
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

	record.PhoneE164 = stringPointer("not-a-phone")
	if _, err := mapAgentcisContact(record); err == nil {
		t.Fatal("expected invalid E.164 phone to be rejected")
	}
	record.PhoneE164 = nil
	record.DOB = stringPointer("2024-02-31")
	if _, err := mapAgentcisContact(record); err == nil {
		t.Fatal("expected invalid date to be rejected")
	}
}

func TestDecodeAgentcisImportAcceptsObjectArrayAndEnvelope(t *testing.T) {
	for _, input := range []string{
		`{"legacy_agentcis_id":1,"first_name":"Jane","last_name":"Client"}`,
		`[{"legacy_agentcis_id":1,"first_name":"Jane","last_name":"Client"}]`,
		`{"dry_run":true,"contacts":[{"legacy_agentcis_id":1,"full_name":"Jane Client"}]}`,
	} {
		request, err := decodeAgentcisImport(strings.NewReader(input))
		if err != nil {
			t.Fatalf("decodeAgentcisImport(%s): %v", input, err)
		}
		if len(request.Contacts) != 1 {
			t.Fatalf("decodeAgentcisImport(%s) decoded %d contacts, want 1", input, len(request.Contacts))
		}
	}
}

func TestMapAgentcisPayloadVariants(t *testing.T) {
	tests := []struct {
		name        string
		payload     string
		wantID      int64
		wantName    string
		wantPhone   string
		wantCountry string
		wantOffice  string
		wantTags    int
	}{
		{
			name: "flat",
			payload: `{
				"id":5583,
				"full_name":"Synthetic Flat Contact",
				"dob":"1997-03-02",
				"visa_expiry_date":"2027-06-05",
				"country_of_passport_name":"Nepal",
				"phone":"0420332170",
				"branch":{"id":1,"name":"Sydney Office"},
				"preferred_intake":{"actual":"-","formatted":"-"},
				"created_at":{"actual":"2022-02-16T10:48:04+11:00","formatted":"-"},
				"updated_at":{"actual":"2026-11-12T14:01:29+11:00","formatted":"-"},
				"tag":"online-form",
				"tags":["online-form","priority"]
			}`,
			wantID: 5583, wantName: "Synthetic Flat Contact", wantPhone: "+61420332170",
			wantCountry: "Nepal", wantOffice: "Sydney Office", wantTags: 2,
		},
		{
			name: "nested",
			payload: `{
				"id":2030,
				"first_name":"Synthetic",
				"last_name":"Nested Contact",
				"dob":{"actual":"1999-08-27","formatted":"27-08-1999"},
				"visa_expiry_date":{"actual":"2022-06-17","formatted":"17-06-2022"},
				"address":{"city":"Exampletown","country_of_passport":{"name":"NP"}},
				"phone":{"actual":"480223306","formatted":"0408000006"},
				"office":{"id":2,"name":"Melbourne Office"},
				"assignee":{"legacy_id":1,"full_name":"Must not map"},
				"preferred_channel":"Email",
				"status":"-"
			}`,
			wantID: 2030, wantName: "Synthetic Nested Contact", wantPhone: "+61480223306",
			wantCountry: "NP", wantOffice: "Melbourne Office",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var record agentcisContactRecord
			if err := json.Unmarshal([]byte(test.payload), &record); err != nil {
				t.Fatalf("decode fixture: %v", err)
			}
			mapped, err := mapAgentcisContact(record)
			if err != nil {
				t.Fatalf("map fixture: %v", err)
			}
			if mapped.legacyID.Int64 != test.wantID || mapped.fullName != test.wantName ||
				mapped.phoneE164.String != test.wantPhone || mapped.countryOfPassport.String != test.wantCountry ||
				mapped.officeName.String != test.wantOffice || len(mapped.tags) != test.wantTags {
				t.Fatalf("unexpected normalized contact: id=%d name=%q phone=%q country=%q office=%q tags=%d",
					mapped.legacyID.Int64, mapped.fullName, mapped.phoneE164.String,
					mapped.countryOfPassport.String, mapped.officeName.String, len(mapped.tags))
			}
			if test.name == "flat" && mapped.preferredIntake.Valid {
				t.Fatal("sentinel preferred_intake must normalize to null")
			}
			if test.name == "nested" && mapped.status != "Lead" {
				t.Fatalf("sentinel status = %q, want Lead", mapped.status)
			}
		})
	}
}

func TestMapAgentcisFullExportShape(t *testing.T) {
	const payload = `{
		"id": 2031,
		"full_name": "Synthetic Export Contact",
		"email": {"primary": "primary.synthetic@example.test", "secondary": "secondary.synthetic@example.test"},
		"phone": {"actual": "+447700900123", "formatted": "+44 7700 900123"},
		"visa_expiry_date": "2022-06-17T00:00:00+11:00",
		"address": {
			"city": "Exampletown",
			"state": "NSW",
			"zip_code": "-",
			"country": {"name": "United Kingdom"},
			"country_of_passport": {"name": "Nepal"}
		},
		"assignee": {"id": 7},
		"preferred_intake": {"actual": "-", "formatted": ""},
		"status": "-",
		"comment": "first synthetic note line\nsecond synthetic note line"
	}`

	var record agentcisContactRecord
	if err := json.Unmarshal([]byte(payload), &record); err != nil {
		t.Fatalf("decode full export record: %v", err)
	}
	mapped, err := mapAgentcisContact(record)
	if err != nil {
		t.Fatalf("map full export record: %v", err)
	}
	if mapped.legacyID.Int64 != 2031 || mapped.email.String != "primary.synthetic@example.test" ||
		mapped.secondaryEmail.String != "secondary.synthetic@example.test" ||
		mapped.phoneE164.String != "+447700900123" || mapped.country.String != "United Kingdom" ||
		mapped.countryOfPassport.String != "Nepal" || mapped.assigneeLegacyID.Int64 != 7 ||
		mapped.visaExpiryDate.Time.Format("2006-01-02") != "2022-06-17" ||
		mapped.postcode.Valid || mapped.preferredIntake.Valid || mapped.status != "Lead" {
		t.Fatalf("full export fields were not normalized")
	}
}

func TestPhase2EndpointAuthorizationAndValidation(t *testing.T) {
	firmID := uuid.MustParse("01930000-0001-7000-8000-000000000001")
	store := auth.NewTokenStore(map[string]auth.Principal{
		"staff-token":  {FirmID: firmID, Actor: "staff:test", Role: "staff"},
		"lawyer-token": {FirmID: firmID, Actor: "lawyer:test", Role: "lawyer"},
		"kiosk-token":  {FirmID: firmID, Actor: "kiosk:test", Role: "kiosk"},
	})
	mux := NewMux(nil, store, nil, nil, nil, WithUserAuthMiddleware(auth.TokenMiddleware(store)))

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
