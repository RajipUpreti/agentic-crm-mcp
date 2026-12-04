package sms

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTwilioProviderSendAndTimeoutUnknown(t *testing.T) {
	var gotAuthUser, gotAuthPass string
	statusCode := http.StatusCreated
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthUser, gotAuthPass, _ = r.BasicAuth()
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "delivered"})
			return
		}
		w.WriteHeader(statusCode)
		_ = json.NewEncoder(w).Encode(map[string]string{"sid": "SM123456", "status": "queued"})
	}))
	defer srv.Close()

	p, err := NewTwilioProvider("AC_TEST", "SECRET_TEST", "+61400000000", "")
	if err != nil {
		t.Fatalf("NewTwilioProvider: %v", err)
	}
	p.baseURL = srv.URL

	msg := OutboundSMS{
		FirmID:         uuid.New(),
		MessageID:      uuid.New(),
		DraftVersion:   1,
		RecipientPhone: "+61400000101",
		Body:           "Test callback",
		IdempotencyKey: "msg-1-v1",
	}

	res, err := p.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.State != StateSent || res.ProviderMessageID != "SM123456" {
		t.Fatalf("got %+v, want State=sent SID=SM123456", res)
	}
	if gotAuthUser != "AC_TEST" || gotAuthPass != "SECRET_TEST" {
		t.Fatalf("unexpected basic auth: %s:%s", gotAuthUser, gotAuthPass)
	}

	statusCode = http.StatusServiceUnavailable
	res503, err := p.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send 503: %v", err)
	}
	if res503.State != StateUnknown {
		t.Fatalf("503 should enter unknown state, got %q", res503.State)
	}

	reconciled, err := p.QueryStatus(context.Background(), "SM123456")
	if err != nil || reconciled != StateDelivered {
		t.Fatalf("QueryStatus = (%q, %v), want (%q, nil)", reconciled, err, StateDelivered)
	}
}

func TestLANGatewayProviderAndTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/send" {
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "lan-1", "status": "sent"})
			return
		}
		if r.URL.Path == "/status/lan-1" {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "delivered"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	p, err := NewLANGatewayProvider(srv.URL, "lan-secret")
	if err != nil {
		t.Fatalf("NewLANGatewayProvider: %v", err)
	}

	// Simulate timeout -> must return StateUnknown so worker does not double-send.
	p.client.Timeout = 10 * time.Millisecond
	res, err := p.Send(context.Background(), OutboundSMS{
		RecipientPhone: "+61400000101",
		Body:           "Test",
		IdempotencyKey: "k1",
	})
	if err != nil {
		t.Fatalf("Send timeout: %v", err)
	}
	if res.State != StateUnknown {
		t.Fatalf("timeout state = %q, want %q", res.State, StateUnknown)
	}

	p.client.Timeout = 2 * time.Second
	resOK, err := p.Send(context.Background(), OutboundSMS{
		RecipientPhone: "+61400000101",
		Body:           "Test",
		IdempotencyKey: "k2",
	})
	if err != nil || resOK.State != StateSent || resOK.ProviderMessageID != "lan-1" {
		t.Fatalf("Send OK = (%+v, %v)", resOK, err)
	}

	st, err := p.QueryStatus(context.Background(), "lan-1")
	if err != nil || st != StateDelivered {
		t.Fatalf("QueryStatus = (%q, %v), want delivered", st, err)
	}
}
