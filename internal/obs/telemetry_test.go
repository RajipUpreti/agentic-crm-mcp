package obs

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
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
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
}

func TestInitTelemetry_OTLPHTTPExportOnShutdown(t *testing.T) {
	var received atomic.Int32
	var receivedHeader atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		received.Add(1)
		receivedHeader.Store(r.Header.Get("Authorization") == "Bearer test-token")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	shutdown, tracer, err := InitTelemetry(context.Background(), TelemetryConfig{
		OTLPEndpoint: srv.URL,
		OTLPProtocol: "http/protobuf",
		OTLPHeaders:  "Authorization=Bearer%20test-token",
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
	if !receivedHeader.Load() {
		t.Fatal("expected configured OTLP HTTP header")
	}
}

type testTraceExportServer struct {
	v1.UnimplementedTraceServiceServer
	received atomic.Int32
}

func (s *testTraceExportServer) Export(context.Context, *v1.ExportTraceServiceRequest) (*v1.ExportTraceServiceResponse, error) {
	s.received.Add(1)
	return &v1.ExportTraceServiceResponse{}, nil
}

func TestInitTelemetry_OTLPGRPCExportOnShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := grpc.NewServer()
	traceServer := &testTraceExportServer{}
	v1.RegisterTraceServiceServer(server, traceServer)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	shutdown, tracer, err := InitTelemetry(context.Background(), TelemetryConfig{
		OTLPEndpoint: "http://" + listener.Addr().String(),
		OTLPProtocol: "grpc",
		ServiceName:  "mandala-test",
		SamplerRatio: 1,
	})
	if err != nil {
		t.Fatalf("InitTelemetry with OTLP gRPC endpoint failed: %v", err)
	}
	_, span := tracer.Start(context.Background(), "test.grpc.span")
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if traceServer.received.Load() == 0 {
		t.Fatal("expected OTLP gRPC receiver to receive exported spans on shutdown")
	}
}
