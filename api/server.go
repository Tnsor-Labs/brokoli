package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/mcpserver"
	"github.com/Tnsor-Labs/brokoli/pkg/sodp"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
)

// Server is the main HTTP server for Broked.
type Server struct {
	router    *chi.Mux
	port      int
	sodp      *sodp.Server
	ext       *extensions.Registry
	evictDone chan struct{} // closed on shutdown to stop state eviction
}

// NewServer creates a fully configured HTTP server.
func NewServer(port int, s store.Store, e *engine.Engine, uiFS fs.FS, auth *AuthConfig, userStore *UserStore, sched *engine.Scheduler, ext *extensions.Registry, cryptoCfg ...*crypto.Config) *Server {
	r := chi.NewRouter()
	metrics := NewMetrics()
	r.Use(MetricsMiddleware(metrics))
	r.Use(Logger)
	r.Use(SecurityHeaders)
	r.Use(CORS)
	r.Use(RateLimiter(200))   // 200 req/s per IP
	r.Use(RequestTimeout(60)) // 60s default timeout for API requests

	// Auth layers
	if auth != nil {
		r.Use(APIKeyAuth(auth))
	}
	if ext != nil && ext.Auth != nil && ext.Auth.Enabled() {
		r.Use(withPublicAuthBypass(ext.Auth.Middleware()))
		log.Printf("Enterprise: SSO (%s) enabled", ext.Auth.Name())
	}
	if userStore != nil {
		InitJWTSecret()
		r.Use(JWTAuth(userStore))
	}
	// Workspace ownership depends on the identity populated by JWTAuth.
	r.Use(WorkspaceMiddleware)
	// And the identity an embedding application refines depends on both.
	r.Use(RequestIdentity)

	// Observability endpoints (outside /api, no auth required)
	r.Get("/health", HealthHandler(s))
	r.Get("/metrics", PrometheusHandler(metrics, s, e, sched))

	// SODP state server replaces the old WebSocket hub.
	// Engine events are bridged into state mutations with delta fanout.
	sodpSrv := sodp.NewServer()
	sodpWorkspaceIsolation(sodpSrv, s)
	bridgeCh := make(chan sodp.BridgeEvent, 512)
	sodp.Bridge(sodpSrv, bridgeCh)

	// Evict completed run state after 30 minutes (prevents unbounded memory growth)
	evictDone := make(chan struct{})
	sodpSrv.StartEviction(30*time.Minute, 5*time.Minute, evictDone)

	// Local engine events (all-in-one mode and the API's own engine instance).
	go func() {
		for ev := range e.Events() {
			bridgeCh <- modelEventToBridge(ev)
		}
	}()

	// Distributed mode: subscribe to the EventBus and forward worker-published
	// events into the same bridge channel. In all-in-one mode without any
	// remote workers, this subscriber sits idle. In distributed mode, this is
	// the only path that delivers events from worker pods to the API's SODP
	// fanout — the API's own engine.Events() is empty because workers run jobs.
	if ext != nil && ext.EventBus != nil {
		startEventBusBridge(ext.EventBus, bridgeCh)
	}

	// Enterprise: Git sync webhook
	if ext != nil && ext.GitSync != nil && ext.GitSync.Enabled() {
		r.Post("/api/git/webhook", ext.GitSync.WebhookHandler())
		log.Println("Enterprise: Git sync enabled")
	}

	pc := NewPermissionChecker(s)
	RegisterRoutes(r, s, e, sodpSrv, sched, ext, userStore, cryptoCfg...)

	// Auth routes
	if userStore != nil {
		loginLimiter := RateLimiter(3) // 3 req/s for auth — prevents brute force
		r.With(loginLimiter).Post("/api/auth/login", withSessionCookie(LoginHandler(userStore), r))
		r.Post("/api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
			ClearSessionCookie(w, r)
			AuditLog(r, "auth.logout", "auth", "", nil, nil)
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		})
		// Self-service signup is registered by enterprise platform provider
		r.Get("/api/auth/me", MeHandler(s))
		// OAuth for MCP clients (ADR-046 phase 5): discovery and the
		// authorization server's endpoints sit outside /api (no session);
		// the approval itself is an authenticated API call.
		r.Get("/.well-known/oauth-protected-resource", oauthProtectedResource)
		r.Get("/.well-known/oauth-protected-resource/api/mcp", oauthProtectedResource)
		r.Get("/.well-known/oauth-authorization-server", oauthAuthorizationServer)
		r.With(RateLimiter(2)).Post("/oauth/register", oauthRegister(userStore))
		r.Get("/oauth/authorize", oauthAuthorize(userStore))
		r.With(RateLimiter(10)).Post("/oauth/token", oauthToken(userStore))
		r.Post("/oauth/revoke", oauthRevoke(userStore))
		r.Get("/api/oauth/authorize", oauthRequestInfo(userStore))
		r.Post("/api/oauth/authorize", oauthDecide(userStore))
		r.Get("/api/oauth/connections", oauthConnections(userStore))
		r.Delete("/api/oauth/connections/{id}", oauthDisconnect(userStore))
		r.Post("/api/auth/session", func(w http.ResponseWriter, req *http.Request) {
			authHeader := req.Header.Get("Authorization")
			if !strings.HasPrefix(authHeader, "Bearer ") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bearer token required"})
				return
			}
			SetSessionCookie(w, req, strings.TrimPrefix(authHeader, "Bearer "))
			w.WriteHeader(http.StatusNoContent)
		})
		r.Get("/api/auth/me/permissions", func(w http.ResponseWriter, req *http.Request) {
			claims := req.Context().Value("claims")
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
			writeJSON(w, http.StatusOK, pc.requestPermissions(req, mapClaims))
		})
		// Agent identities (ADR-046 phase 2), and the triggers that start
		// their work (ADR-047). Trigger secrets are sealed with the key
		// that protects connection credentials.
		registerAgentRoutes(r, userStore, pc)
		var triggerKey *crypto.Config
		if len(cryptoCfg) > 0 {
			triggerKey = cryptoCfg[0]
		}
		if ts, err := NewTriggerStore(userStore.db, triggerKey); err != nil {
			log.Printf("agent triggers unavailable: %v", err)
		} else {
			registerAgentTriggerRoutes(r, userStore, pc, ts)
		}
		// Messages between agents and people (ADR-048).
		if ms, err := NewMessageStore(userStore.db); err != nil {
			log.Printf("agent messages unavailable: %v", err)
		} else {
			registerMessageRoutes(r, userStore, pc, ms)
		}
		r.Get("/api/auth/users", ListUsersHandler(userStore))
		r.Post("/api/auth/users", CreateUserHandler(userStore))
		r.Get("/api/auth/setup", func(w http.ResponseWriter, r *http.Request) {
			// A database outage is not a fresh install: answering
			// "needs_setup: true" here would send a provisioned system's
			// operators to the bootstrap screen.
			count, err := userStore.UserCountErr()
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
					"error": "cannot determine setup state",
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"needs_setup": count == 0,
			})
		})
		r.Get("/api/auth/methods", authMethodsHandler)
		r.Post("/api/auth/admin-reset-password", func(w http.ResponseWriter, r *http.Request) {
			claimsRaw := r.Context().Value("claims")
			claims, _ := claimsRaw.(*jwt.MapClaims)
			if claims == nil {
				writeError(w, http.StatusUnauthorized, "authentication required")
				return
			}
			role, _ := (*claims)["role"].(string)
			if role != "admin" && role != "superadmin" {
				AuditAuthzDenial(r, "authz.admin_denied", "admin_reset_password", "", map[string]interface{}{"reason": "admin_role_required"})
				writeError(w, http.StatusForbidden, "admin role required")
				return
			}
			var req struct {
				UserID      string `json:"user_id"`
				NewPassword string `json:"new_password"`
			}
			if err := decodeJSON(w, r, &req); err != nil {
				writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			if role != "superadmin" {
				if msg := resetPasswordRefusal(r, userStore, req.UserID); msg != "" {
					AuditAuthzDenial(r, "authz.admin_denied", "admin_reset_password", req.UserID, map[string]interface{}{"reason": "reset_target_refused"})
					writeError(w, http.StatusForbidden, msg)
					return
				}
			}
			if err := userStore.AdminResetPassword(req.UserID, req.NewPassword); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "password reset"})
		})
		// #604: the calling user edits their own profile. The account
		// comes from the token, so this route needs no authorisation
		// beyond being authenticated.
		r.Put("/api/auth/me/profile", UpdateProfileHandler(userStore))
		r.Post("/api/auth/change-password", func(w http.ResponseWriter, r *http.Request) {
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
			if err := userStore.ChangePassword(userID, req.CurrentPassword, req.NewPassword); err != nil {
				AuditLog(r, "auth.password_change", "auth", userID, nil, map[string]interface{}{"success": false})
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			AuditLog(r, "auth.password_change", "auth", userID, nil, map[string]interface{}{"success": true})
			writeJSON(w, http.StatusOK, map[string]string{"status": "password changed"})
		})
	}

	// Agents (ADR-046): MCP over Streamable HTTP. Every tool is a request
	// to this router, as the MCP request's sender, so the routes above and
	// their middleware decide what an agent may do; /api/mcp itself is
	// authenticated like any API path.
	r.Handle("/api/mcp", mcpserver.HTTPHandler(r, buildVersion))

	// Serve embedded UI (or fallback)
	if uiFS != nil {
		r.Get("/*", uiHandler(uiFS))
	} else {
		r.Get("/*", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, placeholderHTML)
		})
	}

	return &Server{router: r, port: port, sodp: sodpSrv, ext: ext, evictDone: evictDone}
}

// uiHandler serves the UI bundle: a file that exists as itself, and
// index.html for any other path, so the client-side router can take it.
//
// Except under /assets/: those are the build's hashed script and style
// files, and one that is not there belongs to another build. A tab opened
// before a deploy asks for its old files; answering with index.html (200,
// text/html) made the browser report "error loading dynamically imported
// module" instead of a missing file, and taught nothing to retry. They get
// a 404, never cached, so the page can tell and load the new version.
func uiHandler(uiFS fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		path := req.URL.Path
		if path == "/" {
			path = "/index.html"
		}
		if f, err := uiFS.Open(path[1:]); err == nil {
			f.Close()
			// Hashed file names: a file's content never changes.
			if strings.HasPrefix(path, "/assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			http.FileServerFS(uiFS).ServeHTTP(w, req)
			return
		}
		if strings.HasPrefix(path, "/assets/") {
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, req)
			return
		}
		indexData, err := fs.ReadFile(uiFS, "index.html")
		if err != nil {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(indexData)
	}
}

// NewMinimalServer creates a lightweight HTTP server exposing only the
// observability surface — /health, /metrics, and (when sched != nil)
// /health/leader — with none of NewServer's UI/auth/user-account/route
// machinery. It exists for --mode scheduler and --mode worker
// (cmd/serve.go): those run modes have no UI to serve and no end-user API
// surface, but still need a bare HTTP endpoint for Kubernetes liveness
// (/health) and, for scheduler replicas, leader-aware readiness
// (/health/leader) for HA deployments running multiple scheduler
// replicas. Reuses HealthHandler/PrometheusHandler/
// LeaderHealthHandler verbatim so all three run modes report identical
// semantics for the same paths.
//
// sched may be nil (--mode worker never constructs a Scheduler — see
// cmd/serve.go): when nil, /health/leader is not registered at all, since
// "leader" is meaningless without a scheduler component. This mirrors
// PrometheusHandler's existing sched==nil handling, which omits the leader
// gauges entirely rather than fabricating a value.
func NewMinimalServer(port int, s store.Store, e *engine.Engine, sched *engine.Scheduler) *Server {
	r := chi.NewRouter()
	metrics := NewMetrics()
	r.Use(MetricsMiddleware(metrics))
	r.Use(Logger)

	r.Get("/health", HealthHandler(s))
	r.Get("/metrics", PrometheusHandler(metrics, s, e, sched))
	if sched != nil {
		r.Get("/health/leader", LeaderHealthHandler(sched))
	}

	// evictDone has no eviction goroutine behind it here (that's only
	// started by NewServer's SODP wiring) but Start()'s shutdown path
	// unconditionally closes it, so it must be a real channel rather than
	// nil — closing a nil channel panics.
	return &Server{router: r, port: port, evictDone: make(chan struct{})}
}

// Start begins listening for HTTP requests with graceful shutdown.
func (s *Server) Start() error {
	addr := fmt.Sprintf(":%d", s.port)
	srv := newHTTPServer(addr, s.router)

	// Graceful shutdown on SIGINT/SIGTERM
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)

	errCh := make(chan error, 1)
	go func() {
		log.Printf("Broked server listening on http://localhost%s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case sig := <-quit:
		log.Printf("Received %v, shutting down gracefully (30s timeout)...", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("Server shutdown error: %v", err)
			return err
		}
		close(s.evictDone)
		log.Println("Server stopped cleanly")
		return nil
	}
}

// newHTTPServer is the server Start listens with.
//
// There is no ReadTimeout or WriteTimeout: either would cut off a long
// upload, a streamed download or a server-sent event stream. IdleTimeout
// needs saying because it falls back to ReadTimeout, so with neither set a
// kept-alive connection that sends nothing more was held open for ever.
// It is longer than any proxy in front is likely to keep a backend
// connection idle (GCP's load balancer: 600s), so the proxy closes first
// and never sends a request down a connection the server is closing.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       11 * time.Minute,
	}
}

const placeholderHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Broked</title>
<style>
  * { margin: 0; padding: 0; box-sizing: border-box; }
  body {
    font-family: "Inter", system-ui, sans-serif;
    background: #09090b;
    color: #fafafa;
    display: flex;
    align-items: center;
    justify-content: center;
    min-height: 100vh;
  }
  .container {
    text-align: center;
    max-width: 480px;
  }
  h1 {
    font-size: 2.5rem;
    font-weight: 700;
    letter-spacing: -0.02em;
    margin-bottom: 0.5rem;
  }
  .accent { color: #6366f1; }
  p {
    color: #a1a1aa;
    font-size: 1rem;
    line-height: 1.6;
    margin-bottom: 1.5rem;
  }
  .status {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
    background: #18181b;
    border: 1px solid #3f3f46;
    border-radius: 6px;
    padding: 0.5rem 1rem;
    font-family: "JetBrains Mono", "Fira Code", monospace;
    font-size: 0.875rem;
    color: #22c55e;
  }
  .dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: #22c55e;
    animation: pulse 2s ease-in-out infinite;
  }
  @keyframes pulse {
    0%, 100% { opacity: 1; }
    50% { opacity: 0.4; }
  }
</style>
</head>
<body>
  <div class="container">
    <h1><span class="accent">brokoli</span></h1>
    <p>Data Orchestration Platform</p>
    <div class="status">
      <span class="dot"></span>
      API running — UI coming soon
    </div>
  </div>
</body>
</html>`

// modelEventToBridge converts an engine models.Event into the dependency-free
// sodp.BridgeEvent struct. The conversion is identical for local engine events
// and EventBus-delivered events.
func modelEventToBridge(ev models.Event) sodp.BridgeEvent {
	return sodp.BridgeEvent{
		Type:         string(ev.Type),
		RunID:        ev.RunID,
		PipelineID:   ev.PipelineID,
		PipelineName: ev.PipelineName,
		OrgID:        ev.OrgID,
		NodeID:       ev.NodeID,
		Status:       string(ev.Status),
		RowCount:     ev.RowCount,
		DurationMs:   ev.DurationMs,
		Error:        ev.Error,
		Level:        string(ev.Level),
		Message:      ev.Message,
		Timestamp:    ev.Timestamp,
	}
}

// startEventBusBridge subscribes to the EventBus on the "events:*" pattern,
// decodes each JSON-marshaled models.Event published by worker pods, and
// forwards it into the SODP bridge channel for state mutation + fanout.
//
// Worker pods publish on either "events:run" (no org) or "events:org:{orgID}".
// The "events:*" subscription receives both. If subscription fails (bus
// implementation error or transient connection issue), we log and skip —
// the API still functions, just without distributed event delivery.
func startEventBusBridge(bus extensions.EventBus, bridgeCh chan<- sodp.BridgeEvent) {
	go func() {
		msgs, closer, err := bus.Subscribe("events:*")
		if err != nil {
			log.Printf("EventBus subscribe failed; distributed events disabled: %v", err)
			return
		}
		defer closer()
		log.Println("EventBus → SODP bridge: subscribed to events:*")

		for msg := range msgs {
			var ev models.Event
			if err := json.Unmarshal(msg.Data, &ev); err != nil {
				log.Printf("EventBus → SODP bridge: malformed event on %q: %v", msg.Channel, err)
				continue
			}
			// Non-blocking: drop on bridge backpressure rather than stalling
			// the bus consumer (which would back up Redis pub/sub).
			select {
			case bridgeCh <- modelEventToBridge(ev):
			default:
				log.Printf("EventBus → SODP bridge: dropped event (bridge channel full)")
			}
		}
	}()
}

// writeJSON writes a JSON response.
func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

// writeError writes a JSON error response.
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// withSessionCookie wraps a login handler to set an httpOnly session cookie on success.
func withSessionCookie(handler http.Handler, router *chi.Mux) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Wrap response writer to intercept the token from the JSON response
		rec := &cookieResponseWriter{ResponseWriter: w, statusCode: 200}
		handler.ServeHTTP(rec, r)

		// If login succeeded (200), try to set cookie from the response body
		if rec.statusCode == 200 && len(rec.body) > 0 {
			var resp map[string]interface{}
			if json.Unmarshal(rec.body, &resp) == nil {
				if token, ok := resp["token"].(string); ok && token != "" {
					SetSessionCookie(w, r, token)
				}
			}
		}
		// Always write the response back
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.statusCode)
		w.Write(rec.body)
	}
}

type cookieResponseWriter struct {
	http.ResponseWriter
	statusCode int
	body       []byte
}

func (w *cookieResponseWriter) WriteHeader(code int) {
	w.statusCode = code
}

func (w *cookieResponseWriter) Write(b []byte) (int, error) {
	w.body = append(w.body, b...)
	return len(b), nil
}

// resetPasswordRefusal says why an admin (not a superadmin) may not reset
// targetID's password, or "" when it may. Setting someone's password is
// taking over their account, everywhere it reaches, so the admin has to
// hold authority over all of it.
func resetPasswordRefusal(r *http.Request, users *UserStore, targetID string) string {
	target, err := users.GetUserByID(targetID)
	if err != nil {
		return "cannot reset password for users outside your organization"
	}
	// No admin outranks a superadmin, whatever organization it is in.
	if target.Role == RoleSuperAdmin {
		return "only a superadmin can reset a superadmin's password"
	}
	if OrgResolverFunc == nil {
		return ""
	}
	callerOrg := GetOrgIDFromRequest(r)
	if callerOrg == "" {
		if claims, ok := r.Context().Value("claims").(*jwt.MapClaims); ok {
			callerID, _ := (*claims)["sub"].(string)
			callerOrg = OrgResolverFunc(callerID)
		}
	}
	if UserOrganizationsFunc == nil {
		if callerOrg == "" || OrgResolverFunc(targetID) != callerOrg {
			return "cannot reset password for users outside your organization"
		}
		return ""
	}
	orgs, err := UserOrganizationsFunc(targetID)
	if err != nil || len(orgs) == 0 {
		return "cannot reset password for users outside your organization"
	}
	for _, org := range orgs {
		if org != callerOrg {
			return "cannot reset password for a user who also belongs to another organization"
		}
	}
	return ""
}

// authMethodsHandler handles GET /api/auth/methods: which ways of signing in
// this server accepts, for the login screen. "password" follows the same
// check the login handler applies, so the screen never offers a password
// form the server will refuse (#594).
func authMethodsHandler(w http.ResponseWriter, r *http.Request) {
	oauth := []string{}
	if AuthMethodsFunc != nil {
		oauth = AuthMethodsFunc()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"password": passwordLoginEnabled(),
		"oauth":    oauth,
	})
}

// passwordLoginEnabled reports whether local username and password login is
// accepted: unless an integration turned it off through
// PasswordLoginEnabledFunc.
func passwordLoginEnabled() bool {
	return PasswordLoginEnabledFunc == nil || PasswordLoginEnabledFunc()
}
