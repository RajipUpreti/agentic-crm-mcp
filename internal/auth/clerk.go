package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/clerk/clerk-sdk-go/v2"
	clerkhttp "github.com/clerk/clerk-sdk-go/v2/http"
	"github.com/google/uuid"
)

type clerkIdentityKey struct{}

// ClerkIdentity contains identity and organization claims verified by Clerk.
type ClerkIdentity struct {
	UserID           string
	SessionID        string
	OrganizationID   string
	OrganizationRole string
}

// ClerkIdentityFromContext returns the verified Clerk identity from ctx.
func ClerkIdentityFromContext(ctx context.Context) (ClerkIdentity, bool) {
	identity, ok := ctx.Value(clerkIdentityKey{}).(ClerkIdentity)
	return identity, ok && identity.UserID != ""
}

// RequireOrgAdmin allows only an authenticated session with an active org:admin role.
// Apply it inside Clerk authentication middleware on organization-admin handlers.
func RequireOrgAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := ClerkIdentityFromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if identity.OrganizationID == "" || identity.OrganizationRole != "org:admin" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ClerkRoleMapping maps a verified Clerk organization role to an application role.
type ClerkRoleMapping struct {
	Role              string `json:"role"`
	CanViewRestricted bool   `json:"can_view_restricted"`
}

type clerkOrganizationMapping struct {
	FirmID string                      `json:"firm_id"`
	Roles  map[string]ClerkRoleMapping `json:"roles"`
}

type clerkOrganization struct {
	firmID uuid.UUID
	roles  map[string]ClerkRoleMapping
}

// NewClerkMiddleware builds fail-closed Clerk session middleware.
func NewClerkMiddleware(secretKey, allowedOrigin, organizationMappingsJSON string) (MiddlewareFunc, error) {
	return newClerkMiddleware(secretKey, allowedOrigin, organizationMappingsJSON)
}

func newClerkMiddleware(secretKey, allowedOrigin, organizationMappingsJSON string, options ...clerkhttp.AuthorizationOption) (MiddlewareFunc, error) {
	secretKey = strings.TrimSpace(secretKey)
	allowedOrigin = strings.TrimSpace(allowedOrigin)
	if secretKey == "" {
		return nil, errors.New("CLERK_SECRET_KEY must be set")
	}
	if strings.TrimSpace(allowedOrigin) == "" {
		return nil, errors.New("ALLOWED_ORIGIN must be set")
	}
	organizations, err := parseClerkOrganizationMappings(organizationMappingsJSON)
	if err != nil {
		return nil, err
	}
	clerk.SetKey(secretKey)

	return func(next http.Handler) http.Handler {
		requireClaims := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := clerk.SessionClaimsFromContext(r.Context())
			if !ok || strings.TrimSpace(claims.Subject) == "" || strings.TrimSpace(claims.SessionID) == "" {
				slog.Warn("Clerk session rejected", "reason", "missing_verified_session_claims")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			organization, ok := organizations[claims.ActiveOrganizationID]
			if !ok {
				slog.Warn("Clerk session rejected", "reason", "organization_not_mapped")
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			roleMapping, ok := organization.roles[claims.ActiveOrganizationRole]
			if !ok {
				slog.Warn("Clerk session rejected", "reason", "organization_role_not_mapped")
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}

			identity := ClerkIdentity{
				UserID:           claims.Subject,
				SessionID:        claims.SessionID,
				OrganizationID:   claims.ActiveOrganizationID,
				OrganizationRole: claims.ActiveOrganizationRole,
			}
			ctx := context.WithValue(r.Context(), clerkIdentityKey{}, identity)
			ctx = WithContext(ctx, Principal{
				FirmID:            organization.firmID,
				Actor:             claims.Subject,
				Role:              roleMapping.Role,
				CanViewRestricted: roleMapping.CanViewRestricted,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})

		middlewareOptions := []clerkhttp.AuthorizationOption{
			clerkhttp.AuthorizedParty(func(authorizedParty string) bool {
				return authorizedParty == allowedOrigin
			}),
			clerkhttp.AuthorizationFailureHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				slog.Warn("Clerk session rejected", "reason", "verification_failed")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			})),
		}
		middlewareOptions = append(middlewareOptions, options...)
		return clerkhttp.WithHeaderAuthorization(middlewareOptions...)(requireClaims)
	}, nil
}

func parseClerkOrganizationMappings(raw string) (map[string]clerkOrganization, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON must be set")
	}

	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var configured map[string]clerkOrganizationMapping
	if err := decoder.Decode(&configured); err != nil {
		return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON must contain valid organization mappings")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON must contain one JSON object")
	}
	if len(configured) == 0 {
		return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON must contain at least one organization mapping")
	}

	organizations := make(map[string]clerkOrganization, len(configured))
	for organizationID, mapping := range configured {
		if !strings.HasPrefix(organizationID, "org_") || strings.TrimSpace(organizationID) != organizationID {
			return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON contains an invalid organization ID")
		}
		firmID, err := uuid.Parse(mapping.FirmID)
		if err != nil || firmID == uuid.Nil {
			return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON contains an invalid firm_id")
		}
		if len(mapping.Roles) == 0 {
			return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON organizations must define roles")
		}

		roles := make(map[string]ClerkRoleMapping, len(mapping.Roles))
		for organizationRole, roleMapping := range mapping.Roles {
			if strings.TrimSpace(organizationRole) == "" || strings.TrimSpace(organizationRole) != organizationRole {
				return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON contains an invalid organization role")
			}
			switch roleMapping.Role {
			case "staff", "lawyer", "admin", "consultant", "kiosk":
			default:
				return nil, errors.New("CLERK_ORG_FIRM_MAP_JSON contains an unsupported application role")
			}
			if roleMapping.CanViewRestricted && roleMapping.Role != "lawyer" && roleMapping.Role != "admin" {
				return nil, errors.New("only lawyer and admin roles may view restricted matters")
			}
			roles[organizationRole] = roleMapping
		}
		organizations[organizationID] = clerkOrganization{firmID: firmID, roles: roles}
	}
	return organizations, nil
}
