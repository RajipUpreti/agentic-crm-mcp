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
	"github.com/riverqueue/river"
	"go.opentelemetry.io/otel/trace"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
	"github.com/mandala-crm/mandala/internal/obs"
	"github.com/mandala-crm/mandala/internal/outbox"
	"github.com/mandala-crm/mandala/internal/sms"
)

// MuxOption customizes optional HTTP mux behavior.
type MuxOption func(*muxConfig)

type muxConfig struct {
	smsQueue                  string
	metrics                   *obs.Metrics
	logger                    *slog.Logger
	tracer                    trace.Tracer
	userAuth                  auth.MiddlewareFunc
	clerkWebhookSigningSecret string
}

// WithSMSQueue overrides the River queue used when enqueuing outbound SMS jobs.
func WithSMSQueue(queue string) MuxOption {
	return func(c *muxConfig) {
		c.smsQueue = queue
	}
}

// WithUserAuthMiddleware sets app-user authentication; NewMux denies requests when omitted.
func WithUserAuthMiddleware(middleware auth.MiddlewareFunc) MuxOption {
	return func(c *muxConfig) {
		c.userAuth = middleware
	}
}

// WithClerkWebhookSigningSecret configures Svix verification for Clerk webhooks.
func WithClerkWebhookSigningSecret(secret string) MuxOption {
	return func(c *muxConfig) {
		c.clerkWebhookSigningSecret = secret
	}
}

// NewMux registers API routes and fails closed on user routes without WithUserAuthMiddleware.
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
	if cfg.metrics == nil {
		cfg.metrics = obs.NewMetrics(pool)
	}
	if cfg.logger == nil {
		cfg.logger = slog.Default()
	}
	userAuth := cfg.userAuth
	if userAuth == nil {
		userAuth = func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			})
		}
	}
	serviceAuth := auth.TokenMiddleware(tokenStore)
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("welcome to CRM api"))
	})
	mux.Handle("GET /healthz", healthzHandler(pool))
	mux.Handle("GET /metrics", roleMiddleware(serviceAuth, cfg.metrics.Handler(), "metrics"))
	mux.Handle("POST /webhooks/clerk", clerkWebhookHandler(pool, cfg.clerkWebhookSigningSecret))
	if mcpHandler != nil {
		mux.Handle("/mcp", roleMiddleware(userAuth, mcpHandler, "staff", "lawyer", "admin", "consultant"))
	}

	mux.Handle("POST /api/approvals/{id}/approve", userAuth(approveHandler(pool, riverClient, cfg.smsQueue, cfg.logger)))
	// Internal relay only: require a system bearer principal. Do not expose this route to provider callbacks before signature verification exists.
	mux.Handle("POST /webhooks/sms/receipt", roleMiddleware(serviceAuth, smsReceiptHandler(pool, cfg.metrics, cfg.logger), "system"))
	mux.Handle("POST /api/sms/reconcile-unknown", roleMiddleware(userAuth, reconcileUnknownHandler(pool, smsSender, cfg.metrics, cfg.logger), "staff", "lawyer", "admin", "consultant"))
	mux.Handle("POST /api/contacts", roleMiddleware(userAuth, createContactHandler(pool, cfg.logger), "staff", "lawyer", "admin", "consultant"))
	mux.Handle("GET /api/contacts", roleMiddleware(userAuth, searchContactsHandler(pool, cfg.logger), "staff", "lawyer", "admin", "consultant"))
	mux.Handle("POST /api/imports/agentcis/contacts", userAuth(agentcisImportHandler(pool, cfg.metrics, cfg.logger, cfg.tracer)))
	mux.Handle("POST /api/checkins", userAuth(createCheckinHandler(pool, cfg.metrics, cfg.logger)))
	mux.Handle("GET /api/checkins", roleMiddleware(userAuth, listCheckinsHandler(pool, cfg.logger), "staff", "lawyer", "admin", "consultant"))
	mux.Handle("POST /api/checkins/{id}/state", roleMiddleware(userAuth, transitionCheckinStateHandler(pool, cfg.metrics, cfg.logger), "staff", "lawyer", "admin", "consultant"))
	registerSwaggerRoutes(mux)

	return observabilityMiddleware(cfg.metrics, cfg.logger, cfg.tracer, mux)
}

func roleMiddleware(middleware auth.MiddlewareFunc, next http.Handler, roles ...string) http.Handler {
	allowed := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		allowed[role] = struct{}{}
	}
	return middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if _, ok := allowed[p.Role]; !ok {
			http.Error(w, "forbidden: role not authorized", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	}))
}

type approveResponse struct {
	ApprovalID   string `json:"approval_id"`
	MessageID    string `json:"message_id"`
	BoundVersion int32  `json:"bound_version"`
	RiverJobID   int64  `json:"river_job_id,omitempty"`
	State        string `json:"state"`
}

func approveHandler(pool *pgxpool.Pool, riverClient *river.Client[pgx.Tx], smsQueue string, logger *slog.Logger) http.Handler {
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
			attrs := append([]any{"firm_id", p.FirmID.String(), "approval_id", approvalID.String()}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(r.Context(), logger).Error("approve outbound action failed", attrs...)
			http.Error(w, "failed to approve outbound action", http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, resp)
	})
}

func smsReceiptHandler(pool *pgxpool.Pool, metrics *obs.Metrics, logger *slog.Logger) http.Handler {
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

		msg, err := outbox.ReconcileReceiptWithObs(r.Context(), pool, p.FirmID, body.ProviderMessageID, body.Status, p.Actor, metrics, logger)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, "SMS message not found", http.StatusNotFound)
				return
			}
			attrs := append([]any{"firm_id", p.FirmID.String(), "provider_message_id", body.ProviderMessageID}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(r.Context(), logger).Warn("SMS receipt reconciliation failed", attrs...)
			http.Error(w, "failed to reconcile SMS receipt", http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"message_id":          msg.ID.String(),
			"provider_message_id": msg.ProviderMessageID.String,
			"state":               msg.State,
		})
	})
}

func reconcileUnknownHandler(pool *pgxpool.Pool, sender sms.Sender, metrics *obs.Metrics, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		resolved, err := outbox.ReconcileUnknownMessagesWithObs(r.Context(), pool, p.FirmID, sender, p.Actor, metrics, logger)
		if err != nil {
			attrs := append([]any{"firm_id", p.FirmID.String()}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(r.Context(), logger).Error("unknown SMS reconciliation failed", attrs...)
			http.Error(w, "failed to reconcile unknown SMS messages", http.StatusInternalServerError)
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

type createContactResponse struct {
	ContactID        string `json:"contact_id"`
	FirmID           string `json:"firm_id"`
	PreferredChannel string `json:"preferred_channel,omitempty"`
	IsSharedNumber   bool   `json:"is_shared_number"`
	CreatedAt        string `json:"created_at"`
}

func createContactHandler(pool *pgxpool.Pool, logger *slog.Logger) http.Handler {
	queries := sqlc.New()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var req CreateContactRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		mapped, err := mapContactFields(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		resp, err := db.RunInTxWithResult(r.Context(), pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) (createContactResponse, error) {
			contact, err := queries.CreateContact(ctx, tx, createContactParams(p.FirmID, mapped))
			if err != nil {
				return createContactResponse{}, fmt.Errorf("create contact: %w", err)
			}

			if _, err := queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
				FirmID:     p.FirmID,
				Actor:      p.Actor,
				EntityType: "contact",
				RecordID:   contact.ID,
				Action:     "contact_created",
				Metadata:   []byte("{}"),
			}); err != nil {
				return createContactResponse{}, fmt.Errorf("insert contact audit receipt: %w", err)
			}

			return createContactResponse{
				ContactID:        contact.ID.String(),
				FirmID:           contact.FirmID.String(),
				PreferredChannel: contact.PreferredChannel.String,
				IsSharedNumber:   contact.IsSharedNumber,
				CreatedAt:        contact.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
			}, nil
		})
		if err != nil {
			attrs := append([]any{"firm_id", p.FirmID.String()}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(r.Context(), logger).Error("create contact failed", attrs...)
			http.Error(w, "failed to create contact", http.StatusInternalServerError)
			return
		}

		obs.LoggerFromContext(r.Context(), logger).Info("contact created",
			"contact_id", resp.ContactID,
		)
		writeJSON(w, http.StatusCreated, resp)
	})
}
