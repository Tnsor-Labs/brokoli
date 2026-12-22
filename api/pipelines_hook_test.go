package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
)

// Every way a request makes a pipeline does the same afterwards: calls the
// hook once with the stored pipeline and the caller's request, saves a first
// version, audits it, and schedules it. Import and clone did none of these.
// A failing hook changes nothing for the caller.
func TestEveryNewPipelineIsFollowedUp(t *testing.T) {
	const body = `{"name":"made","schedule":"0 3 * * *","enabled":true,"edges":[],"nodes":[{"id":"src","type":"source_api","name":"src",
		"config":{"url":"/api/samples/data/employees.json","method":"GET"}}]}`
	for _, hookErr := range []error{nil, errors.New("could not record the owner")} {
		s := newWorkspaceAccessStore(t)
		orig := seedPipeline(t, s, "original", wsAlpha)
		orig.Schedule = "0 4 * * *"
		if err := s.UpdatePipeline(orig); err != nil {
			t.Fatal(err)
		}
		multiTenant(t, map[string][]string{"alice": {wsAlpha}})
		sched := engine.NewScheduler(engine.NewEngine(s), s, nil)
		h := NewPipelineHandler(s, sched)

		var got []*models.Pipeline
		PipelinePostCreateHook = func(p *models.Pipeline, r *http.Request) error {
			if getUserIDFromRequest(r) != "alice" {
				t.Errorf("the hook's request is %q's, want alice's", getUserIDFromRequest(r))
			}
			got = append(got, p)
			return hookErr
		}
		t.Cleanup(func() { PipelinePostCreateHook = nil })

		for name, handler := range map[string]http.HandlerFunc{"create": h.Create, "import": h.Import, "clone": h.Clone} {
			got = nil
			audit := installAuthzCapture(t)
			rec := httptest.NewRecorder()
			sent := body
			if name == "import" {
				sent = `{"pipeline_id":"imported",` + body[1:]
			}
			handler(rec, request(http.MethodPost, "/api/pipelines", "original", "alice", wsAlpha, []byte(sent)))
			if rec.Code != http.StatusCreated {
				t.Fatalf("%s (hook error %v): %d %s", name, hookErr, rec.Code, rec.Body.String())
			}
			if len(got) != 1 || got[0].ID == orig.ID {
				t.Fatalf("%s: the hook got %d pipelines, want the new one", name, len(got))
			}
			id := got[0].ID
			if stored, err := s.GetPipeline(id); err != nil || stored.WorkspaceID != wsAlpha {
				t.Errorf("%s: the hook's pipeline is not the stored one: %v", name, err)
			}
			if versions, err := s.ListPipelineVersions(id); err != nil || len(versions) != 1 {
				t.Errorf("%s: %d versions (%v), want the first", name, len(versions), err)
			}
			if len(audit.entries) != 1 || audit.entries[0].Action != "create" || audit.entries[0].ResourceID != id {
				t.Errorf("%s: audited %+v, want its creation", name, audit.entries)
			}
			if !scheduled(sched, id) {
				t.Errorf("%s: not scheduled", name)
			}
		}
	}
}

// A draft with a schedule is not registered until it is published.
func TestADraftIsNotScheduled(t *testing.T) {
	s := newWorkspaceAccessStore(t)
	sched := engine.NewScheduler(engine.NewEngine(s), s, nil)
	h := NewPipelineHandler(s, sched)
	for _, draft := range []bool{true, false} {
		p := &models.Pipeline{ID: "p", Name: "p", Schedule: "0 3 * * *", Enabled: true, Draft: draft}
		h.syncSchedule(p)
		if scheduled(sched, "p") == draft {
			t.Errorf("draft %v: scheduled %v", draft, draft)
		}
	}
}

func scheduled(s *engine.Scheduler, id string) bool {
	for _, info := range s.Status() {
		if info.PipelineID == id {
			return true
		}
	}
	return false
}
