package api

import (
	"log"
	"net/http"
	"strings"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
)

// registerAuthRoutes registers signing in, the caller's own account and the
// other accounts.
func registerAuthRoutes(r *chi.Mux, s store.Store, users *UserStore, pc *PermissionChecker) {
	loginLimiter := RateLimiter(3) // 3 req/s for auth — prevents brute force
	r.With(loginLimiter).Post("/api/auth/login", withSessionCookie(LoginHandler(users), r))
	r.Post("/api/auth/logout", logoutHandler(users))
	r.Post("/api/auth/users/{id}/end-sessions", endUserSessionsHandler(users))
	// Self-service signup is registered by enterprise platform provider
	r.Get("/api/auth/me", MeHandler(s, users))
	r.Post("/api/auth/session", sessionCookieHandler)
	r.Get("/api/auth/me/permissions", myPermissionsHandler(pc))
	r.Get("/api/auth/users", ListUsersHandler(users))
	r.Post("/api/auth/users", CreateUserHandler(users))
	r.Get("/api/auth/setup", setupStateHandler(users))
	r.Get("/api/auth/methods", authMethodsHandler)
	r.Post("/api/auth/admin-reset-password", adminResetPasswordHandler(users))
	// #604: the calling user edits their own profile. The account
	// comes from the token, so this route needs no authorisation
	// beyond being authenticated.
	r.Put("/api/auth/me/profile", UpdateProfileHandler(users))
	r.Post("/api/auth/change-password", changePasswordHandler(users))
}

// registerOAuthRoutes registers OAuth for MCP clients (ADR-046 phase 5):
// discovery and the authorization server's endpoints sit outside /api (no
// session); the approval itself is an authenticated API call.
func registerOAuthRoutes(r chi.Router, users *UserStore) {
	r.Get("/.well-known/oauth-protected-resource", oauthProtectedResource)
	r.Get("/.well-known/oauth-protected-resource/api/mcp", oauthProtectedResource)
	r.Get("/.well-known/oauth-authorization-server", oauthAuthorizationServer)
	r.With(RateLimiter(2)).Post("/oauth/register", oauthRegister(users))
	r.Get("/oauth/authorize", oauthAuthorize(users))
	r.With(RateLimiter(10)).Post("/oauth/token", oauthToken(users))
	r.Post("/oauth/revoke", oauthRevoke(users))
	r.Get("/api/oauth/authorize", oauthRequestInfo(users))
	r.Post("/api/oauth/authorize", oauthDecide(users))
	r.Get("/api/oauth/connections", oauthConnections(users))
	r.Delete("/api/oauth/connections/{id}", oauthDisconnect(users))
}

// registerAgents registers agent identities (ADR-046 phase 2), the triggers that
// start their work (ADR-047) and their messages with people (ADR-048). key seals
// the secrets of triggers, as it does the credentials of connections.
func registerAgents(r chi.Router, users *UserStore, pc *PermissionChecker, key *crypto.Config) {
	registerAgentRoutes(r, users, pc)
	if ts, err := NewTriggerStore(users.db, key); err != nil {
		log.Printf("agent triggers unavailable: %v", err)
	} else {
		registerAgentTriggerRoutes(r, users, pc, ts)
	}
	if ms, err := NewMessageStore(users.db); err != nil {
		log.Printf("agent messages unavailable: %v", err)
	} else {
		registerMessageRoutes(r, users, pc, ms)
	}
}

// sessionCookieHandler gives a browser that holds a token a session cookie.
func sessionCookieHandler(w http.ResponseWriter, r *http.Request) {
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bearer token required"})
		return
	}
	SetSessionCookie(w, r, strings.TrimPrefix(authHeader, "Bearer "))
	w.WriteHeader(http.StatusNoContent)
}

// myPermissionsHandler lists what the caller may do.
func myPermissionsHandler(pc *PermissionChecker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := r.Context().Value("claims")
		if claims == nil {
			// Open mode — return all permissions
			writeJSON(w, http.StatusOK, models.AllPermissions())
			return
		}
		mapClaims, ok := claims.(*jwt.MapClaims)
		if !ok || mapClaims == nil {
			writeJSON(w, http.StatusOK, []models.Permission{})
			return
		}
		writeJSON(w, http.StatusOK, pc.requestPermissions(r, mapClaims))
	}
}

// setupStateHandler says whether the first account is still to be made.
func setupStateHandler(users *UserStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A database outage is not a fresh install: answering
		// "needs_setup: true" here would send a provisioned system's
		// operators to the bootstrap screen.
		count, err := users.UserCountErr()
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "cannot determine setup state",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"needs_setup": count == 0,
		})
	}
}

// adminResetPasswordHandler sets the password of an account that the caller
// administers.
func adminResetPasswordHandler(users *UserStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UserID      string `json:"user_id"`
			NewPassword string `json:"new_password"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if !mayAdministerUser(w, r, users, "admin_reset_password", req.UserID) {
			return
		}
		if err := users.AdminResetPassword(req.UserID, req.NewPassword); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		AuditLog(r, "auth.password_reset", "auth", req.UserID, nil, map[string]any{"success": true})
		writeJSON(w, http.StatusOK, map[string]string{"status": "password reset"})
	}
}

// changePasswordHandler changes the caller's own password.
func changePasswordHandler(users *UserStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claimsRaw := r.Context().Value("claims")
		claims, _ := claimsRaw.(*jwt.MapClaims)
		if claims == nil {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		var req struct {
			CurrentPassword string `json:"current_password"`
			NewPassword     string `json:"new_password"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		userID, _ := (*claims)["sub"].(string)
		if err := users.ChangePassword(userID, req.CurrentPassword, req.NewPassword); err != nil {
			AuditLog(r, "auth.password_change", "auth", userID, nil, map[string]any{"success": false})
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		AuditLog(r, "auth.password_change", "auth", userID, nil, map[string]any{"success": true})
		// That ended the caller's session too. They are still here, so
		// they get a new one.
		answer := map[string]string{"status": "password changed"}
		addRenewedSession(w, r, userID, answer)
		writeJSON(w, http.StatusOK, answer)
	}
}
