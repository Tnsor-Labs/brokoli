package store

import (
	"cmp"
	"database/sql/driver"
	"fmt"
	"slices"
	"strings"

	"modernc.org/sqlite"
)

// How the newest run of a pipeline went, PipelineDraft for one that is not
// published, and PipelinePaused for another that is not enabled. A pipeline whose newest run was cancelled or skipped is
// in none of these.
const (
	PipelineHealthy  = "healthy"
	PipelineFailing  = "failing"
	PipelineActive   = "active"
	PipelineNeverRun = "never"
	PipelinePaused   = "paused"
	PipelineDraft    = "draft"
)

// The orders of a page of pipelines.
const (
	PipelinesByName    = "name"
	PipelinesByLastRun = "last_run" // the newest first
	PipelinesByUpdate  = "updated"  // the newest first
	PipelinesByNodes   = "nodes"    // the largest first
	// PipelinesByAttention has first those whose newest run failed, then those
	// that run, then the enabled ones.
	PipelinesByAttention = "attention"
)

// PipelineQuery says which pipelines of a workspace a page is of. An empty
// field does not limit them.
type PipelineQuery struct {
	IDs     []string // at most a page of them
	Search  string   // in the name, the description or a tag, in any case
	Tag     string
	Health  string // one of the constants above
	LastRun string // the same for the newest run, also of a pipeline that is paused
	Sort    string // PipelinesByName if empty
	PageParams
}

// Check refuses a query with a value that nothing has.
func (q PipelineQuery) Check() error {
	groups := []string{"", PipelineHealthy, PipelineFailing, PipelineActive, PipelineNeverRun}
	switch {
	case len(q.IDs) > maxPageSize:
		return fmt.Errorf("at most %d pipelines can be named", maxPageSize)
	case !slices.Contains(append(groups, PipelinePaused, PipelineDraft), q.Health):
		return fmt.Errorf("health must be healthy, failing, active, never or paused")
	case !slices.Contains(groups, q.LastRun):
		return fmt.Errorf("last_run must be healthy, failing, active or never")
	case !slices.Contains([]string{"", PipelinesByName, PipelinesByLastRun, PipelinesByUpdate, PipelinesByNodes, PipelinesByAttention}, q.Sort):
		return fmt.Errorf("sort must be name, last_run, updated, nodes or attention")
	}
	return nil
}

// PipelinePage is one page of a workspace's pipelines, and what a list shows
// around it.
type PipelinePage struct {
	Items []PipelineOutline
	Total int // of the query, on all pages
	// The others are over all pipelines of the workspace, and not only those of
	// the query. Enabled counts no drafts, which nothing runs.
	Health          map[string]int
	Enabled, Drafts int
	Tags            []string
}

// pipelineGroup is one of the constants above, for the status of a newest run.
const pipelineGroup = `CASE COALESCE(newest.status, '')
	WHEN '' THEN 'never'
	WHEN 'success' THEN 'healthy' WHEN 'completed' THEN 'healthy'
	WHEN 'failed' THEN 'failing'
	WHEN 'running' THEN 'active' WHEN 'pending' THEN 'active' WHEN 'waiting' THEN 'active'
	ELSE '' END`

const pipelineHealth = `CASE WHEN draft THEN 'draft' WHEN enabled THEN last_run ELSE 'paused' END`

func init() {
	// SQLite's own lower changes only the letters of ASCII.
	sqlite.MustRegisterDeterministicScalarFunction("brokoli_lower", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if text, ok := args[0].(string); ok {
			return strings.ToLower(text), nil
		}
		return args[0], nil
	})
}

func (s sqlStore) lower(text string) string {
	if s.dialect == "postgres" {
		return "LOWER(" + text + ")"
	}
	return "brokoli_lower(" + text + ")"
}

// tagsTable is the tags of a pipeline as the rows of a table t with the column
// value. A pipeline saved without tags holds the JSON null.
func (s sqlStore) tagsTable() string {
	if s.dialect == "postgres" {
		return `jsonb_array_elements_text(CASE WHEN jsonb_typeof(pipelines.tags) = 'array' THEN pipelines.tags ELSE '[]'::jsonb END) AS t(value)`
	}
	return `json_each(CASE WHEN json_type(pipelines.tags) = 'array' THEN pipelines.tags ELSE '[]' END) AS t`
}

// matching is the condition of the parts of a query that need no run.
func (s sqlStore) matching(q PipelineQuery) (string, []any) {
	condition, args := "1 = 1", []any{}
	if search := strings.ToLower(strings.TrimSpace(q.Search)); search != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search) + "%"
		has := func(text string) string { return s.lower(text) + ` LIKE ? ESCAPE '\'` }
		condition += ` AND (` + has("name") + ` OR ` + has("description") + ` OR EXISTS (SELECT 1 FROM ` + s.tagsTable() + ` WHERE ` + has("t.value") + `))`
		args = append(args, like, like, like)
	}
	if len(q.IDs) > 0 {
		marks, ids := inList(q.IDs)
		condition, args = condition+" AND pipelines.id IN "+marks, append(args, ids...)
	}
	if q.Tag != "" {
		condition += ` AND EXISTS (SELECT 1 FROM ` + s.tagsTable() + ` WHERE t.value = ?)`
		args = append(args, q.Tag)
	}
	return condition, args
}

// PipelinePage reads one page of the pipelines of a workspace. Without an
// organization, as in the community edition, the workspace alone selects them.
func (s sqlStore) PipelinePage(orgID, workspaceID string, q PipelineQuery) (PipelinePage, error) {
	page := PipelinePage{Health: map[string]int{}}
	if err := q.Check(); err != nil {
		return page, err
	}
	scope, scoped := "workspace_id = ?", []any{workspaceID}
	if orgID != "" {
		scope, scoped = "org_id = ? AND workspace_id = ?", []any{orgID, workspaceID}
	}
	matches, args := s.matching(q)
	key, order := "0", "name, id"
	switch q.Sort {
	case PipelinesByLastRun:
		order = "started_at DESC NULLS LAST, " + order
	case PipelinesByUpdate:
		key, order = "updated_at", "sort_key DESC, id"
	case PipelinesByAttention:
		order = "CASE WHEN last_run = 'failing' THEN 0 WHEN last_run = 'active' THEN 1 WHEN enabled AND NOT draft THEN 2 ELSE 3 END, " + order
	case PipelinesByNodes:
		key, order = s.jsonLength("nodes"), "sort_key DESC, "+order
	}

	// To look up the newest run of every pipeline is most of the work. The
	// counts and the page are one statement, so that it happens once.
	var ids []string
	err := s.each(func(row scanner) error {
		var isPipeline bool
		var name string
		var all, wanted, enabled, drafts int
		if err := row.Scan(&isPipeline, &name, &all, &wanted, &enabled, &drafts); err != nil {
			return err
		}
		if isPipeline {
			ids = append(ids, name)
		} else {
			page.Health[name] = all
			page.Total += wanted
			page.Enabled += enabled
			page.Drafts += drafts
		}
		return nil
	}, `WITH listed AS MATERIALIZED (
			SELECT id, `+s.lower("name")+` AS name, enabled, draft, `+key+` AS sort_key, (`+matches+`) AS matches,
				(SELECT id FROM runs WHERE pipeline_id = pipelines.id ORDER BY `+newestRunsFirst+` LIMIT 1) AS run_id
			FROM pipelines WHERE `+scope+`),
		grouped AS (
			SELECT listed.*, newest.started_at, `+pipelineGroup+` AS last_run
			FROM listed LEFT JOIN runs AS newest ON newest.id = listed.run_id),
		judged AS MATERIALIZED (
			SELECT id, name, enabled, draft, sort_key, started_at, last_run, `+pipelineHealth+` AS health,
				matches AND ? IN ('', last_run) AND ? IN ('', `+pipelineHealth+`) AS wanted
			FROM grouped),
		page AS (
			SELECT id, ROW_NUMBER() OVER (ORDER BY `+order+`) AS place FROM judged WHERE wanted ORDER BY place LIMIT ? OFFSET ?)
		SELECT is_pipeline, name, n, wanted, enabled, drafts FROM (
			SELECT FALSE AS is_pipeline, health AS name, COUNT(*) AS n, COUNT(*) FILTER (WHERE wanted) AS wanted,
				COUNT(*) FILTER (WHERE enabled AND NOT draft) AS enabled, COUNT(*) FILTER (WHERE draft) AS drafts
			FROM judged GROUP BY health
			UNION ALL SELECT TRUE, id, place, 0, 0, 0 FROM page) AS answer
		ORDER BY is_pipeline, n`, slices.Concat(args, scoped, []any{q.LastRun, q.Health, q.Limit(), q.Offset()})...)
	if err != nil {
		return page, err
	}
	if page.Tags, err = s.ids(`SELECT DISTINCT t.value FROM pipelines, `+s.tagsTable()+` WHERE `+scope+` ORDER BY 1`, scoped...); err != nil {
		return page, err
	}
	if len(ids) == 0 {
		page.Items = []PipelineOutline{}
		return page, nil
	}
	marks, args := inList(ids)
	page.Items, err = s.pipelineOutlines("WHERE id IN "+marks, args...)
	slices.SortFunc(page.Items, func(a, b PipelineOutline) int {
		return cmp.Compare(slices.Index(ids, a.ID), slices.Index(ids, b.ID))
	})
	return page, err
}

// PipelineNames is the name of each pipeline of a workspace, for what needs to
// know which those are and nothing else about them.
func (s sqlStore) PipelineNames(orgID, workspaceID string) (map[string]string, error) {
	where, args := "workspace_id = ?", []any{workspaceID}
	if orgID != "" {
		where, args = "org_id = ? AND workspace_id = ?", []any{orgID, workspaceID}
	}
	names := map[string]string{}
	err := s.each(func(row scanner) error {
		var id, name string
		err := row.Scan(&id, &name)
		names[id] = name
		return err
	}, "SELECT id, name FROM pipelines WHERE "+where, args...)
	return names, err
}
