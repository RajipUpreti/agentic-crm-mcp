package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/httpapi"
	"github.com/mandala-crm/mandala/internal/mcpserver"
	"github.com/mandala-crm/mandala/internal/outbox"
	"github.com/mandala-crm/mandala/internal/seed"
	"github.com/mandala-crm/mandala/internal/sms"
)

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func connectMCPClient(t *testing.T, ctx context.Context, mcpURL, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-assistant", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             mcpURL,
		HTTPClient:           &http.Client{Transport: &bearerTransport{token: token}},
		DisableStandaloneSSE: true,
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("mcp connect(%s): %v", token, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func decodeToolOutput[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected tool error: %+v", res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal structured content into %T: %v", out, err)
	}
	return out
}

func TestPhase1MCPEndToEndAndSMSHarness(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping MCP integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	if err := seed.ApplySynthetic(ctx, pool); err != nil {
		t.Fatalf("seed.ApplySynthetic: %v", err)
	}

	t.Setenv("MANDALA_DEV_MODE", "true")
	tokenStore, err := seed.LoadTokenStoreFromEnv()
	if err != nil {
		t.Fatalf("LoadTokenStoreFromEnv: %v", err)
	}

	harness := sms.NewTestHarness()
	harness.SetPhoneBehavior("+61400000199", sms.StateUnknown)

	workers := river.NewWorkers()
	river.AddWorker(workers, outbox.NewSendSMSWorker(pool, harness, nil))

	testQueue := "test_sms_" + uuid.NewString()[:8]
	riverClient, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues: map[string]river.QueueConfig{
			testQueue: {MaxWorkers: 4},
		},
		Workers: workers,
	})
	if err != nil {
		t.Fatalf("river.NewClient: %v", err)
	}
	if err := riverClient.Start(ctx); err != nil {
		t.Fatalf("riverClient.Start: %v", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = riverClient.Stop(stopCtx)
	}()

	mcpHandler := mcpserver.NewHTTPHandler(pool, tokenStore, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
	mux := httpapi.NewMux(pool, tokenStore, riverClient, harness, mcpHandler, httpapi.WithSMSQueue(testQueue))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Unauthenticated request to /mcp fails closed with 401.
	unauthResp, err := http.Post(srv.URL+"/mcp", "application/json", bytes.NewBufferString(`{}`))
	if err != nil {
		t.Fatalf("unauth POST /mcp: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /mcp status = %d, want 401", unauthResp.StatusCode)
	}

	// 2. Connect ordinary legal staff, supervising legal lawyer, and consultancy staff over Streamable HTTP.
	legalStaff := connectMCPClient(t, ctx, srv.URL+"/mcp", "dev-legal-staff-token")
	legalLawyer := connectMCPClient(t, ctx, srv.URL+"/mcp", "dev-legal-lawyer-token")
	consultStaff := connectMCPClient(t, ctx, srv.URL+"/mcp", "dev-consult-staff-token")

	// 3. Firm isolation & restricted-matter protection in list_queue.
	staffQueueRes, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{Name: "list_queue"})
	if err != nil {
		t.Fatalf("legalStaff list_queue: %v", err)
	}
	staffQueue := decodeToolOutput[mcpserver.ListQueueOutput](t, staffQueueRes)
	for _, item := range staffQueue.Items {
		if item.IsRestricted {
			t.Fatalf("ordinary staff saw restricted matter %s", item.CaseReference)
		}
		if item.CaseReference == "CON-2026-001" {
			t.Fatalf("legal staff saw consultancy matter %s", item.CaseReference)
		}
	}
	if len(staffQueue.Items) < 2 {
		t.Fatalf("expected at least 2 open/waiting legal tasks for staff, got %d", len(staffQueue.Items))
	}

	lawyerQueueRes, err := legalLawyer.CallTool(ctx, &mcp.CallToolParams{Name: "list_queue"})
	if err != nil {
		t.Fatalf("legalLawyer list_queue: %v", err)
	}
	lawyerQueue := decodeToolOutput[mcpserver.ListQueueOutput](t, lawyerQueueRes)
	var sawRestricted bool
	for _, item := range lawyerQueue.Items {
		if item.CaseReference == "LEG-2026-SEC" {
			sawRestricted = true
		}
	}
	if !sawRestricted {
		t.Fatal("supervising lawyer did not see restricted matter LEG-2026-SEC")
	}

	consultQueueRes, err := consultStaff.CallTool(ctx, &mcp.CallToolParams{Name: "list_queue"})
	if err != nil {
		t.Fatalf("consultStaff list_queue: %v", err)
	}
	consultQueue := decodeToolOutput[mcpserver.ListQueueOutput](t, consultQueueRes)
	if len(consultQueue.Items) == 0 || consultQueue.Items[0].CaseReference != "CON-2026-001" {
		t.Fatalf("unexpected consultancy queue: %+v", consultQueue.Items)
	}

	// 4. Ordinary staff cannot write to restricted matter via record_call_outcome or prepare_callback_draft.
	restrictedTaskID := "01930000-0003-7000-8000-000000000003"
	restrictedMatterID := "01930000-0002-7000-8000-000000000002"
	contact1ID := "01930000-0001-7000-8000-000000000001"

	deniedCallRes, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "record_call_outcome",
		Arguments: map[string]any{
			"task_id":     restrictedTaskID,
			"direction":   "outbound",
			"outcome":     "no_answer",
			"next_status": "waiting",
		},
	})
	if err != nil {
		t.Fatalf("CallTool protocol error: %v", err)
	}
	if !deniedCallRes.IsError {
		t.Fatal("expected tool error when ordinary staff records call on restricted matter")
	}

	deniedDraftRes, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "prepare_callback_draft",
		Arguments: map[string]any{
			"matter_id":  restrictedMatterID,
			"contact_id": contact1ID,
			"body":       "Restricted test",
		},
	})
	if err != nil {
		t.Fatalf("CallTool protocol error: %v", err)
	}
	if !deniedDraftRes.IsError {
		t.Fatal("expected tool error when ordinary staff prepares draft on restricted matter")
	}

	// 5. Full synthetic workflow: record_call_outcome -> prepare_callback_draft (shared number warning) ->
	//    submit v1 -> edit draft invalidates v1 -> submit v2 -> approve v2 -> River worker -> receipt reconciliation.
	openTaskID := "01930000-0003-7000-8000-000000000001"
	openMatterID := "01930000-0002-7000-8000-000000000001"
	sharedContactID := "01930000-0001-7000-8000-000000000002"

	callOutRes, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "record_call_outcome",
		Arguments: map[string]any{
			"task_id":     openTaskID,
			"direction":   "outbound",
			"outcome":     "no_answer",
			"next_status": "waiting",
			"next_action": "Send approved callback SMS",
			"waiting_on":  "client",
		},
	})
	if err != nil {
		t.Fatalf("record_call_outcome: %v", err)
	}
	callOut := decodeToolOutput[mcpserver.RecordCallOutcomeOutput](t, callOutRes)
	if callOut.TaskStatus != "waiting" {
		t.Fatalf("task status = %q, want waiting", callOut.TaskStatus)
	}

	draftV1Res, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "prepare_callback_draft",
		Arguments: map[string]any{
			"matter_id":  openMatterID,
			"contact_id": sharedContactID,
			"task_id":    openTaskID,
			"channel":    "sms",
			"body":       "Hi Bina, Mandala Legal called regarding your file. Please call us back on 02 8000 0000.",
		},
	})
	if err != nil {
		t.Fatalf("prepare_callback_draft v1: %v", err)
	}
	draftV1 := decodeToolOutput[mcpserver.PrepareCallbackDraftOutput](t, draftV1Res)
	if draftV1.DraftVersion != 1 || !draftV1.SharedNumberWarning {
		t.Fatalf("unexpected draftV1: %+v", draftV1)
	}

	submitV1Res, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "submit_for_approval",
		Arguments: map[string]any{
			"message_id":    draftV1.MessageID,
			"draft_version": 1,
		},
	})
	if err != nil {
		t.Fatalf("submit_for_approval v1: %v", err)
	}
	submitV1 := decodeToolOutput[mcpserver.SubmitForApprovalOutput](t, submitV1Res)

	// Editing the draft bumps version to 2 and invalidates v1 approval!
	draftV2Res, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "prepare_callback_draft",
		Arguments: map[string]any{
			"message_id": draftV1.MessageID,
			"matter_id":  openMatterID,
			"contact_id": sharedContactID,
			"task_id":    openTaskID,
			"channel":    "sms",
			"body":       "Hi Bina, Mandala Legal called about your visa file. Please call 02 8000 0000.",
		},
	})
	if err != nil {
		t.Fatalf("prepare_callback_draft v2: %v", err)
	}
	draftV2 := decodeToolOutput[mcpserver.PrepareCallbackDraftOutput](t, draftV2Res)
	if draftV2.DraftVersion != 2 || draftV2.State != "draft" {
		t.Fatalf("unexpected draftV2: %+v", draftV2)
	}

	// Stale v1 approval must fail with 409 Conflict.
	staleApproveReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/approvals/"+submitV1.ApprovalID+"/approve", nil)
	staleApproveReq.Header.Set("Authorization", "Bearer dev-legal-lawyer-token")
	staleApproveResp, err := http.DefaultClient.Do(staleApproveReq)
	if err != nil {
		t.Fatalf("approve stale v1: %v", err)
	}
	_ = staleApproveResp.Body.Close()
	if staleApproveResp.StatusCode != http.StatusConflict {
		t.Fatalf("stale approval status = %d, want 409", staleApproveResp.StatusCode)
	}

	// Submit v2 and approve as supervising lawyer -> River SendSMSWorker dispatches via harness.
	submitV2Res, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "submit_for_approval",
		Arguments: map[string]any{
			"message_id":    draftV2.MessageID,
			"draft_version": 2,
		},
	})
	if err != nil {
		t.Fatalf("submit_for_approval v2: %v", err)
	}
	submitV2 := decodeToolOutput[mcpserver.SubmitForApprovalOutput](t, submitV2Res)

	approveReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/approvals/"+submitV2.ApprovalID+"/approve", nil)
	approveReq.Header.Set("Authorization", "Bearer dev-legal-lawyer-token")
	approveResp, err := http.DefaultClient.Do(approveReq)
	if err != nil {
		t.Fatalf("approve v2: %v", err)
	}
	_ = approveResp.Body.Close()
	if approveResp.StatusCode != http.StatusOK {
		t.Fatalf("approve v2 status = %d, want 200", approveResp.StatusCode)
	}

	// Wait briefly for River worker to mark message 'sent'.
	msgID := uuid.MustParse(draftV2.MessageID)
	var msgState, provID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = db.RunInReadOnlyTx(ctx, pool, seed.LegalFirmID, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT state, coalesce(provider_message_id, '') FROM messages WHERE id = $1`, msgID).Scan(&msgState, &provID)
		})
		if msgState == sms.StateSent && provID != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if msgState != sms.StateSent || provID == "" {
		t.Fatalf("expected River worker to move message to sent with provider_message_id, got state=%q provID=%q", msgState, provID)
	}

	// Simulate delivery receipt webhook -> state becomes 'delivered'.
	receiptBody, _ := json.Marshal(map[string]string{
		"provider_message_id": provID,
		"status":              "delivered",
	})
	rcptReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhooks/sms/receipt", bytes.NewReader(receiptBody))
	rcptReq.Header.Set("Authorization", "Bearer dev-legal-staff-token")
	rcptResp, err := http.DefaultClient.Do(rcptReq)
	if err != nil {
		t.Fatalf("POST /webhooks/sms/receipt: %v", err)
	}
	_ = rcptResp.Body.Close()
	if rcptResp.StatusCode != http.StatusOK {
		t.Fatalf("receipt status = %d, want 200", rcptResp.StatusCode)
	}

	_ = db.RunInReadOnlyTx(ctx, pool, seed.LegalFirmID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state FROM messages WHERE id = $1`, msgID).Scan(&msgState)
	})
	if msgState != sms.StateDelivered {
		t.Fatalf("after receipt message state = %q, want delivered", msgState)
	}

	// 6. Test timeout/'unknown' dispatch & reconciliation!
	unkDraftRes, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "prepare_callback_draft",
		Arguments: map[string]any{
			"matter_id":         openMatterID,
			"contact_id":        contact1ID,
			"channel":           "sms",
			"recipient_address": "+61400000199",
			"body":              "Timeout test message",
		},
	})
	if err != nil {
		t.Fatalf("prepare_callback_draft unknown: %v", err)
	}
	unkDraft := decodeToolOutput[mcpserver.PrepareCallbackDraftOutput](t, unkDraftRes)

	unkSubRes, err := legalStaff.CallTool(ctx, &mcp.CallToolParams{
		Name: "submit_for_approval",
		Arguments: map[string]any{
			"message_id":    unkDraft.MessageID,
			"draft_version": 1,
		},
	})
	if err != nil {
		t.Fatalf("submit_for_approval unknown: %v", err)
	}
	unkSub := decodeToolOutput[mcpserver.SubmitForApprovalOutput](t, unkSubRes)

	unkAppReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/approvals/"+unkSub.ApprovalID+"/approve", nil)
	unkAppReq.Header.Set("Authorization", "Bearer dev-legal-lawyer-token")
	unkAppResp, err := http.DefaultClient.Do(unkAppReq)
	if err != nil {
		t.Fatalf("approve unknown: %v", err)
	}
	_ = unkAppResp.Body.Close()
	if unkAppResp.StatusCode != http.StatusOK {
		t.Fatalf("approve unknown status = %d, want 200", unkAppResp.StatusCode)
	}

	unkMsgID := uuid.MustParse(unkDraft.MessageID)
	var unkState, unkProvID string
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = db.RunInReadOnlyTx(ctx, pool, seed.LegalFirmID, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT state, coalesce(provider_message_id, '') FROM messages WHERE id = $1`, unkMsgID).Scan(&unkState, &unkProvID)
		})
		if unkState == sms.StateUnknown && unkProvID != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if unkState != sms.StateUnknown {
		t.Fatalf("expected unknown state on timeout, got %q", unkState)
	}

	// Provider later reports delivered -> reconcile-unknown resolves it cleanly.
	harness.SetProviderStatus(unkProvID, sms.StateDelivered)
	recReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/sms/reconcile-unknown", nil)
	recReq.Header.Set("Authorization", "Bearer dev-legal-staff-token")
	recResp, err := http.DefaultClient.Do(recReq)
	if err != nil {
		t.Fatalf("reconcile-unknown: %v", err)
	}
	_ = recResp.Body.Close()
	if recResp.StatusCode != http.StatusOK {
		t.Fatalf("reconcile-unknown status = %d, want 200", recResp.StatusCode)
	}

	_ = db.RunInReadOnlyTx(ctx, pool, seed.LegalFirmID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state FROM messages WHERE id = $1`, unkMsgID).Scan(&unkState)
	})
	if unkState != sms.StateDelivered {
		t.Fatalf("after reconcile-unknown state = %q, want delivered", unkState)
	}

	// Ensure auth package import stays active if needed by helper assertions.
	_ = auth.Principal{}
}
