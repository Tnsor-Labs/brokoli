package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// statusProbeStore records how Status reads the last runs: per pipeline,
// and whether the scheduler's lock was held at the time.
type statusProbeStore struct {
	store.Store
	sched       *Scheduler
	perPipeline int
	lockHeld    bool
}

func (s *statusProbeStore) ListRunsByPipeline(id string, limit int) ([]models.Run, error) {
	s.perPipeline++
	return s.Store.ListRunsByPipeline(id, limit)
}

func (s *statusProbeStore) GetLatestRunsByPipelineIDs(ids []string) (map[string]*models.Run, error) {
	if s.sched.mu.TryLock() {
		s.sched.mu.Unlock()
	} else {
		s.lockHeld = true
	}
	return s.Store.GetLatestRunsByPipelineIDs(ids)
}

// Status read each schedule's last run with its own query while holding
// the lock a firing schedule needs, so a long list held every schedule up.
// It now reads them in one query, after releasing the lock.
func TestSchedulerStatusReadsLastRunsOnceOutsideTheLock(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "sched.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	probe := &statusProbeStore{Store: st}
	sched := NewScheduler(drainEngineOnCleanup(t, NewEngine(st)), probe, &fakeLeaderElector{leader: true})
	probe.sched = sched

	now := time.Now().UTC()
	for _, id := range []string{"a", "b", "c"} {
		if err := st.CreatePipeline(&models.Pipeline{ID: id, Name: id, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := sched.Register(id, id, "0 * * * *", ""); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	if err := st.CreateRun(&models.Run{ID: common.NewID(), PipelineID: "b", Status: models.RunStatusSuccess, StartedAt: &started}); err != nil {
		t.Fatal(err)
	}

	infos := sched.Status()
	if probe.perPipeline != 0 {
		t.Errorf("Status made %d per-pipeline queries, want 0", probe.perPipeline)
	}
	if probe.lockHeld {
		t.Error("Status queried the store while holding the scheduler lock")
	}
	if len(infos) != 3 {
		t.Fatalf("%d schedules, want 3", len(infos))
	}
	for _, info := range infos {
		want := ""
		if info.PipelineID == "b" {
			want = "2026-10-29T08:00:00Z"
		}
		if info.LastRun != want {
			t.Errorf("%s: LastRun = %q, want %q", info.PipelineID, info.LastRun, want)
		}
	}
}

func TestUpcomingIsTheSchedulesThatFireNext(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "sched.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sched := NewScheduler(drainEngineOnCleanup(t, NewEngine(st)), st, &fakeLeaderElector{leader: true})
	// In ten hours, in one, in five; "never" is a day that no year has.
	now := time.Now().UTC()
	in := func(hours int) string {
		at := now.Add(time.Duration(hours) * time.Hour)
		return fmt.Sprintf("%d %d * * *", at.Minute(), at.Hour())
	}
	for id, schedule := range map[string]string{"late": in(10), "soon": in(1), "later": in(5), "theirs": in(2), "never": "0 0 30 2 *"} {
		if err := sched.Register(id, id, schedule, "UTC"); err != nil {
			t.Fatal(err)
		}
	}
	sched.cron.Start() // sets when each fires next
	t.Cleanup(sched.Stop)
	mine := func(id string) bool { return id != "theirs" }
	for limit, want := range map[int]string{0: "soon later late never", 2: "soon later", 9: "soon later late never"} {
		var got []string
		for _, info := range sched.Upcoming(limit, mine) {
			got = append(got, info.PipelineID)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("the next %d are %q, want %q", limit, got, want)
		}
	}
	if none := sched.Upcoming(0, func(string) bool { return false }); none == nil || len(none) != 0 {
		t.Errorf("none wanted: %v, want an empty list", none)
	}
}
