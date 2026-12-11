package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCORSMiddlewareHandlesAllowedPreflightBeforeProtectedHandler(t *testing.T) {
	called := false
	cors, err := NewCORSMiddleware("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	handler := cors(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))

	req := httptest.NewRequest(http.MethodOptions, "/api/contacts", nil)
	req.Header.Set("Origin", "https://app.example.test")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	if called {
		t.Fatal("preflight reached protected handler")
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.test" {
		t.Fatalf("allow-origin = %q", got)
	}
	if rec.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("CORS must not enable cookie credentials")
	}
}

func TestCORSMiddlewareRejectsOtherOriginsAndUnapprovedHeaders(t *testing.T) {
	cors, err := NewCORSMiddleware("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	handler := cors(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	wrongOrigin := httptest.NewRequest(http.MethodGet, "/api/contacts", nil)
	wrongOrigin.Header.Set("Origin", "https://attacker.example")
	wrongOriginRec := httptest.NewRecorder()
	handler.ServeHTTP(wrongOriginRec, wrongOrigin)
	if wrongOriginRec.Code != http.StatusForbidden {
		t.Fatalf("wrong origin status = %d, want %d", wrongOriginRec.Code, http.StatusForbidden)
	}

	unapprovedHeader := httptest.NewRequest(http.MethodOptions, "/api/contacts", nil)
	unapprovedHeader.Header.Set("Origin", "https://app.example.test")
	unapprovedHeader.Header.Set("Access-Control-Request-Method", http.MethodPost)
	unapprovedHeader.Header.Set("Access-Control-Request-Headers", "x-user-id")
	unapprovedHeaderRec := httptest.NewRecorder()
	handler.ServeHTTP(unapprovedHeaderRec, unapprovedHeader)
	if unapprovedHeaderRec.Code != http.StatusForbidden {
		t.Fatalf("unapproved preflight header status = %d, want %d", unapprovedHeaderRec.Code, http.StatusForbidden)
	}

	unapprovedMethod := httptest.NewRequest(http.MethodOptions, "/api/contacts", nil)
	unapprovedMethod.Header.Set("Origin", "https://app.example.test")
	unapprovedMethod.Header.Set("Access-Control-Request-Method", http.MethodPut)
	unapprovedMethodRec := httptest.NewRecorder()
	handler.ServeHTTP(unapprovedMethodRec, unapprovedMethod)
	if unapprovedMethodRec.Code != http.StatusForbidden {
		t.Fatalf("unapproved preflight method status = %d, want %d", unapprovedMethodRec.Code, http.StatusForbidden)
	}
}

func TestCORSMiddlewareRejectsUnsafeOrigins(t *testing.T) {
	for _, origin := range []string{
		"",
		"*",
		"https://app.example.test/path",
		"http://app.example.test",
	} {
		if _, err := NewCORSMiddleware(origin); err == nil {
			t.Errorf("NewCORSMiddleware(%q) succeeded, want error", origin)
		}
	}
}
