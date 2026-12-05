package api

import (
	"net/http"
	"strings"

	"github.com/Tnsor-Labs/brokoli/store"
)

// SetSessionCookie establishes the browser session used by both HTTP and
// WebSocket authentication.
func SetSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     "brokoli_session",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   86400,
	})
}

// ClearSessionCookie removes the browser session cookie.
func ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     "brokoli_session",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func requestIsHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// WriteJSONPublic is an exported wrapper for writeJSON, used by enterprise extensions.
func WriteJSONPublic(w http.ResponseWriter, status int, data interface{}) {
	writeJSON(w, status, data)
}

// WriteErrorPublic is an exported wrapper for writeError, used by enterprise extensions.
func WriteErrorPublic(w http.ResponseWriter, status int, message string) {
	writeError(w, status, message)
}

// ValidatePassword is an exported wrapper for validatePassword, used by enterprise signup.
func ValidatePassword(password string) error {
	return validatePassword(password)
}

// ParsePageParamsPublic is an exported wrapper for ParsePageParams, used by enterprise handlers.
func ParsePageParamsPublic(r *http.Request) store.PageParams {
	return ParsePageParams(r)
}

// PaginatePublic is an exported wrapper for PaginateSlice, used by enterprise handlers.
func PaginatePublic(items interface{}, total int, params store.PageParams) store.PageResult {
	return PaginateSlice(items, total, params)
}

// OrgIDContextKey is the context key used by enterprise OrgMiddleware to store the org ID.
// Enterprise sets this; open source reads it for multi-tenant scoping.
type OrgIDContextKey struct{}

// OrgResolverFunc resolves the org ID for a given user ID.
// Set by enterprise platform to include org_id in JWT claims.
var OrgResolverFunc func(userID string) string

// UserOrganizationsFunc lists every organization a user belongs to. When
// set, an admin may reset the password only of a user whose sole
// organization is the admin's current one: an account that is also in
// another organization is not that admin's to take over. When nil, the
// primary organizations from OrgResolverFunc are compared instead.
var UserOrganizationsFunc func(userID string) ([]string, error)

// FeatureGateFunc checks if the requesting user's plan includes a feature.
// Set by enterprise. Returns true if allowed, false if blocked.
// When nil (community edition), all features are allowed.
var FeatureGateFunc func(r *http.Request, feature string) bool

// AuthMethodsFunc returns the OAuth provider names currently configured
// (e.g. "github", "google", "keycloak"). Set by enterprise's platform
// provider based on which credentials are actually present.
// When nil (community edition), no OAuth providers are available.
var AuthMethodsFunc func() []string

// PasswordLoginEnabledFunc lets an enterprise integration disable local
// password authentication while retaining the core login route and its
// session-cookie behavior. When nil, password login remains enabled.
var PasswordLoginEnabledFunc func() bool

// RequireFeature middleware blocks access if the user's plan doesn't include the feature.
// In community edition (FeatureGateFunc nil), all features are allowed.
func RequireFeature(feature string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if FeatureGateFunc != nil && !FeatureGateFunc(r, feature) {
				writeError(w, http.StatusForbidden, "this feature requires a plan upgrade")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// DenyOrgAccess writes a 404 for resources that don't belong to the user's org.
// Uses 404 instead of 403 to avoid leaking resource existence.
//
// This is the single choke point for cross-tenant denials, so the attempt is
// audited here (for an authenticated actor) rather than at each of its many
// callers: a signed-in actor reaching for a resource outside their tenant is
// exactly the isolation-breach signal an auditor needs. The client still sees
// an undifferentiated 404 — the audit entry records the reach, not the
// existence of the target.
func DenyOrgAccess(w http.ResponseWriter, r *http.Request) {
	AuditAuthzDenial(r, "authz.cross_tenant_denied", "org_resource", "", map[string]interface{}{
		"reason": "resource_outside_actor_tenant",
		"path":   r.URL.Path,
		"method": r.Method,
	})
	writeError(w, http.StatusNotFound, "not found")
}

// GetOrgIDFromRequest extracts the org ID set by enterprise OrgMiddleware.
// Returns "" if no org context is set (community edition).
func GetOrgIDFromRequest(r *http.Request) string {
	if v := r.Context().Value(OrgIDContextKey{}); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}
