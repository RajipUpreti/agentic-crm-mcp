package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
	"github.com/mandala-crm/mandala/internal/obs"
	"github.com/mandala-crm/mandala/internal/workspace"
)

// NewHTTPHandler builds the Streamable HTTP MCP handler protected by auth.Middleware.
func NewHTTPHandler(pool *pgxpool.Pool, store *auth.TokenStore, opts *mcp.StreamableHTTPOptions) http.Handler {
	return NewHTTPHandlerWithObs(pool, store, opts, nil, nil)
}

// NewHTTPHandlerWithObs builds the Streamable HTTP MCP handler with observability.
func NewHTTPHandlerWithObs(pool *pgxpool.Pool, store *auth.TokenStore, opts *mcp.StreamableHTTPOptions, metrics *obs.Metrics, logger *slog.Logger) http.Handler {
	return NewHTTPHandlerWithWorkspace(pool, store, opts, metrics, logger, nil)
}

func NewHTTPHandlerWithWorkspace(pool *pgxpool.Pool, store *auth.TokenStore, opts *mcp.StreamableHTTPOptions, metrics *obs.Metrics, logger *slog.Logger, workspaceSearch workspace.Searcher) http.Handler {
	return NewHTTPHandlerWithWorkspaceAuth(pool, auth.TokenMiddleware(store), opts, metrics, logger, workspaceSearch)
}

// NewHTTPHandlerWithWorkspaceAuth builds the Streamable HTTP MCP handler with supplied auth middleware.
func NewHTTPHandlerWithWorkspaceAuth(pool *pgxpool.Pool, middleware auth.MiddlewareFunc, opts *mcp.StreamableHTTPOptions, metrics *obs.Metrics, logger *slog.Logger, workspaceSearch workspace.Searcher) http.Handler {
	return middleware(NewHTTPHandlerWithWorkspaceUnprotected(pool, opts, metrics, logger, workspaceSearch))
}

// NewHTTPHandlerWithWorkspaceUnprotected builds an MCP handler that must be wrapped before exposure.
func NewHTTPHandlerWithWorkspaceUnprotected(pool *pgxpool.Pool, opts *mcp.StreamableHTTPOptions, metrics *obs.Metrics, logger *slog.Logger, workspaceSearch workspace.Searcher) http.Handler {
	srv := NewServerWithWorkspace(pool, metrics, logger, workspaceSearch)
	if opts == nil {
		opts = &mcp.StreamableHTTPOptions{}
	}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, opts)
	return workspace.CaptureRequestCredentials(mcpHandler)
}

// NewServer constructs an MCP server with Phase 1 synthetic CRM actions registered.
func NewServer(pool *pgxpool.Pool) *mcp.Server {
	return NewServerWithObs(pool, nil, nil)
}

// NewServerWithObs constructs an MCP server with Phase 1 synthetic CRM actions and observability.
func NewServerWithObs(pool *pgxpool.Pool, metrics *obs.Metrics, logger *slog.Logger) *mcp.Server {
	return NewServerWithWorkspace(pool, metrics, logger, nil)
}

func NewServerWithWorkspace(pool *pgxpool.Pool, metrics *obs.Metrics, logger *slog.Logger, workspaceSearch workspace.Searcher) *mcp.Server {
	if logger == nil {
		logger = slog.Default()
	}
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "mandala-crm",
		Version: "0.1.0",
	}, nil)

	s := &service{
		pool:      pool,
		queries:   sqlc.New(),
		metrics:   metrics,
		logger:    logger,
		workspace: workspaceSearch,
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_queue",
		Description: "List open and waiting follow-up tasks for the authenticated firm, hiding restricted matters from ordinary staff.",
	}, instrumentTool(s, "list_queue", s.listQueue))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "record_call_outcome",
		Description: "Record a phone call event and update the associated task status and next action.",
	}, instrumentTool(s, "record_call_outcome", s.recordCallOutcome))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "prepare_callback_draft",
		Description: "Create or update a versioned outbound callback draft (invalidating prior approvals if edited).",
	}, instrumentTool(s, "prepare_callback_draft", s.prepareCallbackDraft))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "submit_for_approval",
		Description: "Submit an exact draft version for bound human approval (binding recipient, address, body, channel, entity, version).",
	}, instrumentTool(s, "submit_for_approval", s.submitForApproval))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_checkins",
		Description: "List active and recent client self check-ins (in_office or online_waiting) for the authenticated firm.",
	}, instrumentTool(s, "list_checkins", s.listCheckins))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "update_checkin_state",
		Description: "Transition a client check-in state (e.g., in_session, completed, cancelled) or link a contact.",
	}, instrumentTool(s, "update_checkin_state", s.updateCheckinState))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_contacts",
		Description: "Search contacts in the authenticated firm by name, phone, or email.",
	}, instrumentTool(s, "search_contacts", s.searchContacts))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_matters",
		Description: "Search matters in the authenticated firm while hiding restricted matters from unauthorized staff.",
	}, instrumentTool(s, "search_matters", s.searchMatters))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_workspace_messages",
		Description: "Search the authenticated user's Gmail and return message metadata only; requires a firm-bound read-only connector token.",
	}, instrumentTool(s, "search_workspace_messages", s.searchWorkspaceMessages))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "update_task_status",
		Description: "Update a task's status, next action, waiting state, and due date within an accessible matter.",
	}, instrumentTool(s, "update_task_status", s.updateTaskStatus))

	return srv
}

type service struct {
	pool      *pgxpool.Pool
	queries   *sqlc.Queries
	metrics   *obs.Metrics
	logger    *slog.Logger
	workspace workspace.Searcher
}

func instrumentTool[In, Out any](
	s *service,
	toolName string,
	fn func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Out, error),
) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Out, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		ctx, span := otel.Tracer("mandala-crm").Start(ctx, "mcp.tool."+toolName,
			trace.WithAttributes(attribute.String("mcp.tool", toolName)),
		)
		if p, ok := auth.FromContext(ctx); ok {
			span.SetAttributes(
				attribute.String("firm_id", p.FirmID.String()),
				attribute.String("role", p.Role),
			)
		}
		defer span.End()

		start := time.Now()
		res, out, err := fn(ctx, req, in)
		duration := time.Since(start)
		outcome := classifyToolOutcome(out, err)
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "error" && err != nil {
			span.SetStatus(codes.Error, "mcp tool execution failed")
		}

		if s.metrics != nil {
			s.metrics.MCPToolCallsTotal.WithLabelValues(toolName, outcome).Inc()
			s.metrics.MCPToolDurationSeconds.WithLabelValues(toolName, outcome).Observe(duration.Seconds())
		}

		logger := obs.LoggerFromContext(ctx, s.logger)
		attrs := []any{
			"tool_name", toolName,
			"outcome", outcome,
			"duration_ms", duration.Milliseconds(),
		}
		if err != nil {
			attrs = append(attrs, obs.PgErrorAttrs(err)...)
			logger.Warn("mcp tool call failed", attrs...)
		} else {
			logger.Info("mcp tool call", attrs...)
		}
		if outcome == "error" {
			return res, out, errors.New("tool request failed")
		}
		return res, out, err
	}
}

func classifyToolOutcome(out any, err error) string {
	if err != nil {
		msg := strings.ToLower(err.Error())
		switch {
		case strings.Contains(msg, "forbidden:"):
			return "forbidden"
		case strings.Contains(msg, "not found") || errors.Is(err, pgx.ErrNoRows):
			return "not_found"
		case strings.Contains(msg, "required") || strings.Contains(msg, "invalid") || strings.Contains(msg, "must be"):
			return "validation_error"
		default:
			return "error"
		}
	}
	switch v := out.(type) {
	case PrepareCallbackDraftOutput:
		if v.SharedNumberWarning {
			return "disambiguation_needed"
		}
	case SubmitForApprovalOutput:
		if v.State == "pending" {
			return "approval_pending"
		}
	}
	return "ok"
}

func requirePrincipal(ctx context.Context) (auth.Principal, error) {
	p, ok := auth.FromContext(ctx)
	if !ok {
		return auth.Principal{}, errors.New("unauthorized: authenticated firm principal required")
	}
	switch p.Role {
	case "staff", "lawyer", "admin", "consultant":
	default:
		return auth.Principal{}, errors.New("forbidden: role not authorized for MCP")
	}
	return p, nil
}

func loadAccessibleMatter(ctx context.Context, tx pgx.Tx, queries *sqlc.Queries, p auth.Principal, matterID uuid.UUID) (sqlc.Matter, error) {
	matter, err := queries.GetMatterByID(ctx, tx, matterID)
	if err != nil {
		return sqlc.Matter{}, fmt.Errorf("matter not found: %w", err)
	}
	if matter.IsRestricted && !p.CanViewRestricted {
		return sqlc.Matter{}, errors.New("forbidden: restricted matter access denied for current principal")
	}
	return matter, nil
}

// --- list_queue ---

type ListQueueInput struct {
	Statuses []string `json:"statuses,omitempty" jsonschema:"Task statuses to include (defaults to open and waiting)"`
	Limit    int32    `json:"limit,omitempty" jsonschema:"Maximum tasks to return (default 20, max 100)"`
}

type QueueItem struct {
	TaskID           string `json:"task_id"`
	TaskMandalaID    string `json:"task_mandala_id"`
	Reason           string `json:"reason"`
	Owner            string `json:"owner"`
	Status           string `json:"status"`
	NextAction       string `json:"next_action,omitempty"`
	WaitingOn        string `json:"waiting_on,omitempty"`
	DueAt            string `json:"due_at,omitempty"`
	MatterID         string `json:"matter_id"`
	MatterMandalaID  string `json:"matter_mandala_id"`
	CaseReference    string `json:"case_reference"`
	MatterTitle      string `json:"matter_title"`
	MatterStage      string `json:"matter_stage"`
	ServiceType      string `json:"service_type"`
	IsRestricted     bool   `json:"is_restricted"`
	ContactID        string `json:"contact_id,omitempty"`
	ContactName      string `json:"contact_name,omitempty"`
	PhoneE164        string `json:"phone_e164,omitempty"`
	IsSharedNumber   bool   `json:"is_shared_number"`
	PreferredChannel string `json:"preferred_channel,omitempty"`
	SafeContactNotes string `json:"safe_contact_notes,omitempty"`
}

type ListQueueOutput struct {
	FirmID string      `json:"firm_id"`
	Items  []QueueItem `json:"items"`
}

func (s *service) listQueue(ctx context.Context, _ *mcp.CallToolRequest, in ListQueueInput) (*mcp.CallToolResult, ListQueueOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, ListQueueOutput{}, err
	}

	statuses := in.Statuses
	if len(statuses) == 0 {
		statuses = []string{"open", "waiting"}
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}

	var items []QueueItem
	err = db.RunInReadOnlyTx(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := s.queries.ListQueueTasks(ctx, tx, sqlc.ListQueueTasksParams{
			Statuses:        statuses,
			AllowRestricted: p.CanViewRestricted,
			LimitRows:       limit,
		})
		if err != nil {
			return err
		}
		items = make([]QueueItem, 0, len(rows))
		for _, r := range rows {
			item := QueueItem{
				TaskID:           r.TaskID.String(),
				TaskMandalaID:    r.TaskMandalaID,
				Reason:           r.Reason,
				Owner:            r.Owner,
				Status:           r.Status,
				NextAction:       r.NextAction.String,
				WaitingOn:        r.WaitingOn.String,
				MatterID:         r.MatterID.String(),
				MatterMandalaID:  r.MatterMandalaID,
				CaseReference:    r.CaseReference,
				MatterTitle:      r.MatterTitle,
				MatterStage:      r.MatterStage,
				ServiceType:      r.ServiceType,
				IsRestricted:     r.IsRestricted,
				ContactName:      r.ContactName.String,
				PhoneE164:        r.PhoneE164.String,
				IsSharedNumber:   r.IsSharedNumber.Bool,
				PreferredChannel: r.PreferredChannel.String,
				SafeContactNotes: r.SafeContactNotes.String,
			}
			if r.DueAt != nil {
				item.DueAt = r.DueAt.UTC().Format(time.RFC3339)
			}
			if r.ContactID != nil {
				item.ContactID = r.ContactID.String()
			}
			items = append(items, item)
		}
		return nil
	})
	if err != nil {
		return nil, ListQueueOutput{}, err
	}

	return nil, ListQueueOutput{
		FirmID: p.FirmID.String(),
		Items:  items,
	}, nil
}

// --- record_call_outcome ---

type RecordCallOutcomeInput struct {
	TaskID     string `json:"task_id" jsonschema:"UUID of the task being followed up"`
	Direction  string `json:"direction" jsonschema:"Call direction: outbound or inbound"`
	Outcome    string `json:"outcome" jsonschema:"Call outcome, e.g. answered, no_answer, voicemail, callback_requested"`
	NextStatus string `json:"next_status" jsonschema:"Updated task status: open, waiting, completed, or cancelled"`
	NextAction string `json:"next_action,omitempty" jsonschema:"Next action description"`
	WaitingOn  string `json:"waiting_on,omitempty" jsonschema:"Who or what the task is waiting on"`
	SummaryRef string `json:"summary_ref,omitempty" jsonschema:"Opaque reference ID for call notes (no raw sensitive bodies)"`
}

type RecordCallOutcomeOutput struct {
	CallEventID string `json:"call_event_id"`
	TaskID      string `json:"task_id"`
	TaskStatus  string `json:"task_status"`
}

func (s *service) recordCallOutcome(ctx context.Context, _ *mcp.CallToolRequest, in RecordCallOutcomeInput) (*mcp.CallToolResult, RecordCallOutcomeOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, RecordCallOutcomeOutput{}, err
	}

	taskID, err := uuid.Parse(strings.TrimSpace(in.TaskID))
	if err != nil {
		return nil, RecordCallOutcomeOutput{}, fmt.Errorf("invalid task_id: %w", err)
	}
	if in.Direction != "outbound" && in.Direction != "inbound" {
		return nil, RecordCallOutcomeOutput{}, errors.New("direction must be outbound or inbound")
	}
	if strings.TrimSpace(in.Outcome) == "" {
		return nil, RecordCallOutcomeOutput{}, errors.New("outcome is required")
	}
	switch in.NextStatus {
	case "open", "waiting", "completed", "cancelled":
	default:
		return nil, RecordCallOutcomeOutput{}, errors.New("next_status must be open, waiting, completed, or cancelled")
	}

	out, err := db.RunInTxWithResult(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (RecordCallOutcomeOutput, error) {
		task, err := s.queries.GetTaskByID(ctx, tx, taskID)
		if err != nil {
			return RecordCallOutcomeOutput{}, fmt.Errorf("load task: %w", err)
		}
		if _, err := loadAccessibleMatter(ctx, tx, s.queries, p, task.MatterID); err != nil {
			return RecordCallOutcomeOutput{}, err
		}

		ev, err := s.queries.InsertCallEvent(ctx, tx, sqlc.InsertCallEventParams{
			FirmID:     p.FirmID,
			MatterID:   task.MatterID,
			TaskID:     &task.ID,
			ContactID:  task.ContactID,
			Caller:     p.Actor,
			Direction:  in.Direction,
			Outcome:    strings.TrimSpace(in.Outcome),
			OccurredAt: time.Now().UTC(),
			SummaryRef: textOrNull(in.SummaryRef),
		})
		if err != nil {
			return RecordCallOutcomeOutput{}, fmt.Errorf("insert call event: %w", err)
		}

		updatedTask, err := s.queries.UpdateTaskAfterCall(ctx, tx, sqlc.UpdateTaskAfterCallParams{
			ID:         task.ID,
			Status:     in.NextStatus,
			NextAction: textOrNull(in.NextAction),
			WaitingOn:  textOrNull(in.WaitingOn),
			DueAt:      task.DueAt,
		})
		if err != nil {
			return RecordCallOutcomeOutput{}, fmt.Errorf("update task: %w", err)
		}

		if _, err := s.queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
			FirmID:     p.FirmID,
			Actor:      p.Actor,
			EntityType: "call_event",
			RecordID:   ev.ID,
			Action:     "call_outcome_recorded",
			Metadata: mustJSON(map[string]any{
				"task_id":     task.ID.String(),
				"direction":   in.Direction,
				"outcome":     in.Outcome,
				"next_status": updatedTask.Status,
			}),
		}); err != nil {
			return RecordCallOutcomeOutput{}, fmt.Errorf("insert audit receipt: %w", err)
		}

		return RecordCallOutcomeOutput{
			CallEventID: ev.ID.String(),
			TaskID:      updatedTask.ID.String(),
			TaskStatus:  updatedTask.Status,
		}, nil
	})
	if err != nil {
		return nil, RecordCallOutcomeOutput{}, err
	}
	return nil, out, nil
}

// --- prepare_callback_draft ---

type PrepareCallbackDraftInput struct {
	MessageID        string `json:"message_id,omitempty" jsonschema:"Optional existing draft message UUID to edit (increments version and invalidates prior approvals)"`
	MatterID         string `json:"matter_id" jsonschema:"UUID of the matter"`
	ContactID        string `json:"contact_id" jsonschema:"UUID of the recipient contact"`
	TaskID           string `json:"task_id,omitempty" jsonschema:"Optional task UUID"`
	Channel          string `json:"channel,omitempty" jsonschema:"Message channel: sms, calendar_invite, or email (defaults to sms)"`
	RecipientName    string `json:"recipient_name,omitempty" jsonschema:"Recipient display name (defaults to contact full_name)"`
	RecipientAddress string `json:"recipient_address,omitempty" jsonschema:"Recipient phone E.164 or email (defaults to contact phone_e164)"`
	Body             string `json:"body" jsonschema:"Exact outbound draft text"`
}

type PrepareCallbackDraftOutput struct {
	MessageID           string `json:"message_id"`
	DraftVersion        int32  `json:"draft_version"`
	State               string `json:"state"`
	Channel             string `json:"channel"`
	RecipientName       string `json:"recipient_name"`
	RecipientAddress    string `json:"recipient_address"`
	SharedNumberWarning bool   `json:"shared_number_warning"`
}

func (s *service) prepareCallbackDraft(ctx context.Context, _ *mcp.CallToolRequest, in PrepareCallbackDraftInput) (*mcp.CallToolResult, PrepareCallbackDraftOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, PrepareCallbackDraftOutput{}, err
	}

	matterID, err := uuid.Parse(strings.TrimSpace(in.MatterID))
	if err != nil {
		return nil, PrepareCallbackDraftOutput{}, fmt.Errorf("invalid matter_id: %w", err)
	}
	contactID, err := uuid.Parse(strings.TrimSpace(in.ContactID))
	if err != nil {
		return nil, PrepareCallbackDraftOutput{}, fmt.Errorf("invalid contact_id: %w", err)
	}
	var taskID *uuid.UUID
	if strings.TrimSpace(in.TaskID) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(in.TaskID))
		if err != nil {
			return nil, PrepareCallbackDraftOutput{}, fmt.Errorf("invalid task_id: %w", err)
		}
		taskID = &parsed
	}
	channel := strings.TrimSpace(in.Channel)
	if channel == "" {
		channel = "sms"
	}
	switch channel {
	case "sms", "calendar_invite", "email":
	default:
		return nil, PrepareCallbackDraftOutput{}, errors.New("channel must be sms, calendar_invite, or email")
	}
	if strings.TrimSpace(in.Body) == "" {
		return nil, PrepareCallbackDraftOutput{}, errors.New("body is required")
	}

	out, err := db.RunInTxWithResult(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (PrepareCallbackDraftOutput, error) {
		if _, err := loadAccessibleMatter(ctx, tx, s.queries, p, matterID); err != nil {
			return PrepareCallbackDraftOutput{}, err
		}

		contact, err := s.queries.GetContactByID(ctx, tx, contactID)
		if err != nil {
			return PrepareCallbackDraftOutput{}, fmt.Errorf("load contact: %w", err)
		}

		recipientName := strings.TrimSpace(in.RecipientName)
		if recipientName == "" {
			recipientName = contact.FullName
		}
		recipientAddress := strings.TrimSpace(in.RecipientAddress)
		if recipientAddress == "" {
			if channel == "email" && contact.Email.Valid {
				recipientAddress = contact.Email.String
			} else if contact.PhoneE164.Valid {
				recipientAddress = contact.PhoneE164.String
			}
		}
		if recipientAddress == "" {
			return PrepareCallbackDraftOutput{}, errors.New("recipient_address is required when contact has no phone_e164/email")
		}

		var msg sqlc.Message
		if strings.TrimSpace(in.MessageID) != "" {
			msgID, err := uuid.Parse(strings.TrimSpace(in.MessageID))
			if err != nil {
				return PrepareCallbackDraftOutput{}, fmt.Errorf("invalid message_id: %w", err)
			}
			msg, err = s.queries.UpdateMessageDraft(ctx, tx, sqlc.UpdateMessageDraftParams{
				ID:               msgID,
				Channel:          channel,
				RecipientName:    recipientName,
				RecipientAddress: recipientAddress,
				Body:             in.Body,
			})
			if err != nil {
				return PrepareCallbackDraftOutput{}, fmt.Errorf("update message draft: %w", err)
			}
		} else {
			msg, err = s.queries.CreateMessageDraft(ctx, tx, sqlc.CreateMessageDraftParams{
				FirmID:           p.FirmID,
				MatterID:         matterID,
				ContactID:        contactID,
				TaskID:           taskID,
				Channel:          channel,
				RecipientName:    recipientName,
				RecipientAddress: recipientAddress,
				Body:             in.Body,
				CreatedBy:        p.Actor,
			})
			if err != nil {
				return PrepareCallbackDraftOutput{}, fmt.Errorf("create message draft: %w", err)
			}
		}

		if _, err := s.queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
			FirmID:     p.FirmID,
			Actor:      p.Actor,
			EntityType: "message",
			RecordID:   msg.ID,
			Action:     "callback_draft_prepared",
			VersionKey: pgtype.Text{String: fmt.Sprintf("v%d", msg.DraftVersion), Valid: true},
			Metadata: mustJSON(map[string]any{
				"channel":               msg.Channel,
				"shared_number_warning": contact.IsSharedNumber,
			}),
		}); err != nil {
			return PrepareCallbackDraftOutput{}, fmt.Errorf("insert audit receipt: %w", err)
		}

		return PrepareCallbackDraftOutput{
			MessageID:           msg.ID.String(),
			DraftVersion:        msg.DraftVersion,
			State:               msg.State,
			Channel:             msg.Channel,
			RecipientName:       msg.RecipientName,
			RecipientAddress:    msg.RecipientAddress,
			SharedNumberWarning: contact.IsSharedNumber,
		}, nil
	})
	if err != nil {
		return nil, PrepareCallbackDraftOutput{}, err
	}
	return nil, out, nil
}

// --- submit_for_approval ---

type SubmitForApprovalInput struct {
	MessageID    string `json:"message_id" jsonschema:"UUID of the draft message"`
	DraftVersion int32  `json:"draft_version" jsonschema:"Exact draft_version being submitted for bound approval"`
}

type SubmitForApprovalOutput struct {
	ApprovalID   string `json:"approval_id"`
	MessageID    string `json:"message_id"`
	BoundVersion int32  `json:"bound_version"`
	State        string `json:"state"`
}

func (s *service) submitForApproval(ctx context.Context, _ *mcp.CallToolRequest, in SubmitForApprovalInput) (*mcp.CallToolResult, SubmitForApprovalOutput, error) {
	p, err := requirePrincipal(ctx)
	if err != nil {
		return nil, SubmitForApprovalOutput{}, err
	}

	msgID, err := uuid.Parse(strings.TrimSpace(in.MessageID))
	if err != nil {
		return nil, SubmitForApprovalOutput{}, fmt.Errorf("invalid message_id: %w", err)
	}
	if in.DraftVersion < 1 {
		return nil, SubmitForApprovalOutput{}, errors.New("draft_version must be >= 1")
	}

	out, err := db.RunInTxWithResult(ctx, s.pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (SubmitForApprovalOutput, error) {
		existing, err := s.queries.GetMessageByID(ctx, tx, msgID)
		if err != nil {
			return SubmitForApprovalOutput{}, fmt.Errorf("load message: %w", err)
		}
		if _, err := loadAccessibleMatter(ctx, tx, s.queries, p, existing.MatterID); err != nil {
			return SubmitForApprovalOutput{}, err
		}

		msg, err := s.queries.MarkMessagePendingApproval(ctx, tx, sqlc.MarkMessagePendingApprovalParams{
			ID:           msgID,
			DraftVersion: in.DraftVersion,
		})
		if err != nil {
			return SubmitForApprovalOutput{}, fmt.Errorf("message not in draft state at version %d: %w", in.DraftVersion, err)
		}

		sum := sha256.Sum256([]byte(msg.Body))
		approval, err := s.queries.CreateApproval(ctx, tx, sqlc.CreateApprovalParams{
			FirmID:                p.FirmID,
			MessageID:             msg.ID,
			EntityType:            "matter",
			EntityID:              msg.MatterID,
			BoundVersion:          msg.DraftVersion,
			BoundChannel:          msg.Channel,
			BoundRecipientName:    msg.RecipientName,
			BoundRecipientAddress: msg.RecipientAddress,
			BoundBody:             msg.Body,
			BoundBodySha256:       hex.EncodeToString(sum[:]),
			RequestedBy:           p.Actor,
		})
		if err != nil {
			return SubmitForApprovalOutput{}, fmt.Errorf("create approval: %w", err)
		}

		if _, err := s.queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
			FirmID:     p.FirmID,
			Actor:      p.Actor,
			EntityType: "approval",
			RecordID:   approval.ID,
			Action:     "approval_submitted",
			VersionKey: pgtype.Text{String: fmt.Sprintf("v%d", approval.BoundVersion), Valid: true},
			Metadata: mustJSON(map[string]any{
				"message_id": msg.ID.String(),
				"channel":    approval.BoundChannel,
			}),
		}); err != nil {
			return SubmitForApprovalOutput{}, fmt.Errorf("insert audit receipt: %w", err)
		}

		return SubmitForApprovalOutput{
			ApprovalID:   approval.ID.String(),
			MessageID:    msg.ID.String(),
			BoundVersion: approval.BoundVersion,
			State:        approval.State,
		}, nil
	})
	if err != nil {
		return nil, SubmitForApprovalOutput{}, err
	}
	return nil, out, nil
}

func textOrNull(s string) pgtype.Text {
	s = strings.TrimSpace(s)
	if s == "" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: s, Valid: true}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
