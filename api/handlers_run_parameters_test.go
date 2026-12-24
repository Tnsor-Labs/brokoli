package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"

	"github.com/go-chi/chi/v5"
)

// runParametersTestEnv builds a RunHandler over a real SQLite store and a
// real engine, with a pipeline that declares one required typed parameter
// ("region") -- ADR-032 rollout step 4 (#439): TriggerRun must resolve a
// submitted "parameters" field against the pipeline's declarations before
// creating a run.
func runParametersTestEnv(t *testing.T) (*RunHandler, *chi.Mux, string) {
	t.Helper()
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "trigger-params.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	csvPath := filepath.Join(t.TempDir(), "input.csv")
	if err := os.WriteFile(csvPath, []byte("id,name\n1,brokoli\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pipeline := &models.Pipeline{
		ID:         "trigger-param-pipeline",
		PipelineID: "trigger-param",
		Name:       "Trigger parameter pipeline",
		Nodes: []models.Node{{
			ID:     "source",
			Type:   models.NodeTypeSourceFile,
			Name:   "Source",
			Config: map[string]any{"path": csvPath, "format": "csv"},
		}},
		Parameters: map[string]any{
			"region": map[string]any{"type": map[string]any{"kind": "string"}, "required": true},
		},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	eng := engine.NewEngine(s)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.Close(ctx)
	})
	h := NewRunHandler(s, eng)

	r := chi.NewRouter()
	r.Post("/api/pipelines/{id}/run", h.TriggerRun)
	r.Post("/api/pipelines/{id}/backfill", h.Backfill)
	return h, r, pipeline.ID
}

func TestTriggerRun_ValidTypedParameters_ResolvesAndAccepts(t *testing.T) {
	_, r, pipelineID := runParametersTestEnv(t)

	body, _ := json.Marshal(map[string]any{
		"parameters": map[string]any{"region": "us-east"},
	})
	req := httptest.NewRequest("POST", "/api/pipelines/"+pipelineID+"/run", bytes.NewReader(body))
	req = req.WithContext(withOpenMode(req.Context()))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != 202 {
		t.Fatalf("status = %d, want 202; body: %s", w.Code, w.Body.String())
	}
}

func TestTriggerRun_MissingRequiredTypedParameter_Returns400(t *testing.T) {
	_, r, pipelineID := runParametersTestEnv(t)

	body, _ := json.Marshal(map[string]any{
		"parameters": map[string]any{},
	})
	req := httptest.NewRequest("POST", "/api/pipelines/"+pipelineID+"/run", bytes.NewReader(body))
	req = req.WithContext(withOpenMode(req.Context()))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != 400 {
		t.Fatalf("status = %d, want 400 for a missing required run parameter; body: %s", w.Code, w.Body.String())
	}
}

// A stored pipeline that no longer passes validation, here because the
// server's item ceiling was lowered after it was saved, is refused with a
// 400 naming the reason, as saving it would be, not a 500.
func TestTriggerRun_PipelineInvalidUnderCurrentLimits_Returns400(t *testing.T) {
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "trigger-invalid.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pipeline := &models.Pipeline{
		ID: "trigger-invalid", Name: "Mapped",
		Nodes: []models.Node{
			{ID: "src", Type: models.NodeTypeSourceFile, Name: "Src", Config: map[string]any{"path": "x.csv", "format": "csv"}},
			{ID: "fan", Type: models.NodeTypeCode, Name: "Fan", Config: map[string]any{"script": "x", "map": map[string]any{"over": "src", "max_items": float64(6)}}},
		},
		Edges:     []models.Edge{{From: "src", To: "fan"}},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BROKOLI_MAP_MAX_ITEMS", "4")
	eng := engine.NewEngine(s)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.Close(ctx)
	})
	r := chi.NewRouter()
	r.Post("/api/pipelines/{id}/run", NewRunHandler(s, eng).TriggerRun)

	req := httptest.NewRequest("POST", "/api/pipelines/"+pipeline.ID+"/run", bytes.NewReader([]byte("{}")))
	req = req.WithContext(withOpenMode(req.Context()))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 400 || !bytes.Contains(w.Body.Bytes(), []byte("above this server's ceiling of 4 items")) {
		t.Fatalf("status = %d, body = %s; want 400 naming the ceiling", w.Code, w.Body.String())
	}
}

// People run and backfill a pipeline by the name they gave it, and a name
// that does not exist is a 404, not a server error.
func TestRunAndBackfillTakeThePipelineID(t *testing.T) {
	_, r, id := runParametersTestEnv(t)
	call := func(ref, action, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("POST", "/api/pipelines/"+ref+"/"+action, strings.NewReader(body)))
		return rec
	}

	var started struct {
		PipelineID string `json:"pipeline_id"`
	}
	rec := call("trigger-param", "run", `{"parameters":{"region":"us-east"}}`)
	if err := json.Unmarshal(rec.Body.Bytes(), &started); rec.Code != http.StatusAccepted || err != nil || started.PipelineID != id {
		t.Errorf("run by pipeline_id: %d %s, want 202 for %s", rec.Code, rec.Body, id)
	}

	interval := `{"start_date":"2026-01-01","end_date":"2026-01-01"}`
	byID, byName := call(id, "backfill", interval), call("trigger-param", "backfill", interval)
	if byName.Code != byID.Code || byName.Body.String() != byID.Body.String() {
		t.Errorf("backfill by pipeline_id: %d %s, want %d %s as by id", byName.Code, byName.Body, byID.Code, byID.Body)
	}
	if byID.Code == http.StatusNotFound {
		t.Error("backfill by id did not find the pipeline")
	}

	for _, action := range []string{"run", "backfill"} {
		if rec := call("missing", action, interval); rec.Code != http.StatusNotFound {
			t.Errorf("%s of a missing pipeline: %d %s, want 404", action, rec.Code, rec.Body)
		}
	}
}

// A body that cannot be read is refused. The run would otherwise start
// without the parameters it was asked for.
func TestTriggerRunRefusesABodyItCannotRead(t *testing.T) {
	h, r, pipelineID := runParametersTestEnv(t)
	for body, reason := range map[string]string{
		`{"parameters": {"region": "us-east"`:                          "unexpected EOF",
		`{"parameters": {"region": "us-east"}, "params": {"days": 7}}`: "params",
	} {
		req := httptest.NewRequest("POST", "/api/pipelines/"+pipelineID+"/run", strings.NewReader(body))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(withOpenMode(req.Context())))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), reason) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if runs, err := h.store.ListRunsByPipeline(pipelineID, 10); err != nil || len(runs) != 0 {
		t.Errorf("%d runs started, %v", len(runs), err)
	}
}
