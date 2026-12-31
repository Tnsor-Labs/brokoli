package sodp

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// fullStore holds three keys of each run, whose ids are in the order in which
// the runs last changed. Runs in finished ended in that order, long ago.
func fullStore(t *testing.T, runs []string, finished ...string) *StateStore {
	t.Helper()
	s := NewStateStore()
	at := time.Now().Add(-time.Hour)
	for i, id := range runs {
		value := map[string]any{"status": "running"}
		if slices.Contains(finished, id) {
			value = map[string]any{"status": "success", "finished_at": at.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)}
		}
		s.Apply("runs."+id, value)
		s.Apply("runs."+id+".nodes.a", map[string]any{"status": "running"})
		s.Append("runs."+id+".logs", "started", 10)
		for key, entry := range s.entries {
			if strings.HasPrefix(key, "runs."+id) {
				entry.changed = at.Add(time.Duration(i) * time.Minute)
				s.entries[key] = entry
			}
		}
	}
	s.maxKeys = len(s.entries)
	return s
}

func (s *StateStore) runIDs() []string {
	ids := map[string]bool{}
	for key := range s.entries {
		if id, isRun := runOfKey(key); isRun {
			ids[id] = true
		}
	}
	return slices.Sorted(maps.Keys(ids))
}

func TestAFullStateMakesRoomForANewRun(t *testing.T) {
	for name, tc := range map[string]struct {
		finished []string
		want     []string
	}{
		"the run that finished first goes":       {[]string{"b", "c"}, []string{"a", "c", "d", "new"}},
		"or the one that is quiet the longest":   {nil, []string{"b", "c", "d", "new"}},
		"a finished run goes before a quiet one": {[]string{"d"}, []string{"a", "b", "c", "new"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := fullStore(t, []string{"a", "b", "c", "d"}, tc.finished...)
			if s.Apply("runs.new", map[string]any{"status": "running"}) == nil {
				t.Fatal("the new run was refused")
			}
			if got := s.runIDs(); !slices.Equal(got, tc.want) {
				t.Errorf("runs %v are left, want %v", got, tc.want)
			}
			if len(s.entries) != 10 || len(s.deltas) != 10 {
				t.Errorf("%d keys and the history of %d are left, want 10", len(s.entries), len(s.deltas))
			}
		})
	}
}

// The log of a run counts like any other key, and a run does not make room for
// itself by losing what it has.
func TestALogNeedsRoomToo(t *testing.T) {
	s := fullStore(t, []string{"a", "b"})
	delete(s.entries, "runs.a.logs")
	s.maxKeys--
	if s.Append("runs.a.logs", "hello", 10) == nil {
		t.Fatal("the log was refused")
	}
	if got := s.runIDs(); !slices.Equal(got, []string{"a"}) || len(s.entries) != 3 {
		t.Errorf("runs %v are left with %d keys", got, len(s.entries))
	}

	s.maxKeys = 3
	if s.Append("runs.a.more", "hello", 10) != nil || len(s.entries) != 3 {
		t.Errorf("a key was taken beyond the limit: %d keys", len(s.entries))
	}
}

// Room is made for many keys at once, since that goes through all of them.
func TestHowMuchRoomIsMade(t *testing.T) {
	for _, tc := range []struct {
		finished bool
		left     int
	}{{true, 900}, {false, 990}} {
		s := NewStateStore()
		s.maxKeys = 1000
		value := map[string]any{"status": "running"}
		if tc.finished {
			value = map[string]any{"status": "failed", "finished_at": time.Now().Format(time.RFC3339)}
		}
		for i := range s.maxKeys {
			s.Apply(fmt.Sprintf("runs.r%d", i), value)
		}
		s.Apply("runs.new", map[string]any{"status": "running"})
		if len(s.entries) != tc.left {
			t.Errorf("finished %t: %d keys are left, want %d", tc.finished, len(s.entries), tc.left)
		}
	}
}

func TestEvictionOfRunsThatNeverEnded(t *testing.T) {
	s := fullStore(t, []string{"lost", "quiet"})
	s.Apply("dashboard.default", map[string]any{"runs_running": 2})
	age := func(key string, by time.Duration) {
		entry := s.entries[key]
		entry.changed = time.Now().Add(-by)
		s.entries[key] = entry
	}
	for _, key := range []string{"runs.lost", "runs.lost.nodes.a", "runs.lost.logs", "runs.quiet", "runs.quiet.nodes.a", "dashboard.default"} {
		age(key, abandonedAfter+time.Minute)
	}
	age("runs.quiet.logs", abandonedAfter-time.Minute) // it said something since
	if n := s.EvictCompleted(time.Hour); n != 3 {
		t.Errorf("%d keys were evicted, want the 3 of the lost run", n)
	}
	if got := s.runIDs(); !slices.Equal(got, []string{"quiet"}) || s.entries["dashboard.default"].Value == nil {
		t.Errorf("runs %v are left", got)
	}
}

func TestTheHistoryOfADeletedKeyIsFreed(t *testing.T) {
	s := NewStateStore()
	s.Apply("cursor", 1)
	s.Apply("other", 1)
	s.Delete("cursor")
	s.EvictCompleted(time.Hour)
	if len(s.deltas) != 1 || s.deltas["other"] == nil {
		t.Errorf("the history of %d keys is left, want the one of other", len(s.deltas))
	}
}
