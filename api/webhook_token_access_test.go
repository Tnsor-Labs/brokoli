package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Whoever has a pipeline's webhook token can start runs. So nobody gets it who
// may not run the pipeline, from any route, and an agent never does.
func TestOnlyWhoMayRunAPipelineSeesItsWebhookToken(t *testing.T) {
	b := newAgentBed(t)
	const body = `{"name":"armed","pipeline_id":"armed","enabled":true,"webhook_token":"","edges":[],
		"nodes":[{"id":"n","type":"source_file","name":"n","config":{"path":"/tmp/a.csv"}}]}`
	code, created, raw := b.do(http.MethodPost, "/api/pipelines", b.tokens["eve"], body)
	token, _ := created["webhook_token"].(string)
	if code != http.StatusCreated || token == "" {
		t.Fatalf("an editor who creates a pipeline with a webhook gets its token: %d %s", code, raw)
	}
	id := created["id"].(string)
	code, change, raw := b.do(http.MethodPost, "/api/pipelines/"+id+"/changes", b.tokens["eve"], `{"title":"t","pipeline":`+strings.Replace(body, "a.csv", "b.csv", 1)+`}`)
	if code != http.StatusCreated {
		t.Fatalf("propose: %d %s", code, raw)
	}
	var proposed string
	if err := b.s.RawDB().(*sql.DB).QueryRow(`SELECT proposed FROM change_requests WHERE id = ?`, change["id"]).Scan(&proposed); err != nil || strings.Contains(proposed, token) {
		t.Errorf("the proposal is stored with the token: %s (%v)", proposed, err)
	}
	run, now := common.NewID(), time.Now().UTC()
	if err := b.s.CreateRun(&models.Run{ID: run, PipelineID: id, Status: models.RunStatusSuccess, StartedAt: &now, FinishedAt: &now}); err != nil {
		t.Fatal(err)
	}
	_, agent := b.agent("bot", "agent", "ada", "ada", false)

	var routes []string
	if err := chi.Walk(b.srv.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodGet && !strings.Contains(route, "*") {
			routes = append(routes, strings.NewReplacer("{pipeline_id}", "armed", "{changeId}", fmt.Sprint(change["id"]),
				"/runs/{id}", "/runs/"+run, "{runId}", run, "{nodeId}", "n", "{id}", id).Replace(route))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	answered := map[string]int{}
	for who, auth := range map[string]string{"viewer": b.tokens["vic"], "agent": agent} {
		for _, route := range routes {
			if strings.Contains(route, "events") || strings.Contains(route, "{") {
				continue // a stream, or of something this test does not have
			}
			code, _, raw := b.do(http.MethodGet, route, auth, "")
			if code == http.StatusOK {
				answered[who]++
			}
			if strings.Contains(raw, token) {
				t.Errorf("%s gets the token from GET %s", who, route)
			}
		}
		if code, _, raw := b.do(http.MethodGet, "/api/pipelines/"+id, auth, ""); code != http.StatusOK || !strings.Contains(raw, "armed") {
			t.Errorf("%s cannot read the pipeline: %d %s", who, code, raw)
		}
	}
	if answered["viewer"] < 20 || answered["agent"] < 20 {
		t.Errorf("only %v routes answered, so this proves little", answered)
	}

	// Who may run it sees it where the pipeline is, and in the list, where the
	// SDKs look a pipeline up by its name.
	if _, _, raw := b.do(http.MethodGet, "/api/pipelines", b.tokens["eve"], ""); !strings.Contains(raw, `"webhook_token":"`+token) {
		t.Errorf("an editor does not get the token from the list: %s", raw)
	}
	if _, p, raw := b.do(http.MethodGet, "/api/pipelines/"+id, b.tokens["eve"], ""); p["webhook_token"] != token {
		t.Errorf("an editor does not see the token: %s", raw)
	}
	for _, list := range []string{"/api/pipelines/summary", "/api/dashboard", "/api/pipelines/" + id + "/changes/" + fmt.Sprint(change["id"])} {
		if code, _, raw := b.do(http.MethodGet, list, b.tokens["eve"], ""); code != http.StatusOK || strings.Contains(raw, token) {
			t.Errorf("GET %s: %d, with the token: %v", list, code, strings.Contains(raw, token))
		}
	}
	// What a reader of the pipeline got can be saved without touching the token.
	_, seen, raw := b.do(http.MethodPut, "/api/pipelines/"+id, b.tokens["eve"], strings.Replace(body, `"webhook_token":"",`, "", 1))
	if seen["webhook_token"] != token {
		t.Errorf("saving without the token changed it: %s", raw)
	}
}

// A version has no token, so neither a rollback nor a proposal made earlier
// brings back one that was revoked, or takes away one that was made since.
func TestAnOldWebhookTokenDoesNotComeBack(t *testing.T) {
	const old, current = "whk_old", "whk_current"
	document := func(description, token string) string {
		return `{"name":"p","enabled":true,"description":"` + description + `","webhook_token":` + token + `,"edges":[],
			"nodes":[{"id":"n","type":"source_file","name":"n","config":{"path":"/tmp/a.csv"}}]}`
	}
	for name, now := range map[string]string{"revoked": "null", "replaced": `"` + current + `"`} {
		t.Run(name, func(t *testing.T) {
			b := newAgentBed(t)
			do := func(method, path, body string, want int) map[string]any {
				t.Helper()
				code, out, raw := b.do(method, path, b.tokens["eve"], body)
				if code != want {
					t.Fatalf("%s %s: %d %s", method, path, code, raw)
				}
				return out
			}
			id := do(http.MethodPost, "/api/pipelines", document("one", `"`+old+`"`), http.StatusCreated)["id"].(string)
			at := "/api/pipelines/" + id
			if v, err := b.s.GetPipelineVersion(id, 1); err != nil || strings.Contains(v, old) {
				t.Errorf("version 1 has the token: %s (%v)", v, err)
			}
			// As versions and proposals were stored before.
			if _, err := b.s.SavePipelineVersion(id, document("stored before", `"`+old+`"`), "before"); err != nil {
				t.Fatal(err)
			}
			want := strings.Trim(strings.Replace(now, "null", "", 1), `"`)
			check := func(what string) {
				t.Helper()
				p, err := b.s.GetPipeline(id)
				if err != nil {
					t.Fatal(err)
				}
				if p.WebhookToken != want {
					t.Errorf("after %s the token is %q, want %q", what, p.WebhookToken, want)
				}
			}

			do(http.MethodPut, at, document("two", now), http.StatusOK)
			check("the save")
			if p := do(http.MethodPost, at+"/rollback", `{"version":2}`, http.StatusOK); p["description"] != "stored before" {
				t.Errorf("rolled back to %v", p["description"])
			}
			check("the rollback")
			versions, err := b.s.ListPipelineVersions(id)
			if err != nil {
				t.Fatal(err)
			}
			if v, err := b.s.GetPipelineVersion(id, versions[0].Version); err != nil || strings.Contains(v, old) || strings.Contains(v, current) {
				t.Errorf("the version of the rollback has a token: %s (%v)", v, err)
			}

			change := do(http.MethodPost, at+"/changes", `{"title":"t","pipeline":`+document("three", "null")+`}`, http.StatusCreated)["id"].(string)
			if _, err := b.s.RawDB().(*sql.DB).Exec(`UPDATE change_requests SET proposed = ? WHERE id = ?`, document("three", `"`+old+`"`), change); err != nil {
				t.Fatal(err)
			}
			do(http.MethodPost, at+"/changes/"+change+"/apply", `{}`, http.StatusOK)
			check("the proposal")
			if p, _ := b.s.GetPipeline(id); p.Description != "three" {
				t.Errorf("the proposal was not applied: %q", p.Description)
			}
		})
	}
}
