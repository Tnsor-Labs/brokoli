package api

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
)

// Every way a pipeline stops capturing must release the capture, because the
// source keeps its log for a slot nobody reads. Releasing forgets the node's
// position first, which shows here without a source to connect to.
func TestAPipelineThatStopsCapturingReleasesItsCapture(t *testing.T) {
	const plain = `{"name":"p","nodes":[{"id":"n","type":"migrate","name":"n","config":{"source_uri":"/tmp/s.db","source_query":"SELECT 1","dest_uri":"/tmp/d.db","dest_table":"t"}}],"edges":[]}`
	type watermarks interface {
		GetNodeWatermark(pipelineID, nodeID string) (string, bool, error)
		SetNodeWatermark(pipelineID, nodeID, value string) error
	}
	for name, act := range map[string]func(t *testing.T, h *PipelineHandler) int{
		"delete": func(t *testing.T, h *PipelineHandler) int {
			return servePipelineHandler(t, http.MethodDelete, "/pipelines/{id}", "/pipelines/child", nil, h.Delete).Code
		},
		"cascade": func(t *testing.T, h *PipelineHandler) int {
			return servePipelineHandler(t, http.MethodDelete, "/pipelines/{id}", "/pipelines/parent?resolve=cascade", nil, h.Delete).Code
		},
		"bulk delete": func(t *testing.T, h *PipelineHandler) int {
			all := func(models.Permission) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler { return next }
			}
			return servePipelineHandler(t, http.MethodPost, "/pipelines/bulk", "/pipelines/bulk", []byte(`{"action":"delete","ids":["child"]}`), h.Bulk(all)).Code
		},
		"update": func(t *testing.T, h *PipelineHandler) int {
			return servePipelineHandler(t, http.MethodPut, "/pipelines/{id}", "/pipelines/child", []byte(plain), h.Update).Code
		},
		"rollback": func(t *testing.T, h *PipelineHandler) int {
			if _, err := h.store.SavePipelineVersion("child", plain, "v1"); err != nil {
				t.Fatal(err)
			}
			return servePipelineHandler(t, http.MethodPost, "/pipelines/{id}/rollback", "/pipelines/child/rollback", []byte(`{"version":1}`), h.Rollback).Code
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newWorkspaceAccessStore(t)
			h := NewPipelineHandler(s, nil)
			h.connections = engine.NewConnectionResolver(s, nil)
			now := time.Now().UTC()
			for _, p := range []*models.Pipeline{
				{ID: "parent", Name: "parent"},
				{ID: "child", Name: "child", DependsOn: []string{"parent"}, Nodes: []models.Node{{
					ID: "n", Type: models.NodeTypeMigrate, Name: "n",
					Config: map[string]interface{}{"cdc": true, "source_uri": "/tmp/s.db", "source_table": "t"},
				}}},
			} {
				p.CreatedAt, p.UpdatedAt = now, now
				if err := s.CreatePipeline(p); err != nil {
					t.Fatal(err)
				}
			}
			marks := s.(watermarks)
			if err := marks.SetNodeWatermark("child", "n", "0/1"); err != nil {
				t.Fatal(err)
			}
			if code := act(t, h); code/100 != 2 {
				t.Fatalf("status %d", code)
			}
			if _, has, err := marks.GetNodeWatermark("child", "n"); err != nil || has {
				t.Errorf("the capture was not released (position kept %v, err %v)", has, err)
			}
		})
	}
}

func TestRollbackAppliesTheSchedule(t *testing.T) {
	s := newWorkspaceAccessStore(t)
	sched := engine.NewScheduler(engine.NewEngine(s), s, nil)
	h := NewPipelineHandler(s, sched)
	now := time.Now().UTC()
	p := &models.Pipeline{ID: "p", Name: "p", Schedule: "0 3 * * *", Enabled: true, CreatedAt: now, UpdatedAt: now}
	if err := s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	h.syncSchedule(p)
	version := fmt.Sprintf(`{"name":"p","schedule":%q,"enabled":true,"nodes":[{"id":"n","type":"source_file","name":"n","config":{"path":"/tmp/a.csv"}}]}`, "15 7 * * *")
	if _, err := s.SavePipelineVersion("p", version, "v1"); err != nil {
		t.Fatal(err)
	}
	rec := servePipelineHandler(t, http.MethodPost, "/pipelines/{id}/rollback", "/pipelines/p/rollback", []byte(`{"version":1}`), h.Rollback)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	for _, info := range sched.Status() {
		if info.PipelineID == "p" && info.Schedule != "15 7 * * *" {
			t.Errorf("scheduled %q, want the version's 15 7 * * *", info.Schedule)
		}
	}
	if !scheduled(sched, "p") {
		t.Error("not scheduled")
	}
}
