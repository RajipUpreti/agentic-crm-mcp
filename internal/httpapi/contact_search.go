package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mandala-crm/mandala/internal/auth"
	"github.com/mandala-crm/mandala/internal/db"
	"github.com/mandala-crm/mandala/internal/db/sqlc"
	"github.com/mandala-crm/mandala/internal/obs"
)

type contactSearchResult struct {
	ID               string `json:"id"`
	FirmID           string `json:"firm_id"`
	FullName         string `json:"full_name"`
	PhoneE164        string `json:"phone_e164,omitempty"`
	Email            string `json:"email,omitempty"`
	IsSharedNumber   bool   `json:"is_shared_number"`
	PreferredChannel string `json:"preferred_channel,omitempty"`
}

func searchContactsHandler(pool *pgxpool.Pool, logger *slog.Logger) http.Handler {
	queries := sqlc.New()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		searchText := strings.TrimSpace(r.URL.Query().Get("q"))
		if len(searchText) > 200 {
			http.Error(w, "search query is too long", http.StatusBadRequest)
			return
		}
		limit := int32(50)
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 32)
			if err != nil || parsed < 1 || parsed > 100 {
				http.Error(w, "limit must be between 1 and 100", http.StatusBadRequest)
				return
			}
			limit = int32(parsed)
		}

		ctx, span := otel.Tracer("mandala-crm").Start(r.Context(), "contact.search",
			trace.WithAttributes(attribute.String("firm_id", p.FirmID.String())),
		)
		defer span.End()
		rows, err := db.RunInTxWithResult(ctx, pool, p.FirmID, func(ctx context.Context, tx pgx.Tx) ([]sqlc.SearchContactsRow, error) {
			return queries.SearchContacts(ctx, tx, sqlc.SearchContactsParams{
				FirmID: p.FirmID, SearchText: searchText, LimitRows: limit,
			})
		})
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "contact search failed")
			attrs := append([]any{"firm_id", p.FirmID.String()}, obs.PgErrorAttrs(err)...)
			obs.LoggerFromContext(ctx, logger).Error("contact search failed", attrs...)
			http.Error(w, "failed to search contacts", http.StatusInternalServerError)
			return
		}
		items := make([]contactSearchResult, 0, len(rows))
		for _, row := range rows {
			item := contactSearchResult{
				ID: row.ID.String(), FirmID: row.FirmID.String(), FullName: row.FullName,
				IsSharedNumber: row.IsSharedNumber,
			}
			if row.PhoneE164.Valid {
				item.PhoneE164 = row.PhoneE164.String
			}
			if row.Email.Valid {
				item.Email = row.Email.String
			}
			if row.PreferredChannel.Valid {
				item.PreferredChannel = row.PreferredChannel.String
			}
			items = append(items, item)
		}
		span.SetAttributes(attribute.Int("result_count", len(items)))
		writeJSON(w, http.StatusOK, map[string]any{"contacts": items})
	})
}
