package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/go-chi/chi/v5"
)

// upsertServer routes PUT /by-pipeline-id/{pipeline_id} as the real table
// does, with a gate that lets through only the permissions in allowed.
func upsertServer(s store.Store, allowed ...models.Permission) http.Handler {
	gate := func(perm models.Permission) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !slices.Contains(allowed, perm) {
					writeError(w, http.StatusForbidden, "needs "+string(perm))
					return
				}
				next.ServeHTTP(w, r)
			})
		}
	}
	h := NewPipelineHandler(s, nil)
	h.maySeeToken = func(*http.Request) bool { return slices.Contains(allowed, models.PermPipelinesRun) }
	r := chi.NewRouter()
	r.Put("/by-pipeline-id/{pipeline_id}", h.Upsert(gate))
	return r
}

// putPipeline sends an upsert as alice, working in workspace ws.
func putPipeline(srv http.Handler, ws, escapedID, body string) *httptest.ResponseRecorder {
	req := request(http.MethodPut, "/by-pipeline-id/"+escapedID, "", "alice", ws, []byte(body))
	// The router under test makes its own.
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, nil))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func upsertBody(name, extra string) string {
	return `{"name":"` + name + `","enabled":true,"edges":[],` + extra + `"nodes":[{"id":"src","type":"source_api","name":"src",
		"config":{"url":"/api/samples/data/employees.json","method":"GET"}}]}`
}

func decodeSaved(t *testing.T, rec *httptest.ResponseRecorder, want int) models.Pipeline {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("answered %d, want %d: %s", rec.Code, want, rec.Body.String())
	}
	var p models.Pipeline
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

const (
	mayCreate = models.PermPipelinesCreate
	mayEdit   = models.PermPipelinesEdit
)

// The first request creates and the next replaces the same pipeline, which
// keeps its id, webhook secret and history.
func TestUpsertCreatesThenReplaces(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	s := newWorkspaceAccessStore(t)
	srv := upsertServer(s, mayCreate, mayEdit, models.PermPipelinesRun)

	made := decodeSaved(t, putPipeline(srv, wsAlpha, "orders", upsertBody("Orders", `"webhook_token":"",`)), http.StatusCreated)
	if made.PipelineID != "orders" || made.WorkspaceID != wsAlpha || made.OrgID != wsOrg || made.WebhookToken == "" {
		t.Fatalf("created %+v", made)
	}
	saved := decodeSaved(t, putPipeline(srv, wsAlpha, "orders", upsertBody("Orders v2", `"pipeline_id":"orders",`)), http.StatusOK)
	if saved.ID != made.ID || saved.Name != "Orders v2" || saved.WebhookToken != made.WebhookToken {
		t.Errorf("replaced %q (%q) with %q (%q)", made.ID, made.Name, saved.ID, saved.Name)
	}

	if v, err := s.ListPipelineVersions(made.ID); err != nil || len(v) != 2 {
		t.Errorf("%d versions (%v), want 2", len(v), err)
	}
	// A caller who may not run it replaces it too, and does not get the token.
	hidden := decodeSaved(t, putPipeline(upsertServer(s, mayCreate, mayEdit), wsAlpha, "orders", upsertBody("Orders v2", "")), http.StatusOK)
	if p, err := s.GetPipeline(made.ID); err != nil || hidden.WebhookToken != "" || p.WebhookToken != made.WebhookToken {
		t.Errorf("without pipelines.run: answered %q, stored the same: %v (%v)", hidden.WebhookToken, err == nil && p.WebhookToken == made.WebhookToken, err)
	}
}

// A pipeline_id belongs to a workspace, so the same one elsewhere in the
// organization is another pipeline: it is neither replaced nor in the way.
func TestUpsertStaysInItsWorkspace(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha, wsBeta}})
	s := newWorkspaceAccessStore(t)
	other := seedPipeline(t, s, "orders", wsBeta)
	made := decodeSaved(t, putPipeline(upsertServer(s, mayCreate, mayEdit), wsAlpha, "orders", upsertBody("Mine", "")), http.StatusCreated)
	if made.ID == other.ID || made.WorkspaceID != wsAlpha {
		t.Errorf("made %q in %q", made.ID, made.WorkspaceID)
	}
	if kept, err := s.GetPipeline(other.ID); err != nil || kept.Name != "orders" {
		t.Errorf("the other workspace's pipeline became %+v (%v)", kept, err)
	}
}

// Creating needs the create permission and replacing the edit one; neither
// stands in for the other.
func TestUpsertNeedsThePermissionForWhatItDoes(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	for _, tc := range []struct {
		may  models.Permission
		id   string
		want int
	}{
		{mayCreate, "new", http.StatusCreated},
		{mayEdit, "new", http.StatusForbidden},
		{mayEdit, "old", http.StatusOK},
		{mayCreate, "old", http.StatusForbidden},
	} {
		s := newWorkspaceAccessStore(t)
		seedPipeline(t, s, "old", wsAlpha)
		rec := putPipeline(upsertServer(s, tc.may), wsAlpha, tc.id, upsertBody("Sent", ""))
		if rec.Code != tc.want {
			t.Errorf("%s with only %s: %d, want %d", tc.id, tc.may, rec.Code, tc.want)
		}
		if tc.want == http.StatusForbidden {
			if all, _ := s.ListPipelines(); len(all) != 1 || all[0].Name != "old" {
				t.Errorf("%s with only %s: refused, but stored %+v", tc.id, tc.may, all)
			}
		}
	}
}

func TestUpsertRefuses(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	s := newWorkspaceAccessStore(t)
	git := seedPipeline(t, s, "from-git", wsAlpha)
	git.Source = models.PipelineSourceGit
	if err := s.UpdatePipeline(git); err != nil {
		t.Fatal(err)
	}
	srv := upsertServer(s, mayCreate, mayEdit)
	for name, tc := range map[string]struct {
		id, body string
		want     int
	}{
		"another pipeline_id in the body": {"a", upsertBody("A", `"pipeline_id":"b",`), http.StatusBadRequest},
		"an unknown field":                {"a", upsertBody("A", `"surprise":1,`), http.StatusBadRequest},
		"an invalid pipeline":             {"a", `{"name":""}`, http.StatusBadRequest},
		"a pipeline managed in Git":       {"from-git", upsertBody("A", ""), http.StatusForbidden},
	} {
		if rec := putPipeline(srv, wsAlpha, tc.id, tc.body); rec.Code != tc.want {
			t.Errorf("%s: %d, want %d: %s", name, rec.Code, tc.want, rec.Body.String())
		}
	}
	if all, _ := s.ListPipelines(); len(all) != 1 || all[0].Name != "from-git" {
		t.Errorf("a refused request stored something: %+v", all)
	}
}

// A pipeline_id is any text, so one with a slash or a space arrives escaped.
func TestUpsertUnescapesThePipelineID(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	srv := upsertServer(newWorkspaceAccessStore(t), mayCreate, mayEdit)
	for escaped, want := range map[string]string{"team%2Forders": "team/orders", "my%20orders": "my orders", "a%252Fb": "a%2Fb"} {
		if got := decodeSaved(t, putPipeline(srv, wsAlpha, escaped, upsertBody("P", "")), http.StatusCreated).PipelineID; got != want {
			t.Errorf("%s: stored as %q, want %q", escaped, got, want)
		}
	}
}

// lateStore does not see a pipeline at the first lookup: the state of a
// request that another one overtakes between its lookup and its insert.
type lateStore struct {
	store.Store
	once sync.Once
}

func (s *lateStore) GetPipelineByPipelineIDInWorkspace(org, ws, pid string) (p *models.Pipeline, err error) {
	missed := false
	s.once.Do(func() { missed = true })
	if missed {
		return nil, sql.ErrNoRows
	}
	return s.Store.GetPipelineByPipelineIDInWorkspace(org, ws, pid)
}

// Overtaken, it replaces what the other request made, if it may edit.
func TestUpsertThatLosesTheRaceReplaces(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	s := newWorkspaceAccessStore(t)
	first := seedPipeline(t, s, "orders", wsAlpha)
	if rec := putPipeline(upsertServer(&lateStore{Store: s}, mayCreate), wsAlpha, "orders", upsertBody("Second", "")); rec.Code != http.StatusForbidden {
		t.Errorf("without the edit permission: %d, want 403", rec.Code)
	}
	got := decodeSaved(t, putPipeline(upsertServer(&lateStore{Store: s}, mayCreate, mayEdit), wsAlpha, "orders", upsertBody("Second", "")), http.StatusOK)
	if got.ID != first.ID || got.Name != "Second" {
		t.Errorf("answered %q %q", got.ID, got.Name)
	}
}

// Many deploys of one new pipeline at once make one pipeline.
func TestConcurrentUpsertsMakeOnePipeline(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	s := newWorkspaceAccessStore(t)
	srv := upsertServer(s, mayCreate, mayEdit)
	codes := make([]int, 12)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i] = putPipeline(srv, wsAlpha, "orders", upsertBody(fmt.Sprint("Orders ", i), "")).Code })
	}
	wg.Wait()
	created := 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Errorf("one answered %d", c)
		}
	}
	if all, _ := s.ListPipelines(); created != 1 || len(all) != 1 {
		t.Errorf("%d created and %d stored, want one of each", created, len(all))
	}
}

// Importing a document whose pipeline_id is taken is the caller's to fix,
// and a copy of a draft is a draft, though it could not run yet.
func TestImportConflictAndCloneOfADraft(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	s := newWorkspaceAccessStore(t)
	draft := seedPipeline(t, s, "half-built", wsAlpha)
	draft.Draft, draft.Nodes = true, []models.Node{{ID: "n", Type: models.NodeTypeSourceDB, Name: "n"}}
	if err := s.UpdatePipeline(draft); err != nil {
		t.Fatal(err)
	}
	h := NewPipelineHandler(s, nil)

	rec := httptest.NewRecorder()
	h.Import(rec, request(http.MethodPost, "/", "", "alice", wsAlpha, []byte(upsertBody("X", `"pipeline_id":"half-built",`))))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "pipeline_id") {
		t.Errorf("import: %d %s, want 409", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.Clone(rec, request(http.MethodPost, "/", draft.ID, "alice", wsAlpha, nil))
	if got := decodeSaved(t, rec, http.StatusCreated); !got.Draft {
		t.Error("the copy of a draft is not a draft")
	}
}
