package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
	"github.com/mandala-crm/mandala/internal/obs"
)

const (
	maxImportBodyBytes = 5 << 20
	maxImportContacts  = 1000
)

type agentcisImportRequest struct {
	DryRun   bool              `json:"dry_run,omitempty"`
	Contacts []json.RawMessage `json:"contacts"`
}

type agentcisValue struct {
	Value *string
}

func (v *agentcisValue) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		v.Value = nil
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err == nil {
		v.Value = normalizeOptionalString(&value)
		return nil
	}
	var object struct {
		Actual    *string `json:"actual"`
		Formatted *string `json:"formatted"`
		Name      *string `json:"name"`
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return errors.New("value must be a string, null, or Agentcis value object")
	}
	for _, candidate := range []*string{object.Actual, object.Formatted, object.Name} {
		if candidate = normalizeOptionalString(candidate); candidate != nil {
			v.Value = candidate
			return nil
		}
	}
	v.Value = nil
	return nil
}

type agentcisOffice struct {
	ID   *int64  `json:"id"`
	Name *string `json:"name"`
}

type agentcisAddress struct {
	Street            *string       `json:"street"`
	City              *string       `json:"city"`
	State             *string       `json:"state"`
	Postcode          *string       `json:"postcode"`
	ZipCode           *string       `json:"zip_code"`
	Country           agentcisValue `json:"country"`
	CountryOfPassport agentcisValue `json:"country_of_passport"`
}

type agentcisEmail struct {
	Primary   agentcisValue
	Secondary agentcisValue
}

func (e *agentcisEmail) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		*e = agentcisEmail{}
		return nil
	}

	var primary string
	if err := json.Unmarshal(data, &primary); err == nil {
		e.Primary = agentcisValue{Value: normalizeOptionalString(&primary)}
		e.Secondary = agentcisValue{}
		return nil
	}

	var object struct {
		Primary   agentcisValue `json:"primary"`
		Secondary agentcisValue `json:"secondary"`
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return errors.New("email must be a string, null, or Agentcis email object")
	}
	e.Primary = object.Primary
	e.Secondary = object.Secondary
	return nil
}

type agentcisContactRecord struct {
	ID                     int64           `json:"id"`
	LegacyAgentcisID       int64           `json:"legacy_agentcis_id"`
	InternalID             agentcisValue   `json:"internal_id"`
	EmailValue             agentcisEmail   `json:"email"`
	LegacyInternalID       *string         `json:"legacy_internal_id"`
	ClientIdentifier       *string         `json:"client_identifier"`
	FirstName              *string         `json:"first_name"`
	LastName               *string         `json:"last_name"`
	DOBValue               agentcisValue   `json:"dob"`
	Phone                  agentcisValue   `json:"phone"`
	CountryOfPassportValue agentcisValue   `json:"country_of_passport"`
	CountryOfPassportName  agentcisValue   `json:"country_of_passport_name"`
	CountryName            agentcisValue   `json:"country_name"`
	PreferredIntakeValue   agentcisValue   `json:"preferred_intake"`
	ContactPreference      agentcisValue   `json:"contact_preference"`
	VisaExpiryValue        agentcisValue   `json:"visa_expiry_date"`
	CreatedAtValue         agentcisValue   `json:"created_at"`
	UpdatedAtValue         agentcisValue   `json:"updated_at"`
	SourceCreatedAtValue   agentcisValue   `json:"source_created_at"`
	SourceUpdatedAtValue   agentcisValue   `json:"source_updated_at"`
	Address                agentcisAddress `json:"address"`
	Branch                 agentcisOffice  `json:"branch"`
	Office                 agentcisOffice  `json:"office"`
	OfficeLegacyID         *int64          `json:"office_legacy_id"`
	Assignee               struct {
		LegacyID *int64 `json:"legacy_id"`
		ID       *int64 `json:"id"`
	} `json:"assignee"`
	AssigneeID   *int64          `json:"assignee_id"`
	BranchID     *int64          `json:"branch_id"`
	Tag          *string         `json:"tag"`
	VisaSubclass *string         `json:"visa_subclass"`
	VisaType     *string         `json:"visa_type"`
	VisaVerified bool            `json:"visa_verified"`
	IsArchived   bool            `json:"is_archived"`
	Sources      json.RawMessage `json:"sources"`
	CreateContactRequest
}

type importRecordResult struct {
	LegacyAgentcisID int64  `json:"legacy_agentcis_id,omitempty"`
	ContactID        string `json:"contact_id,omitempty"`
	Outcome          string `json:"outcome"`
}

type agentcisImportResponse struct {
	BatchID              string               `json:"batch_id,omitempty"`
	DryRun               bool                 `json:"dry_run"`
	CreatedCount         int32                `json:"created_count"`
	UpdatedOrLinkedCount int32                `json:"updated_or_linked_count"`
	ConflictCount        int32                `json:"conflict_count"`
	FailedCount          int32                `json:"failed_count"`
	DurationMs           int64                `json:"duration_ms"`
	Results              []importRecordResult `json:"results"`
}

type mappedAgentcisContact struct {
	legacyID              pgtype.Int8
	officeName            pgtype.Text
	fullName              string
	aliases               []string
	dob                   pgtype.Date
	gender                pgtype.Text
	countryOfPassport     pgtype.Text
	passportNumber        pgtype.Text
	countryOfResidence    pgtype.Text
	city                  pgtype.Text
	phoneE164             pgtype.Text
	phoneVerifiedAt       *time.Time
	phoneVerificationSrc  pgtype.Text
	isSharedNumber        bool
	email                 pgtype.Text
	secondaryEmail        pgtype.Text
	preferredChannel      pgtype.Text
	safeContactNotes      pgtype.Text
	status                string
	sourceTitle           pgtype.Text
	subAgentName          pgtype.Text
	tags                  []string
	interestedServices    []string
	educationDegreeLevels []string
	preferredIntake       pgtype.Text
	clientPortalStatus    pgtype.Text
	customFields          []byte
	legacyInternalID      pgtype.Text
	clientIdentifier      pgtype.Text
	firstName             pgtype.Text
	lastName              pgtype.Text
	street                pgtype.Text
	state                 pgtype.Text
	postcode              pgtype.Text
	country               pgtype.Text
	officeLegacyID        pgtype.Int8
	assigneeLegacyID      pgtype.Int8
	visaSubclass          pgtype.Text
	visaType              pgtype.Text
	visaExpiryDate        pgtype.Date
	visaVerified          bool
	isArchived            bool
	sources               []byte
	sourceCreatedAt       *time.Time
	sourceUpdatedAt       *time.Time
}

func agentcisImportHandler(pool *pgxpool.Pool, metrics *obs.Metrics, logger *slog.Logger, tracer trace.Tracer) http.Handler {
	queries := sqlc.New()
	if tracer == nil {
		tracer = otel.Tracer("mandala-crm")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if p.Role != "admin" && p.Role != "lawyer" {
			http.Error(w, "forbidden: import role required", http.StatusForbidden)
			return
		}

		req, err := decodeAgentcisImport(http.MaxBytesReader(w, r.Body, maxImportBodyBytes))
		if err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		if len(req.Contacts) == 0 || len(req.Contacts) > maxImportContacts {
			http.Error(w, "contacts must contain between 1 and 1000 records", http.StatusBadRequest)
			return
		}

		ctx, span := tracer.Start(r.Context(), "import.agentcis.contacts",
			trace.WithAttributes(
				attribute.String("firm_id", p.FirmID.String()),
				attribute.Bool("dry_run", req.DryRun),
				attribute.Int("record_count", len(req.Contacts)),
			),
		)
		defer span.End()

		started := time.Now()
		resp, err := db.RunInTxWithResult(ctx, pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (agentcisImportResponse, error) {
			batch, err := queries.CreateLegacyImportBatch(ctx, tx, sqlc.CreateLegacyImportBatchParams{
				FirmID:       p.FirmID,
				SourceSystem: "agentcis",
				DryRun:       req.DryRun,
				CreatedBy:    p.Actor,
			})
			if err != nil {
				return agentcisImportResponse{}, fmt.Errorf("create import batch: %w", err)
			}

			out := agentcisImportResponse{
				BatchID: batch.ID.String(),
				DryRun:  req.DryRun,
				Results: make([]importRecordResult, 0, len(req.Contacts)),
			}
			seenIDs := make(map[int64]struct{}, len(req.Contacts))
			for index, raw := range req.Contacts {
				var record agentcisContactRecord
				if err := json.Unmarshal(raw, &record); err != nil {
					out.FailedCount++
					out.Results = append(out.Results, importRecordResult{Outcome: "failed"})
					if !req.DryRun {
						if err := saveImportRecord(ctx, queries, tx, p.FirmID, batch.ID, fmt.Sprintf("invalid-row-%d", index+1), raw, nil, "failed", "invalid_record"); err != nil {
							return agentcisImportResponse{}, err
						}
					}
					continue
				}
				if record.LegacyAgentcisID == 0 {
					record.LegacyAgentcisID = record.ID
				}
				result := importRecordResult{LegacyAgentcisID: record.LegacyAgentcisID}
				mapped, err := mapAgentcisContact(record)
				if err != nil {
					out.FailedCount++
					result.Outcome = "failed"
					if !req.DryRun {
						legacyID := fmt.Sprintf("invalid-row-%d", index+1)
						if record.LegacyAgentcisID > 0 {
							legacyID = strconv.FormatInt(record.LegacyAgentcisID, 10)
						}
						if err := saveImportRecord(ctx, queries, tx, p.FirmID, batch.ID, legacyID, raw, nil, "failed", "invalid_record"); err != nil {
							return agentcisImportResponse{}, err
						}
						if err := writeImportAudit(ctx, queries, tx, p, batch.ID, "agentcis_contact_import_failed"); err != nil {
							return agentcisImportResponse{}, err
						}
					}
					out.Results = append(out.Results, result)
					continue
				}
				if _, exists := seenIDs[record.LegacyAgentcisID]; exists {
					out.ConflictCount++
					result.Outcome = "conflict"
					if !req.DryRun {
						if err := writeImportAudit(ctx, queries, tx, p, batch.ID, "agentcis_contact_conflict"); err != nil {
							return agentcisImportResponse{}, err
						}
					}
					out.Results = append(out.Results, result)
					continue
				}
				seenIDs[record.LegacyAgentcisID] = struct{}{}

				_, existingErr := queries.GetContactByLegacyAgentcisID(ctx, tx, sqlc.GetContactByLegacyAgentcisIDParams{
					FirmID:           p.FirmID,
					LegacyAgentcisID: mapped.legacyID,
				})
				if existingErr != nil && !errors.Is(existingErr, pgx.ErrNoRows) {
					return agentcisImportResponse{}, fmt.Errorf("lookup imported contact: %w", existingErr)
				}

				collisions, err := queries.FindAgentcisContactCollision(ctx, tx, sqlc.FindAgentcisContactCollisionParams{
					FirmID:           p.FirmID,
					LegacyAgentcisID: mapped.legacyID,
					PhoneE164:        mapped.phoneE164,
					Email:            mapped.email,
				})
				if err != nil {
					return agentcisImportResponse{}, fmt.Errorf("check contact collision: %w", err)
				}
				if len(collisions) > 0 && errors.Is(existingErr, pgx.ErrNoRows) {
					out.ConflictCount++
					result.Outcome = "conflict"
					if !req.DryRun {
						if err := saveImportRecord(ctx, queries, tx, p.FirmID, batch.ID, strconv.FormatInt(record.LegacyAgentcisID, 10), raw, nil, "conflict", "contact_collision"); err != nil {
							return agentcisImportResponse{}, err
						}
						if err := writeImportAudit(ctx, queries, tx, p, batch.ID, "agentcis_contact_conflict"); err != nil {
							return agentcisImportResponse{}, err
						}
					}
					out.Results = append(out.Results, result)
					continue
				}

				if req.DryRun {
					if errors.Is(existingErr, pgx.ErrNoRows) {
						out.CreatedCount++
						result.Outcome = "would_create"
					} else {
						out.UpdatedOrLinkedCount++
						result.Outcome = "would_update"
					}
					out.Results = append(out.Results, result)
					continue
				}

				upserted, err := queries.UpsertAgentcisContact(ctx, tx, upsertAgentcisContactParams(p.FirmID, mapped))
				if err != nil {
					return agentcisImportResponse{}, fmt.Errorf("write imported contact: %w", err)
				}
				contactID := upserted.ID
				result.ContactID = contactID.String()
				if upserted.Created {
					out.CreatedCount++
					result.Outcome = "created"
				} else {
					out.UpdatedOrLinkedCount++
					result.Outcome = "updated"
				}
				if err := saveImportRecord(ctx, queries, tx, p.FirmID, batch.ID, strconv.FormatInt(record.LegacyAgentcisID, 10), raw, &contactID, "imported", ""); err != nil {
					return agentcisImportResponse{}, err
				}
				if _, err := queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
					FirmID:     p.FirmID,
					Actor:      p.Actor,
					EntityType: "contact",
					RecordID:   contactID,
					Action:     "agentcis_contact_upserted",
					Metadata:   []byte("{}"),
				}); err != nil {
					return agentcisImportResponse{}, err
				}
				out.Results = append(out.Results, result)
			}

			out.DurationMs = time.Since(started).Milliseconds()
			if _, err := queries.CompleteLegacyImportBatch(ctx, tx, sqlc.CompleteLegacyImportBatchParams{
				ID:                   batch.ID,
				FirmID:               p.FirmID,
				CreatedCount:         out.CreatedCount,
				UpdatedOrLinkedCount: out.UpdatedOrLinkedCount,
				ConflictCount:        out.ConflictCount,
				FailedCount:          out.FailedCount,
				DurationMs:           out.DurationMs,
			}); err != nil {
				return agentcisImportResponse{}, fmt.Errorf("complete import batch: %w", err)
			}
			return out, nil
		})
		if err != nil {
			span.SetStatus(codes.Error, "Agentcis contact import failed")
			attrs := append([]any{"firm_id", p.FirmID.String()}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(ctx, logger).Error("Agentcis contact import failed", attrs...)
			http.Error(w, "failed to import Agentcis contacts", http.StatusInternalServerError)
			return
		}

		span.SetAttributes(
			attribute.Int64("duration_ms", resp.DurationMs),
			attribute.Int("created_count", int(resp.CreatedCount)),
			attribute.Int("updated_or_linked_count", int(resp.UpdatedOrLinkedCount)),
			attribute.Int("conflict_count", int(resp.ConflictCount)),
			attribute.Int("failed_count", int(resp.FailedCount)),
		)
		if metrics != nil {
			metrics.ImportBatchesTotal.WithLabelValues("agentcis", strconv.FormatBool(req.DryRun)).Inc()
			metrics.ImportBatchDurationSeconds.WithLabelValues("agentcis", strconv.FormatBool(req.DryRun)).Observe(float64(resp.DurationMs) / 1000)
			for _, result := range resp.Results {
				metrics.ImportRecordsTotal.WithLabelValues("agentcis", result.Outcome).Inc()
			}
		}
		obs.LoggerFromContext(ctx, logger).Info("Agentcis contact import completed",
			"dry_run", req.DryRun,
			"record_count", len(resp.Results),
			"created_count", resp.CreatedCount,
			"updated_or_linked_count", resp.UpdatedOrLinkedCount,
			"conflict_count", resp.ConflictCount,
			"failed_count", resp.FailedCount,
			"duration_ms", resp.DurationMs,
		)
		status := http.StatusOK
		if resp.CreatedCount > 0 && resp.UpdatedOrLinkedCount == 0 && resp.ConflictCount == 0 && resp.FailedCount == 0 && !req.DryRun {
			status = http.StatusCreated
		}
		writeJSON(w, status, resp)
	})
}

func decodeAgentcisImport(body io.Reader) (agentcisImportRequest, error) {
	var payload json.RawMessage
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(&payload); err != nil {
		return agentcisImportRequest{}, err
	}
	payload = json.RawMessage(strings.TrimSpace(string(payload)))
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return agentcisImportRequest{}, errors.New("request must contain one JSON value")
	}

	switch {
	case len(payload) == 0:
		return agentcisImportRequest{}, errors.New("request body is empty")
	case payload[0] == '[':
		var contacts []json.RawMessage
		if err := json.Unmarshal(payload, &contacts); err != nil {
			return agentcisImportRequest{}, err
		}
		return agentcisImportRequest{Contacts: contacts}, nil
	case payload[0] == '{':
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			return agentcisImportRequest{}, err
		}
		if _, isEnvelope := fields["contacts"]; isEnvelope {
			var request agentcisImportRequest
			if err := json.Unmarshal(payload, &request); err != nil {
				return agentcisImportRequest{}, err
			}
			return request, nil
		}
		return agentcisImportRequest{Contacts: []json.RawMessage{payload}}, nil
	default:
		return agentcisImportRequest{}, errors.New("request must be an object or array")
	}
}

func mapAgentcisContact(record agentcisContactRecord) (mappedAgentcisContact, error) {
	if record.LegacyAgentcisID == 0 {
		record.LegacyAgentcisID = record.ID
	}
	if record.LegacyAgentcisID <= 0 {
		return mappedAgentcisContact{}, errors.New("legacy_agentcis_id must be positive")
	}
	if record.LegacyInternalID == nil {
		record.LegacyInternalID = record.InternalID.Value
	}
	record.LegacyInternalID = normalizeOptionalString(record.LegacyInternalID)
	record.ClientIdentifier = normalizeOptionalString(record.ClientIdentifier)
	record.FirstName = normalizeOptionalString(record.FirstName)
	record.LastName = normalizeOptionalString(record.LastName)
	record.Address.Street = normalizeOptionalString(record.Address.Street)
	record.Address.City = normalizeOptionalString(record.Address.City)
	record.Address.State = normalizeOptionalString(record.Address.State)
	record.Address.Postcode = normalizeOptionalString(record.Address.Postcode)
	record.Address.ZipCode = normalizeOptionalString(record.Address.ZipCode)
	record.Address.Country.Value = normalizeOptionalString(record.Address.Country.Value)
	record.VisaSubclass = normalizeOptionalString(record.VisaSubclass)
	record.VisaType = normalizeOptionalString(record.VisaType)
	if record.Email == nil {
		record.Email = stringValuePointer(record.EmailValue.Primary)
	}
	if record.SecondaryEmail == nil {
		record.SecondaryEmail = stringValuePointer(record.EmailValue.Secondary)
	}
	if record.Address.Postcode == nil {
		record.Address.Postcode = record.Address.ZipCode
	}
	if record.CountryOfPassport == nil {
		record.CountryOfPassport = firstAgentcisValue(
			record.CountryOfPassportName,
			record.Address.CountryOfPassport,
			record.CountryOfPassportValue,
		)
	}
	if record.CountryOfResidence == nil {
		record.CountryOfResidence = record.CountryName.Value
	}
	if record.PhoneE164 == nil {
		record.PhoneE164 = record.Phone.Value
	}
	if record.PhoneE164 != nil {
		phone, err := normalizeAgentcisPhone(*record.PhoneE164)
		if err != nil {
			return mappedAgentcisContact{}, err
		}
		record.PhoneE164 = &phone
	}
	if record.DOBValue.Value != nil {
		record.DOB = record.DOBValue.Value
	}
	if record.PreferredIntakeValue.Value != nil {
		record.PreferredIntake = record.PreferredIntakeValue.Value
	}
	if record.ContactPreference.Value != nil && (record.PreferredChannel == nil || *record.PreferredChannel == "") {
		record.PreferredChannel = record.ContactPreference.Value
	}
	if record.OfficeName == nil || normalizeOptionalString(record.OfficeName) == nil {
		record.OfficeName = record.Branch.Name
		if normalizeOptionalString(record.OfficeName) == nil {
			record.OfficeName = record.Office.Name
		}
	}
	if record.OfficeLegacyID == nil {
		record.OfficeLegacyID = record.Branch.ID
	}
	if record.OfficeLegacyID == nil {
		record.OfficeLegacyID = record.Office.ID
	}
	if record.OfficeLegacyID == nil {
		record.OfficeLegacyID = record.BranchID
	}
	if record.Assignee.LegacyID == nil {
		record.Assignee.LegacyID = record.Assignee.ID
	}
	if record.Assignee.LegacyID == nil {
		record.Assignee.LegacyID = record.AssigneeID
	}
	sourceCreatedAt := record.SourceCreatedAtValue.Value
	if sourceCreatedAt == nil {
		sourceCreatedAt = record.CreatedAtValue.Value
	}
	sourceUpdatedAt := record.SourceUpdatedAtValue.Value
	if sourceUpdatedAt == nil {
		sourceUpdatedAt = record.UpdatedAtValue.Value
	}
	fullName := normalizeOptionalString(&record.FullName)
	if fullName != nil {
		record.FullName = *fullName
	} else {
		record.FullName = ""
	}
	if record.FullName == "" {
		record.FullName = strings.TrimSpace(strings.Join([]string{valueOrEmpty(record.FirstName), valueOrEmpty(record.LastName)}, " "))
	}
	if record.FullName == "" {
		return mappedAgentcisContact{}, errors.New("full_name or first_name and last_name are required")
	}
	record.City = normalizeOptionalString(record.City)
	if record.City == nil {
		record.City = record.Address.City
	}
	if record.PreferredIntake == nil {
		record.PreferredIntake = stringValuePointer(record.PreferredIntakeValue)
	}
	if record.Tag != nil {
		record.Tags = append(record.Tags, *record.Tag)
	}
	record.OfficeName = normalizeOptionalString(record.OfficeName)
	if record.OfficeLegacyID != nil && *record.OfficeLegacyID <= 0 {
		return mappedAgentcisContact{}, errors.New("office_legacy_id must be positive")
	}
	if record.Assignee.LegacyID != nil && *record.Assignee.LegacyID <= 0 {
		return mappedAgentcisContact{}, errors.New("assignee.legacy_id must be positive")
	}
	record.PreferredChannel = normalizeOptionalString(record.PreferredChannel)
	if record.PreferredChannel != nil {
		channel := strings.ToLower(*record.PreferredChannel)
		record.PreferredChannel = &channel
	}
	mapped, err := mapContactFields(record.CreateContactRequest)
	if err != nil {
		return mappedAgentcisContact{}, err
	}
	mapped.legacyInternalID = optionalText(record.LegacyInternalID)
	mapped.clientIdentifier = optionalText(record.ClientIdentifier)
	mapped.firstName = optionalText(record.FirstName)
	mapped.lastName = optionalText(record.LastName)
	mapped.street = optionalText(record.Address.Street)
	mapped.state = optionalText(record.Address.State)
	mapped.postcode = optionalText(record.Address.Postcode)
	mapped.country = optionalText(record.Address.Country.Value)
	mapped.officeLegacyID = optionalInt8(record.OfficeLegacyID)
	mapped.assigneeLegacyID = optionalInt8(record.Assignee.LegacyID)
	mapped.visaSubclass = optionalText(record.VisaSubclass)
	mapped.visaType = optionalText(record.VisaType)
	if visaExpiryDate := normalizeOptionalString(record.VisaExpiryValue.Value); visaExpiryDate != nil {
		parsed, err := parseAgentcisDate(*visaExpiryDate)
		if err != nil {
			return mappedAgentcisContact{}, errors.New("visa_expiry_date must use YYYY-MM-DD or DD-MM-YYYY format")
		}
		mapped.visaExpiryDate = pgtype.Date{Time: parsed, Valid: true}
	}
	mapped.visaVerified = record.VisaVerified
	mapped.isArchived = record.IsArchived
	if len(record.Sources) == 0 {
		mapped.sources = []byte("null")
	} else if !json.Valid(record.Sources) {
		return mappedAgentcisContact{}, errors.New("sources must be valid JSON")
	} else {
		var sourceText string
		if json.Unmarshal(record.Sources, &sourceText) == nil &&
			(strings.TrimSpace(sourceText) == "" || strings.TrimSpace(sourceText) == "-") {
			mapped.sources = []byte("null")
		} else {
			mapped.sources = record.Sources
		}
	}
	mapped.sourceCreatedAt, err = parseOptionalRFC3339(sourceCreatedAt, "source_created_at")
	if err != nil {
		return mappedAgentcisContact{}, err
	}
	mapped.sourceUpdatedAt, err = parseOptionalRFC3339(sourceUpdatedAt, "source_updated_at")
	if err != nil {
		return mappedAgentcisContact{}, err
	}
	mapped.legacyID = pgtype.Int8{Int64: record.LegacyAgentcisID, Valid: true}
	return mapped, nil
}

func firstAgentcisValue(values ...agentcisValue) *string {
	for _, value := range values {
		if normalized := normalizeOptionalString(value.Value); normalized != nil {
			return normalized
		}
	}
	return nil
}

func stringValuePointer(value agentcisValue) *string {
	return normalizeOptionalString(value.Value)
}

func normalizeAgentcisPhone(value string) (string, error) {
	value = strings.TrimSpace(value)
	digits := strings.Builder{}
	for _, r := range value {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	n := digits.String()
	switch {
	case strings.HasPrefix(value, "+") && len(n) >= 8 && len(n) <= 15 && n[0] != '0':
		value = "+" + n
	case strings.HasPrefix(n, "00") && len(n) >= 10 && len(n) <= 17:
		value = "+" + strings.TrimPrefix(n, "00")
	case len(n) == 10 && strings.HasPrefix(n, "04"):
		value = "+61" + n[1:]
	case len(n) == 9 && strings.HasPrefix(n, "4"):
		value = "+61" + n
	case len(n) == 11 && strings.HasPrefix(n, "61"):
		value = "+" + n
	default:
		return "", errors.New("phone must be a valid E.164 number or Australian local mobile")
	}
	if !e164Pattern.MatchString(value) {
		return "", errors.New("phone must be a valid E.164 number or Australian local mobile")
	}
	return value, nil
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func optionalInt8(value *int64) pgtype.Int8 {
	if value == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *value, Valid: true}
}

func parseOptionalRFC3339(value *string, field string) (*time.Time, error) {
	value = normalizeOptionalString(value)
	if value == nil {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, *value)
	if err == nil {
		return &parsed, nil
	}
	parsed, err = parseAgentcisDate(*value)
	if err == nil {
		return &parsed, nil
	}
	return nil, fmt.Errorf("%s must use RFC3339 or a supported date format", field)
}

func parseAgentcisDate(value string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02", "02-01-2006"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed, nil
		}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, errors.New("invalid Agentcis date")
}

func mapContactFields(req CreateContactRequest) (mappedAgentcisContact, error) {
	req.Normalize()
	if req.FullName == "" {
		return mappedAgentcisContact{}, errors.New("full_name is required")
	}
	if req.PhoneE164 != nil && !e164Pattern.MatchString(*req.PhoneE164) {
		return mappedAgentcisContact{}, errors.New("phone_e164 must use E.164 format")
	}
	if req.PreferredChannel != nil && *req.PreferredChannel != "sms" && *req.PreferredChannel != "call" && *req.PreferredChannel != "email" {
		return mappedAgentcisContact{}, errors.New("invalid preferred_channel")
	}

	var dob pgtype.Date
	if req.DOB != nil {
		parsed, err := parseAgentcisDate(*req.DOB)
		if err != nil {
			return mappedAgentcisContact{}, errors.New("dob must use YYYY-MM-DD or DD-MM-YYYY format")
		}
		dob = pgtype.Date{Time: parsed, Valid: true}
	}
	var verifiedAt *time.Time
	if req.PhoneVerifiedAt != nil {
		parsed, err := time.Parse(time.RFC3339, *req.PhoneVerifiedAt)
		if err != nil {
			return mappedAgentcisContact{}, errors.New("phone_verified_at must use RFC3339 format")
		}
		verifiedAt = &parsed
	}
	customFields, err := req.MarshalCustomFields()
	if err != nil {
		return mappedAgentcisContact{}, errors.New("custom_fields must be valid JSON")
	}

	return mappedAgentcisContact{
		officeName:            optionalText(req.OfficeName),
		fullName:              req.FullName,
		aliases:               req.Aliases,
		dob:                   dob,
		gender:                optionalText(req.Gender),
		countryOfPassport:     optionalText(req.CountryOfPassport),
		passportNumber:        optionalText(req.PassportNumber),
		countryOfResidence:    optionalText(req.CountryOfResidence),
		city:                  optionalText(req.City),
		phoneE164:             optionalText(req.PhoneE164),
		phoneVerifiedAt:       verifiedAt,
		phoneVerificationSrc:  optionalText(req.PhoneVerificationSrc),
		isSharedNumber:        req.IsSharedNumber,
		email:                 optionalText(req.Email),
		secondaryEmail:        optionalText(req.SecondaryEmail),
		preferredChannel:      optionalText(req.PreferredChannel),
		safeContactNotes:      optionalText(req.SafeContactNotes),
		status:                req.Status,
		sourceTitle:           optionalText(req.SourceTitle),
		subAgentName:          optionalText(req.SubAgentName),
		tags:                  req.Tags,
		interestedServices:    req.InterestedServices,
		educationDegreeLevels: req.EducationDegreeLevels,
		preferredIntake:       optionalText(req.PreferredIntake),
		clientPortalStatus:    optionalText(req.ClientPortalStatus),
		customFields:          customFields,
	}, nil
}

func optionalText(value *string) pgtype.Text {
	if value == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *value, Valid: true}
}

func createAgentcisParams(firmID uuid.UUID, c mappedAgentcisContact) sqlc.CreateAgentcisContactParams {
	return sqlc.CreateAgentcisContactParams{
		FirmID: firmID, LegacyAgentcisID: c.legacyID, OfficeName: c.officeName, FullName: c.fullName,
		Aliases: c.aliases, Dob: c.dob, Gender: c.gender, CountryOfPassport: c.countryOfPassport,
		PassportNumber: c.passportNumber, CountryOfResidence: c.countryOfResidence, City: c.city,
		PhoneE164: c.phoneE164, PhoneVerifiedAt: c.phoneVerifiedAt,
		PhoneVerificationSource: c.phoneVerificationSrc, IsSharedNumber: c.isSharedNumber,
		Email: c.email, SecondaryEmail: c.secondaryEmail, PreferredChannel: c.preferredChannel,
		SafeContactNotes: c.safeContactNotes, Status: c.status, SourceTitle: c.sourceTitle,
		SubAgentName: c.subAgentName, Tags: c.tags, InterestedServices: c.interestedServices,
		EducationDegreeLevels: c.educationDegreeLevels, PreferredIntake: c.preferredIntake,
		ClientPortalStatus: c.clientPortalStatus, CustomFields: c.customFields,
	}
}

func createContactParams(firmID uuid.UUID, c mappedAgentcisContact) sqlc.CreateContactParams {
	return sqlc.CreateContactParams{
		FirmID: firmID, OfficeName: c.officeName, FullName: c.fullName, Aliases: c.aliases, Dob: c.dob,
		Gender: c.gender, CountryOfPassport: c.countryOfPassport, PassportNumber: c.passportNumber,
		CountryOfResidence: c.countryOfResidence, City: c.city, PhoneE164: c.phoneE164,
		PhoneVerifiedAt: c.phoneVerifiedAt, PhoneVerificationSource: c.phoneVerificationSrc,
		IsSharedNumber: c.isSharedNumber, Email: c.email, SecondaryEmail: c.secondaryEmail,
		PreferredChannel: c.preferredChannel, SafeContactNotes: c.safeContactNotes, Status: c.status,
		SourceTitle: c.sourceTitle, SubAgentName: c.subAgentName, Tags: c.tags,
		InterestedServices: c.interestedServices, EducationDegreeLevels: c.educationDegreeLevels,
		PreferredIntake: c.preferredIntake, ClientPortalStatus: c.clientPortalStatus,
		CustomFields: c.customFields,
	}
}

func updateAgentcisParams(firmID uuid.UUID, c mappedAgentcisContact) sqlc.UpdateAgentcisContactParams {
	return sqlc.UpdateAgentcisContactParams{
		FirmID: firmID, LegacyAgentcisID: c.legacyID, OfficeName: c.officeName, FullName: c.fullName,
		Aliases: c.aliases, Dob: c.dob, Gender: c.gender, CountryOfPassport: c.countryOfPassport,
		PassportNumber: c.passportNumber, CountryOfResidence: c.countryOfResidence, City: c.city,
		PhoneE164: c.phoneE164, PhoneVerifiedAt: c.phoneVerifiedAt,
		PhoneVerificationSource: c.phoneVerificationSrc, IsSharedNumber: c.isSharedNumber,
		Email: c.email, SecondaryEmail: c.secondaryEmail, PreferredChannel: c.preferredChannel,
		SafeContactNotes: c.safeContactNotes, Status: c.status, SourceTitle: c.sourceTitle,
		SubAgentName: c.subAgentName, Tags: c.tags, InterestedServices: c.interestedServices,
		EducationDegreeLevels: c.educationDegreeLevels, PreferredIntake: c.preferredIntake,
		ClientPortalStatus: c.clientPortalStatus, CustomFields: c.customFields,
	}
}

func upsertAgentcisContactParams(firmID uuid.UUID, c mappedAgentcisContact) sqlc.UpsertAgentcisContactParams {
	return sqlc.UpsertAgentcisContactParams{
		FirmID: firmID, LegacyAgentcisID: c.legacyID, LegacyInternalID: c.legacyInternalID,
		ClientIdentifier: c.clientIdentifier, FirstName: c.firstName, LastName: c.lastName,
		FullName: c.fullName, Aliases: c.aliases, Dob: c.dob, Gender: c.gender,
		CountryOfPassport: c.countryOfPassport, PassportNumber: c.passportNumber,
		CountryOfResidence: c.countryOfResidence, PhoneVerifiedAt: c.phoneVerifiedAt,
		PhoneVerificationSource: c.phoneVerificationSrc, IsSharedNumber: c.isSharedNumber,
		PhoneE164: c.phoneE164, Email: c.email, SecondaryEmail: c.secondaryEmail,
		PreferredChannel: c.preferredChannel, SafeContactNotes: c.safeContactNotes, Street: c.street,
		City: c.city, State: c.state, Postcode: c.postcode, Country: c.country, Status: c.status,
		OfficeLegacyID: c.officeLegacyID, OfficeName: c.officeName,
		AssigneeLegacyID: c.assigneeLegacyID, SourceTitle: c.sourceTitle, SubAgentName: c.subAgentName,
		VisaSubclass: c.visaSubclass, VisaType: c.visaType,
		LegacyVisaExpiryDate: c.visaExpiryDate, VisaVerified: c.visaVerified, IsArchived: c.isArchived,
		Tags: c.tags, InterestedServices: c.interestedServices, EducationDegreeLevels: c.educationDegreeLevels,
		PreferredIntake: c.preferredIntake, ClientPortalStatus: c.clientPortalStatus,
		CustomFields: c.customFields, Sources: c.sources,
		SourceCreatedAt: c.sourceCreatedAt, SourceUpdatedAt: c.sourceUpdatedAt,
	}
}

func saveImportRecord(ctx context.Context, queries *sqlc.Queries, tx pgx.Tx, firmID, batchID uuid.UUID, legacyID string, raw []byte, targetID *uuid.UUID, state, errorCode string) error {
	batchIDCopy := batchID
	return queries.UpsertLegacyImportRecord(ctx, tx, sqlc.UpsertLegacyImportRecordParams{
		FirmID: firmID, SourceSystem: "agentcis", EntityType: "contact", LegacyID: legacyID,
		TargetID: targetID, RawPayload: raw, BatchID: &batchIDCopy, State: state,
		ErrorCode: optionalTextString(errorCode),
	})
}

func optionalTextString(value string) pgtype.Text {
	if value == "" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: value, Valid: true}
}

func writeImportAudit(ctx context.Context, queries *sqlc.Queries, tx pgx.Tx, p auth.Principal, recordID uuid.UUID, action string) error {
	_, err := queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
		FirmID: p.FirmID, Actor: p.Actor, EntityType: "legacy_import", RecordID: recordID,
		Action: action, Metadata: []byte("{}"),
	})
	return err
}
