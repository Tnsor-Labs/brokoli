package api

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
	"github.com/golang-jwt/jwt/v5"
)

const workspaceKey = "workspace_id"

// WorkspaceMiddleware extracts workspace ID from X-Workspace-ID header,
// sanitizes it, validates ownership, and adds it to the request context.
func WorkspaceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsID := r.Header.Get("X-Workspace-ID")
		if wsID == "" {
			wsID = models.DefaultWorkspaceID
		}
		wsID = sanitizeWorkspaceID(wsID)

		// Single-tenant: this build has no workspace registry, no way to
		// create a second workspace, and no page that can navigate to one,
		// so the header names nothing it can be checked against. Honouring
		// it anyway does not scope a request, it files it under a name
		// nobody can reach: a stale value left in a browser by some other
		// instance hides every existing row behind an empty 200 -- not an
		// error a caller can react to -- and new rows are written where the
		// operator cannot list them. The header is a multi-tenant input, so
		// a build with no tenant resolver ignores it (#231).
		if UserWorkspaceResolverFunc == nil {
			wsID = models.DefaultWorkspaceID
		}

		if isWorkspacePublicRoute(r) {
			ctx := context.WithValue(r.Context(), workspaceKey, wsID)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// In multi-tenant mode, resolve the default to an owned workspace and
		// reject explicit cross-workspace requests instead of silently falling
		// back to another tenant scope.
		if UserWorkspaceResolverFunc != nil {
			userID := getUserIDFromRequest(r)
			if userID == "" {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
				return
			}
			userWorkspaces := UserWorkspaceResolverFunc(userID)
			// A token minted for one workspace acts in that workspace only,
			// and its scope sees no other (ADR-049). Its claim was set and
			// never read, so the token reached every workspace its creator
			// belongs to.
			if bound := tokenWorkspace(r); bound != "" {
				if !slices.Contains(userWorkspaces, bound) || (wsID != models.DefaultWorkspaceID && wsID != bound) {
					AuditAuthzDenial(r, "authz.workspace_denied", "workspace", wsID, map[string]interface{}{"reason": "token_bound_workspace_mismatch"})
					writeJSON(w, http.StatusForbidden, map[string]string{"error": "workspace access denied"})
					return
				}
				userWorkspaces = []string{bound}
			}
			if len(userWorkspaces) == 0 {
				AuditAuthzDenial(r, "authz.workspace_denied", "workspace", wsID, map[string]interface{}{"reason": "no_workspace_membership"})
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "no workspace access"})
				return
			}
			if wsID == models.DefaultWorkspaceID {
				wsID = userWorkspaces[0]
			} else {
				owned := false
				for _, uw := range userWorkspaces {
					owned = owned || uw == wsID
				}
				if !owned {
					AuditAuthzDenial(r, "authz.workspace_denied", "workspace", wsID, map[string]interface{}{"reason": "workspace_not_owned"})
					writeJSON(w, http.StatusForbidden, map[string]string{"error": "workspace access denied"})
					return
				}
			}
			// The request's tenancy scope (ADR-049), from the membership
			// just resolved, so handlers do not resolve it again.
			ctx := context.WithValue(r.Context(), workspaceKey, wsID)
			ctx = tenancy.WithScope(ctx, scopeFor(GetOrgIDFromRequest(r), wsID, userWorkspaces, requestActor(r)))
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		ctx := context.WithValue(r.Context(), workspaceKey, wsID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func isWorkspacePublicRoute(r *http.Request) bool {
	path := r.URL.Path
	return isPublicCapabilitiesRequest(r) ||
		// The data plane carries its own authorization: an opaque
		// capability naming one object, plus the worker identity blobAuth
		// resolves. A worker holds no session and belongs to no user, so
		// resolving a workspace for it is not a check that can succeed --
		// it just answers 401 before blobAuth is ever reached.
		//
		// Only visible in a multi-tenant deployment. With no workspace
		// resolver the branch below is skipped entirely, so every
		// single-tenant test passed while every reference-based task
		// input on a real fleet got 401.
		//
		// isDataPlaneBlobRequest, not a path prefix: it matches on
		// segment shape and reads RawPath, so a caller cannot reach this
		// exemption by burying "blobs" in some other route (the parser
		// differential behind GHSA-jxjf-p7pv-22m9).
		isDataPlaneBlobRequest(r) ||
		!strings.HasPrefix(path, "/api/") ||
		strings.HasPrefix(path, "/api/auth/") ||
		strings.HasPrefix(path, "/api/workers/") ||
		strings.HasPrefix(path, "/api/invites/") ||
		strings.HasPrefix(path, "/api/samples/") ||
		// The webhook routes by shape, as the auth middleware matches
		// them. A substring test let any POST whose path contained
		// "/webhook" (a GitHub owner of that name in a repository sync,
		// say) skip the membership check below and act in whatever
		// workspace its header named.
		isWebhookTriggerRequest(r)
}

// getUserIDFromRequest extracts the user ID from JWT claims in the request context.
func getUserIDFromRequest(r *http.Request) string {
	claims, ok := r.Context().Value("claims").(*jwt.MapClaims)
	if !ok || claims == nil {
		return ""
	}
	sub, _ := (*claims)["sub"].(string)
	return sub
}

// sanitizeWorkspaceID only allows alphanumeric characters, hyphens, and underscores.
func sanitizeWorkspaceID(id string) string {
	clean := make([]byte, 0, len(id))
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			clean = append(clean, c)
		}
	}
	if len(clean) == 0 {
		return models.DefaultWorkspaceID
	}
	return string(clean)
}

// effectiveWorkspace names the workspace a list should be scoped to, and
// reports whether the caller can see anything at all.
//
// GetWorkspaceID answers "default" for a session that has not named a
// workspace, which in a single-tenant install is the right answer and the
// only workspace there is. In an organization it is not: the caller's
// pipelines sit in a workspace of their own, so filtering on "default"
// would show them an empty list while their work is one header away. The
// resolver knows which workspaces they belong to, so the first of those
// stands in until they choose one, matching the workspace the middleware
// would have filed the request under.
//
// ok is false only when an organization member belongs to no workspace at
// all. That is not an error and not "show everything": there is nothing
// they may see, so the caller answers with an empty list.
//
// A workspace the caller does not belong to is never the answer, even when
// the request names it: the request scope refuses it (computeScope), and
// ok is false.
func effectiveWorkspace(r *http.Request) (wsID string, ok bool) {
	wsID = GetWorkspaceID(r)
	if GetOrgIDFromRequest(r) == "" || UserWorkspaceResolverFunc == nil {
		return wsID, true
	}
	if getUserIDFromRequest(r) == "" {
		return wsID, true
	}
	s := RequestScope(r)
	if !s.Valid() {
		return "", false
	}
	return s.Workspace, true
}

// writeWorkspace resolves the workspace a create writes into. A body that
// names none, or "default", gets the workspace the request acts in. A body that names one
// must name the workspace this request was authorized for: the permission
// that let the write through was checked there, and a workspace_id from
// the body is otherwise a way to write into somebody else's. ok is false
// when it names any other, and when an organization member belongs to no
// workspace at all.
func writeWorkspace(r *http.Request, bodyWS string) (wsID string, ok bool) {
	if bodyWS != "" && bodyWS != models.DefaultWorkspaceID {
		if GetOrgIDFromRequest(r) == "" {
			return bodyWS, true
		}
		current, ok := effectiveWorkspace(r)
		return bodyWS, ok && current == bodyWS
	}
	if GetOrgIDFromRequest(r) != "" && UserWorkspaceResolverFunc != nil {
		if getUserIDFromRequest(r) == "" {
			return "", false
		}
		// The workspace the request acts in, where its permissions were
		// checked (ADR-049). The caller's first workspace was used, so a
		// create made while working in another went into that one.
		// Someone in an organization but in none of its workspaces has
		// nowhere to write; effectiveWorkspace says so.
		return effectiveWorkspace(r)
	}
	return GetWorkspaceID(r), true
}

// GetWorkspaceID returns the workspace ID from the request context.
func GetWorkspaceID(r *http.Request) string {
	if ws, ok := r.Context().Value(workspaceKey).(string); ok && ws != "" {
		return ws
	}
	return models.DefaultWorkspaceID
}

// UserWorkspaceResolverFunc resolves workspace IDs for a user (set by enterprise).
var UserWorkspaceResolverFunc func(userID string) []string

// tokenWorkspace is the workspace a token was minted for, from its
// "workspace_id" claim, or "" for a login session or a token for no one
// workspace.
func tokenWorkspace(r *http.Request) string {
	claims, ok := r.Context().Value("claims").(*jwt.MapClaims)
	if !ok || claims == nil {
		return ""
	}
	ws, _ := (*claims)["workspace_id"].(string)
	return ws
}
