package api

import (
	"database/sql"
	"log"
	"net/http"
	"slices"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/pkg/sodp"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
)

// apiRoutes is what the routes of the API are made from. Each of its methods
// registers one area.
type apiRoutes struct {
	store  store.Store
	engine *engine.Engine
	ws     *sodp.Server
	sched  *engine.Scheduler
	ext    *extensions.Registry
	users  *UserStore
	// crypto has no key where none is configured, and saving or reading a
	// stored credential then fails with an error. It never falls back to a
	// fixed key, which would store credentials anyone can decrypt (#754).
	crypto *crypto.Config
	// permissions decides for agents: an agent's permissions are its role's,
	// narrowed to its owner's (ADR-046), which a role name cannot express.
	permissions *PermissionChecker
	runs        *RunHandler
}

// RegisterRoutes sets up all API routes on the given router. The engine is
// required; ext is nil in the open-source build.
func RegisterRoutes(r chi.Router, s store.Store, e *engine.Engine, ws *sodp.Server, sched *engine.Scheduler, ext *extensions.Registry, userStore *UserStore, cryptoCfg ...*crypto.Config) {
	if ext == nil {
		ext = &extensions.Registry{}
	}
	a := &apiRoutes{store: s, engine: e, ws: ws, sched: sched, ext: ext, users: userStore,
		crypto: &crypto.Config{}, permissions: NewPermissionChecker(s), runs: NewRunHandler(s, e)}
	if len(cryptoCfg) > 0 && cryptoCfg[0] != nil {
		a.crypto = cryptoCfg[0]
	}
	if ext.Audit != nil {
		auditLogger = ext.Audit
		// Also let the in-process engine audit run-time credential resolution.
		// Only this (in-process) resolver is wired: a run dispatched to an
		// enterprise worker is audited where the API hands the worker its
		// credentials, so wiring the worker's resolver too would double-record.
		if e.ConnResolver != nil {
			e.ConnResolver.SetAuditLogger(ext.Audit)
		}
	}
	r.Route("/api", func(r chi.Router) {
		a.registerTemplates(r)
		a.registerPipelines(r)
		a.registerPlugins(r)
		a.registerTaskData(r)
		a.registerRuns(r)
		a.registerAlerts(r)
		a.registerConnections(r)
		a.registerVariables(r)
		a.registerNotifications(r)
		a.registerDrivers(r)
		a.registerInstance(r)
		a.registerEnterprise(r)
	})
}

// requirePerm is the permission check of a route: the distribution's RBAC, or
// without one what the caller's role lists.
func (a *apiRoutes) requirePerm(perm models.Permission) func(http.Handler) http.Handler {
	if mw := a.teamPermission(perm); mw != nil {
		return mw
	}
	return fallbackPermissionMiddlewareWith(perm, a.permissions)
}

// requireStrictPerm is requirePerm for what has host-wide blast radius: a
// plugin install runs arbitrary code in this process, system/purge deletes run
// history, notification settings say where alerts go, and templates are shared
// by the whole instance. Without a distribution's RBAC it takes an admin,
// whatever the caller's role lists.
func (a *apiRoutes) requireStrictPerm(perm models.Permission) func(http.Handler) http.Handler {
	if mw := a.teamPermission(perm); mw != nil {
		return mw
	}
	return requireAdmin
}

// teamPermission is the check of the distribution's RBAC, nil without one.
func (a *apiRoutes) teamPermission(perm models.Permission) func(http.Handler) http.Handler {
	if a.ext.Team == nil || !a.ext.Team.Enabled() {
		return nil
	}
	mw := a.ext.Team.PermissionMiddleware(string(perm))
	if mw == nil {
		return nil
	}
	// A check of another type is a mistake in the distribution, and panics here
	// rather than leaving the route to the open-source check.
	return mw.(func(http.Handler) http.Handler)
}

// registerTemplates registers the templates offered when a pipeline is made,
// and their sample data.
func (a *apiRoutes) registerTemplates(r chi.Router) {
	th := NewTemplateHandler(a.store)
	// Sample data for the built-in pipeline templates (public, no auth
	// required — see AuthMiddleware/WorkspaceMiddleware's "/api/samples/"
	// exemption).
	r.Get("/samples/data/{file}", samplesDataHandler())

	// The templates (store.Store's pipeline_templates table, seeded from
	// pkg/templates.Builtin). Listing requires no permission. Curation
	// asks for templates.manage through requireStrictPerm: templates are
	// global, not per-org, so the open-source answer is admin only, and a
	// distribution with real RBAC decides who holds the permission rather
	// than whoever carries a role named "admin".
	r.Get("/templates", th.List)
	r.With(a.requireStrictPerm(models.PermTemplatesManage)).Post("/templates", th.Create)
	r.With(a.requireStrictPerm(models.PermTemplatesManage)).Put("/templates/{id}", th.Update)
	r.With(a.requireStrictPerm(models.PermTemplatesManage)).Delete("/templates/{id}", th.Delete)
}

// registerPipelines registers pipelines: their definitions, versions and
// proposed changes, and what is derived from them.
func (a *apiRoutes) registerPipelines(r chi.Router) {
	ph := NewPipelineHandler(a.store, a.sched, a.engine.Executors...)
	ph.connections = a.engine.ConnResolver
	mayCreate, mayEdit := a.requirePerm(models.PermPipelinesCreate), a.requirePerm(models.PermPipelinesEdit)
	ph.mayChange = func(r *http.Request) bool { return permitted(mayEdit, r) || permitted(mayCreate, r) }
	ph.maySeeToken = func(r *http.Request) bool {
		claims, _ := r.Context().Value("claims").(*jwt.MapClaims)
		return !isAgentClaims(claims) && a.permissions.HasPermission(r, models.PermPipelinesRun)
	}
	r.Get("/pipelines", ph.List)
	r.With(a.requirePerm(models.PermPipelinesCreate)).Post("/pipelines", ph.Create)
	r.Get("/pipelines/{id}", ph.Get)
	r.With(a.requirePerm(models.PermPipelinesEdit)).Put("/pipelines/{id}", ph.Update)
	r.Put("/pipelines/by-pipeline-id/{pipeline_id}", ph.Upsert(a.requirePerm))
	r.With(a.requirePerm(models.PermPipelinesDelete)).Delete("/pipelines/{id}", ph.Delete)
	r.With(a.requirePerm(models.PermPipelinesExport)).Get("/pipelines/{id}/export", ph.Export)
	r.Get("/pipelines/summary", pipelineSummaryHandler(a.store, a.sched))
	r.Post("/pipelines/bulk", ph.Bulk(a.requirePerm))
	r.With(a.requirePerm(models.PermPipelinesCreate)).Post("/pipelines/import", ph.Import)
	r.Get("/pipelines/{id}/validate", ph.Validate)
	// Stateless: validates a request-body IR document without
	// persisting anything (#109 M2). Auth-only, like its by-id
	// sibling: validation reads no tenant data. Plugins are asked only
	// for a caller that ph.mayChange allows.
	r.Post("/pipelines/validate", ph.ValidateDocument)
	// What a schedule input means, before anything is saved. Read-only
	// and gated like any other authenticated route (#552).
	r.Post("/schedule/preview", SchedulePreview)
	r.Get("/pipelines/{id}/versions", ph.ListVersions)
	r.With(a.requirePerm(models.PermPipelinesEdit)).Post("/pipelines/{id}/rollback", ph.Rollback)
	r.With(a.requirePerm(models.PermPipelinesEdit)).Post("/pipelines/{id}/clone", ph.Clone)
	r.Post("/pipelines/{id}/validate-nodes", ph.ValidateNodes)
	// Physical plan explanation, before execution (#90 M2).
	r.Get("/pipelines/{id}/plan", ph.Plan)
	// Pipeline dependencies status + graph
	r.Get("/pipelines/{id}/deps", pipelineDepsHandler(a.store))
	r.Get("/pipelines/{id}/dependents", pipelineDependentsHandler(a.store))
	r.Get("/pipelines/dependency-graph", pipelineDependencyGraphHandler(a.store))
	// Impact analysis (stub — returns downstream dependencies)
	r.Get("/pipelines/{id}/impact", func(w http.ResponseWriter, r *http.Request) {
		_ = chi.URLParam(r, "id")
		writeJSON(w, http.StatusOK, map[string]any{
			"downstream": []any{},
		})
	})
	r.Get("/lineage", lineageHandler(a.store))

	// Change requests (ADR-046 phase 3): proposed versions a person
	// applies. Only where the store is SQL, which it always is today.
	if db, ok := a.store.RawDB().(*sql.DB); ok && db != nil {
		var err error
		gen := &generators{ph: ph, users: a.users, gate: a.requirePerm}
		if cs, err := NewChangeRequestStore(db); err != nil {
			log.Printf("change requests unavailable: %v", err)
		} else {
			gen.changes = registerChangeRequestRoutes(r, ph, a.engine, cs, a.permissions, a.requirePerm)
		}
		// Generators (ADR-050 phase 4): pipelines that make pipelines.
		if gen.gs, err = NewGeneratorStore(db); err != nil {
			log.Printf("pipeline generators unavailable: %v", err)
		} else {
			registerGeneratorRoutes(r, gen, a.engine)
		}
	}
}

// registerPlugins registers plugin management (#110 M2). Install runs plugin
// code on the host, so changing plugins needs plugins.manage; list and archive
// fetch are read-only (archive fetch is how workers pull by digest). Node types
// hot-reload on install/remove.
func (a *apiRoutes) registerPlugins(r chi.Router) {
	// The plugin manager is one of the engine's executors; find the
	// concrete type so the plugin API can install/remove/serve against
	// the same instance the engine resolves node types through (that
	// shared instance is what makes hot reload work).
	var pluginMgr *plugins.Manager
	for _, ex := range a.engine.Executors {
		if pm, ok := ex.(*plugins.Manager); ok {
			pluginMgr = pm
			break
		}
	}
	plugh := NewPluginHandler(pluginMgr)
	r.Get("/plugins", plugh.List)
	r.Get("/plugins/index", plugh.Index)
	r.With(a.requireStrictPerm(models.PermPluginsManage)).Post("/plugins/index/{name}", plugh.InstallByName)
	r.With(a.requireStrictPerm(models.PermPluginsManage)).Post("/plugins", plugh.Install)
	r.With(a.requireStrictPerm(models.PermPluginsManage)).Delete("/plugins/{name}", plugh.Remove)
	r.With(a.requireStrictPerm(models.PermPluginsManage)).Post("/plugins/{name}/rollback", plugh.Rollback)
	r.Get("/plugins/{name}/archive", plugh.Archive)
}

// registerTaskData registers what a worker fetches and stores for a task: blobs
// and task bundles.
func (a *apiRoutes) registerTaskData(r chi.Router) {
	// Data-plane blobs (ADR-033 sections 6 and 8). Registered only
	// when this deployment actually has a blob store: an endpoint
	// that exists and can never succeed looks like a capability the
	// deployment has.
	//
	// Authorization is the capability header, not the route
	// permission: the caller's session says which tenant it acts
	// for, and the capability says which single object it may touch.
	// Both are required and neither substitutes for the other.
	if bh := NewBlobHandler(a.store, a.engine.ArtifactStore); bh != nil {
		// blobAuth, not the session middleware. A worker cannot
		// produce a session and holds an opaque token instead, and
		// that token is deliberately accepted HERE and nowhere else:
		// it is handed to a machine, and in a hybrid deployment to a
		// machine we do not operate.
		r.With(blobAuth).Group(func(r chi.Router) {
			r.Get("/runs/{runID}/nodes/{nodeID}/attempts/{attempt}/blobs/{objectID}", bh.Get)
			r.Put("/runs/{runID}/nodes/{nodeID}/attempts/{attempt}/blobs/{objectID}", bh.Put)
			// POST to the collection: an attempt-scoped write grant,
			// whose object id the server assigns by content digest.
			r.Post("/runs/{runID}/nodes/{nodeID}/attempts/{attempt}/blobs", bh.Create)
		})
	}
	// Task bundles (ADR-031). Uploads are content-addressed by the URL
	// digest, which the handler re-hashes before persisting; uploads need
	// pipelines.create (authoring a bundle is authoring pipeline input),
	// fetches are auth-only like the plugin archive. Both org-scoped.
	tbh := NewTaskBundleHandler(a.store)
	r.With(a.requirePerm(models.PermPipelinesCreate)).Post("/task-bundles/{digest}", tbh.Upload)
	r.Get("/task-bundles/{digest}", tbh.Get)

	// Task bundles v2 (ADR-033) -- additive alongside the v1 endpoints
	// above, same contract, distinct content-address namespace.
	tbh2 := NewTaskBundleV2Handler(a.store)
	r.With(a.requirePerm(models.PermPipelinesCreate)).Post("/task-bundles-v2/{digest}", tbh2.Upload)
	r.Get("/task-bundles-v2/{digest}", tbh2.Get)
}

// registerRuns registers runs and what is known about them.
func (a *apiRoutes) registerRuns(r chi.Router) {
	rh := a.runs
	r.With(a.requirePerm(models.PermPipelinesRun)).Post("/pipelines/{id}/run", rh.TriggerRun)
	r.With(a.requirePerm(models.PermPipelinesRun)).Post("/pipelines/{id}/dry-run", rh.DryRun)
	r.With(a.requirePerm(models.PermPipelinesRun)).Post("/pipelines/{id}/backfill", rh.Backfill)
	r.Get("/pipelines/{id}/runs", rh.ListByPipeline)
	r.Get("/pipelines/{id}/grid", rh.Grid)
	r.Get("/pipelines/{id}/node-stats", rh.NodeStats)
	// #241: the caller's own recent runs, across pipelines.
	r.Get("/runs", rh.ListStartedBy)
	r.Get("/runs/{id}", rh.Get)
	r.With(a.requirePerm(models.PermRunsResume)).Post("/runs/{id}/resume", rh.ResumeRun)
	r.With(a.requirePerm(models.PermRunsCancel)).Post("/runs/{id}/cancel", rh.CancelRun)
	r.Get("/runs/{id}/logs", rh.GetLogs)
	// Physical plan as persisted for this run (#90 M2, ADR-015).
	r.Get("/runs/{id}/plan", rh.GetPlan)
	// What the run actually consumed and produced (ADR-039).
	r.Get("/runs/{id}/provenance", rh.GetProvenance)
	// Physical instances that executed in this run (#90 M2, ADR-015).
	r.Get("/runs/{id}/instances", rh.GetInstances)
	r.Get("/runs/{id}/logs/export", rh.ExportLogs)

	// Durable run lifecycle event log
	r.Get("/runs/{id}/events", rh.GetEvents)
	// Node profiles
	r.Get("/runs/{id}/nodes/{nodeId}/profile", rh.GetNodeProfile)
	r.Get("/runs/{id}/nodes/{nodeId}/preview", rh.GetNodePreview)
	r.Get("/runs/calendar", calendarHandler(a.store))
	// Dead letters of one pipeline
	r.Get("/pipelines/{id}/dlq", dlqListHandler(a.store))
	r.With(a.requirePerm(models.PermRunsResume)).Post("/pipelines/{id}/dlq/{dlqId}/resolve", dlqResolveHandler(a.store))
	// Webhook trigger
	r.Post("/pipelines/{id}/webhook", webhookTriggerHandler(a.store, a.engine))
}

// registerAlerts registers the alert inbox, and the dead letters of every
// pipeline.
func (a *apiRoutes) registerAlerts(r chi.Router) {
	ah := NewAlertHandler(a.store)
	// Alert inbox — persisted, readable notifications. Listing and
	// mutating are org-scoped inside the handler; no extra permission
	// is required to read or dismiss your own org's alerts.
	r.Get("/alerts", ah.List)
	r.Post("/alerts/{id}/read", ah.MarkRead)
	r.Post("/alerts/read-all", ah.MarkAllRead)
	r.Delete("/alerts/{id}", ah.Dismiss)
	// Incident ownership (brokoli-ee#242). Same permission as reading
	// and dismissing: taking ownership of a failure is triage, not
	// administration, and requiring an admin to press "I am on it"
	// is how an incident sits unowned.
	r.Post("/alerts/{id}/assign", ah.Assign)
	r.Post("/alerts/{id}/acknowledge", ah.Acknowledge)
	r.Post("/alerts/{id}/resolve", ah.Resolve)

	// Dead letter queue across every pipeline in the org
	r.Get("/dlq", ah.ListDLQ)
}

// registerConnections registers connections and the secret stores (ADR-041)
// that a connection's secret:// references name.
func (a *apiRoutes) registerConnections(r chi.Router) {
	ch := NewConnectionHandler(a.store, a.crypto)
	if a.engine.ConnResolver != nil {
		ch.tokens = a.engine.ConnResolver.TokenSource()
	}
	ch.nativeWorker = func() engine.NativeADBCRunner { return a.engine.NativeADBCWorker }
	ssh := &SecretStoreHandler{store: a.store, crypto: a.crypto}
	if ss, ok := a.store.(store.SecretStoreStore); ok {
		ssh.stores = ss
	}
	if a.engine.SecretStores != nil {
		ssh.resolver = a.engine.SecretStores
		ch.useSecretStores(a.engine.SecretStores)
	}
	r.Get("/connections", ch.List)
	r.With(a.requirePerm(models.PermConnectionsCreate)).Post("/connections", ch.Create)
	r.Get("/connections/{connId}", ch.Get)
	r.With(a.requirePerm(models.PermConnectionsEdit)).Put("/connections/{connId}", ch.Update)
	r.With(a.requirePerm(models.PermConnectionsDelete)).Delete("/connections/{connId}", ch.Delete)
	r.With(a.requirePerm(models.PermConnectionsTest)).Post("/connections/{connId}/test", ch.Test)
	r.Get("/connections/{connId}/used-by", connectionUsedByHandler(a.store))
	r.With(a.requirePerm(models.PermConnectionsTest)).Post("/test-connection", a.runs.TestConnection)
	r.Get("/connection-types", ConnectionTypes)

	// Reading secret stores is open to signed-in members of the workspace, as
	// reading connections is: a store's settings are where secrets
	// live, never a secret. Changing one takes secret_stores.manage, which
	// editors hold by default and a distribution may restrict further;
	// testing one, connections.test.
	r.Get("/secret-stores/providers", ssh.Providers)
	r.Get("/secret-stores", ssh.List)
	r.With(a.requirePerm(models.PermSecretStoresManage)).Post("/secret-stores", ssh.Create)
	r.Get("/secret-stores/{storeId}", ssh.Get)
	r.With(a.requirePerm(models.PermSecretStoresManage)).Put("/secret-stores/{storeId}", ssh.Update)
	r.With(a.requirePerm(models.PermSecretStoresManage)).Delete("/secret-stores/{storeId}", ssh.Delete)
	r.With(a.requirePerm(models.PermConnectionsTest)).Post("/secret-stores/{storeId}/test", ssh.Test)
}

// registerVariables registers variables.
func (a *apiRoutes) registerVariables(r chi.Router) {
	vh := NewVariableHandler(a.store, a.crypto)
	r.Get("/variables", vh.List)
	r.With(a.requirePerm(models.PermVariablesCreate)).Post("/variables", vh.Set)
	r.Get("/variables/{key}", vh.Get)
	r.With(a.requirePerm(models.PermVariablesEdit)).Put("/variables/{key}", vh.Set)
	r.With(a.requirePerm(models.PermVariablesDelete)).Delete("/variables/{key}", vh.Delete)
	r.Get("/variables/{key}/used-by", variableUsedByHandler(a.store))
}

// registerNotifications registers where outbound alerts go.
func (a *apiRoutes) registerNotifications(r chi.Router) {
	nh := NewNotificationSettingsHandler(a.store, a.ext)
	r.With(a.requireStrictPerm(models.PermNotificationsManage)).Get("/settings/notifications", nh.Get)
	r.With(a.requireStrictPerm(models.PermNotificationsManage)).Put("/settings/notifications", nh.Update)
	r.With(a.requireStrictPerm(models.PermNotificationsManage)).Post("/settings/notifications/test", nh.Test)
	r.With(a.requireStrictPerm(models.PermNotificationsManage)).Delete("/settings/notifications", nh.Delete)
}

// registerDrivers registers the native drivers. They are host-wide: browsing is
// open to any signed-in user, changing them takes drivers.manage (see its
// definition).
func (a *apiRoutes) registerDrivers(r chi.Router) {
	dh := NewDriverHandler(a.store)
	r.Get("/drivers", dh.Installed)
	r.Get("/drivers/catalog", dh.Catalog)
	r.Get("/drivers/catalog/{name}/{version}/docs", dh.Documentation)
	r.With(a.requireStrictPerm(models.PermDriversManage)).Post("/drivers/catalog/{name}/install", dh.Install)
	r.With(a.requireStrictPerm(models.PermDriversManage)).Delete("/drivers/{name}", dh.Remove)
}

// registerInstance registers what concerns the whole instance, or all of a
// workspace at once.
func (a *apiRoutes) registerInstance(r chi.Router) {
	// Dashboard (single request for all dashboard data)
	r.Get("/dashboard", dashboardHandler(a.store))
	// Search across pipelines, connections, and variables
	r.Get("/search", searchHandler(a.store))
	r.Get("/scheduler/status", schedulerStatusHandler(a.sched, a.store))
	r.Get("/system/info", systemInfo(a.store, a.engine))
	r.Get("/capabilities", capabilitiesOf(a.engine))
	r.With(a.requireStrictPerm(models.PermSettingsEdit)).Post("/system/purge", systemPurge(a.store, a.engine))

	// WebSocket (SODP binary protocol)
	r.Get("/ws", a.ws.HandleWS)
}

// registerEnterprise registers what a distribution adds.
func (a *apiRoutes) registerEnterprise(r chi.Router) {
	if gs := a.ext.GitSync; gs != nil {
		h := &gitSyncHandler{store: a.store, sync: gs}
		r.With(RequireFeature("gitsync")).Get("/git/config", h.config)
		r.With(RequireFeature("gitsync"), a.requirePerm(models.PermGitSyncView)).Get("/git/status", h.status)
		r.With(a.requirePerm(models.PermGitSyncPull)).Post("/git/pull", h.pull)
		r.With(a.requirePerm(models.PermGitSyncPush)).Post("/git/push/{id}", h.push)
	}
	if a.ext.Audit != nil {
		h := &auditHandler{log: a.ext.Audit}
		r.With(RequireFeature("audit"), a.requirePerm(models.PermAuditView)).Get("/audit", h.list)
		r.With(RequireFeature("audit"), a.requirePerm(models.PermAuditView)).Get("/audit/{id}", h.get)
	}
	if a.ext.License != nil {
		r.Get("/license", licenseHandler(a.ext.License))
	}
	// Platform features (enterprise: orgs, admin, tickets, announcements)
	if a.ext.Platform != nil && a.ext.Platform.Enabled() {
		// The crypto config rides along after the engine. An
		// enterprise build that stores a secret of its own -- a git
		// credential, for instance -- must encrypt it with the SAME
		// key core uses, and the only alternative is for it to
		// re-derive the key from the environment. Two components
		// resolving a key independently is how they end up
		// disagreeing, and a disagreement here surfaces as a
		// decryption failure long after the write.
		a.ext.Platform.RegisterRoutes(r, a.store, a.users, a.engine, a.crypto)
	}

	// Team features (enterprise: workspaces, roles, permissions, RBAC)
	if a.ext.Team != nil && a.ext.Team.Enabled() {
		a.ext.Team.RegisterRoutes(r, a.store)
	}
}

func licenseHandler(license extensions.LicenseProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		info, err := license.Validate()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, info)
	}
}

// buildVersion is the release this binary was built from, set by the
// server at startup from the same ldflags value `--version` prints.
//
// It defaults to "dev" so a locally built binary says so rather than
// claiming a release it is not. Nothing derives behaviour from it; it
// exists to be reported.
var buildVersion = "dev"

// SetBuildVersion records the running version for /api/system/info.
// Called once at startup, before the server accepts requests.
func SetBuildVersion(v string) {
	if v != "" {
		buildVersion = v
	}
}

func systemInfo(s store.Store, e *engine.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		active, maxC := e.GetQueueInfo()
		writeJSON(w, http.StatusOK, map[string]any{
			// The version the server is actually running. The UI had no
			// way to ask: the sidebar printed a hardcoded literal and
			// Settings read a field this endpoint never sent, so both
			// showed the same wrong string on every build ever made.
			"version":             buildVersion,
			"active_runs":         active,
			"max_concurrent_runs": maxC,
		})
	}
}

// fallbackPermissionMiddlewareWith is the open-source permission gate, used
// whenever the enterprise Team extension is not supplying real RBAC. It
// decides for an agent (ADR-046) by pc: its role's permissions narrowed to
// its owner's. Without pc an agent is refused.
func fallbackPermissionMiddlewareWith(perm models.Permission, pc *PermissionChecker) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := r.Context().Value("claims")
			if claims == nil {
				// No claims is ambiguous, and this used to resolve the
				// ambiguity the wrong way. It is what an open-mode request
				// looks like, and equally what any request looks like that
				// reached here without being authenticated: one an auth
				// middleware deliberately skipped, or one that arrived
				// when no auth middleware was mounted at all.
				//
				// Only JWTAuth's explicit marker means open mode.
				// HasPermission was corrected for this exact ambiguity
				// (see its comment in permissions.go, and the
				// openModeCtxKey doc in users.go); this is its sibling,
				// which kept inferring the permissive reading from
				// absence.
				if IsOpenMode(r) {
					next.ServeHTTP(w, r)
					return
				}
				writeError(w, http.StatusUnauthorized, "authentication required")
				return
			}
			mc, ok := claims.(*jwt.MapClaims)
			if !ok || mc == nil {
				// Something stamped a claims value of an unexpected type.
				// The old code type-asserted without checking and would
				// have panicked; refusing is the only safe reading.
				writeError(w, http.StatusUnauthorized, "authentication required")
				return
			}
			// The route asks the roles table, as /api/auth/me/permissions
			// does, so a person may do here exactly what that endpoint
			// lists. It decided by role name, letting admin and editor do
			// everything and viewer read, and refusing every other role:
			// an operator was told it may run a pipeline and then refused,
			// and a custom role got nothing it listed (#864).
			// An agent is refused without pc: its permissions are its
			// owner's narrowed, which only a checker computes.
			allowed := !(isAgentClaims(mc) && pc == nil) &&
				slices.Contains(pc.requestPermissions(r, mc), perm)
			if !allowed {
				writeError(w, http.StatusForbidden, "insufficient permissions")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requireAdmin gates a route to the "admin"/"superadmin" role only,
// matching /api/auth/admin-reset-password's existing inline check. It is
// requireStrictPerm's open-source fallback: requirePerm's fallback grants
// what the caller's role lists, and an operation with host-wide blast
// radius is kept to admins whatever a custom role lists.
// It reads the role claim alone, so it is only the answer where no
// permission system is installed.
func requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, _ := r.Context().Value("claims").(*jwt.MapClaims)
		if claims == nil {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		role, _ := (*claims)["role"].(string)
		if role != "admin" && role != "superadmin" {
			writeError(w, http.StatusForbidden, "admin role required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func systemPurge(s store.Store, e *engine.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Days int `json:"days"`
		}
		if err := decodeJSON(w, r, &req); err != nil || req.Days <= 0 {
			req.Days = 30
		}

		// Scope purge by org whenever there is one. An organization whose
		// id is "default" is still one organization: treating that id as
		// "no organization" purged every tenant's runs for its members.
		orgID := GetOrgIDFromRequest(r)
		// Where workspaces are kept apart, the current workspace's runs
		// only (ADR-049): settings.edit is a workspace permission, and a
		// purge by organization let an admin of one workspace delete the
		// run history of all of them.
		if scope := RequestScope(r); scope.ByWorkspace() {
			runIDs, err := s.PurgeRunsIn(scope, req.Days)
			purgeRunFiles(e, runIDs)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"deleted":      len(runIDs),
				"days":         req.Days,
				"org_id":       orgID,
				"workspace_id": scope.Workspace,
			})
			return
		}
		if orgID != "" {
			runIDs, err := s.ListRunIDsOlderThanByOrg(req.Days, orgID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			deleted, err := s.PurgeRunsOlderThanByOrg(req.Days, orgID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			purgeRunFiles(e, runIDs)
			writeJSON(w, http.StatusOK, map[string]any{
				"deleted": deleted,
				"days":    req.Days,
				"org_id":  orgID,
			})
			return
		}

		// Community edition / default org — purge all (single tenant)
		runIDs, err := s.ListRunIDsOlderThan(req.Days)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		deleted, err := s.PurgeRunsOlderThan(req.Days)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		purgeRunFiles(e, runIDs)
		writeJSON(w, http.StatusOK, map[string]any{
			"deleted": deleted,
			"days":    req.Days,
		})
	}
}

// purgeRunFiles removes each run's local-disk artifacts and pagination
// checkpoints after its DB rows are gone (Tnsor-Labs/brokoli#49) — neither
// store keeps track of which runs exist on its own, so system/purge is
// what tells them a run is gone. A per-run deletion failure is logged, not
// fatal to the purge: the DB rows are already gone either way, and this
// only means some disk usage lingers until the next purge retries the same
// (now already-DB-purged) run ID — same "log, don't fail" policy
// ArtifactStore.WriteArtifact's callers already use for storage-adjacent
// side effects. e is nil-safe (both stores default to non-nil in
// engine.NewEngine, but a test or embedder could still construct an Engine
// without them).
func purgeRunFiles(e *engine.Engine, runIDs []string) {
	if e == nil {
		return
	}
	for _, runID := range runIDs {
		if e.ArtifactStore != nil {
			if err := e.ArtifactStore.DeleteRunArtifacts(runID); err != nil {
				// runID came back from ListRunIDsOlderThan(By/Org) — a
				// server-generated run ID already in the database, never
				// raw request input — so this isn't a log-injection sink
				// despite matching gosec's generic taint pattern.
				// #nosec G706
				log.Printf("system/purge: failed to delete artifacts for run %s: %v", runID, err)
			}
		}
		if e.PaginationCheckpointStore != nil {
			if err := e.PaginationCheckpointStore.DeleteRunCheckpoints(runID); err != nil {
				// #nosec G706 -- see identical justification above.
				log.Printf("system/purge: failed to delete pagination checkpoints for run %s: %v", runID, err)
			}
		}
	}
}
