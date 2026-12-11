package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/obs"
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
	var logBuffer bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuffer, nil))
	metrics := obs.NewMetrics(nil)
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	t.Cleanup(func() {
		if err := tracerProvider.Shutdown(context.Background()); err != nil {
			t.Errorf("shutdown test tracer: %v", err)
		}
	})
	mux := NewMux(pool, store, nil, nil, nil,
		WithObservability(metrics, logger),
		WithTracer(tracerProvider.Tracer("mandala-crm")),
		WithUserAuthMiddleware(auth.TokenMiddleware(store)),
	)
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
		if rec.Code == http.StatusOK || rec.Code == http.StatusCreated {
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
	if createdRec.Code != http.StatusCreated || created.CreatedCount != 1 {
		t.Fatalf("create import = status %d, response %+v, logs=%s", createdRec.Code, created, logBuffer.String())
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

	const rojanPayload = `{
		"legacy_agentcis_id": 2030,
		"legacy_internal_id": "MANDALA:-2030",
		"client_identifier": null,
		"first_name": "Rojan",
		"last_name": "Shrestha",
		"dob": "1999-08-27",
		"gender": null,
		"country_of_passport": "NP",
		"passport_number": "TESTPASSPORTPII0001",
		"phone_e164": "+61400000997",
		"email": "rojan.synthetic@example.test",
		"secondary_email": "rojan.secondary.synthetic@example.test",
		"preferred_channel": "email",
		"address": {
			"street": "42 Synthetic Road",
			"city": "Exampletown",
			"state": "NSW",
			"postcode": "TEST-POSTCODE-01",
			"country": "AU"
		},
		"status": "client",
		"is_archived": false,
		"office_legacy_id": 1,
		"office_name": "Sydney Office",
		"assignee": {
			"legacy_id": 1,
			"full_name": "Synthetic Assignee PII",
			"email": "assignee.private.synthetic@example.test"
		},
		"visa_subclass": "500",
		"visa_type": "Student (500)",
		"visa_expiry_date": "2022-06-17",
		"visa_verified": false,
		"tags": ["online-form", "online-form"],
		"preferred_intake": null,
		"interested_services": [],
		"custom_fields": {"marker": "must-not-be-logged"},
		"sources": null,
		"source_created_at": "2022-02-16T10:48:04+11:00",
		"source_updated_at": "2026-11-12T14:01:29+11:00"
	}`
	sendCleanedPayload := func(payload string) (*httptest.ResponseRecorder, agentcisImportResponse) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/imports/agentcis/contacts", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer lawyer-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var response agentcisImportResponse
		if rec.Code == http.StatusOK || rec.Code == http.StatusCreated {
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode cleaned import response: %v", err)
			}
		}
		return rec, response
	}

	const exportShapeDryRun = `{
		"dry_run": true,
		"contacts": [{
			"id": 2032,
			"full_name": "Synthetic Dry Run Contact",
			"email": {"primary": "dryrun.primary@example.test", "secondary": "dryrun.secondary@example.test"},
			"phone": {"actual": "+447700900124", "formatted": "+44 7700 900124"},
			"address": {
				"street": "7 Synthetic Lane",
				"city": "Exampletown",
				"state": "NSW",
				"zip_code": "-",
				"country": {"name": "United Kingdom"},
				"country_of_passport": {"name": "Nepal"}
			},
			"assignee": {"id": 7},
			"preferred_intake": {"actual": "-", "formatted": ""},
			"status": "-",
			"comment": "synthetic note line one\nsynthetic note line two"
		}]
	}`
	exportDryRunRec, exportDryRun := sendCleanedPayload(exportShapeDryRun)
	if exportDryRunRec.Code != http.StatusOK || exportDryRun.CreatedCount != 1 ||
		exportDryRun.Results[0].Outcome != "would_create" {
		t.Fatalf("full export dry-run status = %d, counts %+v", exportDryRunRec.Code, exportDryRun)
	}
	for _, private := range []string{
		"Synthetic Dry Run Contact", "dryrun.primary@example.test", "dryrun.secondary@example.test",
		"+447700900124", "7 Synthetic Lane", "synthetic note line one",
	} {
		if strings.Contains(exportDryRunRec.Body.String(), private) {
			t.Fatalf("full export dry-run response leaked private data")
		}
	}
	if err := db.RunInReadOnlyTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM contacts
			WHERE firm_id = $1 AND legacy_agentcis_id = 2032`, firmID).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			t.Fatalf("full export dry-run created %d contacts, want 0", count)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify full export dry-run: %v", err)
	}

	cleanedRec, cleaned := sendCleanedPayload(rojanPayload)
	if cleanedRec.Code != http.StatusCreated || cleaned.CreatedCount != 1 || cleaned.Results[0].ContactID == "" {
		t.Fatalf("cleaned first import = status %d, counts %+v", cleanedRec.Code, cleaned)
	}
	for _, private := range []string{
		"Rojan", "Shrestha", "+61400000997", "rojan.synthetic@example.test",
		"42 Synthetic Road", "Exampletown", "must-not-be-logged",
	} {
		if strings.Contains(cleanedRec.Body.String(), private) {
			t.Fatalf("cleaned import response leaked private data")
		}
	}

	var cleanID uuid.UUID
	if err := cleanID.Scan(cleaned.Results[0].ContactID); err != nil {
		t.Fatalf("parse cleaned contact ID: %v", err)
	}
	if err := db.RunInReadOnlyTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		var firstName, lastName, street, city, state, country string
		var tagCount int
		if err := tx.QueryRow(ctx, `SELECT first_name, last_name, street, city, state, country, cardinality(tags)
			FROM contacts WHERE firm_id = $1 AND id = $2`, firmID, cleanID).
			Scan(&firstName, &lastName, &street, &city, &state, &country, &tagCount); err != nil {
			return err
		}
		if firstName != "Rojan" || lastName != "Shrestha" || street != "42 Synthetic Road" ||
			city != "Exampletown" || state != "NSW" || country != "AU" || tagCount != 1 {
			t.Fatalf("cleaned contact fields were not persisted")
		}
		var receipts int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit_receipts
			WHERE firm_id = $1 AND entity_type = 'contact' AND record_id = $2 AND action = 'agentcis_contact_upserted'`,
			firmID, cleanID).Scan(&receipts); err != nil {
			return err
		}
		if receipts != 1 {
			t.Fatalf("upsert audit receipts = %d, want 1", receipts)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify cleaned contact: %v", err)
	}

	cleanedArray, err := json.Marshal([]json.RawMessage{json.RawMessage(rojanPayload)})
	if err != nil {
		t.Fatalf("marshal cleaned contact array: %v", err)
	}
	reimportRec, reimport := sendCleanedPayload(string(cleanedArray))
	if reimportRec.Code != http.StatusOK || reimport.UpdatedOrLinkedCount != 1 ||
		reimport.Results[0].ContactID != cleaned.Results[0].ContactID {
		t.Fatalf("cleaned idempotent import = status %d, counts %+v", reimportRec.Code, reimport)
	}

	const flatPayload = `{
		"id": 5583,
		"full_name": "Synthetic Flat Contact",
		"dob": "1997-03-02",
		"visa_expiry_date": "2027-06-05",
		"country_of_passport_name": "TEST-COUNTRY-PASSPORT",
		"city": "Flat Exampletown",
		"phone": "0420332170",
		"email": "flat.synthetic@example.test",
		"preferred_channel": "Email",
		"branch": {"id": 1, "name": "Sydney Office"},
		"preferred_intake": {"actual": "-", "formatted": "-"},
		"created_at": {"actual": "2022-02-16T10:48:04+11:00", "formatted": "-"},
		"updated_at": {"actual": "2026-11-12T14:01:29+11:00", "formatted": "-"},
		"status": "-",
		"tag": "online-form",
		"tags": ["online-form", "priority"],
		"custom_fields": {"marker": "flat-private-marker"}
	}`
	flatRec, flat := sendCleanedPayload(flatPayload)
	if flatRec.Code != http.StatusCreated || flat.CreatedCount != 1 || flat.Results[0].ContactID == "" {
		t.Fatalf("flat first import = status %d, counts %+v", flatRec.Code, flat)
	}
	flatReimportRec, flatReimport := sendCleanedPayload(flatPayload)
	if flatReimportRec.Code != http.StatusOK || flatReimport.UpdatedOrLinkedCount != 1 ||
		flatReimport.Results[0].ContactID != flat.Results[0].ContactID {
		t.Fatalf("flat idempotent import = status %d, counts %+v", flatReimportRec.Code, flatReimport)
	}
	var flatID uuid.UUID
	if err := flatID.Scan(flat.Results[0].ContactID); err != nil {
		t.Fatalf("parse flat contact ID: %v", err)
	}
	if err := db.RunInReadOnlyTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		var fullName, phone, country, officeName, status string
		var preferredIntakeIsNull bool
		var tagCount int
		if err := tx.QueryRow(ctx, `SELECT full_name, phone_e164, country_of_passport, office_name, status,
			preferred_intake IS NULL, cardinality(tags)
			FROM contacts WHERE firm_id = $1 AND id = $2`, firmID, flatID).
			Scan(&fullName, &phone, &country, &officeName, &status, &preferredIntakeIsNull, &tagCount); err != nil {
			return err
		}
		if fullName != "Synthetic Flat Contact" || phone != "+61420332170" ||
			country != "TEST-COUNTRY-PASSPORT" || officeName != "Sydney Office" ||
			status != "Lead" || !preferredIntakeIsNull || tagCount != 2 {
			t.Fatalf("flat Agentcis values were not normalized")
		}
		return nil
	}); err != nil {
		t.Fatalf("verify flat contact: %v", err)
	}

	privateValues := []string{
		"Rojan", "Shrestha", "1999-08-27", "TESTPASSPORTPII0001", "+61400000997",
		"rojan.synthetic@example.test", "rojan.secondary.synthetic@example.test",
		"42 Synthetic Road", "Exampletown", "NSW", "TEST-POSTCODE-01",
		"Synthetic Assignee PII", "assignee.private.synthetic@example.test", "must-not-be-logged",
		"Synthetic Flat Contact", "1997-03-02", "2027-06-05", "TEST-COUNTRY-PASSPORT",
		"Flat Exampletown", "+61420332170", "flat.synthetic@example.test", "flat-private-marker",
		"Synthetic Dry Run Contact", "dryrun.primary@example.test", "dryrun.secondary@example.test",
		"+447700900124", "7 Synthetic Lane", "synthetic note line one", "synthetic note line two",
	}
	for _, private := range privateValues {
		if strings.Contains(logBuffer.String(), private) {
			t.Fatalf("import logs leaked private data")
		}
	}
	metricsRec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricsRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, private := range privateValues {
		if strings.Contains(metricsRec.Body.String(), private) {
			t.Fatalf("import metrics leaked private data")
		}
	}
	spans := spanRecorder.Ended()
	if len(spans) == 0 {
		t.Fatal("expected import spans")
	}
	var traceOutput strings.Builder
	for _, span := range spans {
		traceOutput.WriteString(fmt.Sprint(span.Name(), span.Attributes(), span.Events(), span.Status()))
	}
	for _, private := range privateValues {
		if strings.Contains(traceOutput.String(), private) {
			t.Fatalf("import spans leaked private data")
		}
	}
}
