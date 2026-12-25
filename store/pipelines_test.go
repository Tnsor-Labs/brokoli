package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// fullPipeline has a value of its own in every field, so that two columns
// which change places are noticed.
func fullPipeline(id string) *models.Pipeline {
	yes := true
	return &models.Pipeline{
		ID: id, IRVersion: "2.3", Name: "name", Description: "description",
		Nodes:    []models.Node{{ID: "n", Type: models.NodeTypeCode, Name: "N", Config: map[string]any{"script": "x"}}},
		Edges:    []models.Edge{{From: "n", To: "m", Condition: &yes}},
		Schedule: "0 * * * *", ScheduleTimezone: "Africa/Maputo", Catchup: true, WebhookURL: "https://example.com/hook",
		Params: map[string]string{"day": "1"}, Parameters: map[string]any{"limit": map[string]any{"type": "integer"}},
		Tags: []string{"tag"}, Hooks: map[string]models.Hook{"on_start": {Type: "webhook", URL: "https://example.com", Enabled: true}},
		SLADeadline: "08:00", SLATimezone: "Europe/Lisbon", DependsOn: []string{"before"},
		DependencyRules: []models.DependencyRule{{PipelineID: "rule"}}, WebhookToken: id + "-token", MaxInstances: 7,
		Extensions: map[string]json.RawMessage{"x.example": json.RawMessage(`{"a":1}`)},
		PipelineID: id + "-slug", Source: "git", WorkspaceID: id + "-ws", OrgID: id + "-org",
		CreatedAt: testTime, UpdatedAt: testTime.Add(time.Hour),
	}
}

// samePipeline compares through JSON, since PostgreSQL writes the JSON of an
// extension in its own way.
func samePipeline(t *testing.T, what string, got, want *models.Pipeline) {
	t.Helper()
	read := func(p *models.Pipeline) (fields map[string]any) {
		data, err := json.Marshal(p)
		must(t, err)
		must(t, json.Unmarshal(data, &fields))
		return fields
	}
	utc := *want
	utc.CreatedAt, utc.UpdatedAt = want.CreatedAt.UTC(), want.UpdatedAt.UTC()
	if g, w := read(got), read(&utc); !reflect.DeepEqual(g, w) {
		t.Errorf("%s:\ngot  %v\nwant %v", what, g, w)
	}
}

func TestAPipelineReadsBackAsItWasSaved(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		p := fullPipeline(prefix + "full")
		must(t, s.CreatePipeline(p))
		t.Cleanup(func() { _ = s.DeletePipeline(p.ID) })

		check := func(what string) {
			t.Helper()
			for by, get := range map[string]func() (*models.Pipeline, error){
				"id":   func() (*models.Pipeline, error) { return s.GetPipeline(p.ID) },
				"slug": func() (*models.Pipeline, error) { return s.GetPipelineByPipelineID(p.PipelineID) },
				"workspace": func() (*models.Pipeline, error) {
					return s.GetPipelineByPipelineIDInWorkspace(p.OrgID, p.WorkspaceID, p.PipelineID)
				},
				"organization": func() (*models.Pipeline, error) { return s.GetPipelineByPipelineIDInOrg(p.OrgID, p.PipelineID) },
			} {
				got, err := get()
				must(t, err)
				samePipeline(t, what+", by "+by, got, p)
			}
			deps, err := s.ListPipelineDepsByOrg(p.OrgID)
			if want := []models.PipelineDepSummary{{ID: p.ID, Name: p.Name, OrgID: p.OrgID, Enabled: p.Enabled, DependsOn: p.DependsOn, DependencyRules: p.DependencyRules}}; err != nil || !reflect.DeepEqual(deps, want) {
				t.Errorf("%s: it waits for %+v, %v, want %+v", what, deps, err, want)
			}
		}
		check("created")

		other := fullPipeline(p.ID)
		other.IRVersion, other.Name, other.Description, other.Nodes[0].Name, other.Edges = "2.1", "name 2", "description 2", "N2", []models.Edge{}
		other.Schedule, other.ScheduleTimezone, other.WebhookURL, other.Params["day"], other.Tags = "", "UTC", "", "2", []string{"a", "b"}
		other.SLADeadline, other.SLATimezone, other.DependsOn, other.DependencyRules[0].PipelineID = "09:00", "UTC", []string{"b"}, "rule 2"
		other.WebhookToken, other.Enabled, other.Catchup, other.Draft, other.MaxInstances = p.ID+"-token2", true, false, true, 8
		other.PipelineID, other.Source, other.WorkspaceID, other.OrgID = p.PipelineID+"2", "ui", p.WorkspaceID+"2", p.OrgID+"2"
		other.Hooks, other.Extensions, other.Parameters = nil, nil, nil
		other.UpdatedAt = testTime.Add(2 * time.Hour)
		p = other
		must(t, s.UpdatePipeline(p))
		check("updated")

		p.Name, p.Enabled = "name 3", false
		must(t, s.WithTx(func(tx *sql.Tx) error { return s.UpdatePipelineTx(tx, p) }))
		check("updated in a transaction")

		must(t, s.WithTx(func(tx *sql.Tx) error { return s.DeletePipelineTx(tx, p.ID) }))
		for what, err := range map[string]error{
			"update":    s.UpdatePipeline(p),
			"delete":    s.DeletePipeline(p.ID),
			"tx update": s.WithTx(func(tx *sql.Tx) error { return s.UpdatePipelineTx(tx, p) }),
			"tx delete": s.WithTx(func(tx *sql.Tx) error { return s.DeletePipelineTx(tx, p.ID) }),
		} {
			if err == nil {
				t.Errorf("%s of a pipeline that is not there succeeds", what)
			}
		}
		_, byID := s.GetPipeline(p.ID)
		_, byOrg := s.GetPipelineByPipelineIDInOrg(p.OrgID, p.PipelineID)
		if !errors.Is(byID, sql.ErrNoRows) || !errors.Is(byOrg, sql.ErrNoRows) {
			t.Errorf("a pipeline that is not there: %v, %v", byID, byOrg)
		}
	})
}

// A pipeline whose steps cannot be read must not look like one without any:
// saved again, it would lose them.
func TestAPipelineThatCannotBeReadIsAnError(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		p := fullPipeline(prefix + "bad")
		must(t, s.CreatePipeline(p))
		t.Cleanup(func() { _ = s.DeletePipeline(p.ID) })
		for _, column := range []string{"nodes", "edges", "hooks", "extensions", "parameters"} {
			_, err := sqlStoreOf(t, s).exec(`UPDATE pipelines SET `+column+` = '"text"' WHERE id = ?`, p.ID)
			must(t, err)
			_, err = s.GetPipeline(p.ID)
			wantError(t, err, "unmarshal "+column)
			must(t, s.UpdatePipeline(p))
		}
		for _, column := range []string{"params", "tags", "depends_on", "dependency_rules"} {
			_, err := sqlStoreOf(t, s).exec(`UPDATE pipelines SET `+column+` = '"text"' WHERE id = ?`, p.ID)
			must(t, err)
			got, err := s.GetPipeline(p.ID)
			must(t, err)
			samePipeline(t, column, &models.Pipeline{Params: got.Params, Tags: got.Tags, DependsOn: got.DependsOn, DependencyRules: got.DependencyRules},
				map[string]*models.Pipeline{
					"params":           {Params: got.Params, Tags: p.Tags, DependsOn: p.DependsOn, DependencyRules: p.DependencyRules},
					"tags":             {Params: p.Params, Tags: []string{}, DependsOn: p.DependsOn, DependencyRules: p.DependencyRules},
					"depends_on":       {Params: p.Params, Tags: p.Tags, DependsOn: []string{}, DependencyRules: p.DependencyRules},
					"dependency_rules": {Params: p.Params, Tags: p.Tags, DependsOn: p.DependsOn, DependencyRules: []models.DependencyRule{}},
				}[column])
			if column == "params" && len(got.Params) != 0 {
				t.Errorf("params are %v", got.Params)
			}
			if got.DependsOn == nil {
				t.Errorf("%s: depends_on is nil, and not an empty list", column)
			}
			must(t, s.UpdatePipeline(p))
		}
		p.Extensions = map[string]json.RawMessage{"x": json.RawMessage(`{`)}
		wantError(t, s.UpdatePipeline(p), "marshal extensions")
	})
}

func TestAnUpdateToATakenPipelineIDIsADuplicate(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		a, b := fullPipeline(prefix+"a"), fullPipeline(prefix+"b")
		b.OrgID, b.WorkspaceID = a.OrgID, a.WorkspaceID
		for _, p := range []*models.Pipeline{a, b} {
			must(t, s.CreatePipeline(p))
			t.Cleanup(func() { _ = s.DeletePipeline(p.ID) })
		}
		b.PipelineID = a.PipelineID
		if err := s.UpdatePipeline(b); !errors.Is(err, ErrDuplicatePipelineID) {
			t.Errorf("update: %v", err)
		}
		if err := s.WithTx(func(tx *sql.Tx) error { return s.UpdatePipelineTx(tx, b) }); !errors.Is(err, ErrDuplicatePipelineID) {
			t.Errorf("update in a transaction: %v", err)
		}
		b.WorkspaceID = b.ID
		must(t, s.UpdatePipeline(b))
		if _, err := s.GetPipelineByPipelineIDInOrg(a.OrgID, a.PipelineID); !errors.Is(err, ErrAmbiguousPipelineID) {
			t.Errorf("two workspaces have it: %v", err)
		}
	})
}
