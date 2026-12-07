package obs

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestInitTelemetry_EmptyEndpointNoOp(t *testing.T) {
	shutdown, tracer, err := InitTelemetry(context.Background(), TelemetryConfig{
		ServiceName: "mandala-test",
	})
	if err != nil {
		t.Fatalf("InitTelemetry empty endpoint failed: %v", err)
	}
	_, span := tracer.Start(context.Background(), "noop.span")
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
}

func TestInitTelemetry_OTLPHTTPExportOnShutdown(t *testing.T) {
	var received atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		received.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	shutdown, tracer, err := InitTelemetry(context.Background(), TelemetryConfig{
		OTLPEndpoint: srv.URL,
		ServiceName:  "mandala-test",
		SamplerRatio: 1.0,
	})
	if err != nil {
		t.Fatalf("InitTelemetry with OTLP endpoint failed: %v", err)
	}

	_, span := tracer.Start(context.Background(), "test.span")
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if received.Load() == 0 {
		t.Fatal("expected OTLP HTTP receiver to receive exported spans on shutdown")
	}
}
