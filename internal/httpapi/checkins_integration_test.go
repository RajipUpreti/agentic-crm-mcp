package httpapi

import (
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

func TestCheckinsTenantIsolationRestrictedAccessAndKioskPrivacy(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping check-in integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	legalFirmID, otherFirmID := uuid.New(), uuid.New()
	legalContacts := []uuid.UUID{uuid.New(), uuid.New()}
	otherContactID := uuid.New()
	restrictedMatterID := uuid.New()
	if err := createIntegrationFirm(ctx, pool, legalFirmID); err != nil {
		t.Fatalf("create legal test firm: %v", err)
	}
	if err := createIntegrationFirm(ctx, pool, otherFirmID); err != nil {
		t.Fatalf("create other test firm: %v", err)
	}
	for _, contactID := range legalContacts {
		if err := createIntegrationContact(ctx, pool, legalFirmID, contactID, "+61400000888"); err != nil {
			t.Fatalf("create legal test contact: %v", err)
		}
	}
	if err := createIntegrationContact(ctx, pool, otherFirmID, otherContactID, "+61400000888"); err != nil {
		t.Fatalf("create other-firm test contact: %v", err)
	}
	if err := db.RunInTx(ctx, pool, legalFirmID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO matters (id, firm_id, mandala_id, service_type, case_reference, title, stage, is_restricted)
			VALUES ($1, $2, $3, 'migration_visa', $4, 'Synthetic restricted test matter', 'review', true)`,
			restrictedMatterID, legalFirmID, "TEST-MAT-"+uuid.NewString()[:8], "TEST-CASE-"+uuid.NewString()[:8])
		return err
	}); err != nil {
		t.Fatalf("create restricted test matter: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		for _, firmID := range []uuid.UUID{legalFirmID, otherFirmID} {
			if err := db.RunInTx(cleanupCtx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `DELETE FROM client_checkins WHERE firm_id = $1`, firmID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `DELETE FROM contacts WHERE firm_id = $1`, firmID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `DELETE FROM matters WHERE firm_id = $1`, firmID); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `DELETE FROM firms WHERE id = $1`, firmID)
				return err
			}); err != nil {
				t.Errorf("clean up check-in test firm: %v", err)
			}
		}
	})

	store := auth.NewTokenStore(map[string]auth.Principal{
		"legal-staff":  {FirmID: legalFirmID, Actor: "staff:checkin_test", Role: "staff"},
		"legal-lawyer": {FirmID: legalFirmID, Actor: "lawyer:checkin_test", Role: "lawyer", CanViewRestricted: true},
		"other-staff":  {FirmID: otherFirmID, Actor: "staff:other_test", Role: "staff"},
		"legal-kiosk":  {FirmID: legalFirmID, Actor: "kiosk:checkin_test", Role: "kiosk"},
	})
	mux := NewMux(pool, store, nil, nil, nil, WithUserAuthMiddleware(auth.TokenMiddleware(store)))
	post := func(path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	kioskRec := post("/api/checkins", "legal-kiosk", `{"mode":"in_office","visitor_name":"Synthetic Visitor","phone_e164":"+61400000888"}`)
	if kioskRec.Code != http.StatusCreated {
		t.Fatalf("kiosk check-in status = %d, body=%s", kioskRec.Code, kioskRec.Body.String())
	}
	if strings.Contains(kioskRec.Body.String(), "Synthetic Visitor") || strings.Contains(kioskRec.Body.String(), legalContacts[0].String()) {
		t.Fatalf("kiosk response leaked visitor or contact details: %s", kioskRec.Body.String())
	}
	var kioskResponse struct {
		CheckinID string `json:"checkin_id"`
		State     string `json:"state"`
	}
	if err := json.Unmarshal(kioskRec.Body.Bytes(), &kioskResponse); err != nil {
		t.Fatalf("decode kiosk response: %v", err)
	}
	if kioskResponse.State != "needs_disambiguation" {
		t.Fatalf("kiosk check-in state = %q, want needs_disambiguation", kioskResponse.State)
	}

	foreignContactRec := post("/api/checkins", "legal-staff", `{"mode":"online_waiting","visitor_name":"Synthetic Visitor","contact_id":"`+otherContactID.String()+`"}`)
	if foreignContactRec.Code != http.StatusNotFound {
		t.Fatalf("cross-firm contact link status = %d, want 404", foreignContactRec.Code)
	}
	restrictedRec := post("/api/checkins", "legal-staff", `{"mode":"online_waiting","visitor_name":"Synthetic Visitor","matter_id":"`+restrictedMatterID.String()+`"}`)
	if restrictedRec.Code != http.StatusForbidden {
		t.Fatalf("restricted matter check-in status = %d, want 403", restrictedRec.Code)
	}
	lawyerRec := post("/api/checkins", "legal-lawyer", `{"mode":"online_waiting","visitor_name":"Synthetic Visitor","matter_id":"`+restrictedMatterID.String()+`"}`)
	if lawyerRec.Code != http.StatusCreated {
		t.Fatalf("lawyer restricted matter check-in status = %d, body=%s", lawyerRec.Code, lawyerRec.Body.String())
	}
	var lawyerResponse struct {
		CheckinID string `json:"checkin_id"`
	}
	if err := json.Unmarshal(lawyerRec.Body.Bytes(), &lawyerResponse); err != nil {
		t.Fatalf("decode lawyer check-in response: %v", err)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/checkins", nil)
	listReq.Header.Set("Authorization", "Bearer legal-staff")
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK || strings.Contains(listRec.Body.String(), lawyerResponse.CheckinID) {
		t.Fatalf("ordinary staff check-in list exposed restricted matter: status=%d body=%s", listRec.Code, listRec.Body.String())
	}

	otherListReq := httptest.NewRequest(http.MethodGet, "/api/checkins", nil)
	otherListReq.Header.Set("Authorization", "Bearer other-staff")
	otherListRec := httptest.NewRecorder()
	mux.ServeHTTP(otherListRec, otherListReq)
	if otherListRec.Code != http.StatusOK || strings.Contains(otherListRec.Body.String(), kioskResponse.CheckinID) {
		t.Fatalf("cross-firm check-in list exposed record: status=%d body=%s", otherListRec.Code, otherListRec.Body.String())
	}

	transitionRec := post("/api/checkins/"+lawyerResponse.CheckinID+"/state", "legal-staff", `{"state":"completed"}`)
	if transitionRec.Code != http.StatusForbidden {
		t.Fatalf("ordinary staff transition of restricted matter check-in status = %d, want 403", transitionRec.Code)
	}
}

func createIntegrationFirm(ctx context.Context, pool *pgxpool.Pool, firmID uuid.UUID) error {
	return db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		slug := "test_" + strings.ReplaceAll(firmID.String(), "-", "")[:20]
		_, err := tx.Exec(ctx, `INSERT INTO firms (id, slug, name) VALUES ($1, $2, 'Synthetic integration test')`, firmID, slug)
		return err
	})
}

func createIntegrationContact(ctx context.Context, pool *pgxpool.Pool, firmID, contactID uuid.UUID, phone string) error {
	return db.RunInTx(ctx, pool, firmID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO contacts (id, firm_id, full_name, phone_e164, is_shared_number, aliases, tags, interested_services, education_degree_levels, custom_fields)
			VALUES ($1, $2, 'Synthetic Check-in Contact', $3, false, '{}', '{}', '{}', '{}', '{}'::jsonb)`,
			contactID, firmID, phone)
		return err
	})
}
