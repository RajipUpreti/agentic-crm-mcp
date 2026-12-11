package auth

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// Principal represents an authenticated caller scoped to a single firm.
type Principal struct {
	FirmID            uuid.UUID
	Actor             string
	Role              string
	CanViewRestricted bool
}

// MiddlewareFunc authenticates a request before passing it to the next handler.
type MiddlewareFunc func(http.Handler) http.Handler

type contextKey struct{}

// WithContext returns a copy of ctx carrying principal.
func WithContext(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, p)
}

// FromContext extracts the authenticated Principal from ctx.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(contextKey{}).(Principal)
	return p, ok && p.FirmID != uuid.Nil
}

// TokenStore maps bearer tokens to firm-scoped Principals.
type TokenStore struct {
	entries []tokenEntry
}

type tokenEntry struct {
	token     string
	principal Principal
}

// NewTokenStore creates a TokenStore from a map of bearer token -> Principal.
func NewTokenStore(tokens map[string]Principal) *TokenStore {
	entries := make([]tokenEntry, 0, len(tokens))
	for tok, p := range tokens {
		if tok == "" || p.FirmID == uuid.Nil {
			continue
		}
		entries = append(entries, tokenEntry{token: tok, principal: p})
	}
	return &TokenStore{entries: entries}
}

// TokenMiddleware returns middleware that authenticates a bearer token from store.
func TokenMiddleware(store *TokenStore) MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if !strings.HasPrefix(authHeader, prefix) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			token := strings.TrimSpace(strings.TrimPrefix(authHeader, prefix))
			principal, ok := store.Authenticate(token)
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithContext(r.Context(), principal)))
		})
	}
}

// Authenticate validates a bearer token using constant-time comparison.
func (s *TokenStore) Authenticate(token string) (Principal, bool) {
	if s == nil || token == "" {
		return Principal{}, false
	}
	var matched Principal
	var found bool
	for _, entry := range s.entries {
		if subtle.ConstantTimeCompare([]byte(token), []byte(entry.token)) == 1 {
			matched = entry.principal
			found = true
		}
	}
	return matched, found
}

// Middleware requires a valid Authorization: Bearer <token> header and rejects unauthenticated requests with 401.
func Middleware(store *TokenStore, next http.Handler) http.Handler {
	return TokenMiddleware(store)(next)
}
