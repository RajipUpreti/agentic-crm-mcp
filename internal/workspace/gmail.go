package workspace

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mandala-crm/mandala/internal/auth"
)

const (
	gmailReadOnlyScope   = "https://www.googleapis.com/auth/gmail.readonly"
	maxConnectorLifetime = 5 * time.Minute
	jwksCacheTTL         = 5 * time.Minute
	maxAssertionBytes    = 16 << 10
	maxAccessTokenBytes  = 8 << 10
	maxProviderBodyBytes = 1 << 20
	defaultGmailAPIBase  = "https://gmail.googleapis.com/gmail/v1"
)

var (
	ErrNotConfigured     = errors.New("workspace lookup is not configured")
	ErrMissingCredential = errors.New("workspace connector credentials are missing")
	ErrInvalidAssertion  = errors.New("workspace connector assertion is invalid")
	ErrProviderRequest   = errors.New("workspace provider request failed")
	ErrInvalidQuery      = errors.New("workspace query must contain 1 to 256 characters")
	ErrInvalidLimit      = errors.New("workspace limit must be between 1 and 10")
)

type Credentials struct {
	Assertion   string
	AccessToken string
}

type credentialsKey struct{}

func CredentialsFromContext(ctx context.Context) (Credentials, bool) {
	credentials, ok := ctx.Value(credentialsKey{}).(Credentials)
	return credentials, ok && credentials.Assertion != "" && credentials.AccessToken != ""
}

func CaptureRequestCredentials(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credentials := Credentials{
			Assertion:   r.Header.Get("X-Workspace-Assertion"),
			AccessToken: r.Header.Get("X-Workspace-Access-Token"),
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), credentialsKey{}, credentials)))
	})
}

type MessageMetadata struct {
	MessageID string `json:"message_id"`
	ThreadID  string `json:"thread_id,omitempty"`
	Subject   string `json:"subject,omitempty"`
	From      string `json:"from,omitempty"`
	Received  string `json:"received_at,omitempty"`
}

type Searcher interface {
	SearchMessages(context.Context, auth.Principal, Credentials, string, int32) ([]MessageMetadata, error)
}

type Config struct {
	JWKSURL         string
	Issuer          string
	Audience        string
	GmailAPIBaseURL string
	HTTPClient      *http.Client
}

type Client struct {
	jwksURL         string
	issuer          string
	audience        string
	gmailAPIBaseURL string
	httpClient      *http.Client

	jwksMu      sync.Mutex
	jwksKeys    map[string]*rsa.PublicKey
	jwksExpires time.Time
}

func ConfigFromEnv() Config {
	return Config{
		JWKSURL:  strings.TrimSpace(os.Getenv("WORKSPACE_JWKS_URL")),
		Issuer:   strings.TrimSpace(os.Getenv("WORKSPACE_JWT_ISSUER")),
		Audience: strings.TrimSpace(os.Getenv("WORKSPACE_JWT_AUDIENCE")),
	}
}

func NewClient(cfg Config) *Client {
	if cfg.GmailAPIBaseURL == "" {
		cfg.GmailAPIBaseURL = defaultGmailAPIBase
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &Client{
		jwksURL:         strings.TrimSpace(cfg.JWKSURL),
		issuer:          strings.TrimSpace(cfg.Issuer),
		audience:        strings.TrimSpace(cfg.Audience),
		gmailAPIBaseURL: strings.TrimRight(strings.TrimSpace(cfg.GmailAPIBaseURL), "/"),
		httpClient:      cfg.HTTPClient,
	}
}

func (c *Client) SearchMessages(
	ctx context.Context,
	principal auth.Principal,
	credentials Credentials,
	query string,
	limit int32,
) ([]MessageMetadata, error) {
	if principal.FirmID == uuid.Nil || principal.Actor == "" {
		return nil, ErrInvalidAssertion
	}
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 256 {
		return nil, ErrInvalidQuery
	}
	if limit == 0 {
		limit = 5
	}
	if limit < 1 || limit > 10 {
		return nil, ErrInvalidLimit
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := c.verifyConnectorAssertion(ctx, principal, credentials); err != nil {
		return nil, err
	}
	if !validAPIEndpoint(c.gmailAPIBaseURL) {
		return nil, ErrNotConfigured
	}

	listURL, err := url.Parse(c.gmailAPIBaseURL + "/users/me/messages")
	if err != nil {
		return nil, ErrNotConfigured
	}
	params := listURL.Query()
	params.Set("q", query)
	params.Set("maxResults", strconv.Itoa(int(limit)))
	params.Set("fields", "messages(id,threadId)")
	listURL.RawQuery = params.Encode()

	var listed struct {
		Messages []struct {
			ID       string `json:"id"`
			ThreadID string `json:"threadId"`
		} `json:"messages"`
	}
	if err := c.getJSON(ctx, credentials.AccessToken, listURL.String(), &listed); err != nil {
		return nil, err
	}
	if len(listed.Messages) > int(limit) {
		listed.Messages = listed.Messages[:limit]
	}

	results := make([]MessageMetadata, 0, len(listed.Messages))
	for _, listedMessage := range listed.Messages {
		if listedMessage.ID == "" {
			continue
		}
		item, err := c.getMessageMetadata(ctx, credentials.AccessToken, listedMessage.ID)
		if err != nil {
			return nil, err
		}
		if item.ThreadID == "" {
			item.ThreadID = listedMessage.ThreadID
		}
		results = append(results, item)
	}
	return results, nil
}

func (c *Client) verifyConnectorAssertion(ctx context.Context, principal auth.Principal, credentials Credentials) error {
	if c.jwksURL == "" || c.issuer == "" || c.audience == "" {
		return ErrNotConfigured
	}
	if len(credentials.Assertion) == 0 || len(credentials.Assertion) > maxAssertionBytes ||
		len(credentials.AccessToken) == 0 || len(credentials.AccessToken) > maxAccessTokenBytes {
		return ErrMissingCredential
	}

	parts := strings.Split(credentials.Assertion, ".")
	if len(parts) != 3 {
		return ErrInvalidAssertion
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return ErrInvalidAssertion
	}
	var header struct {
		Algorithm string `json:"alg"`
		KeyID     string `json:"kid"`
	}
	if json.Unmarshal(headerJSON, &header) != nil || header.Algorithm != "RS256" || header.KeyID == "" {
		return ErrInvalidAssertion
	}

	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ErrInvalidAssertion
	}
	var claims struct {
		Issuer                  string          `json:"iss"`
		Audience                json.RawMessage `json:"aud"`
		Subject                 string          `json:"sub"`
		ExpiresAt               int64           `json:"exp"`
		IssuedAt                int64           `json:"iat"`
		NotBefore               int64           `json:"nbf,omitempty"`
		FirmID                  string          `json:"firm_id"`
		Actor                   string          `json:"actor"`
		Scope                   string          `json:"scope"`
		GoogleAccessTokenSHA256 string          `json:"google_access_token_sha256"`
	}
	if json.Unmarshal(claimsJSON, &claims) != nil {
		return ErrInvalidAssertion
	}
	firmID, err := uuid.Parse(claims.FirmID)
	if err != nil {
		return ErrInvalidAssertion
	}
	now := time.Now()
	issuedAt := time.Unix(claims.IssuedAt, 0)
	expiresAt := time.Unix(claims.ExpiresAt, 0)
	if claims.Issuer != c.issuer || !audienceContains(claims.Audience, c.audience) ||
		claims.Subject == "" || claims.Actor != principal.Actor || firmID != principal.FirmID ||
		claims.Scope != gmailReadOnlyScope || claims.IssuedAt == 0 ||
		issuedAt.After(now.Add(30*time.Second)) || now.Sub(issuedAt) > maxConnectorLifetime ||
		!expiresAt.After(now) || !expiresAt.After(issuedAt) || expiresAt.Sub(issuedAt) > maxConnectorLifetime ||
		(claims.NotBefore != 0 && time.Unix(claims.NotBefore, 0).After(now.Add(30*time.Second))) {
		return ErrInvalidAssertion
	}
	expectedTokenHash, err := hex.DecodeString(claims.GoogleAccessTokenSHA256)
	if err != nil || len(expectedTokenHash) != sha256.Size {
		return ErrInvalidAssertion
	}
	actualTokenHash := sha256.Sum256([]byte(credentials.AccessToken))
	if subtle.ConstantTimeCompare(expectedTokenHash, actualTokenHash[:]) != 1 {
		return ErrInvalidAssertion
	}

	publicKey, err := c.publicKey(ctx, header.KeyID)
	if err != nil {
		return err
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return ErrInvalidAssertion
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(publicKey, crypto.SHA256, digest[:], signature); err != nil {
		return ErrInvalidAssertion
	}
	return nil
}

func audienceContains(raw json.RawMessage, expected string) bool {
	var single string
	if json.Unmarshal(raw, &single) == nil {
		return single == expected
	}
	var multiple []string
	if json.Unmarshal(raw, &multiple) != nil {
		return false
	}
	for _, audience := range multiple {
		if audience == expected {
			return true
		}
	}
	return false
}

func (c *Client) publicKey(ctx context.Context, keyID string) (*rsa.PublicKey, error) {
	c.jwksMu.Lock()
	defer c.jwksMu.Unlock()

	if time.Now().Before(c.jwksExpires) {
		if key := c.jwksKeys[keyID]; key != nil {
			return key, nil
		}
	}
	keys, err := c.fetchJWKS(ctx)
	if err != nil {
		return nil, err
	}
	c.jwksKeys = keys
	c.jwksExpires = time.Now().Add(jwksCacheTTL)
	if key := keys[keyID]; key != nil {
		return key, nil
	}
	return nil, ErrInvalidAssertion
}

func (c *Client) fetchJWKS(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	if !validAPIEndpoint(c.jwksURL) {
		return nil, ErrNotConfigured
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.jwksURL, nil)
	if err != nil {
		return nil, ErrNotConfigured
	}
	response, err := c.httpClient.Do(req)
	if err != nil {
		return nil, ErrProviderRequest
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, ErrProviderRequest
	}
	body, err := readLimited(response.Body, maxProviderBodyBytes)
	if err != nil {
		return nil, ErrProviderRequest
	}
	var document struct {
		Keys []struct {
			KeyType  string `json:"kty"`
			KeyID    string `json:"kid"`
			Use      string `json:"use"`
			Alg      string `json:"alg"`
			Modulus  string `json:"n"`
			Exponent string `json:"e"`
		} `json:"keys"`
	}
	if json.Unmarshal(body, &document) != nil {
		return nil, ErrProviderRequest
	}
	keys := make(map[string]*rsa.PublicKey, len(document.Keys))
	for _, item := range document.Keys {
		if item.KeyType != "RSA" || item.KeyID == "" ||
			(item.Use != "" && item.Use != "sig") || (item.Alg != "" && item.Alg != "RS256") {
			continue
		}
		modulus, errN := base64.RawURLEncoding.DecodeString(item.Modulus)
		exponent, errE := base64.RawURLEncoding.DecodeString(item.Exponent)
		if errN != nil || errE != nil || len(modulus) == 0 || len(exponent) == 0 {
			continue
		}
		exponentValue := 0
		for _, octet := range exponent {
			if exponentValue > (1<<31-1)>>8 {
				exponentValue = 0
				break
			}
			exponentValue = exponentValue<<8 | int(octet)
		}
		publicKey := &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: exponentValue}
		if publicKey.N.BitLen() < 2048 || publicKey.E < 3 || publicKey.E%2 == 0 {
			continue
		}
		keys[item.KeyID] = publicKey
	}
	if len(keys) == 0 {
		return nil, ErrProviderRequest
	}
	return keys, nil
}

func (c *Client) getMessageMetadata(ctx context.Context, accessToken, messageID string) (MessageMetadata, error) {
	endpoint, err := url.Parse(c.gmailAPIBaseURL + "/users/me/messages/" + url.PathEscape(messageID))
	if err != nil {
		return MessageMetadata{}, ErrNotConfigured
	}
	params := endpoint.Query()
	params.Set("format", "metadata")
	params.Add("metadataHeaders", "Subject")
	params.Add("metadataHeaders", "From")
	params.Set("fields", "id,threadId,internalDate,payload(headers(name,value))")
	endpoint.RawQuery = params.Encode()

	var message struct {
		ID           string `json:"id"`
		ThreadID     string `json:"threadId"`
		InternalDate string `json:"internalDate"`
		Payload      struct {
			Headers []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"headers"`
		} `json:"payload"`
	}
	if err := c.getJSON(ctx, accessToken, endpoint.String(), &message); err != nil {
		return MessageMetadata{}, err
	}
	item := MessageMetadata{MessageID: message.ID, ThreadID: message.ThreadID}
	if item.MessageID == "" {
		item.MessageID = messageID
	}
	for _, header := range message.Payload.Headers {
		switch strings.ToLower(header.Name) {
		case "subject":
			item.Subject = header.Value
		case "from":
			item.From = header.Value
		}
	}
	if millis, err := strconv.ParseInt(message.InternalDate, 10, 64); err == nil && millis > 0 {
		item.Received = time.UnixMilli(millis).UTC().Format(time.RFC3339)
	}
	return item, nil
}

func (c *Client) getJSON(ctx context.Context, accessToken, endpoint string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ErrNotConfigured
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	response, err := c.httpClient.Do(req)
	if err != nil {
		return ErrProviderRequest
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ErrProviderRequest
	}
	body, err := readLimited(response.Body, maxProviderBodyBytes)
	if err != nil || json.Unmarshal(body, target) != nil {
		return ErrProviderRequest
	}
	return nil
}

func readLimited(reader io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, errors.New("provider response exceeds safe limit")
	}
	return body, nil
}

func validAPIEndpoint(raw string) bool {
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.Fragment != "" {
		return false
	}
	if endpoint.Scheme == "https" {
		return true
	}
	if endpoint.Scheme != "http" {
		return false
	}
	host := endpoint.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
