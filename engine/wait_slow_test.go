package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/store"
)

// slowServer answers "not yet" at once until it hangs, and then answers a
// request only when it is let go. asked counts those that hang.
type slowServer struct {
	*httptest.Server
	mu           sync.Mutex
	hangs, ready bool
	asked, most  int
	letGo        chan struct{}
}

func newSlowServer(t *testing.T) *slowServer {
	t.Helper()
	t.Cleanup(netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true}))
	s := &slowServer{letGo: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		hangs := s.hangs && r.URL.Path != "/ready"
		if hangs {
			s.asked++
			s.most = max(s.most, s.asked)
		}
		s.mu.Unlock()
		if hangs {
			select {
			case <-s.letGo:
			case <-r.Context().Done():
			}
			s.mu.Lock()
			s.asked--
			s.mu.Unlock()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.ready {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *slowServer) set(hangs, ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hangs, s.ready = hangs, ready
}

func (s *slowServer) inFlight() (now, most int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked, s.most
}

// waitingFor starts a run that waits for condition.
func waitingFor(t *testing.T, st *store.SQLiteStore, eng *Engine, dir, id string, condition map[string]any) *models.Run {
	t.Helper()
	mkWaitPipeline(t, st, dir, id, "", condition)
	run, err := eng.RunPipeline(id)
	if err != nil || run.Status != models.RunStatusWaiting {
		t.Fatalf("%s: %+v, %v", id, run, err)
	}
	return run
}

func soon(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not in 10 seconds: %s", what)
		}
	}
}

func hasStatus(t *testing.T, st store.Store, id string, want models.RunStatus) bool {
	t.Helper()
	run, err := st.GetRun(id)
	if err != nil {
		t.Fatal(err)
	}
	return run.Status == want
}

// A run that waits for a server that hangs holds up nobody else, is asked for
// once at a time, and is woken when its answer comes.
func TestAServerThatHangsHoldsUpNoOtherRun(t *testing.T) {
	st, eng, dir := waitTestEngine(t)
	srv := newSlowServer(t)
	asks := map[string]any{"condition": "http", "url": srv.URL, "poll_interval": "1ms"}
	var slow []*models.Run
	for i := range 3 {
		slow = append(slow, waitingFor(t, st, eng, dir, fmt.Sprint("slow", i), asks))
	}
	gate := filepath.Join(dir, "ready.flag")
	quick := waitingFor(t, st, eng, dir, "quick", map[string]any{"path": gate, "poll_interval": "1ms"})
	late := waitingFor(t, st, eng, dir, "late", map[string]any{"condition": "http", "url": srv.URL, "poll_interval": "1ms", "timeout": "1s"})
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	srv.set(true, false)

	sched := NewScheduler(eng, st, &fakeLeaderElector{leader: true})
	start := time.Now()
	sched.pollParkedWaits()
	soon(t, "the run whose file is there goes on", func() bool { return hasStatus(t, st, quick.ID, models.RunStatusSuccess) })
	soon(t, "the server is asked for each run", func() bool { now, _ := srv.inFlight(); return now == 4 })
	for range 5 {
		sched.pollParkedWaits()
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("the others were held up for %s", took)
	}
	soon(t, "a run that waited for too long fails while its server hangs", func() bool {
		sched.pollParkedWaits()
		return hasStatus(t, st, late.ID, models.RunStatusFailed)
	})
	if _, most := srv.inFlight(); most != 4 {
		t.Errorf("%d requests at once, for 4 runs", most)
	}

	srv.set(true, true)
	close(srv.letGo)
	for _, run := range slow {
		soon(t, "the run goes on once its server answers", func() bool { return hasStatus(t, st, run.ID, models.RunStatusSuccess) })
	}
}

// Stopping does not wait for the servers that are being asked.
func TestStoppingEndsTheChecks(t *testing.T) {
	st, eng, dir := waitTestEngine(t)
	srv := newSlowServer(t)
	run := waitingFor(t, st, eng, dir, "slow", map[string]any{"condition": "http", "url": srv.URL, "poll_interval": "1ms"})
	srv.set(true, false)
	sched := NewScheduler(eng, st, &fakeLeaderElector{leader: true})
	sched.pollParkedWaits()
	soon(t, "the server is asked", func() bool { now, _ := srv.inFlight(); return now == 1 })
	start := time.Now()
	sched.Stop()
	eng.bg.Wait()
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("stopping took %s", took)
	}
	if !hasStatus(t, st, run.ID, models.RunStatusWaiting) {
		t.Error("the run no longer waits")
	}
}

// When as many servers are asked as may be, the rest have their turn later.
func TestOnlySoManyServersAreAskedAtOnce(t *testing.T) {
	st, eng, dir := waitTestEngine(t)
	srv := newSlowServer(t)
	runs := map[string]*models.Run{}
	for i := range 5 {
		id := fmt.Sprint("slow", i)
		runs[id] = waitingFor(t, st, eng, dir, id, map[string]any{"condition": "http", "url": srv.URL, "poll_interval": "1h"})
		if err := st.BumpParkedWait(runs[id].ID, time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	srv.set(true, true)
	old := waitWatchInterval
	waitWatchInterval = time.Millisecond
	t.Cleanup(func() { waitWatchInterval = old })
	sched := NewScheduler(eng, st, &fakeLeaderElector{leader: true})
	sched.askSlots = make(chan struct{}, 2)
	for range 3 {
		sched.pollParkedWaits()
	}
	soon(t, "two are asked for", func() bool { now, _ := srv.inFlight(); return now == 2 })
	close(srv.letGo)
	soon(t, "all go on", func() bool {
		sched.pollParkedWaits()
		for _, run := range runs {
			if !hasStatus(t, st, run.ID, models.RunStatusSuccess) {
				return false
			}
		}
		return true
	})
	if _, most := srv.inFlight(); most != 2 {
		t.Errorf("%d requests at once, want 2", most)
	}
}

// A server that says "not yet" is asked again, once the interval is over.
func TestAServerIsAskedAgain(t *testing.T) {
	st, eng, dir := waitTestEngine(t)
	srv := newSlowServer(t)
	run := waitingFor(t, st, eng, dir, "asks", map[string]any{"condition": "http", "url": srv.URL, "poll_interval": "1h"})
	sched := NewScheduler(eng, st, &fakeLeaderElector{leader: true})
	due := func() int {
		waits, err := st.ListDueParkedWaits(time.Now().UTC(), 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(waits)
	}
	for range 2 {
		if err := st.BumpParkedWait(run.ID, time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		if due() != 1 {
			t.Fatal("the wait is not due")
		}
		sched.pollParkedWaits()
		eng.bg.Wait()
		if due() != 0 {
			t.Error("the wait is due before its interval is over")
		}
		if hasStatus(t, st, run.ID, models.RunStatusWaiting) {
			srv.set(false, true)
		}
	}
	if !hasStatus(t, st, run.ID, models.RunStatusSuccess) {
		t.Error("the run still waits, though its server is ready")
	}
}

// Of what several nodes or items wait for, one is enough. What is known here
// is looked at before anyone is asked, and an answer ends the other questions.
func TestOneOfSeveralWaits(t *testing.T) {
	srv := newSlowServer(t)
	srv.set(true, true)
	run := &models.Run{ID: "r"}
	hour := time.Now().Add(time.Hour)
	hangs := pendingWait{Condition: waitCondition{Type: "http", URL: srv.URL}, Until: hour}
	many := make([]pendingWait, 3*waitAsksOfARun)
	for i := range many {
		many[i] = hangs
	}
	group := pendingWait{Condition: waitCondition{Type: waitsForAny, Any: many}, Until: hour}
	bad := pendingWait{Condition: waitCondition{Type: "of an unknown type"}, Until: hour}
	st, _, _ := waitTestEngine(t)

	for _, c := range []struct {
		name  string
		waits []pendingWait
		asks  bool
	}{
		{"its time is over", append(many, pendingWait{Condition: hangs.Condition, Until: time.Now()}), false},
		{"the time has come", append(many, pendingWait{Condition: waitCondition{Type: waitsForTime, At: time.Now()}, Until: hour}), false},
		{"one server says so", append(append(many[:4:4], bad), pendingWait{Condition: waitCondition{Type: "http", URL: srv.URL + "/ready"}, Until: hour}), true},
	} {
		start := time.Now()
		met, err := waitConditionMet(t.Context(), st, run, waitCondition{Type: waitsForAny, Any: c.waits})
		if !met || err != nil || time.Since(start) > 5*time.Second {
			t.Errorf("%s: %v, %v, after %s", c.name, met, err, time.Since(start))
		}
		if _, most := srv.inFlight(); most > 0 && !c.asks {
			t.Errorf("%s: a server was asked", c.name)
		}
	}

	soon(t, "the questions are over", func() bool { now, _ := srv.inFlight(); return now == 0 })
	if !group.Condition.asksAServer() || bad.Condition.asksAServer() {
		t.Error("what asks a server is not known")
	}
	srv.set(true, false)
	answer := make(chan error)
	go func() {
		met, err := waitConditionMet(t.Context(), st, run, waitCondition{Type: waitsForAny, Any: append(slices.Clip(many), bad)})
		if met {
			err = fmt.Errorf("met, though nothing is ready")
		}
		answer <- err
	}()
	soon(t, "a few are asked for at once", func() bool { now, _ := srv.inFlight(); return now == waitAsksOfARun })
	close(srv.letGo)
	if err := <-answer; err == nil || err.Error() != `unknown wait condition "of an unknown type"` {
		t.Errorf("the problem of one of them: %v", err)
	}
	if _, most := srv.inFlight(); most != waitAsksOfARun {
		t.Errorf("%d requests at once, want %d", most, waitAsksOfARun)
	}
}

// A run that is to be cancelled goes on without an answer of its server.
func TestACancelledRunWaitsForNoServer(t *testing.T) {
	st, eng, dir := waitTestEngine(t)
	srv := newSlowServer(t)
	run := waitingFor(t, st, eng, dir, "slow", map[string]any{"condition": "http", "url": srv.URL, "poll_interval": "1ms"})
	srv.set(true, false)
	if ok, err := st.RequestRunCancel(run.ID); err != nil || !ok {
		t.Fatalf("%v, %v", ok, err)
	}
	NewScheduler(eng, st, &fakeLeaderElector{leader: true}).pollParkedWaits()
	eng.bg.Wait()
	if _, asked := srv.inFlight(); asked != 0 || !hasStatus(t, st, run.ID, models.RunStatusCancelled) {
		t.Errorf("the server was asked %d times, or the run is not cancelled", asked)
	}
}
