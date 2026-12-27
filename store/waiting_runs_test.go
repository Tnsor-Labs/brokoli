package store

import (
	"cmp"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestCountWaitingRuns(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		// The Postgres database has the runs of other tests too.
		before, err := s.CountWaitingRuns()
		must(t, err)
		if prefix == "" && before != (WaitingRuns{}) {
			t.Errorf("an empty server has %+v", before)
		}

		add := func(pipeline, org, workspace string, statuses ...models.RunStatus) (first string) {
			t.Helper()
			id := prefix + pipeline
			must(t, s.CreatePipeline(&models.Pipeline{ID: id, Name: id, OrgID: org, WorkspaceID: workspace, CreatedAt: testTime, UpdatedAt: testTime}))
			t.Cleanup(func() { _ = s.DeletePipeline(id) })
			for _, status := range statuses {
				run := &models.Run{ID: common.NewID(), PipelineID: id, Status: status, OrgID: org}
				must(t, s.CreateRun(run))
				first = cmp.Or(first, run.ID)
			}
			return first
		}
		const pending = models.RunStatusPending
		many := make([]models.RunStatus, before.Most+2)
		for i := range many {
			many[i] = pending
		}
		start := time.Now().Add(-time.Millisecond)
		// Two workspaces of one organization are one tenant, and so are two
		// pipelines of one workspace.
		first := add("a1", prefix+"org", prefix+"w1", many...)
		add("a2", prefix+"org", prefix+"w2", pending)
		add("b1", "", prefix+"w3", pending)
		add("b2", "", prefix+"w3", pending)
		add("d", "", prefix+"w5", pending)
		add("c", "", prefix+"w4", models.RunStatusRunning, models.RunStatusSuccess, models.RunStatusWaiting)

		got, err := s.CountWaitingRuns()
		must(t, err)
		if got.Tenants != before.Tenants+3 || got.Most != before.Most+3 {
			t.Errorf("%+v after %+v, want three more tenants, and %d of one", got, before, before.Most+3)
		}
		if prefix == "" && (got.Oldest.Before(start) || !got.Oldest.Equal(acceptedAt(first))) {
			t.Errorf("the oldest is from %s, want that of %s, after %s", got.Oldest, first, start)
		}
	})
}

// Only an id that has a time tells one.
func TestWhenARunWasAccepted(t *testing.T) {
	if at := acceptedAt("01a2b7c6-21d9-7368-b3cb-5c193881ddb2"); at.UnixMilli() != 0x01a2b7c621d9 {
		t.Errorf("accepted at %s", at)
	}
	for _, id := range []string{"", "run-1", uuid.NewString()} {
		if at := acceptedAt(id); !at.IsZero() {
			t.Errorf("%q was accepted at %s", id, at)
		}
	}
}
