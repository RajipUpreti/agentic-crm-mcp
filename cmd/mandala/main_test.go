package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mandala-crm/mandala/internal/httpapi"
)

func TestRootGetHandler(t *testing.T) {
	handler := httpapi.NewMux(nil, nil, nil, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "welcome to CRM api" {
		t.Fatalf("GET / body = %q, want %q", got, "welcome to CRM api")
	}

	postReq := httptest.NewRequest(http.MethodPost, "/", nil)
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / status = %d, want %d", postRec.Code, http.StatusMethodNotAllowed)
	}

	notFoundReq := httptest.NewRequest(http.MethodGet, "/other", nil)
	notFoundRec := httptest.NewRecorder()
	handler.ServeHTTP(notFoundRec, notFoundReq)
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("GET /other status = %d, want %d", notFoundRec.Code, http.StatusNotFound)
	}
}
