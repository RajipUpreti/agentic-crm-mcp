package outbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
	"github.com/mandala-crm/mandala/internal/obs"
	"github.com/mandala-crm/mandala/internal/sms"
)

// SendSMSArgs carries only record IDs and version key into River (never raw SMS bodies or client notes).
type SendSMSArgs struct {
	FirmID       uuid.UUID `json:"firm_id"`
	MessageID    uuid.UUID `json:"message_id"`
	ApprovalID   uuid.UUID `json:"approval_id"`
	DraftVersion int32     `json:"draft_version"`
}

func (SendSMSArgs) Kind() string { return "sms_send" }

// SendSMSWorker dispatches approved SMS messages and records operational receipts.
type SendSMSWorker struct {
	river.WorkerDefaults[SendSMSArgs]
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	sender  sms.Sender
	logger  *slog.Logger
	metrics *obs.Metrics
}

// NewSendSMSWorker constructs a SendSMSWorker.
func NewSendSMSWorker(pool *pgxpool.Pool, sender sms.Sender, logger *slog.Logger) *SendSMSWorker {
	return NewSendSMSWorkerWithMetrics(pool, sender, logger, nil)
}

// NewSendSMSWorkerWithMetrics constructs a SendSMSWorker with Prometheus metrics.
func NewSendSMSWorkerWithMetrics(pool *pgxpool.Pool, sender sms.Sender, logger *slog.Logger, metrics *obs.Metrics) *SendSMSWorker {
	if logger == nil {
		logger = slog.Default()
	}
	return &SendSMSWorker{
		pool:    pool,
		queries: sqlc.New(),
		sender:  sender,
		logger:  logger,
		metrics: metrics,
	}
}

type preparedDispatch struct {
	skip     bool
	outbound sms.OutboundSMS
}

func (w *SendSMSWorker) Work(ctx context.Context, job *river.Job[SendSMSArgs]) error {
	args := job.Args
	versionKey := fmt.Sprintf("v%d", args.DraftVersion)
	ctx, span := otel.Tracer("mandala-crm").Start(ctx, "sms.dispatch",
		trace.WithAttributes(
			attribute.String("firm_id", args.FirmID.String()),
			attribute.String("message_id", args.MessageID.String()),
			attribute.String("approval_id", args.ApprovalID.String()),
			attribute.Int64("river_job_id", job.ID),
			attribute.String("provider", w.sender.Name()),
		),
	)
	defer span.End()

	prep, err := db.RunInTxWithResult(ctx, w.pool, args.FirmID, func(ctx context.Context, tx pgx.Tx) (preparedDispatch, error) {
		msg, err := w.queries.GetMessageByID(ctx, tx, args.MessageID)
		if err != nil {
			return preparedDispatch{}, fmt.Errorf("load message: %w", err)
		}
		if msg.State == sms.StateSent || msg.State == sms.StateDelivered {
			return preparedDispatch{skip: true}, nil
		}

		approval, err := w.queries.GetApprovalByID(ctx, tx, args.ApprovalID)
		if err != nil {
			return preparedDispatch{}, fmt.Errorf("load approval: %w", err)
		}

		if err := verifyBoundApproval(msg, approval, args.DraftVersion); err != nil {
			_, _ = w.queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
				FirmID:     args.FirmID,
				Actor:      "system:outbox_worker",
				EntityType: "message",
				RecordID:   msg.ID,
				Action:     "sms_dispatch_blocked",
				VersionKey: pgtype.Text{String: versionKey, Valid: true},
				Metadata:   mustJSON(map[string]any{"reason": err.Error()}),
			})
			return preparedDispatch{skip: true}, nil
		}

		if msg.State == "approved" {
			if _, err := w.queries.MarkMessageQueued(ctx, tx, sqlc.MarkMessageQueuedParams{
				ID:           msg.ID,
				DraftVersion: args.DraftVersion,
			}); err != nil {
				return preparedDispatch{}, fmt.Errorf("mark message queued: %w", err)
			}
		}

		return preparedDispatch{
			outbound: sms.OutboundSMS{
				FirmID:         args.FirmID,
				MessageID:      msg.ID,
				DraftVersion:   msg.DraftVersion,
				RecipientName:  msg.RecipientName,
				RecipientPhone: msg.RecipientAddress,
				Body:           msg.Body,
				IdempotencyKey: fmt.Sprintf("%s-v%d", msg.ID.String(), msg.DraftVersion),
			},
		}, nil
	})
	if err != nil {
		span.SetStatus(codes.Error, "sms dispatch preparation failed")
		attrs := []any{
			"firm_id", args.FirmID.String(),
			"message_id", args.MessageID.String(),
			"approval_id", args.ApprovalID.String(),
			"river_job_id", job.ID,
			"version_key", versionKey,
		}
		attrs = append(attrs, obs.PgErrorAttrs(err)...)
		w.logger.Error("sms dispatch preparation failed", attrs...)
		return err
	}
	if prep.skip {
		return nil
	}

	start := time.Now()
	res, sendErr := w.sender.Send(ctx, prep.outbound)
	duration := time.Since(start)
	res.State = sms.NormalizeReceiptStatus(res.State)
	if sendErr != nil && res.State == sms.StateUnknown {
		res.State = sms.StateUnknown
		res.ErrorCode = "sender_error"
	}
	span.SetAttributes(attribute.String("state", res.State))

	if w.metrics != nil {
		w.metrics.SMSDispatchesTotal.WithLabelValues(w.sender.Name(), res.State).Inc()
		w.metrics.SMSDispatchDurationSeconds.WithLabelValues(w.sender.Name(), res.State).Observe(duration.Seconds())
	}

	// Never log raw SMS body or phone number; log only record IDs and version keys.
	w.logger.Info("sms dispatch attempted",
		"firm_id", args.FirmID.String(),
		"message_id", args.MessageID.String(),
		"approval_id", args.ApprovalID.String(),
		"river_job_id", job.ID,
		"version_key", versionKey,
		"provider", w.sender.Name(),
		"state", res.State,
		"provider_message_id", res.ProviderMessageID,
		"duration_ms", duration.Milliseconds(),
	)

	return db.RunInTx(ctx, w.pool, args.FirmID, func(ctx context.Context, tx pgx.Tx) error {
		var provID pgtype.Text
		if res.ProviderMessageID != "" {
			provID = pgtype.Text{String: res.ProviderMessageID, Valid: true}
		}
		if _, err := w.queries.MarkMessageDispatchResult(ctx, tx, sqlc.MarkMessageDispatchResultParams{
			ID:                args.MessageID,
			State:             res.State,
			ProviderMessageID: provID,
		}); err != nil {
			return fmt.Errorf("update message dispatch result: %w", err)
		}

		if res.State == sms.StateSent || res.State == sms.StateDelivered {
			if _, err := w.queries.ConsumeApproval(ctx, tx, args.ApprovalID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("consume approval: %w", err)
			}
		}

		_, err := w.queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
			FirmID:     args.FirmID,
			Actor:      "system:outbox_worker",
			EntityType: "message",
			RecordID:   args.MessageID,
			Action:     "sms_dispatch_" + res.State,
			VersionKey: pgtype.Text{String: versionKey, Valid: true},
			Metadata: mustJSON(map[string]any{
				"provider":            w.sender.Name(),
				"provider_message_id": res.ProviderMessageID,
				"error_code":          res.ErrorCode,
			}),
		})
		return err
	})
}

// ReconcileReceipt updates message delivery state from a provider callback or status poll.
func ReconcileReceipt(ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID, providerMessageID, rawStatus, actor string) (sqlc.Message, error) {
	return ReconcileReceiptWithObs(ctx, pool, firmID, providerMessageID, rawStatus, actor, nil, nil)
}

// ReconcileReceiptWithObs updates message delivery state and records observability metrics/logs.
func ReconcileReceiptWithObs(ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID, providerMessageID, rawStatus, actor string, metrics *obs.Metrics, logger *slog.Logger) (sqlc.Message, error) {
	queries := sqlc.New()
	normalized := sms.NormalizeReceiptStatus(rawStatus)
	log := obs.LoggerFromContext(ctx, logger)
	ctx, span := otel.Tracer("mandala-crm").Start(ctx, "sms.receipt.reconcile",
		trace.WithAttributes(
			attribute.String("firm_id", firmID.String()),
			attribute.String("provider_message_id", providerMessageID),
			attribute.String("state", normalized),
		),
	)
	defer span.End()

	msg, err := db.RunInTxWithResult(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) (sqlc.Message, error) {
		msg, err := queries.GetMessageByProviderID(ctx, tx, pgtype.Text{String: providerMessageID, Valid: true})
		if err != nil {
			return sqlc.Message{}, fmt.Errorf("lookup message by provider id: %w", err)
		}

		updated, err := queries.MarkMessageDispatchResult(ctx, tx, sqlc.MarkMessageDispatchResultParams{
			ID:                msg.ID,
			State:             normalized,
			ProviderMessageID: pgtype.Text{String: providerMessageID, Valid: true},
		})
		if err != nil {
			return sqlc.Message{}, fmt.Errorf("update message state from receipt: %w", err)
		}

		if _, err := queries.InsertAuditReceipt(ctx, tx, sqlc.InsertAuditReceiptParams{
			FirmID:     firmID,
			Actor:      actor,
			EntityType: "message",
			RecordID:   msg.ID,
			Action:     "sms_receipt_" + normalized,
			VersionKey: pgtype.Text{String: fmt.Sprintf("v%d", msg.DraftVersion), Valid: true},
			Metadata: mustJSON(map[string]any{
				"provider_message_id": providerMessageID,
				"status":              normalized,
			}),
		}); err != nil {
			return sqlc.Message{}, err
		}
		return updated, nil
	})
	if err != nil {
		span.SetStatus(codes.Error, "sms receipt reconciliation failed")
		attrs := []any{
			"firm_id", firmID.String(),
			"provider_message_id", providerMessageID,
			"state", normalized,
		}
		attrs = append(attrs, obs.PgErrorAttrs(err)...)
		log.Warn("sms receipt reconciliation failed", attrs...)
		return sqlc.Message{}, err
	}

	if metrics != nil {
		metrics.SMSReceiptsTotal.WithLabelValues(normalized, normalized).Inc()
	}
	span.SetAttributes(attribute.String("message_id", msg.ID.String()))
	log.Info("sms receipt reconciled",
		"firm_id", firmID.String(),
		"message_id", msg.ID.String(),
		"provider_message_id", providerMessageID,
		"state", normalized,
	)
	return msg, nil
}

// ReconcileUnknownMessages polls the SMS sender for any messages stuck in state='unknown'.
func ReconcileUnknownMessages(ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID, sender sms.Sender, actor string) (int, error) {
	return ReconcileUnknownMessagesWithObs(ctx, pool, firmID, sender, actor, nil, nil)
}

// ReconcileUnknownMessagesWithObs polls the SMS sender for unknown messages and records observability metrics/logs.
func ReconcileUnknownMessagesWithObs(ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID, sender sms.Sender, actor string, metrics *obs.Metrics, logger *slog.Logger) (int, error) {
	queries := sqlc.New()
	log := obs.LoggerFromContext(ctx, logger)
	ctx, span := otel.Tracer("mandala-crm").Start(ctx, "sms.unknown.reconcile",
		trace.WithAttributes(attribute.String("firm_id", firmID.String())),
	)
	defer span.End()
	var msgs []sqlc.Message
	if err := db.RunInReadOnlyTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		msgs, err = queries.ListUnknownMessages(ctx, tx, 50)
		return err
	}); err != nil {
		attrs := []any{"firm_id", firmID.String()}
		attrs = append(attrs, obs.PgErrorAttrs(err)...)
		log.Error("list unknown sms messages failed", attrs...)
		return 0, err
	}

	resolved := 0
	for _, msg := range msgs {
		if !msg.ProviderMessageID.Valid || msg.ProviderMessageID.String == "" {
			continue
		}
		status, qErr := sender.QueryStatus(ctx, msg.ProviderMessageID.String)
		if qErr != nil || status == sms.StateUnknown {
			continue
		}
		if _, err := ReconcileReceiptWithObs(ctx, pool, firmID, msg.ProviderMessageID.String, status, actor, metrics, logger); err != nil {
			return resolved, err
		}
		resolved++
	}
	if resolved > 0 && metrics != nil {
		metrics.SMSUnknownReconciledTotal.Add(float64(resolved))
	}
	log.Info("sms unknown reconciliation complete",
		"firm_id", firmID.String(),
		"resolved_count", resolved,
	)
	return resolved, nil
}

func verifyBoundApproval(msg sqlc.Message, approval sqlc.Approval, expectedVersion int32) error {
	if approval.State != "approved" {
		return fmt.Errorf("approval state is %q, expected approved", approval.State)
	}
	if approval.MessageID != msg.ID {
		return errors.New("approval message_id mismatch")
	}
	if msg.DraftVersion != expectedVersion || approval.BoundVersion != msg.DraftVersion {
		return fmt.Errorf("draft version mismatch: msg=%d approval=%d job=%d", msg.DraftVersion, approval.BoundVersion, expectedVersion)
	}
	if approval.BoundChannel != msg.Channel || msg.Channel != "sms" {
		return errors.New("channel binding mismatch")
	}
	if approval.BoundRecipientName != msg.RecipientName || approval.BoundRecipientAddress != msg.RecipientAddress {
		return errors.New("recipient binding mismatch")
	}
	sum := sha256.Sum256([]byte(msg.Body))
	if hex.EncodeToString(sum[:]) != approval.BoundBodySha256 || msg.Body != approval.BoundBody {
		return errors.New("message body hash mismatch")
	}
	return nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
