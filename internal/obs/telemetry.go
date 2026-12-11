package obs

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// TelemetryConfig configures OpenTelemetry tracing.
type TelemetryConfig struct {
	OTLPEndpoint   string
	OTLPProtocol   string
	OTLPHeaders    string
	ServiceName    string
	ServiceVersion string
	SamplerRatio   float64
}

// TelemetryConfigFromEnv builds TelemetryConfig from standard OTEL_* environment variables.
func TelemetryConfigFromEnv() TelemetryConfig {
	ratio := 1.0
	if raw := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_RATIO")); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil {
			ratio = parsed
		}
	}
	if ratio < 0 {
		ratio = 0
	} else if ratio > 1 {
		ratio = 1
	}

	serviceName := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	if serviceName == "" {
		serviceName = "mandala-crm"
	}

	protocol := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))
	if protocol == "" {
		protocol = "http/protobuf"
	}

	return TelemetryConfig{
		OTLPEndpoint:   strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")),
		OTLPProtocol:   protocol,
		OTLPHeaders:    strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")),
		ServiceName:    serviceName,
		ServiceVersion: "0.1.0",
		SamplerRatio:   ratio,
	}
}

// InitTelemetry initializes the global W3C propagator and OpenTelemetry TracerProvider.
// When OTLPEndpoint is empty, it returns a safe no-op tracer and shutdown function.
func InitTelemetry(ctx context.Context, cfg TelemetryConfig) (func(context.Context) error, trace.Tracer, error) {
	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = "mandala-crm"
	}
	serviceVersion := strings.TrimSpace(cfg.ServiceVersion)
	if serviceVersion == "" {
		serviceVersion = "0.1.0"
	}

	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	endpoint := strings.TrimSpace(cfg.OTLPEndpoint)
	if endpoint == "" {
		return func(context.Context) error { return nil }, noop.NewTracerProvider().Tracer(serviceName), nil
	}

	headers, err := parseOTLPHeaders(cfg.OTLPHeaders)
	if err != nil {
		return nil, nil, err
	}
	protocol := strings.TrimSpace(cfg.OTLPProtocol)
	if protocol == "" {
		protocol = "http/protobuf"
	}

	var exporter sdktrace.SpanExporter
	switch protocol {
	case "http/protobuf":
		opts := []otlptracehttp.Option{otlptracehttp.WithHeaders(headers)}
		if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
			opts = append(opts, otlptracehttp.WithEndpointURL(endpoint))
		} else {
			opts = append(opts, otlptracehttp.WithEndpoint(endpoint), otlptracehttp.WithInsecure())
		}
		exporter, err = otlptracehttp.New(ctx, opts...)
	case "grpc":
		opts := []otlptracegrpc.Option{otlptracegrpc.WithHeaders(headers)}
		if strings.Contains(endpoint, "://") {
			parsed, parseErr := url.Parse(endpoint)
			if parseErr != nil || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
				return nil, nil, fmt.Errorf("invalid OTLP gRPC endpoint")
			}
			if parsed.Scheme != "http" && parsed.Scheme != "https" {
				return nil, nil, fmt.Errorf("invalid OTLP gRPC endpoint scheme")
			}
			opts = append(opts, otlptracegrpc.WithEndpoint(parsed.Host))
			if parsed.Scheme == "http" {
				opts = append(opts, otlptracegrpc.WithInsecure())
			}
		} else {
			opts = append(opts, otlptracegrpc.WithEndpoint(endpoint))
		}
		exporter, err = otlptracegrpc.New(ctx, opts...)
	default:
		return nil, nil, fmt.Errorf("unsupported OTLP protocol %q", protocol)
	}
	if err != nil {
		return nil, nil, err
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceNameKey.String(serviceName),
			semconv.ServiceVersionKey.String(serviceVersion),
		),
	)
	if err != nil {
		return nil, nil, err
	}

	ratio := cfg.SamplerRatio
	if ratio < 0 {
		ratio = 0
	} else if ratio > 1 {
		ratio = 1
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
	)
	otel.SetTracerProvider(tp)

	return tp.Shutdown, tp.Tracer(serviceName), nil
}

func parseOTLPHeaders(raw string) (map[string]string, error) {
	headers := make(map[string]string)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		key, value, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("invalid OTLP header configuration")
		}
		decoded, err := url.QueryUnescape(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("invalid OTLP header encoding")
		}
		headers[strings.TrimSpace(key)] = decoded
	}
	return headers, nil
}
