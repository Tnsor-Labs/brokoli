package api

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/store"
)

type countingStore struct {
	store.Store
	counts map[string]int
	err    error
	calls  int

	waiting    store.WaitingRuns
	waitingErr error
}

func (c *countingStore) CountWaitingRuns() (store.WaitingRuns, error) { return c.waiting, c.waitingErr }

func (c *countingStore) CountRunsByStatus() (map[string]int, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	return c.counts, nil
}

func resetFiguresCache() {
	figuresCache.Lock()
	figuresCache.at, figuresCache.storeFigures = time.Time{}, storeFigures{}
	figuresCache.Unlock()
}

// Run totals must describe the deployment, not whichever process
// answered the scrape: runs execute on workers, so the API's in-process
// counters are always zero and a worker's vanish with the pod.
func TestFleetRunCountsComeFromTheStore(t *testing.T) {
	resetFiguresCache()
	s := &countingStore{counts: map[string]int{"success": 12, "failed": 3}}

	got := cachedFigures(s).runs
	if got["success"] != 12 || got["failed"] != 3 {
		t.Fatalf("unexpected counts: %v", got)
	}
}

// A burst of scrapes costs one query.
func TestRunCountsAreCachedBetweenScrapes(t *testing.T) {
	resetFiguresCache()
	s := &countingStore{counts: map[string]int{"success": 1}}

	for range 5 {
		cachedFigures(s)
	}
	if s.calls != 1 {
		t.Fatalf("expected 1 query for 5 scrapes, got %d", s.calls)
	}
}

// The cache expires, so the numbers track reality.
func TestRunCountsRefreshAfterTTL(t *testing.T) {
	resetFiguresCache()
	prev := figuresCacheTTL
	figuresCacheTTL = 10 * time.Millisecond
	defer func() { figuresCacheTTL = prev }()

	s := &countingStore{counts: map[string]int{"success": 1}}
	cachedFigures(s)
	time.Sleep(20 * time.Millisecond)
	cachedFigures(s)

	if s.calls != 2 {
		t.Fatalf("expected a refresh after the TTL, got %d queries", s.calls)
	}
}

// A database blip serves the last known numbers rather than reporting
// an idle fleet.
func TestRunCountsSurviveAQueryError(t *testing.T) {
	resetFiguresCache()
	prev := figuresCacheTTL
	figuresCacheTTL = 10 * time.Millisecond
	defer func() { figuresCacheTTL = prev }()

	s := &countingStore{counts: map[string]int{"success": 7}}
	cachedFigures(s)

	s.err = errors.New("database unavailable")
	time.Sleep(20 * time.Millisecond)
	got := cachedFigures(s).runs

	if got["success"] != 7 {
		t.Fatalf("expected the last known counts, got %v", got)
	}
}

// With nothing cached and a failing store, the scrape still succeeds.
func TestRunCountsEmptyWhenNothingKnown(t *testing.T) {
	resetFiguresCache()
	s := &countingStore{err: errors.New("down")}
	if got := cachedFigures(s).runs; len(got) != 0 {
		t.Fatalf("expected empty counts, got %v", got)
	}
}

// The exposition format is what Prometheus expects.
func TestRunStatusMetricIsLabelled(t *testing.T) {
	line := ""
	for status, count := range map[string]int{"success": 4} {
		line = strings.TrimSpace(sprintfRunStatus(status, count))
	}
	if line != `brokoli_runs_by_status{status="success"} 4` {
		t.Fatalf("unexpected exposition line: %q", line)
	}
}

// The counts and the waiting runs are read together, so one that cannot be
// read leaves both as they were.
func TestAFailedReadLeavesTheFiguresAsTheyWere(t *testing.T) {
	resetFiguresCache()
	prev := figuresCacheTTL
	figuresCacheTTL = 0
	defer func() { figuresCacheTTL = prev }()

	s := &countingStore{counts: map[string]int{"pending": 5}, waiting: store.WaitingRuns{Tenants: 2, Most: 4}}
	cachedFigures(s)
	s.counts, s.waiting, s.waitingErr = map[string]int{"pending": 0}, store.WaitingRuns{}, errors.New("down")
	if got := cachedFigures(s); got.runs["pending"] != 5 || got.waiting.Tenants != 2 || got.waiting.Most != 4 {
		t.Errorf("after a failed read: %+v", got)
	}
}

func TestTheMetricsOfWaitingRuns(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		waiting store.WaitingRuns
		want    string
	}{
		"none":           {store.WaitingRuns{}, "0 0 0"},
		"some":           {store.WaitingRuns{Tenants: 3, Most: 90, Oldest: now.Add(-95 * time.Second)}, "3 90 95"},
		"a clock behind": {store.WaitingRuns{Tenants: 1, Most: 1, Oldest: now.Add(time.Minute)}, "1 1 0"},
	} {
		var out strings.Builder
		writeWaitingRuns(&out, c.waiting, now)
		var values []string
		for line := range strings.Lines(out.String()) {
			if !strings.HasPrefix(line, "#") {
				values = append(values, strings.Fields(line)[1])
			}
		}
		if got := strings.Join(values, " "); got != c.want {
			t.Errorf("%s: %s, want %s\n%s", name, got, c.want, out.String())
		}
	}
}
