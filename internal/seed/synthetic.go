package seed

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
)

// Deterministic Phase 1 synthetic firm IDs.
var (
	LegalFirmID   = uuid.MustParse("01930000-0000-7000-8000-000000000001")
	ConsultFirmID = uuid.MustParse("01930000-0000-7000-8000-000000000002")
)

// LoadTokenStoreFromEnv builds a TokenStore from MANDALA_TOKENS_JSON, or synthetic dev tokens when MANDALA_DEV_MODE=true.
func LoadTokenStoreFromEnv() (*auth.TokenStore, error) {
	if raw := os.Getenv("MANDALA_TOKENS_JSON"); raw != "" {
		var entries map[string]auth.Principal
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			return nil, err
		}
		if entries == nil {
			entries = make(map[string]auth.Principal)
		}
		if err := addMetricsToken(entries); err != nil {
			return nil, err
		}
		return auth.NewTokenStore(entries), nil
	}
	if os.Getenv("MANDALA_DEV_MODE") == "true" {
		entries := map[string]auth.Principal{
			"dev-legal-staff-token": {
				FirmID:            LegalFirmID,
				Actor:             "staff:legal_1",
				Role:              "staff",
				CanViewRestricted: false,
			},
			"dev-legal-lawyer-token": {
				FirmID:            LegalFirmID,
				Actor:             "lawyer:legal_lead",
				Role:              "lawyer",
				CanViewRestricted: true,
			},
			"dev-consult-staff-token": {
				FirmID:            ConsultFirmID,
				Actor:             "staff:consult_1",
				Role:              "staff",
				CanViewRestricted: false,
			},
			"dev-legal-kiosk-token": {
				FirmID: LegalFirmID,
				Actor:  "kiosk:legal_reception",
				Role:   "kiosk",
			},
			"dev-consult-kiosk-token": {
				FirmID: ConsultFirmID,
				Actor:  "kiosk:consult_reception",
				Role:   "kiosk",
			},
			"dev-sms-system-token": {
				FirmID: LegalFirmID,
				Actor:  "system:sms_harness",
				Role:   "system",
			},
		}
		if err := addMetricsToken(entries); err != nil {
			return nil, err
		}
		return auth.NewTokenStore(entries), nil
	}
	entries := make(map[string]auth.Principal)
	if err := addMetricsToken(entries); err != nil {
		return nil, err
	}
	return auth.NewTokenStore(entries), nil
}

func addMetricsToken(entries map[string]auth.Principal) error {
	token := strings.TrimSpace(os.Getenv("PROMETHEUS_BEARER_TOKEN"))
	if token == "" {
		return nil
	}
	if token == "dev-prometheus-token" && os.Getenv("MANDALA_DEV_MODE") != "true" {
		return errors.New("dev Prometheus bearer token cannot be used when MANDALA_DEV_MODE is disabled")
	}
	if existing, ok := entries[token]; ok && (existing.Role != "metrics" || existing.FirmID != LegalFirmID) {
		return errors.New("PROMETHEUS_BEARER_TOKEN conflicts with an existing application token")
	}
	entries[token] = auth.Principal{
		FirmID: LegalFirmID,
		Actor:  "system:prometheus",
		Role:   "metrics",
	}
	return nil
}

// ApplySynthetic inserts idempotent synthetic Phase 1 records across Mandala Legal and Mandala Consultancy.
func ApplySynthetic(ctx context.Context, pool *pgxpool.Pool) error {
	if err := seedLegalFirm(ctx, pool); err != nil {
		return err
	}
	return seedConsultancyFirm(ctx, pool)
}

func seedLegalFirm(ctx context.Context, pool *pgxpool.Pool) error {
	c1 := uuid.MustParse("01930000-0001-7000-8000-000000000001")
	c2 := uuid.MustParse("01930000-0001-7000-8000-000000000002")
	c3 := uuid.MustParse("01930000-0001-7000-8000-000000000003")
	m1 := uuid.MustParse("01930000-0002-7000-8000-000000000001")
	m2 := uuid.MustParse("01930000-0002-7000-8000-000000000002")
	t1 := uuid.MustParse("01930000-0003-7000-8000-000000000001")
	t2 := uuid.MustParse("01930000-0003-7000-8000-000000000002")
	t3 := uuid.MustParse("01930000-0003-7000-8000-000000000003")

	return db.RunInTx(ctx, pool, LegalFirmID, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO firms (id, slug, name) VALUES ($1, 'mandala_legal', 'Mandala Legal (Synthetic)')
			ON CONFLICT (id) DO NOTHING`, LegalFirmID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO contacts (id, firm_id, office_name, full_name, phone_e164, is_shared_number, preferred_channel, safe_contact_notes)
			VALUES
				($2, $1, 'Sydney Office', 'Aarav Sharma', '+61400000101', false, 'sms', 'Verified mobile for synthetic demo'),
				($3, $1, 'Sydney Office', 'Bina Gurung', '+61400000102', true, 'call', 'Shared household number; verify identity first'),
				($4, $1, 'Melbourne Office', 'Aarav Sharma', '+61400000103', false, 'email', 'Same-name disambiguation synthetic contact')
			ON CONFLICT (id) DO NOTHING`, LegalFirmID, c1, c2, c3); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO matters (id, firm_id, mandala_id, service_type, case_reference, title, stage, is_restricted, restricted_reason)
			VALUES
				($2, $1, 'MND-MAT-L001', 'migration_visa', 'LEG-2026-001', 'Subclass 482 Visa Follow-up', 'active', false, NULL),
				($3, $1, 'MND-MAT-L002', 'protection_visa', 'LEG-2026-SEC', 'Confidential Protection Review', 'review', true, 'sensitive_protection_file')
			ON CONFLICT (id) DO NOTHING`, LegalFirmID, m1, m2); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, firm_id, mandala_id, matter_id, contact_id, reason, owner, status, next_action)
			VALUES
				($2, $1, 'MND-TSK-L001', $3, $4, 'Confirm employer nomination documents', 'staff:legal_1', 'open', 'Call primary applicant and prepare SMS callback'),
				($5, $1, 'MND-TSK-L002', $3, $6, 'Follow up shared family contact verification', 'staff:legal_1', 'waiting', 'Await callback confirmation'),
				($7, $1, 'MND-TSK-L003', $8, $4, 'Restricted protection matter review', 'lawyer:legal_lead', 'open', 'Supervising lawyer only')
			ON CONFLICT (id) DO NOTHING`, LegalFirmID, t1, m1, c1, t2, c2, t3, m2); err != nil {
			return err
		}
		return nil
	})
}

func seedConsultancyFirm(ctx context.Context, pool *pgxpool.Pool) error {
	c1 := uuid.MustParse("01930000-0011-7000-8000-000000000001")
	m1 := uuid.MustParse("01930000-0012-7000-8000-000000000001")
	t1 := uuid.MustParse("01930000-0013-7000-8000-000000000001")

	return db.RunInTx(ctx, pool, ConsultFirmID, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO firms (id, slug, name) VALUES ($1, 'mandala_consultancy', 'Mandala Consultancy (Synthetic)')
			ON CONFLICT (id) DO NOTHING`, ConsultFirmID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO contacts (id, firm_id, office_name, full_name, phone_e164, is_shared_number, preferred_channel)
			VALUES ($2, $1, 'Sydney Office', 'Sita Adhikari', '+61400000201', false, 'sms')
			ON CONFLICT (id) DO NOTHING`, ConsultFirmID, c1); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO matters (id, firm_id, mandala_id, service_type, case_reference, title, stage, is_restricted)
			VALUES ($2, $1, 'MND-MAT-C001', 'education_placement', 'CON-2026-001', 'Master of IT Offer Acceptance', 'active', false)
			ON CONFLICT (id) DO NOTHING`, ConsultFirmID, m1); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, firm_id, mandala_id, matter_id, contact_id, reason, owner, status, next_action)
			VALUES ($2, $1, 'MND-TSK-C001', $3, $4, 'Confirm CoE fee receipt', 'staff:consult_1', 'open', 'Call student before 4pm AEST')
			ON CONFLICT (id) DO NOTHING`, ConsultFirmID, t1, m1, c1); err != nil {
			return err
		}
		return nil
	})
}
