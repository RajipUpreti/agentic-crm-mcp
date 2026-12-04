package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
	"github.com/mandala-crm/mandala/internal/outbox"
	"github.com/mandala-crm/mandala/internal/sms"
)

// MuxOption customizes optional HTTP mux behavior.
type MuxOption func(*muxConfig)

type muxConfig struct {
	smsQueue string
}

// WithSMSQueue overrides the River queue used when enqueuing outbound SMS jobs.
func WithSMSQueue(queue string) MuxOption {
	return func(c *muxConfig) {
		c.smsQueue = queue
	}
}

// NewMux registers the root endpoint, MCP Streamable HTTP endpoint, bound approval trigger, and SMS receipt/reconciliation routes.
func NewMux(
	pool *pgxpool.Pool,
	tokenStore *auth.TokenStore,
	riverClient *river.Client[pgx.Tx],
	smsSender sms.Sender,
	mcpHandler http.Handler,
	opts ...MuxOption,
) http.Handler {
	cfg := muxConfig{smsQueue: river.QueueDefault}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("welcome to CRM api"))
	})

	if mcpHandler != nil {
		mux.Handle("/mcp", mcpHandler)
	}

	mux.Handle("POST /api/approvals/{id}/approve", auth.Middleware(tokenStore, approveHandler(pool, riverClient, cfg.smsQueue)))
	mux.Handle("POST /webhooks/sms/receipt", auth.Middleware(tokenStore, smsReceiptHandler(pool)))
	mux.Handle("POST /api/sms/reconcile-unknown", auth.Middleware(tokenStore, reconcileUnknownHandler(pool, smsSender)))

	registerSwaggerRoutes(mux)

	return mux
}

type approveResponse struct {
	ApprovalID   string `json:"approval_id"`
	MessageID    string `json:"message_id"`
	BoundVersion int32  `json:"bound_version"`
	RiverJobID   int64  `json:"river_job_id,omitempty"`
	State        string `json:"state"`
}

func approveHandler(pool *pgxpool.Pool, riverClient *river.Client[pgx.Tx], smsQueue string) http.Handler {
	queries := sqlc.New()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if p.Role != "lawyer" && p.Role != "admin" {
			http.Error(w, "forbidden: approver role required", http.StatusForbidden)
			return
		}

		approvalID, err := uuid.Parse(strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			http.Error(w, "invalid approval id", http.StatusBadRequest)
			return
		}

		resp, err := db.RunInTxWithResult(r.Context(), pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (approveResponse, error) {
			approval, err := queries.ApproveBoundApproval(ctx, tx, sqlc.ApproveBoundApprovalParams{
				ID:       approvalID,
				Approver: pgtype.Text{String: p.Actor, Valid: true},
			})
			if err != nil {
				return approveResponse{}, fmt.Errorf("approve bound record: %w", err)
			}

			msg, err := queries.MarkMessageApproved(ctx, tx, sqlc.MarkMessageApprovedParams{
				ID:           approval.MessageID,
				DraftVersion: approval.BoundVersion,
			})
			if err != nil {
				return approveResponse{}, fmt.Errorf("mark message approved at bound version: %w", err)
			}

			var jobID int64
			if msg.Channel == "sms" && riverClient != nil {
				res, err := riverClient.InsertTx(ctx, tx, outbox.SendSMSArgs{
					FirmID:       p.FirmID,
					MessageID:    msg.ID,
					ApprovalID:   approval.ID,
					DraftVersion: msg.DraftVersion,
				}, &river.InsertOpts{Queue: smsQueue})
				if err != nil {
					return approveResponse{}, fmt.Errorf("enqueue river sms job: %w", err)
				}
				jobID = res.Job.ID
			}

			meta, _ := json.Marshal(map[string]any{
				"message_id":   msg.ID.String(),
				"river_job_id": jobID,
			})
			if _, err := queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
				FirmID:     p.FirmID,
				Actor:      p.Actor,
				EntityType: "approval",
				RecordID:   approval.ID,
				Action:     "approval_granted",
				VersionKey: pgtype.Text{String: fmt.Sprintf("v%d", approval.BoundVersion), Valid: true},
				Metadata:   meta,
			}); err != nil {
				return approveResponse{}, err
			}

			return approveResponse{
				ApprovalID:   approval.ID.String(),
				MessageID:    msg.ID.String(),
				BoundVersion: approval.BoundVersion,
				RiverJobID:   jobID,
				State:        approval.State,
			}, nil
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, "approval not found or no longer pending", http.StatusConflict)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		writeJSON(w, http.StatusOK, resp)
	})
}

func smsReceiptHandler(pool *pgxpool.Pool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var body struct {
			ProviderMessageID string `json:"provider_message_id"`
			Status            string `json:"status"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(body.ProviderMessageID) == "" || strings.TrimSpace(body.Status) == "" {
			http.Error(w, "provider_message_id and status are required", http.StatusBadRequest)
			return
		}

		msg, err := outbox.ReconcileReceipt(r.Context(), pool, p.FirmID, body.ProviderMessageID, body.Status, p.Actor)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"message_id":          msg.ID.String(),
			"provider_message_id": msg.ProviderMessageID.String,
			"state":               msg.State,
		})
	})
}

func reconcileUnknownHandler(pool *pgxpool.Pool, sender sms.Sender) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		resolved, err := outbox.ReconcileUnknownMessages(r.Context(), pool, p.FirmID, sender, p.Actor)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"resolved_count": resolved})
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
