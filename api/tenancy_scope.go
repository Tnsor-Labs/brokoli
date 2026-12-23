package api

import (
	"errors"
	"log"
	"net/http"
	"slices"
	"sync"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/sodp"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/golang-jwt/jwt/v5"
)

// RequestScope is what this request may see (ADR-049): the one place the
// tenant rules are derived, for every handler.
//
// WorkspaceMiddleware computes the workspace facts once and carries them
// in the context. The organization is read at call time, because an
// embedding application's own middleware may set it later in the chain.
// A request that never met the middleware (a handler mounted directly, as
// tests do) gets the same scope computed here, so the rules do not depend
// on how a handler was reached.
func RequestScope(r *http.Request) tenancy.Scope {
	orgID := GetOrgIDFromRequest(r)
	cached, ok := tenancy.From(r.Context())
	if ok && cached.OrgID == orgID {
		return cached
	}
	if ok {
		return scopeFor(orgID, cached.Workspace, cached.Member, cached.Actor)
	}
	return computeScope(r, orgID)
}

// scopedStore is s as this request may use it.
func scopedStore(s store.Store, r *http.Request) store.ScopedStore {
	return store.Scoped(s, RequestScope(r))
}

// pipelineToRead is the pipeline id names when this request may read it.
// Otherwise it has written the answer, and ok is false.
func pipelineToRead(w http.ResponseWriter, r *http.Request, s store.Store, id string) (p *models.Pipeline, ok bool) {
	p, err := scopedStore(s, r).Pipeline(id)
	if err != nil {
		writePipelineError(w, r, id, err)
	}
	return p, err == nil
}

// pipelineToChange is pipelineToRead for a request that will change it.
func pipelineToChange(w http.ResponseWriter, r *http.Request, s store.Store, id string) (p *models.Pipeline, ok bool) {
	p, err := scopedStore(s, r).PipelineToChange(id)
	if err != nil {
		writePipelineError(w, r, id, err)
	}
	return p, err == nil
}

// pipelineToChangeNamed is pipelineToChange for an endpoint that people and
// scripts call by hand: ref is the id, or the pipeline_id its author chose.
func pipelineToChangeNamed(w http.ResponseWriter, r *http.Request, s store.Store, ref string) (p *models.Pipeline, ok bool) {
	p, err := scopedStore(s, r).PipelineToChangeNamed(ref)
	if err != nil {
		writePipelineError(w, r, ref, err)
	}
	return p, err == nil
}

// writePipelineError answers a scoped read of pipeline id that failed. A
// pipeline that is missing, outside the scope or unreadable gets the same
// answer, which so does not say which ids exist elsewhere. The difference
// goes to the audit trail and the log.
func writePipelineError(w http.ResponseWriter, r *http.Request, id string, err error) {
	switch {
	case !errors.Is(err, store.ErrNotVisible):
		log.Printf("load pipeline: %v", err)
	case errors.Is(err, store.ErrOutsideScope):
		AuditAuthzDenial(r, "authz.cross_tenant_denied", "pipeline", id, map[string]interface{}{
			"reason": "resource_outside_actor_tenant",
			"path":   r.URL.Path,
			"method": r.Method,
		})
	}
	writeError(w, http.StatusNotFound, "pipeline not found")
}

func scopeFor(orgID, workspace string, member []string, actor tenancy.Actor) tenancy.Scope {
	// No organization (community edition): nothing to keep apart.
	if orgID == "" {
		return tenancy.Unrestricted(workspace)
	}
	// Organizations but no workspace registry: the organization rule
	// alone, as ValidateOrgAccess applied it.
	if UserWorkspaceResolverFunc == nil {
		return tenancy.OrgOnly(orgID, workspace, actor)
	}
	return tenancy.New(orgID, workspace, member, actor)
}

func computeScope(r *http.Request, orgID string) tenancy.Scope {
	if orgID == "" {
		return tenancy.Unrestricted(GetWorkspaceID(r))
	}
	if UserWorkspaceResolverFunc == nil {
		return tenancy.OrgOnly(orgID, GetWorkspaceID(r), requestActor(r))
	}
	userID := getUserIDFromRequest(r)
	if userID == "" {
		return tenancy.Scope{} // sees nothing
	}
	member := UserWorkspaceResolverFunc(userID)
	if bound := tokenWorkspace(r); bound != "" {
		// A token for one workspace sees that one, as the middleware has it.
		if !slices.Contains(member, bound) {
			return tenancy.Scope{}
		}
		member = []string{bound}
	}
	if len(member) == 0 {
		return tenancy.Scope{} // in the organization but in no workspace: sees nothing
	}
	ws := GetWorkspaceID(r)
	if ws == models.DefaultWorkspaceID {
		ws = member[0]
	}
	// Only the middleware checks the header against membership, and it
	// skips the routes that carry their own authorization. Anywhere else
	// an unchecked header would become the workspace this scope lists and
	// acts in.
	if !slices.Contains(member, ws) {
		return tenancy.Scope{}
	}
	return tenancy.New(orgID, ws, member, requestActor(r))
}

func requestActor(r *http.Request) tenancy.Actor {
	if claims, _ := r.Context().Value("claims").(*jwt.MapClaims); claims != nil {
		if kind, _ := (*claims)["kind"].(string); kind == UserKindAgent {
			return tenancy.ActorAgent
		}
	}
	return tenancy.ActorPerson
}

// pipelineVisible reports whether a pipeline the handler has already
// loaded may be reached by id under this request's scope: the same rule
// the scoped store applies (ADR-049), without reading the pipeline twice.
// It replaces the ValidateOrgAccess + userOwnsWorkspace pair the pipeline
// routes each wrote by hand, and the routes that wrote only the first.
func pipelineVisible(r *http.Request, p *models.Pipeline) bool {
	return p != nil && RequestScope(r).Sees(p.OrgID, p.WorkspaceID)
}

// The resources whose tables this package owns (ADR-049). Change requests
// belong to their pipeline's workspace; triggers and conversations carry
// their workspace directly.
func init() {
	tenancy.Register("change_requests", tenancy.Via("change_requests", "pipeline_id", "pipelines"))
	tenancy.Register("agent_triggers", tenancy.InWorkspace("agent_triggers", "workspace_id"))
	tenancy.Register("agent_conversations", tenancy.InWorkspace("agent_conversations", "workspace_id"))
}

// sodpWorkspaceIsolation gives the live-state server the request scope and
// the store's view of runs and pipelines, so a connection watches only its
// workspaces' runs and dashboards (ADR-049). It checked the organization
// only: the organization's dashboard listed every workspace's runs, and
// their ids opened their live logs.
func sodpWorkspaceIsolation(srv *sodp.Server, s store.Store) {
	srv.ScopeFor = RequestScope
	srv.RunVisible = func(scope tenancy.Scope, runID string) bool {
		return store.Scoped(s, scope).Visible("runs", runID)
	}
	// A pipeline's workspace does not change, so it is read once.
	var workspaces sync.Map
	srv.PipelineWorkspace = func(pipelineID string) string {
		if ws, ok := workspaces.Load(pipelineID); ok {
			return ws.(string)
		}
		_, ws, err := s.TenancyOwner("pipelines", pipelineID)
		if err != nil {
			return ""
		}
		workspaces.Store(pipelineID, ws)
		return ws
	}
}
