package httpapi

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
)

var corsAllowedHeaders = map[string]struct{}{
	"accept":               {},
	"authorization":        {},
	"content-type":         {},
	"last-event-id":        {},
	"mcp-protocol-version": {},
	"mcp-session-id":       {},
}

// NewCORSMiddleware returns exact-origin CORS handling for browser API requests.
func NewCORSMiddleware(allowedOrigin string) (func(http.Handler) http.Handler, error) {
	allowedOrigin = strings.TrimSpace(allowedOrigin)
	if allowedOrigin == "" || allowedOrigin == "*" {
		return nil, errors.New("ALLOWED_ORIGIN must be one explicit origin")
	}
	origin, err := url.Parse(allowedOrigin)
	if err != nil || origin.Scheme == "" || origin.Host == "" ||
		origin.User != nil || origin.Path != "" || origin.RawQuery != "" ||
		origin.Fragment != "" || origin.String() != allowedOrigin {
		return nil, errors.New("ALLOWED_ORIGIN must be an origin without path, query, or fragment")
	}
	if origin.Scheme != "https" && !(origin.Scheme == "http" && isLoopbackHost(origin.Hostname())) {
		return nil, errors.New("ALLOWED_ORIGIN must use HTTPS except for loopback development")
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestOrigin := r.Header.Get("Origin")
			if requestOrigin != "" && requestOrigin != allowedOrigin {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if requestOrigin != "" {
				w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
				w.Header().Add("Vary", "Origin")
			}

			if r.Method == http.MethodOptions {
				if requestOrigin == "" {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				if !validPreflightMethod(r.Header.Get("Access-Control-Request-Method")) {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				if !validPreflightHeaders(r.Header.Get("Access-Control-Request-Headers")) {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, Last-Event-ID, Mcp-Protocol-Version, Mcp-Session-Id")
				w.Header().Set("Access-Control-Expose-Headers", "Mcp-Protocol-Version, Mcp-Session-Id")
				w.Header().Set("Access-Control-Max-Age", "600")
				w.Header().Add("Vary", "Access-Control-Request-Method")
				w.Header().Add("Vary", "Access-Control-Request-Headers")
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validPreflightHeaders(raw string) bool {
	for _, header := range strings.Split(raw, ",") {
		header = strings.ToLower(strings.TrimSpace(header))
		if header == "" {
			continue
		}
		if _, ok := corsAllowedHeaders[header]; !ok {
			return false
		}
	}
	return true
}

func validPreflightMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodDelete:
		return true
	default:
		return false
	}
}
