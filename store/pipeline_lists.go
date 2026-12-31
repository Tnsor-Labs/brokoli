package store

import (
	"encoding/json"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// pipelines runs a SELECT over pipelines, and rest is what follows FROM
// pipelines.
func (s sqlStore) pipelines(rest string, args ...any) ([]models.Pipeline, error) {
	return collect(s, scanPipeline, "SELECT "+pipelineColumns+" FROM pipelines "+rest, args...)
}

// pipelinesAfter is one page of a keyset walk: ids are sortable UUIDv7s, so the page
// is "id < cursor" descending, and one extra row answers whether there is
// another page.
func (s sqlStore) pipelinesAfter(afterID string, limit int, where string, args ...any) ([]models.Pipeline, bool, error) {
	if afterID != "" {
		where, args = where+" AND id < ?", append(args, afterID)
	}
	page, err := s.pipelines("WHERE "+where+" ORDER BY id DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, false, err
	}
	if len(page) > limit {
		return page[:limit], true, nil
	}
	return page, false, nil
}

func (s sqlStore) ListPipelines() ([]models.Pipeline, error) {
	return s.pipelines("ORDER BY created_at DESC")
}

func (s sqlStore) ListPipelinesByWorkspace(workspaceID string) ([]models.Pipeline, error) {
	return s.pipelines("WHERE workspace_id = ? ORDER BY created_at DESC", workspaceID)
}

func (s sqlStore) ListPipelinesByOrg(orgID string) ([]models.Pipeline, error) {
	return s.pipelines("WHERE org_id = ? ORDER BY created_at DESC", orgID)
}

// ListPipelinesByOrgAndWorkspace applies both predicates: the workspace
// alone would match a row another organization put in a workspace of the
// same name, and the organization alone made every workspace show the same
// list.
func (s sqlStore) ListPipelinesByOrgAndWorkspace(orgID, workspaceID string) ([]models.Pipeline, error) {
	return s.pipelines("WHERE org_id = ? AND workspace_id = ? ORDER BY created_at DESC", orgID, workspaceID)
}

func (s sqlStore) ListPipelinesByOrgAndWorkspaceCursor(orgID, workspaceID, afterID string, limit int) ([]models.Pipeline, bool, error) {
	return s.pipelinesAfter(afterID, limit, "org_id = ? AND workspace_id = ?", orgID, workspaceID)
}

func (s sqlStore) ListPipelinesByOrgCursor(orgID, afterID string, limit int) ([]models.Pipeline, bool, error) {
	return s.pipelinesAfter(afterID, limit, "org_id = ?", orgID)
}

func (s sqlStore) ListPipelinesByOrgPaged(orgID string, limit, offset int) ([]models.Pipeline, int, error) {
	total, err := s.count("SELECT COUNT(*) FROM pipelines WHERE org_id = ?", orgID)
	if err != nil {
		return nil, 0, err
	}
	page, err := s.pipelines("WHERE org_id = ? ORDER BY created_at DESC LIMIT ? OFFSET ?", orgID, limit, offset)
	return page, total, err
}

// PipelineOutline is a pipeline without its graph and what hangs from it:
// what a list shows and what the scheduler needs. The nodes and edges are
// most of a pipeline, so reading them only to count them made every list
// cost as much as opening each pipeline in it.
//
// It is a type of its own and not a models.Pipeline with empty nodes,
// because saving one of those would delete the graph.
type PipelineOutline struct {
	ID          string
	PipelineID  string
	OrgID       string
	WorkspaceID string
	Name        string
	Description string
	Source      string
	Tags        []string
	DependsOn   []string
	NodeCount   int
	EdgeCount   int

	Enabled          bool
	Draft            bool
	Catchup          bool
	Schedule         string
	ScheduleTimezone string
	SLADeadline      string
	SLATimezone      string
	WebhookToken     string

	CreatedAt time.Time
	UpdatedAt time.Time
}

// OutlineOf is the outline of a pipeline already read in full.
func OutlineOf(p models.Pipeline) PipelineOutline {
	return PipelineOutline{
		ID: p.ID, PipelineID: p.PipelineID, OrgID: p.OrgID, WorkspaceID: p.WorkspaceID,
		Name: p.Name, Description: p.Description, Source: p.Source, Tags: p.Tags, DependsOn: p.DependsOn,
		NodeCount: len(p.Nodes), EdgeCount: len(p.Edges),
		Enabled: p.Enabled, Draft: p.Draft, Catchup: p.Catchup, Schedule: p.Schedule, ScheduleTimezone: p.ScheduleTimezone,
		SLADeadline: p.SLADeadline, SLATimezone: p.SLATimezone, WebhookToken: p.WebhookToken,
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

// ListPipelineOutlines is every pipeline on the server, for its own loops
// and never for a request.
func (s sqlStore) ListPipelineOutlines() ([]PipelineOutline, error) {
	return s.pipelineOutlines("ORDER BY created_at DESC")
}

// ListPipelineOutlinesIn is the pipelines of one workspace. Without an
// organization (community mode) the workspace alone selects them.
func (s sqlStore) ListPipelineOutlinesIn(orgID, workspaceID string) ([]PipelineOutline, error) {
	if orgID == "" {
		return s.pipelineOutlines("WHERE workspace_id = ? ORDER BY created_at DESC", workspaceID)
	}
	return s.pipelineOutlines("WHERE org_id = ? AND workspace_id = ? ORDER BY created_at DESC", orgID, workspaceID)
}

func (s sqlStore) pipelineOutlines(rest string, args ...any) ([]PipelineOutline, error) {
	columns := `id, pipeline_id, org_id, workspace_id, name, description, source, tags, depends_on, ` +
		s.jsonLength("nodes") + `, ` + s.jsonLength("edges") + `, enabled, draft, catchup, schedule, schedule_timezone,
		sla_deadline, sla_timezone, webhook_token, created_at, updated_at`
	return collect(s, scanPipelineOutline, "SELECT "+columns+" FROM pipelines "+rest, args...)
}

// jsonLength is how many elements the list in a column has. A pipeline saved
// without nodes holds the JSON null, which PostgreSQL refuses to take the length
// of.
func (s sqlStore) jsonLength(column string) string {
	if s.dialect == "postgres" {
		return "CASE WHEN jsonb_typeof(" + column + ") = 'array' THEN jsonb_array_length(" + column + ") ELSE 0 END"
	}
	return "json_array_length(" + column + ")"
}

func scanPipelineOutline(row scanner) (*PipelineOutline, error) {
	var o PipelineOutline
	var tags, dependsOn []byte
	if err := row.Scan(&o.ID, &o.PipelineID, &o.OrgID, &o.WorkspaceID, &o.Name, &o.Description, &o.Source, &tags, &dependsOn,
		&o.NodeCount, &o.EdgeCount, &o.Enabled, &o.Draft, &o.Catchup, &o.Schedule, &o.ScheduleTimezone,
		&o.SLADeadline, &o.SLATimezone, &o.WebhookToken, dbTime{&o.CreatedAt}, dbTime{&o.UpdatedAt}); err != nil {
		return nil, err
	}
	// A list that does not decode reads as empty, as in a full read.
	_ = json.Unmarshal(tags, &o.Tags)
	_ = json.Unmarshal(dependsOn, &o.DependsOn)
	return &o, nil
}
