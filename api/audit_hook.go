package api

import (
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/golang-jwt/jwt/v5"
)

// Global audit logger — set by RegisterRoutes from the extensions registry.
var auditLogger extensions.AuditLogger

// AuditAuthEvent records an authentication event (login success/failure,
// logout, password change) that happens without a usable authenticated
// request context — at login there are no claims yet, so the normal AuditLog
// path cannot derive the actor. The username and client IP are passed
// explicitly; these events are not tenant-scoped (no org_id), so they chain
// under the global scope. A no-op when audit logging is not enabled.
func AuditAuthEvent(username, ip, action string, success bool, extra map[string]any) {
	if auditLogger == nil {
		return
	}
	after := map[string]any{"success": success}
	maps.Copy(after, extra)
	auditLogger.Log(extensions.AuditEntry{
		Timestamp:  time.Now(),
		Username:   username,
		Action:     action,
		Resource:   "auth",
		ResourceID: username,
		After:      after,
		IP:         ip,
	})
}

// hasAuthenticatedActor reports whether the request carries usable
// authentication claims with a subject. It is the guard that keeps denial
// auditing to real actors.
func hasAuthenticatedActor(r *http.Request) bool {
	claims, ok := r.Context().Value("claims").(*jwt.MapClaims)
	if !ok || claims == nil {
		return false
	}
	sub, err := claims.GetSubject()
	return err == nil && sub != ""
}

// AuditAuthzDenial records an authorization denial made against an
// authenticated actor: an RBAC permission check, a workspace/tenant-scope
// check, an admin-role gate, or a cross-tenant visibility failure.
//
// Anonymous requests (no usable claims) are deliberately NOT recorded. A
// denial to an unauthenticated caller is login noise already covered by the
// auth events, and recording it would let an unauthenticated scanner flood
// the append-only audit log with one chained row per blocked request. The
// signal here is a known actor probing or being denied something they cannot
// reach, which is the insider-access and privilege-escalation case an
// incident responder needs.
//
// resource/resourceID name what was denied; detail carries the reason and,
// where relevant, the required permission. A no-op when audit logging is off.
func AuditAuthzDenial(r *http.Request, action, resource, resourceID string, detail map[string]any) {
	if auditLogger == nil {
		return
	}
	if !hasAuthenticatedActor(r) {
		return
	}
	AuditLog(r, action, resource, resourceID, nil, detail)
}

// AuditLog records an action if audit logging is enabled.
func AuditLog(r *http.Request, action, resource, resourceID string, before, after map[string]any) {
	if auditLogger == nil {
		return
	}

	userID := ""
	username := ""
	if claims, ok := r.Context().Value("claims").(*jwt.MapClaims); ok && claims != nil {
		if sub, err := claims.GetSubject(); err == nil {
			userID = sub
		}
		if u, ok := (*claims)["username"].(string); ok {
			username = u
		}
	}

	// Stamp the tenant onto every entry. The audit query filters by the
	// caller's org — that is the isolation boundary and it is applied
	// server-side — so an entry written without one can never be read
	// back through the API. Everything recorded from here (pipelines,
	// connections, variables, runs) was landing in the table with no
	// org and disappearing from the audit view: on a live instance, 66
	// of 67 stored entries were unreachable, leaving "who changed this
	// connection?" unanswerable by the product while the row sat in the
	// database. Enterprise handlers already set this; core did not.
	entry := extensions.AuditEntry{
		Timestamp:  time.Now(),
		UserID:     userID,
		Username:   username,
		Action:     action,
		Resource:   resource,
		ResourceID: resourceID,
		Before:     before,
		After:      after,
		IP:         CallerIP(r),
	}
	if orgID := auditOrgID(r, userID); orgID != "" {
		entry.Metadata = map[string]any{"org_id": orgID}
	}
	// What the sender or a proxy said, which anyone can make up.
	if claimed := strings.Join(r.Header.Values("X-Forwarded-For"), ", "); claimed != "" {
		if entry.Metadata == nil {
			entry.Metadata = map[string]any{}
		}
		entry.Metadata["forwarded_for"] = claimed[:min(len(claimed), 256)]
	}
	// An agent's action says it was an agent, whose, and for whom.
	if claims, ok := r.Context().Value("claims").(*jwt.MapClaims); ok && isAgentClaims(claims) {
		if entry.Metadata == nil {
			entry.Metadata = map[string]any{}
		}
		entry.Metadata["actor_kind"] = UserKindAgent
		for _, k := range []string{"owner_id", "on_behalf_of", "token_name"} {
			if v, _ := (*claims)[k].(string); v != "" {
				entry.Metadata[k] = v
			}
		}
	}
	auditLogger.Log(entry)
}

// auditOrgID resolves the tenant to label an audit entry with, trying
// three sources in order of authority.
//
// The request context is the server-resolved answer, but only routes
// behind the enterprise org middleware have it — the pipeline,
// connection and variable handlers do not, which is why stamping from
// the context alone still left their entries tenant-less and therefore
// invisible to the org-filtered audit query.
//
// The session token is the next best source: it is signed by this
// server and already carries org_id for exactly this kind of labelling.
// Failing both, the org resolver maps the user to their org directly.
//
// This is a label on a record of something that already happened, not
// an authorization decision — the audit query keeps deriving the
// caller's own org server-side, so a token cannot widen what its holder
// can read.
func auditOrgID(r *http.Request, userID string) string {
	if orgID := GetOrgIDFromRequest(r); orgID != "" {
		return orgID
	}
	if claims, ok := r.Context().Value("claims").(*jwt.MapClaims); ok && claims != nil {
		if orgID, ok := (*claims)["org_id"].(string); ok && orgID != "" {
			return orgID
		}
	}
	if OrgResolverFunc != nil && userID != "" {
		return OrgResolverFunc(userID)
	}
	return ""
}
