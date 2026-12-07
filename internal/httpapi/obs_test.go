package httpapi

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/obs"
)

type flushableRecorder struct {
	*httptest.ResponseRecorder
	flushed bool
}

func (f *flushableRecorder) Flush() {
	f.flushed = true
	f.ResponseRecorder.Flush()
}

func TestObservability_RequestIDAndFlusher(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	metrics := obs.NewMetrics(nil)

	sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("wrapped ResponseWriter does not implement http.Flusher")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: ok\n\n"))
		flusher.Flush()
	})

	store := auth.NewTokenStore(map[string]auth.Principal{
		"staff-token": {
			FirmID: uuid.MustParse("01930000-0001-7000-8000-000000000001"),
			Actor:  "staff:test",
			Role:   "staff",
		},
	})
	mux := NewMux(nil, store, nil, nil, sseHandler, WithObservability(metrics, logger))

	// 1. Generated X-Request-Id when omitted.
	req1 := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", rec1.Code)
	}
	if rec1.Header().Get("X-Request-Id") == "" {
		t.Fatal("expected generated X-Request-Id response header")
	}

	// 2. Propagated X-Request-Id and preserved http.Flusher on /mcp.
	req2 := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req2.Header.Set("Authorization", "Bearer staff-token")
	req2.Header.Set("X-Request-Id", "req-custom-123")
	rec2 := &flushableRecorder{ResponseRecorder: httptest.NewRecorder()}
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /mcp status = %d, want 200", rec2.Code)
	}
	if got := rec2.Header().Get("X-Request-Id"); got != "req-custom-123" {
		t.Fatalf("X-Request-Id = %q, want req-custom-123", got)
	}
	if !rec2.flushed {
		t.Fatal("expected Flush() to propagate to underlying http.Flusher")
	}
}

func TestObservability_MetricsEndpointAndNoPIIInLogs(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	metrics := obs.NewMetrics(nil)

	firmID := uuid.MustParse("01930000-0001-7000-8000-000000000001")
	store := auth.NewTokenStore(map[string]auth.Principal{
		"test-token": {
			FirmID: firmID,
			Actor:  "lawyer@mandala.example",
			Role:   "lawyer",
		},
		"metrics-token": {
			FirmID: firmID,
			Actor:  "system:prometheus",
			Role:   "metrics",
		},
	})

	// Simulate MCP and SMS metric increments.
	metrics.MCPToolCallsTotal.WithLabelValues("prepare_callback_draft", "ok").Inc()
	metrics.SMSDispatchesTotal.WithLabelValues("synthetic", "sent").Inc()
	metrics.SMSReceiptsTotal.WithLabelValues("delivered", "delivered").Inc()
	metrics.SMSUnknownReconciledTotal.Add(1)
	metrics.ImportBatchesTotal.WithLabelValues("agentcis", "false").Inc()
	metrics.ImportBatchDurationSeconds.WithLabelValues("agentcis", "false").Observe(0.25)
	metrics.ImportRecordsTotal.WithLabelValues("agentcis", "created").Inc()

	// Simulate a request carrying sensitive fields in query/body that must never be logged.
	sensitivePhone := "+61412345678"
	sensitiveBody := "Secret client SMS body"
	mcpHandler := auth.Middleware(store, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		obs.LoggerFromContext(ctx, logger).Info("simulated contact callback",
			"contact_id", "01930000-0002-7000-8000-000000000002",
			"message_id", "01930000-0003-7000-8000-000000000003",
		)
		w.WriteHeader(http.StatusOK)
	}))

	mux := NewMux(nil, store, nil, nil, mcpHandler, WithObservability(metrics, logger))

	req := httptest.NewRequest(http.MethodPost, "/mcp?phone="+sensitivePhone, strings.NewReader(sensitiveBody))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("X-Request-Id", "req-pii-check")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp status = %d, want 200", rec.Code)
	}

	// Unauthenticated /metrics must be 401.
	unauthReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /metrics status = %d, want 401", unauthRec.Code)
	}

	// Authenticated /metrics must expose all custom metric families.
	authReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	authReq.Header.Set("Authorization", "Bearer metrics-token")
	authRec := httptest.NewRecorder()
	mux.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /metrics status = %d, want 200", authRec.Code)
	}
	body := authRec.Body.String()
	for _, metricName := range []string{
		"mandala_http_requests_total",
		"mandala_mcp_tool_calls_total",
		"mandala_sms_dispatches_total",
		"mandala_sms_receipts_total",
		"mandala_sms_unknown_reconciled_total",
		"mandala_import_batches_total",
		"mandala_import_batch_duration_seconds",
		"mandala_import_records_total",
	} {
		if !strings.Contains(body, metricName) {
			t.Fatalf("GET /metrics missing %q", metricName)
		}
	}
	for _, pii := range []string{sensitivePhone, sensitiveBody, "secret@example.test"} {
		if strings.Contains(body, pii) {
			t.Fatalf("metrics leaked PII %q", pii)
		}
	}

	restrictedReq := httptest.NewRequest(http.MethodGet, "/api/contacts", nil)
	restrictedReq.Header.Set("Authorization", "Bearer metrics-token")
	restrictedRec := httptest.NewRecorder()
	mux.ServeHTTP(restrictedRec, restrictedReq)
	if restrictedRec.Code != http.StatusForbidden {
		t.Fatalf("metrics principal GET /api/contacts status = %d, want 403", restrictedRec.Code)
	}

	logs := logBuf.String()
	if strings.Contains(logs, sensitivePhone) {
		t.Fatalf("logs leaked sensitive phone number %q", sensitivePhone)
	}
	if strings.Contains(logs, sensitiveBody) {
		t.Fatalf("logs leaked sensitive message body %q", sensitiveBody)
	}
	if !strings.Contains(logs, "req-pii-check") {
		t.Fatal("logs missing request_id")
	}
	if !strings.Contains(logs, firmID.String()) {
		t.Fatal("logs missing firm_id")
	}
}
