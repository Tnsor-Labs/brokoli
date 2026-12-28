package sodp

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// A page takes any change of the snapshot as the sign to fetch what it shows,
// so a step that starts or ends changes it, and nothing in it but the time.
func TestAStepMovesOnlyTheTimeOfTheSnapshot(t *testing.T) {
	srv := NewServer()
	srv.PipelineWorkspace = func(string) string { return "w" }
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	send := func(kind string, after time.Duration) {
		bridgeEvent(srv, BridgeEvent{Type: kind, RunID: "r", NodeID: "n", PipelineID: "p", OrgID: "o", Timestamp: now.Add(after)})
	}
	keys := []string{"dashboard.o", "dashboard.o.w"}

	// The run started on another replica: its first sign here is a step.
	send("node.started", 0)
	for _, key := range keys {
		if v, _ := srv.State.Get(key); v == nil || v.(map[string]any)["runs_running"] != 0 {
			t.Errorf("%s after a step of an unknown run: %v", key, v)
		}
	}

	send("run.started", time.Second)
	for i, kind := range []string{"node.started", "node.completed", "node.failed"} {
		after := time.Duration(i+2) * time.Second
		want, versions := map[string]map[string]any{}, map[string]uint64{}
		for _, key := range keys {
			old, version := srv.State.Get(key)
			want[key], versions[key] = maps.Clone(old.(map[string]any)), version
			want[key]["updated_at"] = now.Add(after).Format(time.RFC3339)
		}
		send(kind, after)
		for _, key := range keys {
			got, version := srv.State.Get(key)
			if !reflect.DeepEqual(got, want[key]) || got.(map[string]any)["runs_running"] != 1 {
				t.Errorf("%s: %s is %v, want %v", kind, key, got, want[key])
			}
			if changes := srv.State.DeltasSince(key, versions[key]); version == versions[key] || len(changes) != 1 || len(changes[0].Ops) != 1 {
				t.Errorf("%s: those who watch %s are told %v", kind, key, changes)
			}
		}
	}
	send("run.completed", time.Minute)
	for _, key := range keys {
		if v, _ := srv.State.Get(key); v.(map[string]any)["runs_running"] != 0 || v.(map[string]any)["runs_24h_success"] != 1 {
			t.Errorf("%s after the run: %v", key, v)
		}
	}
}

// Runs that start in one second, and pipelines that fail as often as each other,
// have one order: without it every event sent changes that were none.
func TestTheSnapshotHasOneOrder(t *testing.T) {
	srv := NewServer()
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	for i := range 20 {
		srv.State.Apply(fmt.Sprintf("runs.r%02d", i), map[string]any{"status": []string{"failed", "running"}[i%2],
			"pipeline_id": fmt.Sprintf("p%02d", i), "pipeline_name": "x", "started_at": now.Format(time.RFC3339)})
	}
	for range 5 {
		recomputeDashboard(srv, "", "", now)
		got := dashboardSnapshot(t, srv, "")
		var recent, failing []any
		for _, r := range got["recent_runs"].([]map[string]any) {
			recent = append(recent, r["run_id"])
		}
		for _, p := range got["top_failing"].([]map[string]any) {
			failing = append(failing, p["pipeline_id"])
		}
		if len(recent) != maxRecentRuns || recent[0] != "r00" || recent[11] != "r11" ||
			!reflect.DeepEqual(failing, []any{"p00", "p02", "p04", "p06", "p08"}) || !slices.IsSorted(got["running_run_ids"].([]string)) {
			t.Fatalf("recent %v, failing %v, running %v", recent, failing, got["running_run_ids"])
		}
	}
}

// A pipeline that was renamed is listed under the name it has now.
func TestAFailingPipelineHasTheNameOfItsNewestRun(t *testing.T) {
	for _, reversed := range []bool{false, true} {
		runs := []liveRun{{PipelineID: "p", PipelineName: "new", Status: "failed"}, {PipelineID: "p", PipelineName: "old", Status: "failed"}, {PipelineID: "p", Status: "failed"}}
		want := "new"
		if reversed {
			slices.Reverse(runs)
			want = "old"
		}
		if got := topFailing(runs); len(got) != 1 || got[0]["name"] != want || got[0]["fail_count"] != 3 {
			t.Errorf("%v, want the name %s", got, want)
		}
	}
}

// Of the runs that ended long ago nothing stays, and of the others everything,
// also when their names begin alike.
func TestEvictionTakesWholeRuns(t *testing.T) {
	s := NewStateStore()
	ended := func(ago time.Duration) map[string]any {
		return map[string]any{"status": "success", "finished_at": time.Now().Add(-ago).Format(time.RFC3339)}
	}
	for id, value := range map[string]any{"a": ended(time.Hour), "ab": ended(time.Second), "b": map[string]any{"status": "running", "finished_at": ended(time.Hour)["finished_at"]}, "c": ended(time.Hour)} {
		s.Apply("runs."+id, value)
		s.Apply("runs."+id+".nodes.n", "x")
		s.Append("runs."+id+".logs", "x", 5)
	}
	s.Apply("runs.a2.nodes.n", "its run was never seen")
	s.Apply("dashboard.a", "x")
	if n := s.EvictCompleted(time.Minute); n != 6 {
		t.Errorf("%d keys evicted, want the 6 of a and c", n)
	}
	want := []string{"dashboard.a", "runs.a2.nodes.n", "runs.ab", "runs.ab.logs", "runs.ab.nodes.n", "runs.b", "runs.b.logs", "runs.b.nodes.n"}
	if got := slices.Sorted(maps.Keys(s.entries)); !slices.Equal(got, want) {
		t.Errorf("left are %v, want %v", got, want)
	}
	if got := slices.Sorted(maps.Keys(s.deltas)); !slices.Equal(got, want) {
		t.Errorf("the changes left are of %v, want %v", got, want)
	}
}

// Most keys change two or three times, so a log has no room for many changes
// before there are many.
func TestARingLogGrowsToItsSize(t *testing.T) {
	r := newRingLog(1000)
	for v := range uint64(2500) {
		r.push(DeltaEntry{Version: v + 1})
		if have := uint64(cap(r.buf)); have > 3*(v+1) {
			t.Fatalf("room for %d changes after %d", have, v+1)
		}
		var first, last, n uint64
		r.scan(func(d DeltaEntry) bool {
			if n == 0 {
				first = d.Version
			}
			last = d.Version
			n++
			return true
		})
		if want := min(v+1, 1000); n != want || last != v+1 || first != v+2-want || r.oldestVersion() != first {
			t.Fatalf("after %d changes the log has %d, from %d to %d, and says %d", v+1, n, first, last, r.oldestVersion())
		}
	}
}

func TestTheFiguresOfTheSnapshot(t *testing.T) {
	now := time.Date(2026, 3, 9, 6, 0, 0, 0, time.UTC)
	srv := NewServer()
	for id, r := range map[string]struct {
		org, workspace, status, pipeline string
		hoursAgo                         int
	}{
		"a": {"o", "w", "running", "p1", 0},
		"b": {"o", "w", "success", "p1", 1},
		"c": {"o", "w", "failed", "p1", 7},           // yesterday
		"d": {"o", "v", "failed", "p2", 23},          // yesterday
		"e": {"o", "v", "completed", "p2", 25},       // yesterday, and more than a day ago
		"f": {"o", "", "failed", "p2", 6 + 24*3 + 1}, // four days ago
		"g": {"o", "w", "cancelled", "p1", 2},
		"h": {"o", "w", "failed", "p3", 24 * 8},
		"i": {"other", "w", "failed", "p4", 1},
		"j": {"", "", "running", "p5", 1},
	} {
		srv.State.Apply("runs."+id, map[string]any{"org_id": r.org, "workspace_id": r.workspace, "status": r.status, "pipeline_id": r.pipeline,
			"started_at": now.Add(-time.Duration(r.hoursAgo) * time.Hour).Format(time.RFC3339)})
	}
	for _, c := range []struct {
		org, workspace, recent, failing, trend string
		figures                                [7]int // today, yesterday, running, then of 24 hours: all, success, failed, rate
	}{
		{"o", "", "abgcdefh", "p2 p1 p3", "03 0/0/0 04 0/0/0 05 0/1/1 06 0/0/0 07 0/0/0 08 1/2/3 09 1/0/3", [7]int{3, 3, 1, 5, 1, 2, 20}},
		{"o", "w", "abgch", "p1 p3", "03 0/0/0 04 0/0/0 05 0/0/0 06 0/0/0 07 0/0/0 08 0/1/1 09 1/0/3", [7]int{3, 1, 1, 4, 1, 1, 25}},
		{"other", "", "i", "p4", "03 0/0/0 04 0/0/0 05 0/0/0 06 0/0/0 07 0/0/0 08 0/0/0 09 0/1/1", [7]int{1, 0, 0, 1, 0, 1, 0}},
		{"default", "", "j", "", "03 0/0/0 04 0/0/0 05 0/0/0 06 0/0/0 07 0/0/0 08 0/0/0 09 0/0/1", [7]int{1, 0, 1, 1, 0, 0, 0}},
		{"nobody", "", "", "", "03 0/0/0 04 0/0/0 05 0/0/0 06 0/0/0 07 0/0/0 08 0/0/0 09 0/0/0", [7]int{0, 0, 0, 0, 0, 0, 100}},
	} {
		got := dashboardOf(liveRuns(srv, c.org, c.workspace), now)
		var recent string
		var failing, trend []string
		for _, r := range got["recent_runs"].([]map[string]any) {
			recent += r["run_id"].(string)
		}
		for _, p := range got["top_failing"].([]map[string]any) {
			failing = append(failing, p["pipeline_id"].(string))
		}
		for _, d := range got["trends"].([]map[string]any) {
			trend = append(trend, fmt.Sprintf("%s %d/%d/%d", d["date"].(string)[8:], d["success"], d["failed"], d["total"]))
		}
		var figures [7]int
		for i, name := range []string{"runs_today", "runs_yesterday", "runs_running", "runs_24h_total", "runs_24h_success", "runs_24h_failed", "success_rate_24h"} {
			figures[i] = got[name].(int)
		}
		if recent != c.recent || strings.Join(failing, " ") != c.failing || strings.Join(trend, " ") != c.trend || figures != c.figures {
			t.Errorf("%s %s: recent %s, failing %v, trend %v, figures %v, want %+v", c.org, c.workspace, recent, failing, trend, figures, c)
		}
	}
}

// A key that nobody watches any more takes no memory, and a change of it no work.
func TestAKeyWithoutWatchers(t *testing.T) {
	fb := NewFanoutBus()
	send := make(chan []byte, 8)
	watch := func(session string, stream uint32) {
		fb.Subscribe("runs.r", Subscriber{SessionID: session, StreamID: stream, OrgID: "default", Send: send})
	}
	watch("a", 1)
	watch("a", 2)
	watch("b", 1)
	fb.Unsubscribe("runs.r", "a", 1)
	if n := fb.SubscriberCount("runs.r"); n != 2 {
		t.Errorf("%d watchers are left, want 2", n)
	}
	delta := DeltaEntry{Key: "runs.r.logs", Ops: []DeltaOp{{Op: OpAdd, Path: "/-", Value: "x"}}}
	fb.BroadcastAll(delta, "", "")
	if len(send) != 2 {
		t.Errorf("%d watchers were told, want 2", len(send))
	}
	fb.RemoveSession("a")
	if n := fb.SubscriberCount("runs.r"); n != 1 {
		t.Errorf("%d watchers are left without a, want b", n)
	}
	for range 2 {
		fb.Unsubscribe("runs.r", "b", 1)
	}
	if len(fb.subs) != 0 {
		t.Errorf("still there: %v", fb.subs)
	}
	if n := testing.AllocsPerRun(10, func() { fb.Broadcast(delta, "", "") }); n != 0 {
		t.Errorf("a change that nobody watches takes %v allocations", n)
	}
}
