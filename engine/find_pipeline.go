package engine

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

var errPipelineNotFound = errors.New("pipeline not found")

// pipelineFinder is the sliver of store.Store that findPipeline needs.
type pipelineFinder interface {
	GetPipeline(id string) (*models.Pipeline, error)
	GetPipelineByPipelineIDInWorkspace(orgID, workspaceID, pipelineID string) (*models.Pipeline, error)
	GetPipelineByPipelineIDInOrg(orgID, pipelineID string) (*models.Pipeline, error)
}

// findPipeline finds the pipeline that a node of caller names, by its id or
// by its pipeline_id. A pipeline_id is looked for in the caller's workspace
// first, then in its organization, which answers only when one workspace has
// it.
//
// allowed is the tenancy rule for what the node does with it. A pipeline it
// does not allow is answered as one that does not exist, so that a node cannot
// be used to learn that there is one.
func findPipeline(st pipelineFinder, caller *models.Pipeline, ref string, allowed func(orgID, workspaceID string) bool) (*models.Pipeline, error) {
	p, err := st.GetPipeline(ref)
	if errors.Is(err, sql.ErrNoRows) {
		p, err = st.GetPipelineByPipelineIDInWorkspace(caller.OrgID, caller.WorkspaceID, ref)
	}
	if errors.Is(err, sql.ErrNoRows) {
		p, err = st.GetPipelineByPipelineIDInOrg(caller.OrgID, ref)
	}
	switch {
	case errors.Is(err, store.ErrAmbiguousPipelineID):
		return nil, fmt.Errorf("pipeline %q: more than one workspace has it; use its id", ref)
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("pipeline %q: %w", ref, errPipelineNotFound)
	case err != nil:
		return nil, fmt.Errorf("pipeline %q: %w", ref, err)
	case !allowed(orgOrDefault(p.OrgID), p.WorkspaceID):
		return nil, fmt.Errorf("pipeline %q: %w", ref, errPipelineNotFound)
	}
	return p, nil
}

// orgOrDefault names the single-tenant organization, which an empty ID also
// means.
func orgOrDefault(id string) string {
	if id == "" {
		return "default"
	}
	return id
}
