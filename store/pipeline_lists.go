package store

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// pipelineLists is the pipeline listings, which are the same for every
// dialect but for how a row is scanned. Both stores embed it.
type pipelineLists struct {
	db      *sql.DB
	dialect string
	scan    func(scanner) (*models.Pipeline, error)
}

// query runs a SELECT over pipelines with ? placeholders, and rest is what
// follows FROM pipelines.
func (l pipelineLists) query(rest string, args ...any) ([]models.Pipeline, error) {
	return collectRows(l, pipelineColumns, rest, args, l.scan)
}

func collectRows[T any](l pipelineLists, columns, rest string, args []any, scan func(scanner) (*T, error)) ([]T, error) {
	rows, err := l.db.Query(rewritePlaceholders(l.dialect, "SELECT "+columns+" FROM pipelines "+rest), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *item)
	}
	return out, rows.Err()
}

// after is one page of a keyset walk: ids are sortable UUIDv7s, so the page
// is "id < cursor" descending, and one extra row answers whether there is
// another page.
func (l pipelineLists) after(afterID string, limit int, where string, args ...any) ([]models.Pipeline, bool, error) {
	if afterID != "" {
		where, args = where+" AND id < ?", append(args, afterID)
	}
	page, err := l.query("WHERE "+where+" ORDER BY id DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, false, err
	}
	if len(page) > limit {
		return page[:limit], true, nil
	}
	return page, false, nil
}

func (l pipelineLists) ListPipelines() ([]models.Pipeline, error) {
	return l.query("ORDER BY created_at DESC")
}

func (l pipelineLists) ListPipelinesByWorkspace(workspaceID string) ([]models.Pipeline, error) {
	return l.query("WHERE workspace_id = ? ORDER BY created_at DESC", workspaceID)
}

func (l pipelineLists) ListPipelinesByOrg(orgID string) ([]models.Pipeline, error) {
	return l.query("WHERE org_id = ? ORDER BY created_at DESC", orgID)
}

// ListPipelinesByOrgAndWorkspace applies both predicates: the workspace
// alone would match a row another organization put in a workspace of the
// same name, and the organization alone made every workspace show the same
// list.
func (l pipelineLists) ListPipelinesByOrgAndWorkspace(orgID, workspaceID string) ([]models.Pipeline, error) {
	return l.query("WHERE org_id = ? AND workspace_id = ? ORDER BY created_at DESC", orgID, workspaceID)
}

func (l pipelineLists) ListPipelinesByOrgAndWorkspaceCursor(orgID, workspaceID, afterID string, limit int) ([]models.Pipeline, bool, error) {
	return l.after(afterID, limit, "org_id = ? AND workspace_id = ?", orgID, workspaceID)
}

func (l pipelineLists) ListPipelinesByOrgCursor(orgID, afterID string, limit int) ([]models.Pipeline, bool, error) {
	return l.after(afterID, limit, "org_id = ?", orgID)
}

func (l pipelineLists) ListPipelinesByOrgPaged(orgID string, limit, offset int) ([]models.Pipeline, int, error) {
	var total int
	count := rewritePlaceholders(l.dialect, "SELECT COUNT(*) FROM pipelines WHERE org_id = ?")
	if err := l.db.QueryRow(count, orgID).Scan(&total); err != nil {
		return nil, 0, err
	}
	page, err := l.query("WHERE org_id = ? ORDER BY created_at DESC LIMIT ? OFFSET ?", orgID, limit, offset)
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
func (l pipelineLists) ListPipelineOutlines() ([]PipelineOutline, error) {
	return l.outlines("ORDER BY created_at DESC")
}

// ListPipelineOutlinesIn is the pipelines of one workspace. Without an
// organization (community mode) the workspace alone selects them.
func (l pipelineLists) ListPipelineOutlinesIn(orgID, workspaceID string) ([]PipelineOutline, error) {
	if orgID == "" {
		return l.outlines("WHERE workspace_id = ? ORDER BY created_at DESC", workspaceID)
	}
	return l.outlines("WHERE org_id = ? AND workspace_id = ? ORDER BY created_at DESC", orgID, workspaceID)
}

func (l pipelineLists) outlines(rest string, args ...any) ([]PipelineOutline, error) {
	// A pipeline saved without nodes holds the JSON null, which PostgreSQL
	// refuses to take the length of.
	count := func(column string) string { return "json_array_length(" + column + ")" }
	if l.dialect == "postgres" {
		count = func(column string) string {
			return "CASE WHEN jsonb_typeof(" + column + ") = 'array' THEN jsonb_array_length(" + column + ") ELSE 0 END"
		}
	}
	columns := `id, pipeline_id, org_id, workspace_id, name, description, source, tags, depends_on, ` +
		count("nodes") + `, ` + count("edges") + `, enabled, draft, catchup, schedule, schedule_timezone,
		sla_deadline, sla_timezone, webhook_token, created_at, updated_at`
	return collectRows(l, columns, rest, args, l.scanOutline)
}

func (l pipelineLists) scanOutline(sc scanner) (*PipelineOutline, error) {
	var (
		o                PipelineOutline
		tags, dependsOn  []byte
		created, updated any = &o.CreatedAt, &o.UpdatedAt
		createdText      string
		updatedText      string
	)
	if l.dialect != "postgres" {
		created, updated = &createdText, &updatedText
	}
	if err := sc.Scan(&o.ID, &o.PipelineID, &o.OrgID, &o.WorkspaceID, &o.Name, &o.Description, &o.Source, &tags, &dependsOn,
		&o.NodeCount, &o.EdgeCount, &o.Enabled, &o.Draft, &o.Catchup, &o.Schedule, &o.ScheduleTimezone,
		&o.SLADeadline, &o.SLATimezone, &o.WebhookToken, created, updated); err != nil {
		return nil, err
	}
	if l.dialect != "postgres" {
		o.CreatedAt, _ = parseTime(createdText)
		o.UpdatedAt, _ = parseTime(updatedText)
	}
	// A list that does not decode reads as empty, as in a full read.
	_ = json.Unmarshal(tags, &o.Tags)
	_ = json.Unmarshal(dependsOn, &o.DependsOn)
	return &o, nil
}
