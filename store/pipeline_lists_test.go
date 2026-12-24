package store

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// An outline says what a full read of the same pipeline says, on both
// databases, and also for a pipeline saved without nodes, tags or edges.
func TestPipelineOutlinesMatchTheFullPipelines(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		org, ws, now := "org-"+prefix, "ws-"+prefix, time.Now().UTC().Truncate(time.Microsecond)
		add := func(p models.Pipeline) {
			t.Helper()
			p.ID = prefix + p.ID
			if err := s.CreatePipeline(&p); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.DeletePipeline(p.ID) })
		}
		add(models.Pipeline{
			ID: "full", PipelineID: "orders", OrgID: org, WorkspaceID: ws, Name: "Orders", Description: "Loads orders", Source: "git",
			Nodes:   []models.Node{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}, {ID: "c", Name: "C"}},
			Edges:   []models.Edge{{From: "a", To: "b"}, {From: "b", To: "c"}},
			Tags:    []string{"team-a"},
			Enabled: true, Draft: true, Catchup: true, DependsOn: []string{"up"},
			Schedule: "0 5 * * *", ScheduleTimezone: "Africa/Maputo", SLADeadline: "07:00", SLATimezone: "UTC",
			WebhookToken: "whk", CreatedAt: now.Add(-time.Hour), UpdatedAt: now,
		})
		add(models.Pipeline{ID: "bare", OrgID: org, WorkspaceID: ws, Name: "Bare", CreatedAt: now, UpdatedAt: now})
		add(models.Pipeline{ID: "elsewhere", OrgID: org, WorkspaceID: ws + "2", Name: "Elsewhere", CreatedAt: now, UpdatedAt: now})
		add(models.Pipeline{ID: "stranger", OrgID: org + "2", WorkspaceID: ws, Name: "Stranger", CreatedAt: now.Add(time.Hour), UpdatedAt: now})

		names := func(got []PipelineOutline) string {
			var out []string
			for _, o := range got {
				out = append(out, o.Name)
			}
			return strings.Join(out, " ")
		}
		got, err := s.ListPipelineOutlinesIn(org, ws)
		if err != nil {
			t.Fatal(err)
		}
		if names(got) != "Bare Orders" {
			t.Fatalf("the workspace lists %q, want its own two pipelines, newest first", names(got))
		}
		for _, o := range got {
			p, err := s.GetPipeline(o.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := OutlineOf(*p)
			// Nil and empty are the same to every reader.
			if len(o.Tags)+len(want.Tags) == 0 {
				o.Tags, want.Tags = nil, nil
			}
			if len(o.DependsOn)+len(want.DependsOn) == 0 {
				o.DependsOn, want.DependsOn = nil, nil
			}
			if !o.CreatedAt.Equal(want.CreatedAt) || !o.UpdatedAt.Equal(want.UpdatedAt) {
				t.Errorf("%s: times %v and %v, want %v and %v", o.Name, o.CreatedAt, o.UpdatedAt, want.CreatedAt, want.UpdatedAt)
			}
			o.CreatedAt, o.UpdatedAt, want.CreatedAt, want.UpdatedAt = now, now, now, now
			if !reflect.DeepEqual(o, want) {
				t.Errorf("outline %+v\nwant    %+v", o, want)
			}
		}
		if got[1].NodeCount != 3 || got[1].EdgeCount != 2 || !got[1].Catchup {
			t.Errorf("outline of Orders: %+v, want 3 nodes, 2 edges and catch-up", got[1])
		}

		if got, err = s.ListPipelineOutlinesIn("", ws); err != nil || names(got) != "Stranger Bare Orders" {
			t.Errorf("without an organization the workspace lists %q (%v), want every pipeline in it", names(got), err)
		}
		all, err := s.ListPipelineOutlines()
		if err != nil {
			t.Fatal(err)
		}
		mine := 0
		for _, o := range all {
			if strings.HasPrefix(o.OrgID, org) {
				mine++
			}
		}
		if mine != 4 {
			t.Errorf("the whole list has %d of the test's pipelines, want 4", mine)
		}
	})
}

// Each keyset walk returns every pipeline once, and says when it is over.
func TestPipelineCursorsWalkEveryPipelineOnce(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		org, ws := "org-"+prefix, "ws-"+prefix
		for i := range 6 {
			id := fmt.Sprintf("%sp%d", prefix, i)
			if err := s.CreatePipeline(&models.Pipeline{ID: id, OrgID: org, WorkspaceID: fmt.Sprintf("%s%d", ws, i%2), Name: id}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.DeletePipeline(id) })
		}
		walk := func(next func(after string) ([]models.Pipeline, bool, error)) string {
			t.Helper()
			var seen []string
			for after, more := "", true; more; {
				page, hasNext, err := next(after)
				if err != nil {
					t.Fatal(err)
				}
				if len(page) == 0 || len(seen) > 6 {
					t.Fatalf("a page of %d after %v", len(page), seen)
				}
				for _, p := range page {
					seen = append(seen, strings.TrimPrefix(p.ID, prefix))
				}
				after, more = page[len(page)-1].ID, hasNext
			}
			return strings.Join(seen, " ")
		}
		for _, limit := range []int{1, 2, 3, 4, 6, 10} {
			if got := walk(func(after string) ([]models.Pipeline, bool, error) {
				return s.ListPipelinesByOrgCursor(org, after, limit)
			}); got != "p5 p4 p3 p2 p1 p0" {
				t.Errorf("organization, %d a page: %q", limit, got)
			}
			if got := walk(func(after string) ([]models.Pipeline, bool, error) {
				return s.ListPipelinesByOrgAndWorkspaceCursor(org, ws+"1", after, limit)
			}); got != "p5 p3 p1" {
				t.Errorf("workspace, %d a page: %q", limit, got)
			}
		}
	})
}
