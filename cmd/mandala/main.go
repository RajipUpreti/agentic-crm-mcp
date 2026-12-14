package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	dbassets "github.com/mandala-crm/mandala/db"
	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/httpapi"
	"github.com/mandala-crm/mandala/internal/mcpserver"
	"github.com/mandala-crm/mandala/internal/obs"
	"github.com/mandala-crm/mandala/internal/outbox"
	"github.com/mandala-crm/mandala/internal/seed"
	"github.com/mandala-crm/mandala/internal/sms"
	"github.com/mandala-crm/mandala/internal/workspace"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(os.Getenv("LOG_LEVEL")),
	}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if len(os.Args) < 2 {
		logger.Error("missing subcommand", "usage", "mandala <serve|migrate|seed>")
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "migrate":
		err = runMigrate(ctx, logger)
	case "seed":
		err = runSeed(ctx, logger)
	case "serve":
		err = runServe(ctx, logger)
	default:
		err = fmt.Errorf("unknown subcommand %q (expected serve, migrate, or seed)", os.Args[1])
	}

	if err != nil {
		logger.Error("command failed", "subcommand", os.Args[1], "error", err)
		os.Exit(1)
	}
}

func runMigrate(ctx context.Context, logger *slog.Logger) error {
	dsn := os.Getenv("MIGRATION_DATABASE_URL")
	if dsn == "" {
		return errors.New("MIGRATION_DATABASE_URL must be set")
	}

	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open migration db: %w", err)
	}
	defer sqlDB.Close()

	if err := sqlDB.PingContext(ctx); err != nil {
		return fmt.Errorf("ping migration db: %w", err)
	}

	goose.SetBaseFS(dbassets.MigrationsFS)
	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("set goose dialect: %w", err)
	}

	if err := goose.UpContext(ctx, sqlDB, "migrations"); err != nil {
		return fmt.Errorf("run goose migrations: %w", err)
	}

	logger.Info("database migrations complete")
	return nil
}

func runSeed(ctx context.Context, logger *slog.Logger) error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL must be set")
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("create pgx pool: %w", err)
	}
	defer pool.Close()

	if err := verifyRuntimeRole(ctx, pool); err != nil {
		return err
	}
	if err := seed.ApplySynthetic(ctx, pool); err != nil {
		return fmt.Errorf("seed synthetic data: %w", err)
	}

	logger.Info("synthetic phase 1 seed complete")
	return nil
}

func runServe(ctx context.Context, logger *slog.Logger) error {
	secretKey := os.Getenv("CLERK_SECRET_KEY")
	if strings.TrimSpace(secretKey) == "" {
		return errors.New("CLERK_SECRET_KEY must be set")
	}
	allowedOrigin := os.Getenv("ALLOWED_ORIGIN")
	corsMiddleware, err := httpapi.NewCORSMiddleware(allowedOrigin)
	if err != nil {
		return fmt.Errorf("init CORS: %w", err)
	}

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL must be set")
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("create pgx pool: %w", err)
	}
	defer pool.Close()

	if err := verifyRuntimeRole(ctx, pool); err != nil {
		return err
	}

	userAuth, err := auth.NewClerkMiddleware(secretKey, allowedOrigin, db.NewClerkProvisioner(pool))
	if err != nil {
		return fmt.Errorf("init Clerk auth: %w", err)
	}

	tokenStore, err := seed.LoadTokenStoreFromEnv()
	if err != nil {
		return fmt.Errorf("load token store: %w", err)
	}

	smsSender, err := sms.NewSenderFromEnv()
	if err != nil {
		return fmt.Errorf("init sms sender: %w", err)
	}

	metrics := obs.NewMetrics(pool)
	otelShutdown, tracer, err := obs.InitTelemetry(ctx, obs.TelemetryConfigFromEnv())
	if err != nil {
		return fmt.Errorf("init telemetry: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if sErr := otelShutdown(shutdownCtx); sErr != nil {
			logger.Warn("telemetry shutdown failed", "error", sErr)
		}
	}()

	workers := river.NewWorkers()
	river.AddWorker(workers, outbox.NewSendSMSWorkerWithMetrics(pool, smsSender, logger, metrics))

	riverClient, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: 10},
		},
		Workers: workers,
	})
	if err != nil {
		return fmt.Errorf("create river client: %w", err)
	}
	if err := riverClient.Start(ctx); err != nil {
		return fmt.Errorf("start river client: %w", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = riverClient.Stop(stopCtx)
	}()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	mcpHandler := mcpserver.NewHTTPHandlerWithWorkspaceUnprotected(pool, &mcp.StreamableHTTPOptions{
		Logger:    logger,
		Stateless: true,
	}, metrics, logger, workspace.NewClient(workspace.ConfigFromEnv()))
	handler := httpapi.NewMux(pool, tokenStore, riverClient, smsSender, mcpHandler,
		httpapi.WithObservability(metrics, logger),
		httpapi.WithTracer(tracer),
		httpapi.WithUserAuthMiddleware(userAuth),
		httpapi.WithClerkWebhookSigningSecret(os.Getenv("CLERK_WEBHOOK_SIGNING_SECRET")),
	)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           corsMiddleware(handler),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "addr", srv.Addr, "sms_provider", smsSender.Name())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		logger.Info("shutdown signal received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func verifyRuntimeRole(ctx context.Context, pool *pgxpool.Pool) error {
	var roleName string
	var isSuper, bypassRLS bool
	err := pool.QueryRow(ctx, `
		SELECT rolname, rolsuper, rolbypassrls
		FROM pg_roles
		WHERE rolname = current_user
	`).Scan(&roleName, &isSuper, &bypassRLS)
	if err != nil {
		return fmt.Errorf("verify runtime role: %w", err)
	}
	if isSuper || bypassRLS {
		return fmt.Errorf("runtime role %q must not have SUPERUSER or BYPASSRLS privileges", roleName)
	}
	return nil
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
