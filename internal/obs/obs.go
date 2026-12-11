package obs

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/mandala-crm/mandala/internal/auth"
)

type requestIDKey struct{}

// WithRequestID returns a copy of ctx carrying requestID.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestIDFromContext extracts the request ID from ctx, or returns "".
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// NewRequestID generates a UUIDv7 identifier (falling back to UUIDv4 if unavailable).
func NewRequestID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}

// LoggerFromContext enriches base with request_id and authenticated firm_id when present.
func LoggerFromContext(ctx context.Context, base *slog.Logger) *slog.Logger {
	if base == nil {
		base = slog.Default()
	}
	var attrs []any
	if reqID := RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, "request_id", reqID)
	}
	if p, ok := auth.FromContext(ctx); ok {
		attrs = append(attrs, "firm_id", p.FirmID.String())
	}
	if len(attrs) == 0 {
		return base
	}
	return base.With(attrs...)
}

// PgErrorAttrs extracts safe PostgreSQL error metadata (code and constraint) without query parameters.
func PgErrorAttrs(err error) []any {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return nil
	}
	attrs := []any{"pg_code", pgErr.Code}
	if pgErr.ConstraintName != "" {
		attrs = append(attrs, "pg_constraint", pgErr.ConstraintName)
	}
	if pgErr.ColumnName != "" {
		attrs = append(attrs, "pg_column", pgErr.ColumnName)
	}
	return attrs
}

// Metrics holds Prometheus metrics bound to an isolated *prometheus.Registry.
type Metrics struct {
	registry *prometheus.Registry

	HTTPRequestsTotal          *prometheus.CounterVec
	HTTPRequestDurationSeconds *prometheus.HistogramVec

	MCPToolCallsTotal      *prometheus.CounterVec
	MCPToolDurationSeconds *prometheus.HistogramVec

	SMSDispatchesTotal         *prometheus.CounterVec
	SMSDispatchDurationSeconds *prometheus.HistogramVec
	SMSReceiptsTotal           *prometheus.CounterVec
	SMSUnknownReconciledTotal  prometheus.Counter

	CheckinsTotal *prometheus.CounterVec

	ImportBatchesTotal         *prometheus.CounterVec
	ImportBatchDurationSeconds *prometheus.HistogramVec
	ImportRecordsTotal         *prometheus.CounterVec
}

// NewMetrics creates a Metrics instance with its own isolated Prometheus registry.
// If pool is non-nil, a pgxpool.Stat() collector is registered.
func NewMetrics(pool *pgxpool.Pool) *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		registry: reg,
		HTTPRequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mandala_http_requests_total",
			Help: "Total HTTP requests processed, partitioned by method, route pattern, and status code.",
		}, []string{"method", "route", "status"}),
		HTTPRequestDurationSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "mandala_http_request_duration_seconds",
			Help:    "HTTP request latency in seconds.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method", "route", "status"}),
		MCPToolCallsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mandala_mcp_tool_calls_total",
			Help: "Total MCP tool calls, partitioned by tool_name and outcome.",
		}, []string{"tool_name", "outcome"}),
		MCPToolDurationSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "mandala_mcp_tool_duration_seconds",
			Help:    "MCP tool execution latency in seconds.",
			Buckets: prometheus.DefBuckets,
		}, []string{"tool_name", "outcome"}),
		SMSDispatchesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mandala_sms_dispatches_total",
			Help: "Total outbound SMS dispatch attempts, partitioned by provider and result_state.",
		}, []string{"provider", "result_state"}),
		SMSDispatchDurationSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "mandala_sms_dispatch_duration_seconds",
			Help:    "Outbound SMS dispatch latency in seconds.",
			Buckets: prometheus.DefBuckets,
		}, []string{"provider", "result_state"}),
		SMSReceiptsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mandala_sms_receipts_total",
			Help: "Total SMS delivery receipts processed, partitioned by status and reconciled_state.",
		}, []string{"status", "reconciled_state"}),
		SMSUnknownReconciledTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "mandala_sms_unknown_reconciled_total",
			Help: "Total unknown-state SMS messages reconciled with the provider.",
		}),
		CheckinsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mandala_checkins_total",
			Help: "Total client check-in operations, partitioned by mode and outcome.",
		}, []string{"mode", "outcome"}),
		ImportBatchesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mandala_import_batches_total",
			Help: "Completed import batches, partitioned by source system and dry-run mode.",
		}, []string{"source_system", "dry_run"}),
		ImportBatchDurationSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "mandala_import_batch_duration_seconds",
			Help:    "Import batch processing duration in seconds.",
			Buckets: prometheus.DefBuckets,
		}, []string{"source_system", "dry_run"}),
		ImportRecordsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mandala_import_records_total",
			Help: "Import records processed, partitioned by source system and outcome.",
		}, []string{"source_system", "outcome"}),
	}

	reg.MustRegister(
		m.HTTPRequestsTotal,
		m.HTTPRequestDurationSeconds,
		m.MCPToolCallsTotal,
		m.MCPToolDurationSeconds,
		m.SMSDispatchesTotal,
		m.SMSDispatchDurationSeconds,
		m.SMSReceiptsTotal,
		m.SMSUnknownReconciledTotal,
		m.CheckinsTotal,
		m.ImportBatchesTotal,
		m.ImportBatchDurationSeconds,
		m.ImportRecordsTotal,
	)

	if pool != nil {
		reg.MustRegister(newPgxPoolCollector(pool))
	}

	return m
}

// Registry returns the isolated Prometheus registry.
func (m *Metrics) Registry() *prometheus.Registry {
	return m.registry
}

// Handler returns an http.Handler serving Prometheus metrics from the isolated registry.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{Registry: m.registry})
}

type pgxPoolCollector struct {
	pool          *pgxpool.Pool
	acquiredConns *prometheus.Desc
	idleConns     *prometheus.Desc
	totalConns    *prometheus.Desc
	maxConns      *prometheus.Desc
	emptyAcquires *prometheus.Desc
}

func newPgxPoolCollector(pool *pgxpool.Pool) *pgxPoolCollector {
	return &pgxPoolCollector{
		pool: pool,
		acquiredConns: prometheus.NewDesc(
			"mandala_pgxpool_acquired_conns",
			"Number of currently acquired connections in the pgxpool.",
			nil, nil,
		),
		idleConns: prometheus.NewDesc(
			"mandala_pgxpool_idle_conns",
			"Number of currently idle connections in the pgxpool.",
			nil, nil,
		),
		totalConns: prometheus.NewDesc(
			"mandala_pgxpool_total_conns",
			"Total number of connections currently in the pgxpool.",
			nil, nil,
		),
		maxConns: prometheus.NewDesc(
			"mandala_pgxpool_max_conns",
			"Maximum number of connections configured for the pgxpool.",
			nil, nil,
		),
		emptyAcquires: prometheus.NewDesc(
			"mandala_pgxpool_empty_acquire_count_total",
			"Cumulative count of acquires that waited because the pool was empty.",
			nil, nil,
		),
	}
}

func (c *pgxPoolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.acquiredConns
	ch <- c.idleConns
	ch <- c.totalConns
	ch <- c.maxConns
	ch <- c.emptyAcquires
}

func (c *pgxPoolCollector) Collect(ch chan<- prometheus.Metric) {
	stat := c.pool.Stat()
	ch <- prometheus.MustNewConstMetric(c.acquiredConns, prometheus.GaugeValue, float64(stat.AcquiredConns()))
	ch <- prometheus.MustNewConstMetric(c.idleConns, prometheus.GaugeValue, float64(stat.IdleConns()))
	ch <- prometheus.MustNewConstMetric(c.totalConns, prometheus.GaugeValue, float64(stat.TotalConns()))
	ch <- prometheus.MustNewConstMetric(c.maxConns, prometheus.GaugeValue, float64(stat.MaxConns()))
	ch <- prometheus.MustNewConstMetric(c.emptyAcquires, prometheus.CounterValue, float64(stat.EmptyAcquireCount()))
}
