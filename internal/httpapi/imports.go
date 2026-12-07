package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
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

type agentcisContactRecord struct {
	LegacyAgentcisID int64 `json:"legacy_agentcis_id"`
	CreateContactRequest
}

type importRecordResult struct {
	LegacyAgentcisID int64  `json:"legacy_agentcis_id,omitempty"`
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
}

func agentcisImportHandler(pool *pgxpool.Pool, metrics *obs.Metrics, logger *slog.Logger) http.Handler {
	queries := sqlc.New()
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

		var req agentcisImportRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxImportBodyBytes)).Decode(&req); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		if len(req.Contacts) == 0 || len(req.Contacts) > maxImportContacts {
			http.Error(w, "contacts must contain between 1 and 1000 records", http.StatusBadRequest)
			return
		}

		ctx, span := otel.Tracer("mandala-crm").Start(r.Context(), "import.agentcis.contacts",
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

				_, existingErr := queries.GetAgentcisContactID(ctx, tx, sqlc.GetAgentcisContactIDParams{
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

				var contactID uuid.UUID
				if existingErr == nil {
					contactID, err = queries.UpdateAgentcisContact(ctx, tx, updateAgentcisParams(p.FirmID, mapped))
					out.UpdatedOrLinkedCount++
					result.Outcome = "updated"
				} else {
					contactID, err = queries.CreateAgentcisContact(ctx, tx, createAgentcisParams(p.FirmID, mapped))
					if errors.Is(err, pgx.ErrNoRows) {
						contactID, err = queries.UpdateAgentcisContact(ctx, tx, updateAgentcisParams(p.FirmID, mapped))
						if err == nil {
							out.UpdatedOrLinkedCount++
							result.Outcome = "updated"
						}
					} else if err == nil {
						out.CreatedCount++
						result.Outcome = "created"
					}
				}
				if err != nil {
					return agentcisImportResponse{}, fmt.Errorf("write imported contact: %w", err)
				}
				if err := saveImportRecord(ctx, queries, tx, p.FirmID, batch.ID, strconv.FormatInt(record.LegacyAgentcisID, 10), raw, &contactID, "imported", ""); err != nil {
					return agentcisImportResponse{}, err
				}
				if err := writeImportAudit(ctx, queries, tx, p, contactID, "agentcis_contact_imported"); err != nil {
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
			span.RecordError(err)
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
		writeJSON(w, http.StatusOK, resp)
	})
}

func mapAgentcisContact(record agentcisContactRecord) (mappedAgentcisContact, error) {
	if record.LegacyAgentcisID <= 0 {
		return mappedAgentcisContact{}, errors.New("legacy_agentcis_id must be positive")
	}
	mapped, err := mapContactFields(record.CreateContactRequest)
	if err != nil {
		return mappedAgentcisContact{}, err
	}
	mapped.legacyID = pgtype.Int8{Int64: record.LegacyAgentcisID, Valid: true}
	return mapped, nil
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
		parsed, err := time.Parse("2006-01-02", *req.DOB)
		if err != nil {
			return mappedAgentcisContact{}, errors.New("dob must use YYYY-MM-DD format")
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
