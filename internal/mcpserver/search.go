package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
)

type SearchContactsInput struct {
	Query string `json:"query" jsonschema:"Contact name, phone, or email fragment"`
	Limit int32  `json:"limit,omitempty" jsonschema:"Maximum results (default 20, max 100)"`
}

type SearchContactItem struct {
	ContactID        string `json:"contact_id"`
	FullName         string `json:"full_name"`
	PhoneE164        string `json:"phone_e164,omitempty"`
	Email            string `json:"email,omitempty"`
	IsSharedNumber   bool   `json:"is_shared_number"`
	PreferredChannel string `json:"preferred_channel,omitempty"`
}

type SearchContactsOutput struct {
	Contacts []SearchContactItem `json:"contacts"`
}

func (s *service) searchContacts(ctx context.Context, _ *mcp.CallToolRequest, in SearchContactsInput) (*mcp.CallToolResult, SearchContactsOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, SearchContactsOutput{}, err
	}
	query := strings.TrimSpace(in.Query)
	if len(query) > 200 {
		return nil, SearchContactsOutput{}, errors.New("query must be at most 200 characters")
	}
	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := db.RunInTxWithResult(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) ([]sqlc.SearchContactsRow, error) {
		return s.queries.SearchContacts(ctx, tx, sqlc.SearchContactsParams{
			FirmID: p.FirmID, SearchText: query, LimitRows: limit,
		})
	})
	if err != nil {
		return nil, SearchContactsOutput{}, fmt.Errorf("search contacts: %w", err)
	}
	out := SearchContactsOutput{Contacts: make([]SearchContactItem, 0, len(rows))}
	for _, row := range rows {
		item := SearchContactItem{
			ContactID: row.ID.String(), FullName: row.FullName, IsSharedNumber: row.IsSharedNumber,
		}
		if row.PhoneE164.Valid {
			item.PhoneE164 = row.PhoneE164.String
		}
		if row.Email.Valid {
			item.Email = row.Email.String
		}
		if row.PreferredChannel.Valid {
			item.PreferredChannel = row.PreferredChannel.String
		}
		out.Contacts = append(out.Contacts, item)
	}
	return nil, out, nil
}

type SearchMattersInput struct {
	Query string `json:"query" jsonschema:"Matter title, case reference, or Mandala ID fragment"`
	Limit int32  `json:"limit,omitempty" jsonschema:"Maximum results (default 20, max 100)"`
}

type SearchMatterItem struct {
	MatterID      string `json:"matter_id"`
	MandalaID     string `json:"mandala_id"`
	CaseReference string `json:"case_reference"`
	Title         string `json:"title"`
	Stage         string `json:"stage"`
	ServiceType   string `json:"service_type"`
	IsRestricted  bool   `json:"is_restricted"`
}

type SearchMattersOutput struct {
	Matters []SearchMatterItem `json:"matters"`
}

func (s *service) searchMatters(ctx context.Context, _ *mcp.CallToolRequest, in SearchMattersInput) (*mcp.CallToolResult, SearchMattersOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, SearchMattersOutput{}, err
	}
	query := strings.TrimSpace(in.Query)
	if len(query) > 200 {
		return nil, SearchMattersOutput{}, errors.New("query must be at most 200 characters")
	}
	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := db.RunInTxWithResult(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) ([]sqlc.SearchMattersRow, error) {
		return s.queries.SearchMatters(ctx, tx, sqlc.SearchMattersParams{
			FirmID: p.FirmID, SearchText: query, AllowRestricted: p.CanViewRestricted, LimitRows: limit,
		})
	})
	if err != nil {
		return nil, SearchMattersOutput{}, fmt.Errorf("search matters: %w", err)
	}
	out := SearchMattersOutput{Matters: make([]SearchMatterItem, 0, len(rows))}
	for _, row := range rows {
		if row.IsRestricted && !p.CanViewRestricted {
			continue
		}
		out.Matters = append(out.Matters, SearchMatterItem{
			MatterID: row.ID.String(), MandalaID: row.MandalaID, CaseReference: row.CaseReference,
			Title: row.Title, Stage: row.Stage, ServiceType: row.ServiceType, IsRestricted: row.IsRestricted,
		})
	}
	return nil, out, nil
}

type UpdateTaskStatusInput struct {
	TaskID     string `json:"task_id" jsonschema:"UUID of the task"`
	Status     string `json:"status" jsonschema:"Target status: open, waiting, completed, or cancelled"`
	NextAction string `json:"next_action,omitempty" jsonschema:"Optional next action"`
	WaitingOn  string `json:"waiting_on,omitempty" jsonschema:"Optional waiting party or condition"`
	DueAt      string `json:"due_at,omitempty" jsonschema:"Optional RFC3339 due timestamp"`
}

type UpdateTaskStatusOutput struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"`
}

func (s *service) updateTaskStatus(ctx context.Context, _ *mcp.CallToolRequest, in UpdateTaskStatusInput) (*mcp.CallToolResult, UpdateTaskStatusOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, UpdateTaskStatusOutput{}, err
	}
	taskID, err := uuid.Parse(strings.TrimSpace(in.TaskID))
	if err != nil {
		return nil, UpdateTaskStatusOutput{}, errors.New("invalid task_id")
	}
	status := strings.TrimSpace(in.Status)
	switch status {
	case "open", "waiting", "completed", "cancelled":
	default:
		return nil, UpdateTaskStatusOutput{}, errors.New("invalid status")
	}
	var nextAction, waitingOn pgtype.Text
	if value := strings.TrimSpace(in.NextAction); value != "" && value != "-" {
		nextAction = pgtype.Text{String: value, Valid: true}
	}
	if value := strings.TrimSpace(in.WaitingOn); value != "" && value != "-" {
		waitingOn = pgtype.Text{String: value, Valid: true}
	}
	var dueTime *time.Time
	if value := strings.TrimSpace(in.DueAt); value != "" {
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return nil, UpdateTaskStatusOutput{}, errors.New("due_at must use RFC3339 format")
		}
		dueTime = &parsed
	}
	out, err := db.RunInTxWithResult(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (UpdateTaskStatusOutput, error) {
		task, err := s.queries.GetTaskByID(ctx, tx, taskID)
		if err != nil {
			return UpdateTaskStatusOutput{}, fmt.Errorf("task not found: %w", err)
		}
		if _, err := loadAccessibleMatter(ctx, tx, s.queries, p, task.MatterID); err != nil {
			return UpdateTaskStatusOutput{}, err
		}
		updated, err := s.queries.UpdateTaskStatus(ctx, tx, sqlc.UpdateTaskStatusParams{
			ID: taskID, FirmID: p.FirmID, Status: status,
			NextAction: nextAction, WaitingOn: waitingOn, DueAt: dueTime,
		})
		if err != nil {
			return UpdateTaskStatusOutput{}, fmt.Errorf("update task status: %w", err)
		}
		if _, err := s.queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
			FirmID: p.FirmID, Actor: p.Actor, EntityType: "task", RecordID: taskID,
			Action: "task_status_updated", Metadata: []byte("{}"),
		}); err != nil {
			return UpdateTaskStatusOutput{}, fmt.Errorf("insert task audit receipt: %w", err)
		}
		return UpdateTaskStatusOutput{TaskID: updated.ID.String(), Status: updated.Status}, nil
	})
	if err != nil {
		return nil, UpdateTaskStatusOutput{}, err
	}
	return nil, out, nil
}
