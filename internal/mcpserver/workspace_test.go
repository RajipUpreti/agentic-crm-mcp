package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/mcpserver"
	"github.com/mandala-crm/mandala/internal/obs"
	"github.com/mandala-crm/mandala/internal/workspace"
)

type workspaceTransport struct {
	token       string
	assertion   string
	accessToken string
	base        http.RoundTripper
}

func (t *workspaceTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	clone.Header.Set("X-Workspace-Assertion", t.assertion)
	clone.Header.Set("X-Workspace-Access-Token", t.accessToken)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

type workspaceSearcherFunc func(context.Context, auth.Principal, workspace.Credentials, string, int32) ([]workspace.MessageMetadata, error)

func (f workspaceSearcherFunc) SearchMessages(
	ctx context.Context,
	principal auth.Principal,
	credentials workspace.Credentials,
	query string,
	limit int32,
) ([]workspace.MessageMetadata, error) {
	return f(ctx, principal, credentials, query, limit)
}

func TestWorkspaceSearchDoesNotEmitQueryOrMetadataInTelemetry(t *testing.T) {
	const (
		mcpToken    = "synthetic-mcp-token"
		assertion   = "synthetic-signed-assertion"
		accessToken = "synthetic-google-access-token"
		queryMarker = "private-query-marker"
		dataMarker  = "client-pii-marker"
	)
	principal := auth.Principal{FirmID: uuid.New(), Actor: "staff:synthetic", Role: "staff"}
	tokenStore := auth.NewTokenStore(map[string]auth.Principal{mcpToken: principal})
	searcher := workspaceSearcherFunc(func(
		_ context.Context,
		gotPrincipal auth.Principal,
		credentials workspace.Credentials,
		query string,
		limit int32,
	) ([]workspace.MessageMetadata, error) {
		if gotPrincipal.FirmID != principal.FirmID || gotPrincipal.Actor != principal.Actor {
			t.Errorf("workspace principal was not preserved")
		}
		if credentials.Assertion != assertion || credentials.AccessToken != accessToken {
			t.Errorf("workspace connector credentials were not attached")
		}
		if query != queryMarker || limit != 1 {
			t.Errorf("unexpected workspace search inputs")
		}
		return []workspace.MessageMetadata{{
			MessageID: "message-id", Subject: dataMarker, From: "client@example.test",
		}}, nil
	})

	var logOutput bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logOutput, nil))
	metrics := obs.NewMetrics(nil)
	exporter := tracetest.NewInMemoryExporter()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previousTracerProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(tracerProvider)
	t.Cleanup(func() {
		_ = tracerProvider.Shutdown(context.Background())
		otel.SetTracerProvider(previousTracerProvider)
	})

	handler := mcpserver.NewHTTPHandlerWithWorkspace(
		nil,
		tokenStore,
		&mcp.StreamableHTTPOptions{Stateless: true},
		metrics,
		logger,
		searcher,
	)
	server := httptest.NewServer(handler)
	defer server.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "workspace-test", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             server.URL + "/mcp",
		DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: &workspaceTransport{
			token: mcpToken, assertion: assertion, accessToken: accessToken,
		}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connect MCP client: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "search_workspace_messages",
		Arguments: map[string]any{
			"query": queryMarker,
			"limit": 1,
		},
	})
	if err != nil {
		t.Fatalf("search_workspace_messages: %v", err)
	}
	output := decodeToolOutput[mcpserver.SearchWorkspaceMessagesOutput](t, result)
	if len(output.Messages) != 1 || output.Messages[0].Subject != dataMarker {
		t.Fatalf("unexpected workspace result: %+v", output.Messages)
	}

	metricResponse := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	traceData, err := json.Marshal(exporter.GetSpans())
	if err != nil {
		t.Fatalf("marshal captured spans: %v", err)
	}
	for label, emitted := range map[string]string{
		"logs":    logOutput.String(),
		"metrics": metricResponse.Body.String(),
		"traces":  string(traceData),
	} {
		if strings.Contains(emitted, queryMarker) || strings.Contains(emitted, dataMarker) ||
			strings.Contains(emitted, accessToken) || strings.Contains(emitted, assertion) ||
			strings.Contains(emitted, mcpToken) {
			t.Errorf("%s emitted workspace query, metadata, or connector credential", label)
		}
	}
}
