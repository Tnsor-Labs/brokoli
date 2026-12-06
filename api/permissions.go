package api

import (
	"net/http"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/golang-jwt/jwt/v5"
)

// PermissionChecker validates user permissions against roles stored in the database.
type PermissionChecker struct {
	store store.Store
}

// NewPermissionChecker creates a new PermissionChecker.
func NewPermissionChecker(s store.Store) *PermissionChecker {
	return &PermissionChecker{store: s}
}

// GetUserPermissions returns what a role holds: the permissions the roles
// table lists for it, or every permission for a superadmin, which is not a
// row in the table. A role the table does not know holds nothing. It used
// to be read as a viewer, while the open-source route gate refused it
// outright, so the two disagreed about what such a person may do (#864).
//
// A checker without a store, as a test builds, reads the built-in roles.
func (pc *PermissionChecker) GetUserPermissions(userRole string, workspaceID string) []models.Permission {
	if userRole == string(RoleSuperAdmin) {
		return models.AllPermissions()
	}
	if pc == nil || pc.store == nil {
		for _, role := range models.DefaultRoles() {
			if role.ID == userRole {
				return role.Permissions
			}
		}
		return []models.Permission{}
	}
	role, err := pc.store.GetRole(userRole)
	if err != nil || role == nil {
		return []models.Permission{}
	}
	return role.Permissions
}

// HasPermission checks if the current request has a specific permission.
func (pc *PermissionChecker) HasPermission(r *http.Request, perm models.Permission) bool {
	claims := r.Context().Value("claims")
	if claims == nil {
		// An unconfigured system awaiting its first user is allowed
		// through — but only when JWTAuth said so. Absent claims used to
		// be read as open mode on their own, and that is also exactly
		// what a request looks like when no authentication middleware ran
		// at all: NewServer mounts JWTAuth only `if userStore != nil`, so
		// a user store that failed to build served every permission-gated
		// route to anyone, behind nothing but a WARNING in the log.
		return IsOpenMode(r)
	}
	mapClaims, ok := claims.(*jwt.MapClaims)
	if !ok || mapClaims == nil {
		return false
	}
	for _, p := range pc.requestPermissions(r, mapClaims) {
		if p == perm {
			return true
		}
	}
	return false
}

// requestPermissions returns what the request may do: the permissions
// RequestIdentityFunc resolved for it when it resolved any, otherwise those
// of the role its claims carry.
func (pc *PermissionChecker) requestPermissions(r *http.Request, claims *jwt.MapClaims) []models.Permission {
	perms, ok := RequestPermissions(r)
	if !ok {
		role, _ := (*claims)["role"].(string)
		perms = pc.GetUserPermissions(role, GetWorkspaceID(r))
	}
	// An agent (ADR-046) holds what its role grants and its owner holds,
	// never more than the person answering for it. Where a distribution
	// resolved the request's permissions (RequestIdentityFunc), it has
	// bound them to the owner already, as its own roles define them; only
	// what no agent may hold is withheld here.
	if isAgentClaims(claims) && ok {
		return agentPermissions(perms, perms)
	}
	if isAgentClaims(claims) {
		ownerRole, _ := (*claims)["owner_role"].(string)
		owner := models.AllPermissions()
		if ownerRole != string(RoleSuperAdmin) {
			owner = pc.GetUserPermissions(ownerRole, GetWorkspaceID(r))
		}
		perms = agentPermissions(perms, owner)
	}
	return perms
}

// RequirePermission returns middleware that checks for a specific permission.
func (pc *PermissionChecker) RequirePermission(perm models.Permission) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !pc.HasPermission(r, perm) {
				AuditAuthzDenial(r, "authz.permission_denied", "permission", string(perm), map[string]interface{}{
					"reason": "insufficient_permissions",
				})
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "insufficient permissions: " + string(perm),
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
