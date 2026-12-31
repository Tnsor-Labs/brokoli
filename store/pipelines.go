package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// The columns of a pipeline are written here once, in the order in which
// pipelineValues writes them and scanPipeline reads them. A new column goes
// into the three of them, and nowhere else.
const (
	savedPipelineColumns = `ir_version, name, description, nodes, edges, schedule, schedule_timezone, webhook_url, ` +
		`params, tags, sla_deadline, sla_timezone, depends_on, dependency_rules, webhook_token, enabled, updated_at, ` +
		`pipeline_id, source, workspace_id, org_id, hooks, extensions, catchup, parameters, draft, max_instances, overlap`
	pipelineColumns = `id, created_at, ` + savedPipelineColumns
)

func (s sqlStore) pipelineValues(p *models.Pipeline) ([]any, error) {
	var failed error
	asJSON := func(column string, v any, empty string) string {
		data, err := json.Marshal(v)
		if err != nil && failed == nil {
			failed = fmt.Errorf("marshal %s: %w", column, err)
		}
		if string(data) == "null" {
			return empty
		}
		return string(data)
	}
	values := []any{
		p.IRVersion, p.Name, p.Description, asJSON("nodes", p.Nodes, "null"), asJSON("edges", p.Edges, "null"),
		p.Schedule, p.ScheduleTimezone, p.WebhookURL,
		asJSON("params", p.Params, "null"), asJSON("tags", p.Tags, "[]"), p.SLADeadline, p.SLATimezone,
		asJSON("depends_on", p.DependsOn, "[]"), asJSON("dependency_rules", p.DependencyRules, "[]"), p.WebhookToken, p.Enabled, s.at(p.UpdatedAt),
		p.PipelineID, p.Source, p.WorkspaceID, p.OrgID,
		asJSON("hooks", p.Hooks, "{}"), asJSON("extensions", p.Extensions, "{}"), p.Catchup, asJSON("parameters", p.Parameters, "{}"), p.Draft, p.MaxInstances, p.Overlap,
	}
	return values, failed
}

func scanPipeline(row scanner) (*models.Pipeline, error) {
	var p models.Pipeline
	var nodes, edges, params, tags, dependsOn, rules, hooks, extensions, parameters []byte
	if err := row.Scan(&p.ID, dbTime{&p.CreatedAt},
		&p.IRVersion, &p.Name, &p.Description, &nodes, &edges, &p.Schedule, &p.ScheduleTimezone, &p.WebhookURL,
		&params, &tags, &p.SLADeadline, &p.SLATimezone, &dependsOn, &rules, &p.WebhookToken, &p.Enabled, dbTime{&p.UpdatedAt},
		&p.PipelineID, &p.Source, &p.WorkspaceID, &p.OrgID, &hooks, &extensions, &p.Catchup, &parameters, &p.Draft, &p.MaxInstances, &p.Overlap); err != nil {
		return nil, err
	}
	for _, c := range []struct {
		column string
		data   []byte
		to     any
	}{
		{"nodes", nodes, &p.Nodes}, {"edges", edges, &p.Edges}, {"hooks", hooks, &p.Hooks},
		{"extensions", extensions, &p.Extensions}, {"parameters", parameters, &p.Parameters},
	} {
		if len(c.data) == 0 || bytes.Equal(c.data, []byte("{}")) {
			continue
		}
		if err := json.Unmarshal(c.data, c.to); err != nil {
			return nil, fmt.Errorf("unmarshal %s: %w", c.column, err)
		}
	}
	// One of these that does not decode reads as empty.
	_ = json.Unmarshal(params, &p.Params)
	_ = json.Unmarshal(tags, &p.Tags)
	_ = json.Unmarshal(dependsOn, &p.DependsOn)
	_ = json.Unmarshal(rules, &p.DependencyRules)
	if p.Tags == nil {
		p.Tags = []string{}
	}
	if p.DependsOn == nil {
		p.DependsOn = []string{}
	}
	if p.DependencyRules == nil {
		p.DependencyRules = []models.DependencyRule{}
	}
	return &p, nil
}

// CreatePipeline returns ErrDuplicatePipelineID when the workspace has a
// pipeline with this pipeline_id.
func (s sqlStore) CreatePipeline(p *models.Pipeline) error {
	values, err := s.pipelineValues(p)
	if err != nil {
		return wrapStoreErr("CreatePipeline", p.ID, err)
	}
	_, err = s.exec(`INSERT INTO pipelines (`+pipelineColumns+`) VALUES (?, ?`+strings.Repeat(", ?", len(values))+`)`,
		append([]any{p.ID, s.at(p.CreatedAt)}, values...)...)
	if isPipelineIDConflict(err) {
		return ErrDuplicatePipelineID
	}
	return wrapStoreErr("CreatePipeline", p.ID, err)
}

// UpdatePipeline saves everything but the id and the time of creation. It
// returns ErrDuplicatePipelineID like CreatePipeline.
func (s sqlStore) UpdatePipeline(p *models.Pipeline) error { return s.updatePipeline(s.db, p) }

func (s sqlStore) UpdatePipelineTx(tx *sql.Tx, p *models.Pipeline) error {
	return s.updatePipeline(tx, p)
}

func (s sqlStore) updatePipeline(db execer, p *models.Pipeline) error {
	values, err := s.pipelineValues(p)
	if err != nil {
		return wrapStoreErr("UpdatePipeline", p.ID, err)
	}
	result, err := db.Exec(rewritePlaceholders(s.dialect,
		`UPDATE pipelines SET (`+savedPipelineColumns+`) = (?`+strings.Repeat(", ?", len(values)-1)+`) WHERE id = ?`), append(values, p.ID)...)
	if isPipelineIDConflict(err) {
		return ErrDuplicatePipelineID
	}
	if err != nil {
		return wrapStoreErr("UpdatePipeline", p.ID, err)
	}
	return wrapStoreErr("UpdatePipeline", p.ID, checkRowsAffected(result, "pipeline", p.ID))
}

func (s sqlStore) DeletePipeline(id string) error { return s.deletePipeline(s.db, id) }

func (s sqlStore) DeletePipelineTx(tx *sql.Tx, id string) error { return s.deletePipeline(tx, id) }

func (s sqlStore) deletePipeline(db execer, id string) error {
	result, err := db.Exec(rewritePlaceholders(s.dialect, `DELETE FROM pipelines WHERE id = ?`), id)
	if err != nil {
		return wrapStoreErr("DeletePipeline", id, err)
	}
	return wrapStoreErr("DeletePipeline", id, checkRowsAffected(result, "pipeline", id))
}

func (s sqlStore) GetPipeline(id string) (*models.Pipeline, error) {
	return s.pipelineWhere("GetPipeline", id, `id = ?`, id)
}

// GetPipelineByPipelineID finds a pipeline by its pipeline_id alone, which
// is unique only within a workspace.
func (s sqlStore) GetPipelineByPipelineID(pipelineID string) (*models.Pipeline, error) {
	return s.pipelineWhere("GetPipelineByPipelineID", pipelineID, `pipeline_id = ?`, pipelineID)
}

// GetPipelineByPipelineIDInWorkspace finds the pipeline with this
// pipeline_id in one workspace of an organization, where it is unique.
func (s sqlStore) GetPipelineByPipelineIDInWorkspace(orgID, workspaceID, pipelineID string) (*models.Pipeline, error) {
	return s.pipelineWhere("GetPipelineByPipelineIDInWorkspace", pipelineID,
		`org_id = ? AND workspace_id = ? AND pipeline_id = ?`, orgID, workspaceID, pipelineID)
}

func (s sqlStore) pipelineWhere(op, id, where string, args ...any) (*models.Pipeline, error) {
	p, err := scanPipeline(s.queryRow(`SELECT `+pipelineColumns+` FROM pipelines WHERE `+where, args...))
	return p, wrapStoreErr(op, id, err)
}

// GetPipelineByPipelineIDInOrg finds the organization's pipeline with this
// pipeline_id, or ErrAmbiguousPipelineID when more than one workspace has one.
func (s sqlStore) GetPipelineByPipelineIDInOrg(orgID, pipelineID string) (*models.Pipeline, error) {
	found, err := s.pipelines(`WHERE org_id = ? AND pipeline_id = ? LIMIT 2`, orgID, pipelineID)
	switch {
	case err != nil:
	case len(found) == 0:
		err = sql.ErrNoRows
	case len(found) > 1:
		return nil, ErrAmbiguousPipelineID
	default:
		return &found[0], nil
	}
	return nil, wrapStoreErr("GetPipelineByPipelineIDInOrg", pipelineID, err)
}

// ListPipelineDepsByOrg returns what the pipelines of an organization wait
// for, or of all of them without one, and does not read their nodes.
func (s sqlStore) ListPipelineDepsByOrg(orgID string) ([]models.PipelineDepSummary, error) {
	summaries, err := s.pipelineDeps(orgID, false)
	return summaries, wrapStoreErr("ListPipelineDepsByOrg", orgID, err)
}

// ListDependentsByOrg returns those of ListPipelineDepsByOrg that wait for
// another pipeline.
func (s sqlStore) ListDependentsByOrg(orgID string) ([]models.PipelineDepSummary, error) {
	summaries, err := s.pipelineDeps(orgID, true)
	return summaries, wrapStoreErr("ListDependentsByOrg", orgID, err)
}

func (s sqlStore) pipelineDeps(orgID string, dependentsOnly bool) ([]models.PipelineDepSummary, error) {
	where := `WHERE (? = '' OR org_id = ?)`
	if dependentsOnly {
		where += ` AND ` + dependentPipelines
	}
	return collect(s, func(row scanner) (*models.PipelineDepSummary, error) {
		var p models.PipelineDepSummary
		var dependsOn, rules []byte
		if err := row.Scan(&p.ID, &p.Name, &p.OrgID, &p.Enabled, &dependsOn, &rules); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(dependsOn, &p.DependsOn) // as in scanPipeline
		_ = json.Unmarshal(rules, &p.DependencyRules)
		return &p, nil
	}, `SELECT id, name, org_id, enabled, depends_on, dependency_rules FROM pipelines `+where+` ORDER BY id`, orgID, orgID)
}
