package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Only its record wakes a waiting run: while the run has not ended, nothing may
// take the record away without waking it.
func TestTheRecordOfAWaitingRunIsNotLost(t *testing.T) {
	type world struct {
		st    *store.SQLiteStore
		eng   *Engine
		run   *models.Run
		sched func(st store.Store, eng *Engine) *Scheduler
	}
	setStatus := func(t *testing.T, w *world, status models.RunStatus) {
		t.Helper()
		run, err := w.st.GetRun(w.run.ID)
		if err != nil {
			t.Fatal(err)
		}
		run.Status = status
		if err := w.st.UpdateRun(run); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		meanwhile func(t *testing.T, w *world)
		gone      bool // the record is not needed any more
	}{
		"the run is about to wait": {meanwhile: func(t *testing.T, w *world) {
			setStatus(t, w, models.RunStatusRunning)
			w.sched(w.st, w.eng).pollParkedWaits()
			setStatus(t, w, models.RunStatusWaiting)
		}},
		"the run cannot be read": {meanwhile: func(t *testing.T, w *world) {
			w.sched(unreadableRuns{w.st}, w.eng).pollParkedWaits()
		}},
		"the server stops": {meanwhile: func(t *testing.T, w *world) {
			if err := w.eng.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			w.sched(w.st, w.eng).pollParkedWaits()
			w.eng.bg.Wait()
			w.eng = drainEngineOnCleanup(t, NewEngine(w.st))
		}},
		"the run has ended": {gone: true, meanwhile: func(t *testing.T, w *world) {
			setStatus(t, w, models.RunStatusCancelled)
		}},
		"the run is deleted": {gone: true, meanwhile: func(t *testing.T, w *world) {
			if err := w.st.DeletePipeline("rec"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			st, eng, dir := waitTestEngine(t)
			gate := filepath.Join(dir, "ready.flag")
			mkWaitPipeline(t, st, dir, "rec", gate, map[string]any{"poll_interval": "1ms"})
			run, err := eng.RunPipeline("rec")
			if err != nil || run.Status != models.RunStatusWaiting {
				t.Fatalf("park failed: %v %v", run, err)
			}
			awaitNoActiveRuns(t, eng)
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			w := &world{st: st, eng: eng, run: run, sched: func(st store.Store, eng *Engine) *Scheduler {
				time.Sleep(5 * time.Millisecond) // the record is due
				return NewScheduler(eng, st, &fakeLeaderElector{leader: true})
			}}
			c.meanwhile(t, w)
			w.sched(st, w.eng).pollParkedWaits()
			w.eng.bg.Wait()

			if parked, err := st.GetParkedWait(run.ID); err != nil || parked != nil {
				t.Errorf("a record is left: %+v, %v", parked, err)
			}
			if c.gone {
				return
			}
			if got, err := st.GetRun(run.ID); err != nil || got.Status != models.RunStatusSuccess {
				t.Errorf("the run was not woken: %+v, %v", got, err)
			}
		})
	}
}

type unreadableRuns struct{ store.Store }

func (unreadableRuns) GetRun(string) (*models.Run, error) {
	return nil, errors.New("connection reset")
}
