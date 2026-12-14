package auth

import (
	"context"
	"errors"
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

// ClerkIdentityProvisioner resolves verified Clerk IDs to an active firm.
type ClerkIdentityProvisioner interface {
	ProvisionClerkIdentity(ctx context.Context, clerkOrgID, clerkUserID string) (uuid.UUID, bool, error)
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

// NewClerkMiddleware builds fail-closed Clerk session middleware with JIT identity provisioning.
func NewClerkMiddleware(secretKey, allowedOrigin string, provisioner ClerkIdentityProvisioner) (MiddlewareFunc, error) {
	return newClerkMiddleware(secretKey, allowedOrigin, provisioner)
}

func newClerkMiddleware(secretKey, allowedOrigin string, provisioner ClerkIdentityProvisioner, options ...clerkhttp.AuthorizationOption) (MiddlewareFunc, error) {
	secretKey = strings.TrimSpace(secretKey)
	allowedOrigin = strings.TrimSpace(allowedOrigin)
	if secretKey == "" {
		return nil, errors.New("CLERK_SECRET_KEY must be set")
	}
	if strings.TrimSpace(allowedOrigin) == "" {
		return nil, errors.New("ALLOWED_ORIGIN must be set")
	}
	if provisioner == nil {
		return nil, errors.New("Clerk identity provisioner must be set")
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

			organizationID := strings.TrimSpace(claims.ActiveOrganizationID)
			if organizationID == "" {
				slog.Warn("Clerk session rejected", "reason", "missing_active_organization")
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			role, canViewRestricted, ok := mapClerkOrganizationRole(claims.ActiveOrganizationRole)
			if !ok {
				slog.Warn("Clerk session rejected", "reason", "unsupported_organization_role")
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			firmID, active, err := provisioner.ProvisionClerkIdentity(r.Context(), organizationID, claims.Subject)
			if err != nil {
				slog.Error("Clerk identity provisioning failed")
				http.Error(w, "identity provisioning unavailable", http.StatusServiceUnavailable)
				return
			}
			if !active {
				slog.Warn("Clerk session rejected", "reason", "deleted_identity")
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if firmID == uuid.Nil {
				slog.Error("Clerk identity provisioning returned an invalid firm")
				http.Error(w, "identity provisioning unavailable", http.StatusServiceUnavailable)
				return
			}

			identity := ClerkIdentity{
				UserID:           claims.Subject,
				SessionID:        claims.SessionID,
				OrganizationID:   organizationID,
				OrganizationRole: claims.ActiveOrganizationRole,
			}
			ctx := context.WithValue(r.Context(), clerkIdentityKey{}, identity)
			ctx = WithContext(ctx, Principal{
				FirmID:            firmID,
				Actor:             claims.Subject,
				Role:              role,
				CanViewRestricted: canViewRestricted,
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

func mapClerkOrganizationRole(clerkRole string) (string, bool, bool) {
	switch clerkRole {
	case "org:admin":
		return "admin", false, true
	case "org:lawyer":
		return "lawyer", true, true
	case "org:consultant":
		return "consultant", false, true
	case "org:kiosk":
		return "kiosk", false, true
	case "org:member", "org:staff":
		return "staff", false, true
	default:
		return "", false, false
	}
}
