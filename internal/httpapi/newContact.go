package httpapi

import (
	"encoding/json"
	"regexp"
	"strings"
)

var e164Pattern = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

// CreateContactRequest represents the JSON payload accepted by POST /api/contacts.
// FirmID is derived from the authenticated session context (never trusted from the body).
type CreateContactRequest struct {
	OfficeName            *string        `json:"office_name"`
	FullName              string         `json:"full_name"`
	Aliases               []string       `json:"aliases,omitempty"`
	DOB                   *string        `json:"dob"` // YYYY-MM-DD
	Gender                *string        `json:"gender"`
	CountryOfPassport     *string        `json:"country_of_passport"`
	PassportNumber        *string        `json:"passport_number"`
	CountryOfResidence    *string        `json:"country_of_residence"`
	City                  *string        `json:"city"`
	PhoneE164             *string        `json:"phone_e164"`
	PhoneVerifiedAt       *string        `json:"phone_verified_at"` // RFC3339 / ISO 8601
	PhoneVerificationSrc  *string        `json:"phone_verification_source"`
	IsSharedNumber        bool           `json:"is_shared_number"`
	Email                 *string        `json:"email"`
	SecondaryEmail        *string        `json:"secondary_email"`
	PreferredChannel      *string        `json:"preferred_channel"` // "sms", "call", "email"
	SafeContactNotes      *string        `json:"safe_contact_notes"`
	MarketingOptIn        bool           `json:"marketing_opt_in"`
	Status                string         `json:"status,omitempty"`
	SourceTitle           *string        `json:"source_title"`
	SubAgentName          *string        `json:"sub_agent_name"`
	Tags                  []string       `json:"tags,omitempty"`
	InterestedServices    []string       `json:"interested_services,omitempty"`
	EducationDegreeLevels []string       `json:"education_degree_levels,omitempty"`
	PreferredIntake       *string        `json:"preferred_intake"`
	ClientPortalStatus    *string        `json:"client_portal_status"`
	CustomFields          map[string]any `json:"custom_fields,omitempty"`
}

// Normalize cleans incoming strings so empty strings or "-" sentinels become nil,
// sets default status and empty slices/maps, and deduplicates string slices.
func (r *CreateContactRequest) Normalize() {
	r.FullName = strings.TrimSpace(r.FullName)

	r.OfficeName = normalizeOptionalString(r.OfficeName)
	r.DOB = normalizeOptionalString(r.DOB)
	r.Gender = normalizeOptionalString(r.Gender)
	r.CountryOfPassport = normalizeOptionalString(r.CountryOfPassport)
	r.PassportNumber = normalizeOptionalString(r.PassportNumber)
	r.CountryOfResidence = normalizeOptionalString(r.CountryOfResidence)
	r.City = normalizeOptionalString(r.City)
	r.PhoneE164 = normalizeOptionalString(r.PhoneE164)
	r.PhoneVerifiedAt = normalizeOptionalString(r.PhoneVerifiedAt)
	r.PhoneVerificationSrc = normalizeOptionalString(r.PhoneVerificationSrc)
	r.Email = normalizeOptionalString(r.Email)
	r.SecondaryEmail = normalizeOptionalString(r.SecondaryEmail)
	r.PreferredChannel = normalizeOptionalString(r.PreferredChannel)
	r.SafeContactNotes = normalizeOptionalString(r.SafeContactNotes)
	r.SourceTitle = normalizeOptionalString(r.SourceTitle)
	r.SubAgentName = normalizeOptionalString(r.SubAgentName)
	r.PreferredIntake = normalizeOptionalString(r.PreferredIntake)
	r.ClientPortalStatus = normalizeOptionalString(r.ClientPortalStatus)

	if strings.TrimSpace(r.Status) == "" || strings.TrimSpace(r.Status) == "-" {
		r.Status = "Lead"
	} else {
		r.Status = strings.TrimSpace(r.Status)
	}

	r.Aliases = cleanStringSlice(r.Aliases)
	r.Tags = cleanStringSlice(r.Tags)
	r.InterestedServices = cleanStringSlice(r.InterestedServices)
	r.EducationDegreeLevels = cleanStringSlice(r.EducationDegreeLevels)

	if r.CustomFields == nil {
		r.CustomFields = map[string]any{}
	}
}

func normalizeOptionalString(val *string) *string {
	if val == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*val)
	if trimmed == "" || trimmed == "-" {
		return nil
	}
	return &trimmed
}

func cleanStringSlice(items []string) []string {
	if len(items) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || trimmed == "-" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// MarshalCustomFields encodes custom fields as non-null JSON for JSONB columns.
func (r *CreateContactRequest) MarshalCustomFields() ([]byte, error) {
	if len(r.CustomFields) == 0 {
		return []byte("{}"), nil
	}
	return json.Marshal(r.CustomFields)
}
