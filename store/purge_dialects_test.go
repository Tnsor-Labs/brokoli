package store

import (
	"slices"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

func TestPurgingTheRunsOfAnOrganization(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		must(t, s.CreatePipeline(&models.Pipeline{ID: prefix + "p", Name: "p", OrgID: prefix + "org", CreatedAt: testTime, UpdatedAt: testTime}))
		t.Cleanup(func() { _ = s.DeletePipeline(prefix + "p") })
		for id, days := range map[string]int{"old": 31, "older": 90, "new": 29, "other": 31, "never": -1} {
			run := &models.Run{ID: prefix + id, PipelineID: prefix + "p", OrgID: prefix + "org", Status: models.RunStatusSuccess}
			if id == "other" {
				run.OrgID = prefix + "org2"
			}
			if days >= 0 {
				at := time.Now().AddDate(0, 0, -days)
				run.StartedAt = &at
			}
			must(t, s.CreateRun(run))
		}

		ids, err := s.ListRunIDsOlderThanByOrg(30, prefix+"org")
		must(t, err)
		if slices.Sort(ids); !slices.Equal(ids, []string{prefix + "old", prefix + "older"}) {
			t.Errorf("listed %v", ids)
		}
		all, err := s.ListRunIDsOlderThan(30)
		must(t, err)
		if !slices.Contains(all, prefix+"other") || slices.Contains(all, prefix+"new") || slices.Contains(all, prefix+"never") {
			t.Errorf("of all organizations: %v", all)
		}
		if n, err := s.PurgeRunsOlderThanByOrg(30, prefix+"org"); n != 2 || err != nil {
			t.Errorf("deleted %d, %v", n, err)
		}
		left, err := s.ListRunsByPipeline(prefix+"p", 10)
		must(t, err)
		if len(left) != 3 {
			t.Errorf("%d runs are left, want 3", len(left))
		}
	})
}
