package engine

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// dependsOn is a pipeline that runs whenever upstream finishes.
func (b *watchBed) dependsOn(id, upstream string) *models.Pipeline {
	p := b.copier(id, b.scratch, b.scratch+"."+id)
	p.DependencyRules = []models.DependencyRule{{PipelineID: upstream, Mode: models.DepModeTrigger, State: models.DepStateCompleted}}
	return p
}

func (b *watchBed) runs(id string) []models.Run {
	b.t.Helper()
	runs, err := b.s.ListRunsByPipeline(id, 100)
	if err != nil {
		b.t.Fatal(err)
	}
	return runs
}

// A worker may report the end of a run more than once, and to more than one
// server at a time.
func TestARunReportedTwiceStartsItsDependentsOnce(t *testing.T) {
	for name, set := range map[string]func(b *watchBed){
		"in process": func(*watchBed) {},
		"on the queue": func(b *watchBed) {
			b.e.JobQueue, b.e.AppliesForWorkers = &recordingJobQueue{}, true
		},
		"by the host": func(b *watchBed) {
			b.e.StartRun = func(id string, opts RunOptions) error {
				return b.s.CreateRun(&models.Run{ID: opts.RunID, PipelineID: id, Status: models.RunStatusPending, TriggeredBy: opts.TriggeredBy})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newWatchBed(t)
			b.add(b.copier("writer", b.scratch, b.watched))
			b.add(b.dependsOn("after", "writer"))
			set(b)
			report := func(id string) {
				var reports sync.WaitGroup
				for range 4 {
					reports.Go(func() {
						b.e.StartDependents(&models.Run{ID: id, PipelineID: "writer", Status: models.RunStatusSuccess})
					})
				}
				reports.Wait()
				b.e.bg.Wait()
			}
			first := common.NewID()
			report(first)
			report(first)
			for _, id := range []string{"after", "gen"} {
				runs := b.runs(id)
				if len(runs) != 1 {
					t.Fatalf("%s ran %d times, want 1", id, len(runs))
				}
				if by, err := b.s.GetRun(runs[0].ID); err != nil || runs[0].ID != dependentRunID(first, id) || by.Status == models.RunStatusFailed {
					t.Errorf("%s: %+v, %v", id, by, err)
				}
			}
			report(common.NewID())
			if n := len(b.runs("after")); n != 2 {
				t.Errorf("after another run it ran %d times, want 2", n)
			}
		})
	}
}

// Dependents go where every other run of the server goes.
func TestDependentsGoOnTheQueue(t *testing.T) {
	b := newWatchBed(t)
	b.add(b.copier("writer", b.scratch, b.watched))
	b.add(b.dependsOn("after", "writer"))
	queue := &recordingJobQueue{}
	b.e.JobQueue, b.e.AppliesForWorkers = queue, true
	b.e.StartDependents(&models.Run{ID: common.NewID(), PipelineID: "writer", Status: models.RunStatusSuccess})
	b.e.bg.Wait()
	queued := map[string]bool{}
	for _, job := range queue.jobs {
		queued[job.PipelineID] = true
	}
	if len(queue.jobs) != 2 || !queued["after"] || !queued["gen"] {
		t.Errorf("queued %+v, want after and gen", queue.jobs)
	}
}

// A generator on the queue has not read its input yet.
func TestAQueuedGeneratorAnswersForLaterWrites(t *testing.T) {
	b := newWatchBed(t)
	b.add(b.copier("writer", b.scratch, b.watched))
	b.e.JobQueue, b.e.AppliesForWorkers = &recordingJobQueue{}, true
	wrote := func() int {
		b.e.StartDependents(&models.Run{ID: common.NewID(), PipelineID: "writer", Status: models.RunStatusSuccess})
		b.e.bg.Wait()
		return len(b.runs("gen"))
	}
	wrote()
	if n := wrote(); n != 1 {
		t.Fatalf("queued %d runs, want 1", n)
	}
	started := time.Now().UTC()
	if ok, err := b.s.ClaimPendingRun(b.runs("gen")[0].ID, "gen", started, "trace"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if n := wrote(); n != 2 {
		t.Errorf("after the first began there are %d runs, want 2", n)
	}
}

func TestAHostPlacesDependentsItself(t *testing.T) {
	b := newWatchBed(t)
	b.add(b.copier("writer", b.scratch, b.watched))
	b.add(b.dependsOn("after", "writer"))
	queue := &recordingJobQueue{}
	b.e.JobQueue, b.e.AppliesForWorkers = queue, true
	var asked atomic.Int32
	b.e.StartRun = func(id string, opts RunOptions) error {
		asked.Add(1)
		return b.s.CreateRun(&models.Run{ID: opts.RunID, PipelineID: id, Status: models.RunStatusRunning})
	}
	finished := &models.Run{ID: common.NewID(), PipelineID: "writer", Status: models.RunStatusSuccess}
	for range 2 {
		b.e.StartDependents(finished)
		b.e.bg.Wait()
	}
	if n := asked.Load(); n != 2 || len(queue.jobs) != 0 {
		t.Errorf("asked the host %d times, want once for each of 2; %d on the queue", n, len(queue.jobs))
	}
}

func TestABlockedRunStartsNothing(t *testing.T) {
	b := newWatchBed(t)
	b.add(b.copier("writer", b.scratch, b.watched))
	b.add(b.dependsOn("after", "writer"))
	b.e.StartDependents(&models.Run{ID: common.NewID(), PipelineID: "writer", Status: models.RunStatusBlocked})
	b.e.bg.Wait()
	if n := len(b.runs("after")); n != 0 {
		t.Errorf("started %d runs", n)
	}
}

func TestAWorkersEngineLeavesDependentsToItsServer(t *testing.T) {
	b := newWatchBed(t)
	b.add(b.copier("writer", b.scratch, b.watched))
	b.add(b.dependsOn("after", "writer"))
	b.e.NoFanOut = true
	if n := b.ran("writer", "after") + len(b.runs("gen")); n != 0 {
		t.Errorf("started %d runs", n)
	}
}

func TestDependentRunID(t *testing.T) {
	up := common.NewID()
	id := dependentRunID(up, "p")
	if id != dependentRunID(up, "p") {
		t.Error("not the same for the same run")
	}
	if id == dependentRunID(up, "q") || id == dependentRunID(common.NewID(), "p") {
		t.Error("the same for another run or pipeline")
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.Version() != 7 || parsed.Variant() != uuid.RFC4122 {
		t.Errorf("%s is not a version 7 UUID: %v", id, err)
	}
	if id[:13] != up[:13] {
		t.Errorf("%s does not sort beside %s", id, up)
	}
	if _, err := uuid.Parse(dependentRunID("run-1", "p")); err != nil {
		t.Error(err)
	}
}

// A paused pipeline waits for somebody to enable it, unless its dependency
// says otherwise.
func TestAPausedDependentIsStartedOnlyIfItsRuleSaysSo(t *testing.T) {
	b := newWatchBed(t)
	b.add(b.copier("writer", b.scratch, b.watched))
	for id, set := range map[string]func(p *models.Pipeline){
		"active":      func(*models.Pipeline) {},
		"paused":      func(p *models.Pipeline) { p.Enabled = false },
		"when-paused": func(p *models.Pipeline) { p.Enabled, p.DependencyRules[0].WhenPaused = false, true },
	} {
		p := b.dependsOn(id, "writer")
		set(p)
		b.add(p)
	}
	b.e.StartDependents(&models.Run{ID: common.NewID(), PipelineID: "writer", Status: models.RunStatusSuccess})
	b.e.bg.Wait()
	for id, want := range map[string]int{"active": 1, "paused": 0, "when-paused": 1} {
		if n := len(b.runs(id)); n != want {
			t.Errorf("%s ran %d times, want %d", id, n, want)
		}
	}
}
