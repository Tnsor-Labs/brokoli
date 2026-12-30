package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A run that waits says at which node, for what and until when.
func TestARunSaysWhatItWaitsFor(t *testing.T) {
	withoutOrgResolver(t)
	s := newDepAPIStore(t)
	pipe := createOrgPipe(t, s, "a-pipe", "A Pipeline", "org-a", nil)
	router := chi.NewRouter()
	router.Get("/runs/{id}", NewRunHandler(s, nil).Get)

	now := time.Now().UTC().Truncate(time.Second)
	run := &models.Run{ID: "r1", PipelineID: pipe.ID, OrgID: "org-a", Status: models.RunStatusWaiting, StartedAt: &now}
	if err := s.CreateRun(run); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateParkedWait(&models.ParkedWait{
		RunID: "r1", PipelineID: pipe.ID, NodeID: "job", CreatedAt: now, NextPollAt: now, ExpiresAt: now.Add(time.Hour),
		Condition: `{"condition":"time","at":"2030-01-02T03:04:05Z","message":"job 7 is queued"}`,
	}); err != nil {
		t.Fatal(err)
	}
	get := func() (got struct{ Waits []models.RunWait }) {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, reqWithOrg("GET", "/runs/r1", nil, "org-a"))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	waits := get().Waits
	if len(waits) != 1 || waits[0].NodeID != "job" || waits[0].Message != "job 7 is queued" ||
		waits[0].NextLookAt == nil || waits[0].NextLookAt.Year() != 2030 || !waits[0].GivesUpAt.Equal(now.Add(time.Hour)) {
		t.Errorf("waits %+v", waits)
	}
	// What is left of a wait that is over does not count.
	run.Status = models.RunStatusSuccess
	if err := s.UpdateRun(run); err != nil {
		t.Fatal(err)
	}
	if waits := get().Waits; waits != nil {
		t.Errorf("a run that has ended waits for %+v", waits)
	}
}

// A run that waits for its turn names the run that is before it now, which is
// not the one it stood behind at first.
func TestARunThatWaitsForItsTurnNamesTheRunBeforeIt(t *testing.T) {
	withoutOrgResolver(t)
	s := newDepAPIStore(t)
	pipe := createOrgPipe(t, s, "a-pipe", "A Pipeline", "org-a", nil)
	router := chi.NewRouter()
	router.Get("/runs/{id}", NewRunHandler(s, nil).Get)
	now := time.Now().UTC().Truncate(time.Second)
	for _, r := range []*models.Run{
		{ID: "r1", PipelineID: pipe.ID, OrgID: "org-a", Status: models.RunStatusSuccess, StartedAt: &now, FinishedAt: &now},
		{ID: "r2", PipelineID: pipe.ID, OrgID: "org-a", Status: models.RunStatusRunning, StartedAt: &now},
		{ID: "r3", PipelineID: pipe.ID, OrgID: "org-a", Status: models.RunStatusWaiting, BlockedByRunID: "r1"},
	} {
		if err := s.CreateRun(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateParkedWait(&models.ParkedWait{RunID: "r3", PipelineID: pipe.ID, CreatedAt: now, NextPollAt: now,
		ExpiresAt: now.Add(time.Hour), Condition: `{"condition":"turn"}`}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, reqWithOrg("GET", "/runs/r3", nil, "org-a"))
	var got struct{ Waits []map[string]any }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Waits) != 1 || got.Waits[0]["condition"] != "turn" || got.Waits[0]["run_id"] != "r2" {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if end, there := got.Waits[0]["gives_up_at"]; there {
		t.Errorf("it gives up at %v", end)
	}
}

func TestASkippedRunIsNoBlockedRunForAgents(t *testing.T) {
	event := models.RunEvent{RunID: "r", EventType: models.RunEventCreated, Payload: models.RunEventPayload{Status: models.RunStatusBlocked}}
	if got := triggerEventOf(event); got != TriggerEventRunBlocked {
		t.Errorf("blocked by a dependency: %q", got)
	}
	event.Payload.BlockedByRunID = "r1"
	if got := triggerEventOf(event); got != "" {
		t.Errorf("skipped: %q", got)
	}
}
