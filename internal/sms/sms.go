package sms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Delivery and dispatch states stored on messages.state.
const (
	StateSent      = "sent"
	StateDelivered = "delivered"
	StateFailed    = "failed"
	StateUnknown   = "unknown"
)

// OutboundSMS contains the approved outbound SMS payload.
type OutboundSMS struct {
	FirmID         uuid.UUID
	MessageID      uuid.UUID
	DraftVersion   int32
	RecipientName  string
	RecipientPhone string
	Body           string
	IdempotencyKey string
}

// SendResult describes the outcome of a provider dispatch attempt.
type SendResult struct {
	State             string
	ProviderMessageID string
	ErrorCode         string
}

// Sender sends SMS messages and queries delivery status for reconciliation.
type Sender interface {
	Name() string
	Send(ctx context.Context, msg OutboundSMS) (SendResult, error)
	QueryStatus(ctx context.Context, providerMessageID string) (string, error)
}

// NewSenderFromEnv constructs the SMS sender selected by SMS_PROVIDER (harness | twilio | lan).
func NewSenderFromEnv() (Sender, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SMS_PROVIDER"))) {
	case "", "harness", "synthetic":
		return NewTestHarness(), nil
	case "twilio":
		return NewTwilioProvider(
			os.Getenv("TWILIO_ACCOUNT_SID"),
			os.Getenv("TWILIO_AUTH_TOKEN"),
			os.Getenv("TWILIO_FROM_NUMBER"),
			os.Getenv("TWILIO_STATUS_CALLBACK_URL"),
		)
	case "lan":
		return NewLANGatewayProvider(
			os.Getenv("LAN_SMS_GATEWAY_URL"),
			os.Getenv("LAN_SMS_GATEWAY_TOKEN"),
		)
	default:
		return nil, fmt.Errorf("sms: unsupported SMS_PROVIDER %q", os.Getenv("SMS_PROVIDER"))
	}
}

// TestHarness is an in-memory SMS test harness supporting simulated delivery, failure, and timeout/unknown outcomes.
type TestHarness struct {
	mu          sync.Mutex
	phoneModes  map[string]string
	statuses    map[string]string
	dispatched  []OutboundSMS
	defaultMode string
}

// NewTestHarness creates a TestHarness defaulting to StateSent.
func NewTestHarness() *TestHarness {
	return &TestHarness{
		phoneModes:  make(map[string]string),
		statuses:    make(map[string]string),
		defaultMode: StateSent,
	}
}

func (h *TestHarness) Name() string { return "test_harness" }

// SetPhoneBehavior configures a simulated send outcome ("sent", "delivered", "failed", "unknown") for a phone number.
func (h *TestHarness) SetPhoneBehavior(phoneE164, state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.phoneModes[phoneE164] = state
}

// SetProviderStatus sets the reconciled status returned by QueryStatus for a providerMessageID.
func (h *TestHarness) SetProviderStatus(providerMessageID, state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.statuses[providerMessageID] = state
}

// Dispatched returns a copy of all dispatch attempts seen by the harness.
func (h *TestHarness) Dispatched() []OutboundSMS {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]OutboundSMS, len(h.dispatched))
	copy(out, h.dispatched)
	return out
}

func (h *TestHarness) Send(_ context.Context, msg OutboundSMS) (SendResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.dispatched = append(h.dispatched, msg)
	mode := h.defaultMode
	if override, ok := h.phoneModes[msg.RecipientPhone]; ok {
		mode = override
	}

	providerID := "harness-" + msg.IdempotencyKey
	switch mode {
	case StateDelivered:
		h.statuses[providerID] = StateDelivered
		return SendResult{State: StateDelivered, ProviderMessageID: providerID}, nil
	case StateFailed:
		h.statuses[providerID] = StateFailed
		return SendResult{State: StateFailed, ProviderMessageID: providerID, ErrorCode: "simulated_failure"}, nil
	case StateUnknown:
		h.statuses[providerID] = StateUnknown
		return SendResult{State: StateUnknown, ProviderMessageID: providerID, ErrorCode: "simulated_timeout"}, nil
	default:
		h.statuses[providerID] = StateSent
		return SendResult{State: StateSent, ProviderMessageID: providerID}, nil
	}
}

func (h *TestHarness) QueryStatus(_ context.Context, providerMessageID string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	status, ok := h.statuses[providerMessageID]
	if !ok {
		return StateUnknown, nil
	}
	return status, nil
}

// TwilioProvider dispatches SMS via Twilio's REST API (Australia-compatible E.164 sender/number).
type TwilioProvider struct {
	accountSID        string
	authToken         string
	fromNumber        string
	statusCallbackURL string
	baseURL           string
	client            *http.Client
}

// NewTwilioProvider validates Twilio credentials and returns a configured TwilioProvider.
func NewTwilioProvider(accountSID, authToken, fromNumber, statusCallbackURL string) (*TwilioProvider, error) {
	if accountSID == "" || authToken == "" || fromNumber == "" {
		return nil, errors.New("sms: TWILIO_ACCOUNT_SID, TWILIO_AUTH_TOKEN, and TWILIO_FROM_NUMBER are required")
	}
	return &TwilioProvider{
		accountSID:        accountSID,
		authToken:         authToken,
		fromNumber:        fromNumber,
		statusCallbackURL: statusCallbackURL,
		baseURL:           "https://api.twilio.com/2010-04-01",
		client:            &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func (p *TwilioProvider) Name() string { return "twilio" }

func (p *TwilioProvider) Send(ctx context.Context, msg OutboundSMS) (SendResult, error) {
	form := url.Values{}
	form.Set("To", msg.RecipientPhone)
	form.Set("From", p.fromNumber)
	form.Set("Body", msg.Body)
	if p.statusCallbackURL != "" {
		form.Set("StatusCallback", p.statusCallbackURL)
	}

	endpoint := fmt.Sprintf("%s/Accounts/%s/Messages.json", p.baseURL, url.PathEscape(p.accountSID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return SendResult{State: StateFailed, ErrorCode: "request_build_error"}, err
	}
	req.SetBasicAuth(p.accountSID, p.authToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.client.Do(req)
	if err != nil {
		// Network/timeout ambiguity must enter 'unknown' so workers never double-send blindly.
		return SendResult{State: StateUnknown, ErrorCode: "transport_timeout"}, nil
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed struct {
		SID    string `json:"sid"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(raw, &parsed)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return SendResult{State: StateSent, ProviderMessageID: parsed.SID}, nil
	}
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return SendResult{State: StateUnknown, ProviderMessageID: parsed.SID, ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode)}, nil
	}
	return SendResult{State: StateFailed, ProviderMessageID: parsed.SID, ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode)}, nil
}

func (p *TwilioProvider) QueryStatus(ctx context.Context, providerMessageID string) (string, error) {
	if providerMessageID == "" {
		return StateUnknown, nil
	}
	endpoint := fmt.Sprintf("%s/Accounts/%s/Messages/%s.json", p.baseURL, url.PathEscape(p.accountSID), url.PathEscape(providerMessageID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return StateUnknown, err
	}
	req.SetBasicAuth(p.accountSID, p.authToken)

	resp, err := p.client.Do(req)
	if err != nil {
		return StateUnknown, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return StateUnknown, fmt.Errorf("twilio status query http %d", resp.StatusCode)
	}
	var parsed struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return StateUnknown, err
	}
	return NormalizeReceiptStatus(parsed.Status), nil
}

// LANGatewayProvider dispatches SMS via a private LAN HTTP SMS gateway.
type LANGatewayProvider struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewLANGatewayProvider validates the gateway base URL and returns a LANGatewayProvider.
func NewLANGatewayProvider(baseURL, token string) (*LANGatewayProvider, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, errors.New("sms: LAN_SMS_GATEWAY_URL is required")
	}
	return &LANGatewayProvider{
		baseURL: baseURL,
		token:   token,
		client:  &http.Client{Timeout: 8 * time.Second},
	}, nil
}

func (p *LANGatewayProvider) Name() string { return "lan_gateway" }

func (p *LANGatewayProvider) Send(ctx context.Context, msg OutboundSMS) (SendResult, error) {
	payload, err := json.Marshal(map[string]any{
		"to":              msg.RecipientPhone,
		"text":            msg.Body,
		"idempotency_key": msg.IdempotencyKey,
	})
	if err != nil {
		return SendResult{State: StateFailed, ErrorCode: "marshal_error"}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/send", bytes.NewReader(payload))
	if err != nil {
		return SendResult{State: StateFailed, ErrorCode: "request_build_error"}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return SendResult{State: StateUnknown, ErrorCode: "transport_timeout"}, nil
	}
	defer resp.Body.Close()

	var parsed struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		state := NormalizeReceiptStatus(parsed.Status)
		if state == StateUnknown {
			state = StateSent
		}
		return SendResult{State: state, ProviderMessageID: parsed.ID}, nil
	}
	if resp.StatusCode >= 500 {
		return SendResult{State: StateUnknown, ProviderMessageID: parsed.ID, ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode)}, nil
	}
	return SendResult{State: StateFailed, ProviderMessageID: parsed.ID, ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode)}, nil
}

func (p *LANGatewayProvider) QueryStatus(ctx context.Context, providerMessageID string) (string, error) {
	if providerMessageID == "" {
		return StateUnknown, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/status/"+url.PathEscape(providerMessageID), nil)
	if err != nil {
		return StateUnknown, err
	}
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return StateUnknown, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return StateUnknown, fmt.Errorf("lan gateway status http %d", resp.StatusCode)
	}
	var parsed struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return StateUnknown, err
	}
	return NormalizeReceiptStatus(parsed.Status), nil
}

// NormalizeReceiptStatus maps provider-specific statuses onto Mandala's canonical message states.
func NormalizeReceiptStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sent", "queued", "accepted", "sending":
		return StateSent
	case "delivered":
		return StateDelivered
	case "failed", "undelivered", "rejected", "canceled", "cancelled":
		return StateFailed
	default:
		return StateUnknown
	}
}
