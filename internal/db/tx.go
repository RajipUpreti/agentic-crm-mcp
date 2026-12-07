package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ErrMissingFirmID is returned when a tenant-scoped transaction is requested with uuid.Nil.
var ErrMissingFirmID = errors.New("db: non-nil firmID is required for tenant-scoped transaction")

// RunInTx executes fn inside a read-write PostgreSQL transaction with app.current_firm set locally.
func RunInTx(ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return runInTx(ctx, pool, firmID, pgx.TxOptions{}, fn)
}

// RunInReadOnlyTx executes fn inside a read-only PostgreSQL transaction with app.current_firm set locally.
func RunInReadOnlyTx(ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return runInTx(ctx, pool, firmID, pgx.TxOptions{AccessMode: pgx.ReadOnly}, fn)
}

// RunInTxWithResult executes fn inside a read-write PostgreSQL transaction with app.current_firm set locally
// and returns the typed result produced by fn.
func RunInTxWithResult[T any](ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID, fn func(ctx context.Context, tx pgx.Tx) (T, error)) (T, error) {
	var zero T
	var result T
	err := runInTx(ctx, pool, firmID, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
		var innerErr error
		result, innerErr = fn(ctx, tx)
		return innerErr
	})
	if err != nil {
		return zero, err
	}
	return result, nil
}

func runInTx(ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID, opts pgx.TxOptions, fn func(ctx context.Context, tx pgx.Tx) error) (err error) {
	ctx, span := otel.Tracer("mandala-crm").Start(ctx, "db.tx",
		trace.WithAttributes(attribute.String("firm_id", firmID.String())),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "db transaction failed")
		}
		span.End()
	}()

	if pool == nil {
		return errors.New("db: pool is nil")
	}
	if firmID == uuid.Nil {
		return ErrMissingFirmID
	}

	tx, err := pool.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("db: begin tx: %w", err)
	}
	defer func() {
		// Best-effort rollback on error or panic; pgx.ErrTxClosed is expected after Commit.
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			_ = rbErr
		}
	}()

	// is_local = true scopes the GUC strictly to this transaction so pooled connections never leak tenant state.
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_firm', $1, true)", firmID.String()); err != nil {
		return fmt.Errorf("db: set app.current_firm: %w", err)
	}

	if err := fn(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("db: commit tx: %w", err)
	}
	return nil
}
