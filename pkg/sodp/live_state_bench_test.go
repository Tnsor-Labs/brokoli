package sodp

import (
	"fmt"
	"runtime"
	"testing"
	"time"
)

// busyServer holds finished runs of ten steps, of ten organizations.
func busyServer(runs int) *Server {
	srv := NewServer()
	now := time.Now().UTC()
	for r := range runs {
		ev := BridgeEvent{RunID: fmt.Sprint("run", r), PipelineID: fmt.Sprint("p", r%50), OrgID: fmt.Sprint("org", r%10), Timestamp: now}
		key := "runs." + ev.RunID
		srv.State.Apply(key, map[string]any{"status": "running", "org_id": ev.OrgID, "pipeline_id": ev.PipelineID, "started_at": now.Format(time.RFC3339)})
		for n := range 10 {
			srv.State.Apply(fmt.Sprint(key, ".nodes.n", n), map[string]any{"status": "running"})
			srv.State.Apply(fmt.Sprint(key, ".nodes.n", n), map[string]any{"status": "completed"})
		}
		srv.State.Append(key+".logs", map[string]any{"message": "done"}, maxLogEntries)
		srv.State.Apply(key, map[string]any{"status": "success", "org_id": ev.OrgID, "pipeline_id": ev.PipelineID,
			"started_at": now.Format(time.RFC3339), "finished_at": now.Add(-time.Hour).Format(time.RFC3339)})
	}
	return srv
}

func BenchmarkEvent(b *testing.B) {
	for _, kind := range []string{"node.completed", "run.completed"} {
		b.Run(kind, func(b *testing.B) {
			srv := busyServer(2000)
			ev := BridgeEvent{Type: kind, RunID: "run7", NodeID: "n1", PipelineID: "p7", OrgID: "org7", Timestamp: time.Now()}
			b.ReportAllocs()
			for b.Loop() {
				ev.Timestamp = ev.Timestamp.Add(time.Second)
				bridgeEvent(srv, ev)
			}
		})
	}
}

func BenchmarkEvict(b *testing.B) {
	for b.Loop() {
		b.StopTimer()
		srv := busyServer(2000)
		b.StartTimer()
		if n := srv.State.EvictCompleted(time.Minute); n != 2000*12 {
			b.Fatal(n)
		}
	}
}

// Most of the time there is nothing to remove, and the state is locked while it
// is looked for.
func BenchmarkEvictNothing(b *testing.B) {
	srv := busyServer(2000)
	b.ReportAllocs()
	for b.Loop() {
		if n := srv.State.EvictCompleted(24 * time.Hour); n != 0 {
			b.Fatal(n)
		}
	}
}

func BenchmarkStateMemory(b *testing.B) {
	var before, after runtime.MemStats
	for b.Loop() {
		runtime.GC()
		runtime.ReadMemStats(&before)
		srv := busyServer(1000)
		runtime.GC()
		runtime.ReadMemStats(&after)
		b.ReportMetric(float64(after.HeapAlloc-before.HeapAlloc)/1000/1024, "KB/run")
		runtime.KeepAlive(srv)
	}
}

// A full state takes the keys of new runs, with the time that making room for
// them needs.
func BenchmarkNewRunInAFullState(b *testing.B) {
	for name, ended := range map[string]string{"finished": time.Now().Format(time.RFC3339), "under way": ""} {
		b.Run(name, func(b *testing.B) {
			s := NewStateStore()
			for i := 0; len(s.entries) < s.maxKeys; i++ {
				s.Apply(fmt.Sprintf("runs.old%d", i/10), map[string]any{"status": "success", "finished_at": ended})
				s.Apply(fmt.Sprintf("runs.old%d.nodes.n%d", i/10, i), map[string]any{"status": "completed"})
			}
			i := 0
			for b.Loop() {
				i++
				s.Apply(fmt.Sprintf("runs.new%d", i/10), map[string]any{"status": "success", "finished_at": ended})
				s.Apply(fmt.Sprintf("runs.new%d.nodes.n%d", i/10, i), map[string]any{"status": "completed"})
			}
		})
	}
}
