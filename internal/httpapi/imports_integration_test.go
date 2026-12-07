package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
)

func TestAgentcisImportDryRunIdempotencyConflictsAndContactSearch(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping import integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	firmID := uuid.New()
	if err := db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO firms (id, slug, name) VALUES ($1, $2, 'Import integration test')`,
			firmID, "test_"+strings.ReplaceAll(firmID.String(), "-", "")[:20])
		return err
	}); err != nil {
		t.Fatalf("create test firm: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := db.RunInTx(cleanupCtx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
			for _, table := range []string{"legacy_import_records", "client_checkins", "legacy_import_batches", "contacts"} {
				if _, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE firm_id = $1", firmID); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `DELETE FROM firms WHERE id = $1`, firmID); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Errorf("clean up import integration data: %v", err)
		}
	})

	store := auth.NewTokenStore(map[string]auth.Principal{
		"lawyer-token": {FirmID: firmID, Actor: "lawyer:import_test", Role: "lawyer"},
	})
	mux := NewMux(pool, store, nil, nil, nil)
	phone := "+61400000998"
	email := "synthetic-import@example.test"
	name := "Synthetic Import Contact"
	contact := map[string]any{
		"legacy_agentcis_id": int64(912345678),
		"full_name":          name,
		"phone_e164":         phone,
		"email":              email,
		"aliases":            []string{"Import Alias", "Import Alias"},
		"tags":               []string{"sample", "sample"},
	}
	sendImport := func(dryRun bool, contacts ...map[string]any) (*httptest.ResponseRecorder, agentcisImportResponse) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"dry_run": dryRun, "contacts": contacts})
		if err != nil {
			t.Fatalf("marshal import request: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/imports/agentcis/contacts", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer lawyer-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var response agentcisImportResponse
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode import response: %v", err)
			}
		}
		return rec, response
	}

	dryRunRec, dryRun := sendImport(true, contact)
	if dryRunRec.Code != http.StatusOK {
		t.Fatalf("dry-run status = %d, body=%s", dryRunRec.Code, dryRunRec.Body.String())
	}
	if dryRun.CreatedCount != 1 || dryRun.Results[0].Outcome != "would_create" {
		t.Fatalf("unexpected dry-run result: %+v", dryRun)
	}
	var dryRunContacts int
	if err := db.RunInReadOnlyTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM contacts WHERE firm_id = $1`, firmID).Scan(&dryRunContacts)
	}); err != nil {
		t.Fatalf("count dry-run contacts: %v", err)
	}
	if dryRunContacts != 0 {
		t.Fatalf("dry-run created %d contacts, want 0", dryRunContacts)
	}

	createdRec, created := sendImport(false, contact)
	if createdRec.Code != http.StatusOK || created.CreatedCount != 1 {
		t.Fatalf("create import = status %d, response %+v", createdRec.Code, created)
	}
	if strings.Contains(createdRec.Body.String(), name) || strings.Contains(createdRec.Body.String(), phone) || strings.Contains(createdRec.Body.String(), email) {
		t.Fatalf("import response leaked contact PII: %s", createdRec.Body.String())
	}

	updatedRec, updated := sendImport(false, contact)
	if updatedRec.Code != http.StatusOK || updated.UpdatedOrLinkedCount != 1 {
		t.Fatalf("repeat import = status %d, response %+v", updatedRec.Code, updated)
	}

	collision := map[string]any{
		"legacy_agentcis_id": int64(912345679),
		"full_name":          "Another Synthetic Contact",
		"phone_e164":         phone,
	}
	conflictRec, conflict := sendImport(false, collision)
	if conflictRec.Code != http.StatusOK || conflict.ConflictCount != 1 || conflict.Results[0].Outcome != "conflict" {
		t.Fatalf("collision import = status %d, response %+v", conflictRec.Code, conflict)
	}

	searchReq := httptest.NewRequest(http.MethodGet, "/api/contacts?q=Synthetic%20Import", nil)
	searchReq.Header.Set("Authorization", "Bearer lawyer-token")
	searchRec := httptest.NewRecorder()
	mux.ServeHTTP(searchRec, searchReq)
	if searchRec.Code != http.StatusOK || !strings.Contains(searchRec.Body.String(), name) {
		t.Fatalf("contact search status = %d, body=%s", searchRec.Code, searchRec.Body.String())
	}
}
