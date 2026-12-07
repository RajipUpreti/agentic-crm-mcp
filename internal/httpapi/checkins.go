package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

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

var errRestrictedCheckinMatter = errors.New("restricted matter access denied")

type createCheckinRequest struct {
	Mode           string `json:"mode"`
	VisitorName    string `json:"visitor_name"`
	ContactID      string `json:"contact_id"`
	MatterID       string `json:"matter_id"`
	OfficeName     string `json:"office_name"`
	ChannelLabel   string `json:"channel_label"`
	AppointmentRef string `json:"appointment_ref"`
	Notes          string `json:"notes"`
	PhoneE164      string `json:"phone_e164"`
	Email          string `json:"email"`
}

type checkinResponse struct {
	CheckinID      string `json:"checkin_id"`
	FirmID         string `json:"firm_id,omitempty"`
	ContactID      string `json:"contact_id,omitempty"`
	MatterID       string `json:"matter_id,omitempty"`
	Mode           string `json:"mode"`
	State          string `json:"state"`
	OfficeName     string `json:"office_name,omitempty"`
	ChannelLabel   string `json:"channel_label,omitempty"`
	VisitorName    string `json:"visitor_name,omitempty"`
	AppointmentRef string `json:"appointment_ref,omitempty"`
	CheckedInAt    string `json:"checked_in_at"`
	CalledAt       string `json:"called_at,omitempty"`
	CompletedAt    string `json:"completed_at,omitempty"`
}

func normalizeOptionalText(raw string) pgtype.Text {
	s := strings.TrimSpace(raw)
	if s == "" || s == "-" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: s, Valid: true}
}

func isValidCheckinMode(mode string) bool {
	return mode == "in_office" || mode == "online_waiting"
}

func isValidCheckinState(state string) bool {
	switch state {
	case "checked_in", "needs_disambiguation", "in_session", "completed", "cancelled":
		return true
	default:
		return false
	}
}

func toCheckinResponse(row sqlc.ClientCheckin) checkinResponse {
	resp := checkinResponse{
		CheckinID:      row.ID.String(),
		FirmID:         row.FirmID.String(),
		Mode:           row.Mode,
		State:          row.State,
		OfficeName:     row.OfficeName.String,
		ChannelLabel:   row.ChannelLabel.String,
		VisitorName:    row.VisitorName,
		AppointmentRef: row.AppointmentRef.String,
		CheckedInAt:    row.CheckedInAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
	}
	if row.ContactID != nil {
		resp.ContactID = row.ContactID.String()
	}
	if row.MatterID != nil {
		resp.MatterID = row.MatterID.String()
	}
	if row.CalledAt != nil {
		resp.CalledAt = row.CalledAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	if row.CompletedAt != nil {
		resp.CompletedAt = row.CompletedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	return resp
}

func createCheckinHandler(pool *pgxpool.Pool, metrics *obs.Metrics, logger *slog.Logger) http.Handler {
	queries := sqlc.New()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		isKiosk := p.Role == "kiosk"
		if !isKiosk && !isCheckinStaffRole(p.Role) {
			http.Error(w, "forbidden: check-in role required", http.StatusForbidden)
			return
		}

		var req createCheckinRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}

		mode := strings.TrimSpace(req.Mode)
		if !isValidCheckinMode(mode) {
			http.Error(w, "mode must be in_office or online_waiting", http.StatusBadRequest)
			return
		}
		visitorName := strings.TrimSpace(req.VisitorName)
		if visitorName == "" || visitorName == "-" {
			http.Error(w, "visitor_name is required", http.StatusBadRequest)
			return
		}

		var contactID *uuid.UUID
		if s := strings.TrimSpace(req.ContactID); s != "" && s != "-" {
			if isKiosk {
				http.Error(w, "kiosk check-ins cannot link contact records directly", http.StatusBadRequest)
				return
			}
			parsed, err := uuid.Parse(s)
			if err != nil {
				http.Error(w, "invalid contact_id", http.StatusBadRequest)
				return
			}
			contactID = &parsed
		}

		var matterID *uuid.UUID
		if s := strings.TrimSpace(req.MatterID); s != "" && s != "-" {
			if isKiosk {
				http.Error(w, "kiosk check-ins cannot link matter records directly", http.StatusBadRequest)
				return
			}
			parsed, err := uuid.Parse(s)
			if err != nil {
				http.Error(w, "invalid matter_id", http.StatusBadRequest)
				return
			}
			matterID = &parsed
		}

		ctx, span := otel.Tracer("mandala-crm").Start(r.Context(), "checkin.create",
			trace.WithAttributes(
				attribute.String("firm_id", p.FirmID.String()),
				attribute.String("mode", mode),
			),
		)
		defer span.End()

		phone := normalizeOptionalText(req.PhoneE164)
		email := normalizeOptionalText(req.Email)
		if phone.Valid && !e164Pattern.MatchString(phone.String) {
			http.Error(w, "phone_e164 must use E.164 format", http.StatusBadRequest)
			return
		}

		resp, err := db.RunInTxWithResult(ctx, pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (checkinResponse, error) {
			state := "checked_in"
			if contactID == nil && (phone.Valid || email.Valid) {
				matches, err := queries.FindContactsByPhoneOrEmail(ctx, tx, sqlc.FindContactsByPhoneOrEmailParams{
					FirmID:    p.FirmID,
					PhoneE164: phone,
					Email:     email,
				})
				if err != nil {
					return checkinResponse{}, fmt.Errorf("match contact: %w", err)
				}
				switch len(matches) {
				case 1:
					id := matches[0]
					contactID = &id
				case 0:
					// Walk-in / unlinked check-in
				default:
					state = "needs_disambiguation"
				}
			}
			if contactID != nil {
				if _, err := queries.GetContactByID(ctx, tx, *contactID); err != nil {
					return checkinResponse{}, fmt.Errorf("check-in contact not found: %w", err)
				}
			}
			if matterID != nil {
				matter, err := queries.GetMatterByID(ctx, tx, *matterID)
				if err != nil {
					return checkinResponse{}, fmt.Errorf("check-in matter not found: %w", err)
				}
				if matter.IsRestricted && !p.CanViewRestricted {
					return checkinResponse{}, errRestrictedCheckinMatter
				}
			}

			row, err := queries.CreateClientCheckin(ctx, tx, sqlc.CreateClientCheckinParams{
				FirmID:         p.FirmID,
				ContactID:      contactID,
				MatterID:       matterID,
				Mode:           mode,
				State:          state,
				OfficeName:     normalizeOptionalText(req.OfficeName),
				ChannelLabel:   normalizeOptionalText(req.ChannelLabel),
				VisitorName:    visitorName,
				AppointmentRef: normalizeOptionalText(req.AppointmentRef),
				Notes:          normalizeOptionalText(req.Notes),
			})
			if err != nil {
				return checkinResponse{}, fmt.Errorf("create client checkin: %w", err)
			}

			if _, err := queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
				FirmID:     p.FirmID,
				Actor:      p.Actor,
				EntityType: "client_checkin",
				RecordID:   row.ID,
				Action:     "checkin_created",
				Metadata:   []byte("{}"),
			}); err != nil {
				return checkinResponse{}, fmt.Errorf("insert checkin audit receipt: %w", err)
			}

			return toCheckinResponse(row), nil
		})
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "checkin create failed")
			if metrics != nil {
				metrics.CheckinsTotal.WithLabelValues(mode, "error").Inc()
			}
			if errors.Is(err, errRestrictedCheckinMatter) {
				http.Error(w, "restricted matter access denied", http.StatusForbidden)
				return
			}
			if errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, "contact or matter not found", http.StatusNotFound)
				return
			}
			attrs := append([]any{"firm_id", p.FirmID.String(), "mode", mode}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(ctx, logger).Error("create checkin failed", attrs...)
			http.Error(w, "failed to create check-in", http.StatusInternalServerError)
			return
		}

		span.SetAttributes(
			attribute.String("checkin_id", resp.CheckinID),
			attribute.String("state", resp.State),
		)
		if metrics != nil {
			metrics.CheckinsTotal.WithLabelValues(mode, resp.State).Inc()
		}
		obs.LoggerFromContext(ctx, logger).Info("checkin created",
			"checkin_id", resp.CheckinID,
			"mode", resp.Mode,
			"state", resp.State,
		)
		if isKiosk {
			resp.FirmID = ""
			resp.VisitorName = ""
			resp.ContactID = ""
			resp.MatterID = ""
			resp.OfficeName = ""
			resp.ChannelLabel = ""
			resp.AppointmentRef = ""
		}
		writeJSON(w, http.StatusCreated, resp)
	})
}

func listCheckinsHandler(pool *pgxpool.Pool, logger *slog.Logger) http.Handler {
	queries := sqlc.New()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !isCheckinStaffRole(p.Role) {
			http.Error(w, "forbidden: staff check-in role required", http.StatusForbidden)
			return
		}

		modeFilter := normalizeOptionalText(r.URL.Query().Get("mode"))
		if modeFilter.Valid && !isValidCheckinMode(modeFilter.String) {
			http.Error(w, "invalid mode filter", http.StatusBadRequest)
			return
		}
		stateFilter := normalizeOptionalText(r.URL.Query().Get("state"))
		if stateFilter.Valid && !isValidCheckinState(stateFilter.String) {
			http.Error(w, "invalid state filter", http.StatusBadRequest)
			return
		}

		ctx, span := otel.Tracer("mandala-crm").Start(r.Context(), "checkin.list",
			trace.WithAttributes(attribute.String("firm_id", p.FirmID.String())),
		)
		defer span.End()

		rows, err := db.RunInTxWithResult(ctx, pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) ([]sqlc.ClientCheckin, error) {
			return queries.ListActiveClientCheckins(ctx, tx, sqlc.ListActiveClientCheckinsParams{
				FirmID:          p.FirmID,
				AllowRestricted: p.CanViewRestricted,
				Mode:            modeFilter,
				State:           stateFilter,
				LimitRows:       100,
			})
		})
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "checkin list failed")
			attrs := append([]any{"firm_id", p.FirmID.String()}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(ctx, logger).Error("list checkins failed", attrs...)
			http.Error(w, "failed to list check-ins", http.StatusInternalServerError)
			return
		}

		items := make([]checkinResponse, 0, len(rows))
		for _, row := range rows {
			items = append(items, toCheckinResponse(row))
		}
		span.SetAttributes(attribute.Int("count", len(items)))
		writeJSON(w, http.StatusOK, map[string]any{"checkins": items})
	})
}

func transitionCheckinStateHandler(pool *pgxpool.Pool, metrics *obs.Metrics, logger *slog.Logger) http.Handler {
	queries := sqlc.New()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !isCheckinStaffRole(p.Role) {
			http.Error(w, "forbidden: staff check-in role required", http.StatusForbidden)
			return
		}

		checkinID, err := uuid.Parse(strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			http.Error(w, "invalid checkin id", http.StatusBadRequest)
			return
		}

		var body struct {
			State     string `json:"state"`
			ContactID string `json:"contact_id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		targetState := strings.TrimSpace(body.State)
		if !isValidCheckinState(targetState) {
			http.Error(w, "invalid target state", http.StatusBadRequest)
			return
		}

		var contactID *uuid.UUID
		if s := strings.TrimSpace(body.ContactID); s != "" && s != "-" {
			parsed, err := uuid.Parse(s)
			if err != nil {
				http.Error(w, "invalid contact_id", http.StatusBadRequest)
				return
			}
			contactID = &parsed
		}

		ctx, span := otel.Tracer("mandala-crm").Start(r.Context(), "checkin.transition",
			trace.WithAttributes(
				attribute.String("firm_id", p.FirmID.String()),
				attribute.String("checkin_id", checkinID.String()),
				attribute.String("state", targetState),
			),
		)
		defer span.End()

		resp, err := db.RunInTxWithResult(ctx, pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (checkinResponse, error) {
			checkin, err := queries.GetClientCheckinByID(ctx, tx, sqlc.GetClientCheckinByIDParams{
				ID: checkinID, FirmID: p.FirmID,
			})
			if err != nil {
				return checkinResponse{}, err
			}
			if checkin.MatterID != nil {
				matter, err := queries.GetMatterByID(ctx, tx, *checkin.MatterID)
				if err != nil {
					return checkinResponse{}, err
				}
				if matter.IsRestricted && !p.CanViewRestricted {
					return checkinResponse{}, errRestrictedCheckinMatter
				}
			}
			if contactID != nil {
				if _, err := queries.GetContactByID(ctx, tx, *contactID); err != nil {
					return checkinResponse{}, err
				}
			}
			row, err := queries.TransitionClientCheckinState(ctx, tx, sqlc.TransitionClientCheckinStateParams{
				ID:        checkinID,
				FirmID:    p.FirmID,
				State:     targetState,
				ContactID: contactID,
			})
			if err != nil {
				return checkinResponse{}, err
			}

			if _, err := queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
				FirmID:     p.FirmID,
				Actor:      p.Actor,
				EntityType: "client_checkin",
				RecordID:   row.ID,
				Action:     "checkin_state_" + row.State,
				Metadata:   []byte("{}"),
			}); err != nil {
				return checkinResponse{}, fmt.Errorf("insert checkin transition audit receipt: %w", err)
			}

			return toCheckinResponse(row), nil
		})
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "checkin transition failed")
			if errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, "check-in not found", http.StatusNotFound)
				return
			}
			if errors.Is(err, errRestrictedCheckinMatter) {
				http.Error(w, "restricted matter access denied", http.StatusForbidden)
				return
			}
			attrs := append([]any{"firm_id", p.FirmID.String(), "checkin_id", checkinID.String()}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(ctx, logger).Error("transition checkin failed", attrs...)
			http.Error(w, "failed to transition check-in", http.StatusInternalServerError)
			return
		}

		if metrics != nil {
			metrics.CheckinsTotal.WithLabelValues(resp.Mode, resp.State).Inc()
		}
		obs.LoggerFromContext(ctx, logger).Info("checkin state transitioned",
			"checkin_id", resp.CheckinID,
			"mode", resp.Mode,
			"state", resp.State,
		)
		writeJSON(w, http.StatusOK, resp)
	})
}

func isCheckinStaffRole(role string) bool {
	switch role {
	case "staff", "lawyer", "admin", "consultant":
		return true
	default:
		return false
	}
}
