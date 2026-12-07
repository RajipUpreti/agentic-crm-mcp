package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
)

type ListCheckinsInput struct {
	Mode  string `json:"mode,omitempty" jsonschema:"Optional mode filter: in_office or online_waiting"`
	State string `json:"state,omitempty" jsonschema:"Optional state filter: checked_in, needs_disambiguation, in_session, completed, cancelled"`
	Limit int32  `json:"limit,omitempty" jsonschema:"Maximum check-ins to return (default 20, max 100)"`
}

type CheckinQueueItem struct {
	CheckinID      string `json:"checkin_id"`
	Mode           string `json:"mode"`
	State          string `json:"state"`
	OfficeName     string `json:"office_name,omitempty"`
	ChannelLabel   string `json:"channel_label,omitempty"`
	AppointmentRef string `json:"appointment_ref,omitempty"`
	ContactID      string `json:"contact_id,omitempty"`
	MatterID       string `json:"matter_id,omitempty"`
	CheckedInAt    string `json:"checked_in_at"`
}

type ListCheckinsOutput struct {
	Checkins []CheckinQueueItem `json:"checkins"`
}

func (s *service) listCheckins(ctx context.Context, _ *mcp.CallToolRequest, in ListCheckinsInput) (*mcp.CallToolResult, ListCheckinsOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, ListCheckinsOutput{}, err
	}

	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	var modeFilter pgtype.Text
	if m := strings.TrimSpace(in.Mode); m != "" {
		if m != "in_office" && m != "online_waiting" {
			return nil, ListCheckinsOutput{}, errors.New("invalid mode: must be in_office or online_waiting")
		}
		modeFilter = pgtype.Text{String: m, Valid: true}
	}

	var stateFilter pgtype.Text
	if st := strings.TrimSpace(in.State); st != "" {
		switch st {
		case "checked_in", "needs_disambiguation", "in_session", "completed", "cancelled":
			stateFilter = pgtype.Text{String: st, Valid: true}
		default:
			return nil, ListCheckinsOutput{}, errors.New("invalid state filter")
		}
	}

	rows, err := db.RunInTxWithResult(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) ([]sqlc.ClientCheckin, error) {
		return s.queries.ListActiveClientCheckins(ctx, tx, sqlc.ListActiveClientCheckinsParams{
			FirmID:          p.FirmID,
			AllowRestricted: p.CanViewRestricted,
			Mode:            modeFilter,
			State:           stateFilter,
			LimitRows:       limit,
		})
	})
	if err != nil {
		return nil, ListCheckinsOutput{}, fmt.Errorf("list checkins: %w", err)
	}

	items := make([]CheckinQueueItem, 0, len(rows))
	for _, row := range rows {
		item := CheckinQueueItem{
			CheckinID:      row.ID.String(),
			Mode:           row.Mode,
			State:          row.State,
			OfficeName:     row.OfficeName.String,
			ChannelLabel:   row.ChannelLabel.String,
			AppointmentRef: row.AppointmentRef.String,
			CheckedInAt:    row.CheckedInAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		}
		if row.ContactID != nil {
			item.ContactID = row.ContactID.String()
		}
		if row.MatterID != nil {
			item.MatterID = row.MatterID.String()
		}
		items = append(items, item)
	}

	return nil, ListCheckinsOutput{Checkins: items}, nil
}

type UpdateCheckinStateInput struct {
	CheckinID string `json:"checkin_id" jsonschema:"UUID of the client check-in"`
	State     string `json:"state" jsonschema:"Target state: checked_in, needs_disambiguation, in_session, completed, cancelled"`
	ContactID string `json:"contact_id,omitempty" jsonschema:"Optional contact UUID to link when resolving disambiguation"`
}

type UpdateCheckinStateOutput struct {
	CheckinID string `json:"checkin_id"`
	Mode      string `json:"mode"`
	State     string `json:"state"`
	ContactID string `json:"contact_id,omitempty"`
}

func (s *service) updateCheckinState(ctx context.Context, _ *mcp.CallToolRequest, in UpdateCheckinStateInput) (*mcp.CallToolResult, UpdateCheckinStateOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, UpdateCheckinStateOutput{}, err
	}

	checkinID, err := uuid.Parse(strings.TrimSpace(in.CheckinID))
	if err != nil {
		return nil, UpdateCheckinStateOutput{}, errors.New("invalid checkin_id")
	}

	targetState := strings.TrimSpace(in.State)
	switch targetState {
	case "checked_in", "needs_disambiguation", "in_session", "completed", "cancelled":
	default:
		return nil, UpdateCheckinStateOutput{}, errors.New("invalid state")
	}

	var contactID *uuid.UUID
	if c := strings.TrimSpace(in.ContactID); c != "" {
		parsed, err := uuid.Parse(c)
		if err != nil {
			return nil, UpdateCheckinStateOutput{}, errors.New("invalid contact_id")
		}
		contactID = &parsed
	}

	out, err := db.RunInTxWithResult(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (UpdateCheckinStateOutput, error) {
		checkin, err := s.queries.GetClientCheckinByID(ctx, tx, sqlc.GetClientCheckinByIDParams{
			ID: checkinID, FirmID: p.FirmID,
		})
		if err != nil {
			return UpdateCheckinStateOutput{}, fmt.Errorf("load checkin: %w", err)
		}
		if checkin.MatterID != nil {
			if _, err := loadAccessibleMatter(ctx, tx, s.queries, p, *checkin.MatterID); err != nil {
				return UpdateCheckinStateOutput{}, err
			}
		}
		if contactID != nil {
			if _, err := s.queries.GetContactByID(ctx, tx, *contactID); err != nil {
				return UpdateCheckinStateOutput{}, fmt.Errorf("contact not found: %w", err)
			}
		}
		row, err := s.queries.TransitionClientCheckinState(ctx, tx, sqlc.TransitionClientCheckinStateParams{
			ID:        checkinID,
			FirmID:    p.FirmID,
			State:     targetState,
			ContactID: contactID,
		})
		if err != nil {
			return UpdateCheckinStateOutput{}, fmt.Errorf("transition checkin state: %w", err)
		}

		if _, err := s.queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
			FirmID:     p.FirmID,
			Actor:      p.Actor,
			EntityType: "client_checkin",
			RecordID:   row.ID,
			Action:     "checkin_state_" + row.State,
			Metadata:   []byte("{}"),
		}); err != nil {
			return UpdateCheckinStateOutput{}, fmt.Errorf("insert checkin audit receipt: %w", err)
		}

		res := UpdateCheckinStateOutput{
			CheckinID: row.ID.String(),
			Mode:      row.Mode,
			State:     row.State,
		}
		if row.ContactID != nil {
			res.ContactID = row.ContactID.String()
		}
		return res, nil
	})
	if err != nil {
		return nil, UpdateCheckinStateOutput{}, err
	}
	return nil, out, nil
}
