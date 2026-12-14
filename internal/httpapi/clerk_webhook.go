package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	svix "github.com/svix/svix-webhooks/v2/go"

	"github.com/mandala-crm/mandala/internal/db"
)

const maxClerkWebhookBytes = 1 << 20

type clerkWebhookEvent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

func clerkWebhookHandler(pool *pgxpool.Pool, signingSecret string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signingSecret = strings.TrimSpace(signingSecret)
		if signingSecret == "" {
			http.Error(w, "Clerk webhook verification is not configured", http.StatusServiceUnavailable)
			return
		}
		verifier, err := svix.NewWebhook(signingSecret)
		if err != nil {
			http.Error(w, "Clerk webhook verification is not configured", http.StatusServiceUnavailable)
			return
		}

		payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxClerkWebhookBytes))
		if err != nil {
			http.Error(w, "invalid webhook body", http.StatusBadRequest)
			return
		}
		if err := verifier.Verify(payload, r.Header); err != nil {
			http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
			return
		}

		var event clerkWebhookEvent
		if err := json.Unmarshal(payload, &event); err != nil || event.Type == "" || len(event.Data) == 0 {
			http.Error(w, "invalid Clerk webhook event", http.StatusBadRequest)
			return
		}

		var processErr error
		switch event.Type {
		case "organization.created", "organization.updated", "organization.deleted":
			var organization struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				Slug string `json:"slug"`
			}
			if err := json.Unmarshal(event.Data, &organization); err != nil || organization.ID == "" {
				http.Error(w, "invalid Clerk organization event", http.StatusBadRequest)
				return
			}
			processErr = db.UpsertClerkOrganization(r.Context(), pool, organization.ID, organization.Name, organization.Slug, event.Type == "organization.deleted")
		case "user.created", "user.updated", "user.deleted":
			var user struct {
				ID                    string `json:"id"`
				FirstName             string `json:"first_name"`
				LastName              string `json:"last_name"`
				PrimaryEmailAddressID string `json:"primary_email_address_id"`
				EmailAddresses        []struct {
					ID           string `json:"id"`
					EmailAddress string `json:"email_address"`
				} `json:"email_addresses"`
			}
			if err := json.Unmarshal(event.Data, &user); err != nil || user.ID == "" {
				http.Error(w, "invalid Clerk user event", http.StatusBadRequest)
				return
			}
			email := ""
			for _, address := range user.EmailAddresses {
				if address.ID == user.PrimaryEmailAddressID {
					email = address.EmailAddress
					break
				}
			}
			if email == "" && len(user.EmailAddresses) > 0 {
				email = user.EmailAddresses[0].EmailAddress
			}
			fullName := strings.Join(strings.Fields(user.FirstName+" "+user.LastName), " ")
			processErr = db.UpsertClerkUser(r.Context(), pool, user.ID, email, fullName, event.Type == "user.deleted")
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if processErr != nil {
			http.Error(w, "Clerk webhook processing failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
