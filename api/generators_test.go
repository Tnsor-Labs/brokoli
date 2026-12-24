package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Generators (ADR-050 phase 4), through the real server.

type generatorBed struct {
	*agentBed
	id   string // the generator's
	file string // what its source reads
	runs int
}

// newGeneratorBed has eve save a generator that applies as mode says.
func newGeneratorBed(t *testing.T, mode string) *generatorBed {
	t.Helper()
	b := &generatorBed{agentBed: newAgentBed(t), file: filepath.Join(t.TempDir(), "pipelines.json")}
	b.save("eve", http.MethodPost, "/api/pipelines", b.definition(mode))
	b.id = b.pipelineID("Sites")
	return b
}

func (b *generatorBed) definition(mode string) map[string]any {
	return map[string]any{
		"name": "Sites", "pipeline_id": "sites", "enabled": true,
		"nodes": []any{
			map[string]any{"id": "read", "type": "source_file", "name": "Read", "config": map[string]any{"path": b.file, "format": "json"}},
			map[string]any{"id": "apply", "type": "apply_pipelines", "name": "Apply", "config": map[string]any{"apply": mode}},
		},
		"edges": []any{map[string]any{"from": "read", "to": "apply"}},
	}
}

func (b *generatorBed) save(person, method, path string, def map[string]any) {
	b.t.Helper()
	body, _ := json.Marshal(def)
	if code, _, raw := b.do(method, path, b.tokens[person], string(body)); code >= 300 {
		b.t.Fatalf("%s %s as %s: %d %s", method, path, person, code, raw)
	}
}

// site is one generated pipeline that calls url.
func site(key, url string) engine.GeneratedPipeline {
	def, _ := json.Marshal(map[string]any{
		"name": "Site " + key, "enabled": true, "schedule": "0 * * * *",
		"nodes": []any{
			map[string]any{"id": "get", "type": "source_api", "name": "Get", "config": map[string]any{"url": url}},
			map[string]any{"id": "put", "type": "sink_file", "name": "Put", "config": map[string]any{"path": "/tmp/" + key + ".csv", "format": "csv"}},
		},
		"edges": []any{map[string]any{"from": "get", "to": "put"}},
	})
	return engine.GeneratedPipeline{Key: key, Definition: def}
}

func (b *generatorBed) request(review bool, pipelines ...engine.GeneratedPipeline) engine.ApplyPipelinesRequest {
	b.t.Helper()
	gen, err := b.s.GetPipeline(b.id)
	if err != nil {
		b.t.Fatal(err)
	}
	b.runs++
	return engine.ApplyPipelinesRequest{
		Generator: gen, RunID: fmt.Sprintf("run-%d", b.runs), StartedAt: time.Now(), Review: review, MaxNodes: 500, Pipelines: pipelines,
	}
}

func (b *generatorBed) try(req engine.ApplyPipelinesRequest) (map[string]string, error) {
	b.t.Helper()
	changes, err := b.eng.PipelineApplier.ApplyPipelines(context.Background(), req)
	actions := map[string]string{}
	for _, c := range changes {
		actions[c.Key] = c.Action
	}
	return actions, err
}

// apply applies req and checks what it did, as "key=action" pairs.
func (b *generatorBed) apply(req engine.ApplyPipelinesRequest, want string) {
	b.t.Helper()
	actions, err := b.try(req)
	if err != nil {
		b.t.Fatalf("apply: %v", err)
	}
	wanted := map[string]string{}
	for pair := range strings.FieldsSeq(want) {
		key, action, _ := strings.Cut(pair, "=")
		wanted[key] = action
	}
	if fmt.Sprint(actions) != fmt.Sprint(wanted) {
		b.t.Fatalf("applied %v, want %v", actions, wanted)
	}
}

func (b *generatorBed) refused(req engine.ApplyPipelinesRequest, want string) {
	b.t.Helper()
	before := b.count()
	if _, err := b.try(req); err == nil || !strings.Contains(err.Error(), want) {
		b.t.Fatalf("err = %v, want one saying %q", err, want)
	}
	if after := b.count(); after != before {
		b.t.Fatalf("a refused apply left %d pipelines, there were %d", after, before)
	}
}

func (b *generatorBed) count() int {
	b.t.Helper()
	all, err := b.s.ListPipelines()
	if err != nil {
		b.t.Fatal(err)
	}
	return len(all)
}

// made is the pipeline of a key.
func (b *generatorBed) made(key string) *models.Pipeline {
	b.t.Helper()
	all, err := b.s.ListPipelines()
	if err != nil {
		b.t.Fatal(err)
	}
	for i := range all {
		if all[i].PipelineID == "sites."+key {
			p, err := b.s.GetPipeline(all[i].ID)
			if err != nil {
				b.t.Fatal(err)
			}
			return p
		}
	}
	b.t.Fatalf("no pipeline was generated for %q", key)
	return nil
}

func (b *generatorBed) versions(key string) int {
	b.t.Helper()
	v, err := b.s.ListPipelineVersions(b.made(key).ID)
	if err != nil {
		b.t.Fatal(err)
	}
	return len(v)
}

func (b *generatorBed) openChanges(id string) []map[string]any {
	b.t.Helper()
	code, _, raw := b.do(http.MethodGet, "/api/pipelines/"+id+"/changes?status=open", b.tokens["ada"], "")
	var list []map[string]any
	if err := json.Unmarshal([]byte(raw), &list); code != http.StatusOK || err != nil {
		b.t.Fatalf("list changes: %d %s", code, raw)
	}
	return list
}

func TestARunOfAGeneratorMakesItsPipelines(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	run := func(rows ...engine.GeneratedPipeline) *models.Run {
		t.Helper()
		doc := []any{}
		for _, r := range rows {
			doc = append(doc, map[string]any{"key": r.Key, "pipeline": r.Definition})
		}
		data, _ := json.Marshal(doc)
		if err := os.WriteFile(b.file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		code, res, raw := b.do(http.MethodPost, "/api/pipelines/"+b.id+"/run", b.tokens["eve"], `{"params":{"since":"today"}}`)
		if code >= 300 {
			t.Fatalf("run: %d %s", code, raw)
		}
		id, _ := res["run_id"].(string)
		if id == "" {
			id, _ = res["id"].(string)
		}
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got, err := b.s.GetRun(id); err == nil && got.FinishedAt != nil {
				return got
			}
		}
		t.Fatalf("run %q did not finish: %s", id, raw)
		return nil
	}
	logs := func(r *models.Run) string {
		entries, _ := b.s.GetLogs(r.ID)
		var out strings.Builder
		for _, e := range entries {
			out.WriteString(e.Message + "\n")
		}
		return out.String()
	}

	if r := run(site("north", "https://n.example.com"), site("south", "https://s.example.com")); r.Status != models.RunStatusSuccess {
		t.Fatalf("status = %s\n%s", r.Status, logs(r))
	}
	north := b.made("north")
	if north.Source != models.PipelineSourceGenerated || !north.Enabled || north.Schedule != "0 * * * *" || north.WorkspaceID != models.DefaultWorkspaceID {
		t.Fatalf("north = %+v", north)
	}
	r := run(site("north", "https://n2.example.com"))
	if r.Status != models.RunStatusSuccess {
		t.Fatalf("status = %s\n%s", r.Status, logs(r))
	}
	if got := b.made("north").Nodes[0].Config["url"]; got != "https://n2.example.com" {
		t.Fatalf("url = %v", got)
	}
	if b.made("south").Enabled {
		t.Fatal("south was not retired")
	}
	for _, want := range []string{"north: updated", "south: retired"} {
		if !strings.Contains(logs(r), want) {
			t.Errorf("the log lacks %q:\n%s", want, logs(r))
		}
	}
	// An empty answer is more likely a broken source than a decision.
	if r := run(); r.Status != models.RunStatusFailed || !b.made("north").Enabled {
		t.Fatalf("an empty result: %s, north enabled %v", r.Status, b.made("north").Enabled)
	}

	code, _, raw := b.do(http.MethodGet, "/api/pipelines/"+b.id+"/generated", b.tokens["vic"], "")
	if code != http.StatusOK || !strings.Contains(raw, `"key":"north"`) || !strings.Contains(raw, `"retired_at"`) {
		t.Fatalf("generated: %d %s", code, raw)
	}
	code, _, raw = b.do(http.MethodGet, "/api/pipelines/"+north.ID+"/generator", b.tokens["vic"], "")
	if code != http.StatusOK || !strings.Contains(raw, `"name":"Sites"`) {
		t.Fatalf("generator: %d %s", code, raw)
	}
	if code, _, _ = b.do(http.MethodGet, "/api/pipelines/"+b.id+"/generator", b.tokens["vic"], ""); code != http.StatusNotFound {
		t.Fatalf("generator of a pipeline nothing generated: %d", code)
	}
	if _, _, raw = b.do(http.MethodGet, "/api/capabilities", b.tokens["vic"], ""); !strings.Contains(raw, models.FeatureGenerators) {
		t.Fatalf("capabilities do not offer generators: %s", raw)
	}
}

// Writing the file a generator reads makes the pipelines the file describes,
// without anybody running the generator.
func TestWritingItsInputRunsAGenerator(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	def := b.definition("auto")
	def["nodes"].([]any)[1].(map[string]any)["config"].(map[string]any)["run_on_input_change"] = true
	b.save("eve", http.MethodPut, "/api/pipelines/"+b.id, def)

	from := filepath.Join(t.TempDir(), "new.json")
	data, _ := json.Marshal([]any{map[string]any{"key": "a", "pipeline": site("a", "https://a.example.com").Definition}})
	if err := os.WriteFile(from, data, 0o600); err != nil {
		t.Fatal(err)
	}
	b.save("eve", http.MethodPost, "/api/pipelines", map[string]any{
		"name": "Writer", "pipeline_id": "writer", "enabled": true,
		"nodes": []any{
			map[string]any{"id": "in", "type": "source_file", "name": "In", "config": map[string]any{"path": from, "format": "json"}},
			map[string]any{"id": "out", "type": "sink_file", "name": "Out", "config": map[string]any{"path": b.file, "format": "json"}},
		},
		"edges": []any{map[string]any{"from": "in", "to": "out"}},
	})
	b.save("eve", http.MethodPost, "/api/pipelines/"+b.pipelineID("Writer")+"/run", map[string]any{})
	for deadline := time.Now().Add(20 * time.Second); b.count() < 3; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the generator made nothing")
		}
	}
}

func TestAnUnchangedDefinitionMakesNoVersion(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	b.apply(b.request(false, site("a", "https://a.example.com")), "a=created")
	b.apply(b.request(false, site("a", "https://a.example.com")), "a=unchanged")
	if n := b.versions("a"); n != 1 {
		t.Fatalf("%d versions, want 1", n)
	}
	b.apply(b.request(false, site("a", "https://a2.example.com")), "a=updated")
	if n := b.versions("a"); n != 2 {
		t.Fatalf("%d versions, want 2", n)
	}
}

func TestPausingAGeneratedPipelineLasts(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	b.apply(b.request(false, site("a", "https://a.example.com")), "a=created")
	id := b.made("a").ID
	// The list's switch saves the pipeline with only that changed.
	paused := b.edited(id, func(p *models.Pipeline) { p.Enabled = false })
	if code, _, raw := b.do(http.MethodPut, "/api/pipelines/"+id, b.tokens["eve"], string(paused)); code != http.StatusOK {
		t.Fatalf("pause: %d %s", code, raw)
	}
	b.apply(b.request(false, site("a", "https://a.example.com")), "a=unchanged")
	b.apply(b.request(false, site("a", "https://a2.example.com")), "a=updated")
	if b.made("a").Enabled {
		t.Fatal("the generator resumed a pipeline a person paused")
	}
}

func TestAGeneratedPipelineIsChangedByItsGeneratorOnly(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	b.apply(b.request(false, site("a", "https://a.example.com")), "a=created")
	id := b.made("a").ID
	edit := b.edited(id, func(p *models.Pipeline) { p.Nodes[0].Config["url"] = "https://mine.example.com" })
	if code, _, raw := b.do(http.MethodPut, "/api/pipelines/"+id, b.tokens["ada"], string(edit)); code != http.StatusForbidden || !strings.Contains(raw, "generator") {
		t.Fatalf("edit: %d %s", code, raw)
	}
	if code, _, raw := b.propose(b.tokens["ada"], id, edit, "mine"); code != http.StatusConflict {
		t.Fatalf("propose: %d %s", code, raw)
	}
	if got := b.made("a").Nodes[0].Config["url"]; got != "https://a.example.com" {
		t.Fatalf("url = %v", got)
	}

	// A copy is the person's own.
	code, copied, raw := b.do(http.MethodPost, "/api/pipelines/"+id+"/clone", b.tokens["ada"], "{}")
	if code >= 300 || copied["source"] != models.PipelineSourceUI {
		t.Fatalf("clone: %d %s", code, raw)
	}

	// Nobody else can claim to be a generator.
	forged := ordersPipeline()
	forged.Source = models.PipelineSourceGenerated
	b.seedPipeline(forged)
	if p, _ := b.s.GetPipeline(b.pipelineID("orders")); p.Source == models.PipelineSourceGenerated {
		t.Fatal("a client made a pipeline marked as generated")
	}

	// Without the generator it is an ordinary pipeline.
	if code, _, raw := b.do(http.MethodDelete, "/api/pipelines/"+b.id, b.tokens["ada"], ""); code != http.StatusNoContent {
		t.Fatalf("delete the generator: %d %s", code, raw)
	}
	if code, _, raw := b.do(http.MethodPut, "/api/pipelines/"+id, b.tokens["ada"], string(edit)); code != http.StatusOK {
		t.Fatalf("edit after the generator is gone: %d %s", code, raw)
	}
	if p := b.made("a"); p.Source != models.PipelineSourceUI {
		t.Fatalf("source = %s", p.Source)
	}
}

func TestReviewHoldsEveryChange(t *testing.T) {
	b := newGeneratorBed(t, "review")
	b.apply(b.request(true, site("a", "https://a.example.com")), "a=created")
	id := b.made("a").ID
	if b.made("a").Enabled {
		t.Fatal("a new pipeline ran before anyone looked at it")
	}

	b.apply(b.request(true, site("a", "https://v2.example.com")), "a=proposed")
	open := b.openChanges(id)
	if len(open) != 1 || open[0]["created_by_name"] != "eve" {
		t.Fatalf("open changes = %v", open)
	}
	if got := b.made("a").Nodes[0].Config["url"]; got != "https://a.example.com" {
		t.Fatalf("the change was applied: %v", got)
	}
	// The same result again does not ask twice; a newer one replaces it.
	b.apply(b.request(true, site("a", "https://v2.example.com")), "a=proposed")
	if again := b.openChanges(id); len(again) != 1 || again[0]["id"] != open[0]["id"] {
		t.Fatalf("open changes = %v", again)
	}
	b.apply(b.request(true, site("a", "https://v3.example.com")), "a=proposed")
	newer := b.openChanges(id)
	if len(newer) != 1 || newer[0]["id"] == open[0]["id"] {
		t.Fatalf("open changes = %v", newer)
	}

	// Enabling it meanwhile makes the change out of date. The next run
	// proposes it again, for the pipeline as it is now.
	if code, _, raw := b.do(http.MethodPut, "/api/pipelines/"+id, b.tokens["eve"],
		string(b.edited(id, func(p *models.Pipeline) { p.Enabled = true }))); code != http.StatusOK {
		t.Fatalf("enable: %d %s", code, raw)
	}
	b.apply(b.request(true, site("a", "https://v3.example.com")), "a=proposed")
	changes := b.openChanges(id)
	if len(changes) != 1 {
		t.Fatalf("open changes = %v", changes)
	}
	path := "/api/pipelines/" + id + "/changes/" + changes[0]["id"].(string)
	if code, _, raw := b.do(http.MethodPost, path+"/apply", b.tokens["eve"], ""); code != http.StatusOK {
		t.Fatalf("apply the change: %d %s", code, raw)
	}
	if p := b.made("a"); p.Nodes[0].Config["url"] != "https://v3.example.com" || !p.Enabled || p.Source != models.PipelineSourceGenerated {
		t.Fatalf("after applying: %+v", p)
	}
	shown := func() string {
		_, _, raw := b.do(http.MethodGet, "/api/pipelines/"+b.id+"/generated", b.tokens["vic"], "")
		return raw
	}
	if raw := shown(); !strings.Contains(raw, `"key":"a"`) || strings.Contains(raw, "change_request_id") {
		t.Fatalf("an applied change is still shown as open: %s", raw)
	}
	b.apply(b.request(true, site("a", "https://v3.example.com")), "a=unchanged")

	// Declined means declined, until the generator says something else.
	b.apply(b.request(true, site("a", "https://v4.example.com")), "a=proposed")
	if raw := shown(); !strings.Contains(raw, "change_request_id") {
		t.Fatalf("the open change is not shown: %s", raw)
	}
	path = "/api/pipelines/" + id + "/changes/" + b.openChanges(id)[0]["id"].(string)
	if code, _, raw := b.do(http.MethodPost, path+"/decline", b.tokens["eve"], `{"reason":"no"}`); code != http.StatusNoContent {
		t.Fatalf("decline: %d %s", code, raw)
	}
	b.apply(b.request(true, site("a", "https://v4.example.com")), "a=declined")
	b.apply(b.request(true, site("a", "https://v5.example.com")), "a=proposed")
}

func TestAKeyThatGoesIsRetiredAndComesBack(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	a, z := site("a", "https://a.example.com"), site("z", "https://z.example.com")
	b.apply(b.request(false, a, z), "a=created z=created")
	id := b.made("z").ID
	b.apply(b.request(false, a), "a=unchanged z=retired")
	if b.made("z").Enabled {
		t.Fatal("a retired pipeline is still enabled")
	}
	b.apply(b.request(false, a), "a=unchanged")
	b.apply(b.request(false, a, z), "a=unchanged z=updated")
	if back := b.made("z"); back.ID != id || !back.Enabled {
		t.Fatalf("it came back as %s, enabled %v", back.ID, back.Enabled)
	}
	// One deleted by hand is made again.
	if code, _, raw := b.do(http.MethodDelete, "/api/pipelines/"+id, b.tokens["ada"], ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, raw)
	}
	b.apply(b.request(false, a, z), "a=unchanged z=created")
}

func TestADifferentAnswerToTheSameInputIsHeld(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	apply := func(fingerprint, url, want string) {
		t.Helper()
		req := b.request(false, site("a", url))
		req.InputFingerprint = fingerprint
		b.apply(req, want)
	}
	apply("sha256:1", "https://a.example.com", "a=created")
	apply("sha256:1", "https://b.example.com", "a=proposed")
	apply("sha256:2", "https://c.example.com", "a=updated")
	// Not known is not the same.
	apply("", "https://d.example.com", "a=updated")
	apply("", "https://e.example.com", "a=updated")
}

func TestOneBadPipelineChangesNone(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	good := site("good", "https://a.example.com")
	raw := func(key, def string) engine.GeneratedPipeline {
		return engine.GeneratedPipeline{Key: key, Definition: json.RawMessage(def)}
	}
	nested, _ := json.Marshal(b.definition("auto"))
	for _, tc := range []struct{ def, want string }{
		{`{"name":"x","nodez":[]}`, "nodez"},
		{`{"name":"x","nodes":[{"id":"n","type":"nonsense","name":"n","config":{}}],"edges":[]}`, "nonsense"},
		{`{"name":"x","draft":true,"nodes":[],"edges":[]}`, "draft"},
		{string(nested), "cannot be a generator"},
	} {
		b.refused(b.request(false, good, raw("bad", tc.def)), tc.want)
	}
	small := b.request(false, good)
	small.MaxNodes = 1
	b.refused(small, "'max_nodes' is 1")
}

func TestAPipelineIDInUseIsNotTaken(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	mine := ordersPipeline()
	mine.PipelineID = "sites.a"
	b.seedPipeline(mine)
	b.refused(b.request(false, site("a", "https://a.example.com")), "sites.a")
	if p := b.made("a"); p.Name != "orders" {
		t.Fatalf("someone's pipeline became %q", p.Name)
	}
}

// onEve changes the account of the generator's author.
func (b *generatorBed) onEve(stmt string) {
	b.t.Helper()
	if _, err := b.users.db.Exec(b.users.q(stmt), b.ids["eve"]); err != nil {
		b.t.Fatal(err)
	}
}

// A run that stopped after saving a pipeline and before recording it left
// one no generator is known to have made. The next run takes it back.
func TestAnUnrecordedPipelineIsTakenBack(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	b.apply(b.request(false, site("a", "https://a.example.com")), "a=created")
	id := b.made("a").ID
	gs := b.eng.PipelineApplier.(*generators).gs
	if _, err := gs.db.Exec(gs.q(`DELETE FROM generated_pipelines WHERE pipeline_id = ?`), id); err != nil {
		t.Fatal(err)
	}
	b.apply(b.request(false, site("a", "https://a2.example.com")), "a=created")
	if p := b.made("a"); p.ID != id || p.Nodes[0].Config["url"] != "https://a2.example.com" {
		t.Fatalf("made %s with %v", p.ID, p.Nodes[0].Config["url"])
	}

	// One that another generator made is not taken.
	if _, err := gs.db.Exec(gs.q(`UPDATE generated_pipelines SET generator_id = ? WHERE pipeline_id = ?`), "another", id); err != nil {
		t.Fatal(err)
	}
	b.refused(b.request(false, site("a", "https://a3.example.com")), "belongs to another pipeline")
}

func TestAGeneratorHasItsAuthorsAccess(t *testing.T) {
	a := site("a", "https://a.example.com")

	t.Run("saved by someone who may not create", func(t *testing.T) {
		b := newGeneratorBed(t, "auto")
		b.onEve(`UPDATE users SET role = 'viewer' WHERE id = ?`)
		b.refused(b.request(false, a), "eve")
		// Someone who may takes it over by saving it.
		b.save("ada", http.MethodPut, "/api/pipelines/"+b.id, b.definition("auto"))
		b.apply(b.request(false, a), "a=created")
	})
	t.Run("the author's account is gone", func(t *testing.T) {
		b := newGeneratorBed(t, "auto")
		b.onEve(`DELETE FROM users WHERE id = ?`)
		b.refused(b.request(false, a), "no user account")
	})
	t.Run("pausing it does not take it over", func(t *testing.T) {
		b := newGeneratorBed(t, "auto")
		def := b.definition("auto")
		def["enabled"] = false
		b.save("ada", http.MethodPut, "/api/pipelines/"+b.id, def)
		b.apply(b.request(false, a), "a=created")
		b.onEve(`UPDATE users SET role = 'viewer' WHERE id = ?`)
		b.refused(b.request(false, a), "eve")
	})
	t.Run("changed without being saved by anyone", func(t *testing.T) {
		b := newGeneratorBed(t, "auto")
		gen, _ := b.s.GetPipeline(b.id)
		gen.Nodes[0].Config["path"] = "/tmp/other.json"
		if err := b.s.UpdatePipeline(gen); err != nil {
			t.Fatal(err)
		}
		b.refused(b.request(false, a), "not the one its author last saved")
	})
	t.Run("never saved through the API", func(t *testing.T) {
		b := newGeneratorBed(t, "auto")
		gen, _ := b.s.GetPipeline(b.id)
		gen.ID, gen.PipelineID, gen.CreatedAt, gen.UpdatedAt = "other", "other", time.Now(), time.Now()
		if err := b.s.CreatePipeline(gen); err != nil {
			t.Fatal(err)
		}
		req := b.request(false, a)
		req.Generator = gen
		b.refused(req, "nobody has saved this generator")
	})
	t.Run("saved by the server for someone", func(t *testing.T) {
		b := newGeneratorBed(t, "auto")
		// deploy changes the generator in the store, for person.
		deploy := func(path, person string) {
			t.Helper()
			gen, err := b.s.GetPipeline(b.id)
			if err != nil {
				t.Fatal(err)
			}
			gen.Nodes[0].Config["path"] = path
			if err := b.s.UpdatePipeline(gen); err != nil {
				t.Fatal(err)
			}
			if err := SetGeneratorAuthor(b.eng, gen, person); err != nil {
				t.Fatal(err)
			}
		}
		b.onEve(`UPDATE users SET role = 'viewer' WHERE id = ?`)
		deploy("/tmp/1.json", b.ids["ada"])
		b.apply(b.request(false, a), "a=created")
		deploy("/tmp/2.json", b.ids["eve"])
		b.refused(b.request(false, a), "eve")
		deploy("/tmp/3.json", "someone-gone")
		b.refused(b.request(false, a), "no user account")
		deploy("/tmp/4.json", "")
		b.refused(b.request(false, a), "not saved by a person")
	})
	t.Run("only generators have one", func(t *testing.T) {
		e := engine.NewEngine(newAgentBed(t).s) // applies nothing
		if err := SetGeneratorAuthor(e, &models.Pipeline{ID: "plain"}, "ada"); err != nil {
			t.Error(err)
		}
		gen := &models.Pipeline{ID: "g", Nodes: []models.Node{{ID: "a", Type: models.NodeTypeApplyPipelines}}}
		if err := SetGeneratorAuthor(e, gen, "ada"); err == nil {
			t.Error("a process that applies nothing recorded an author")
		}
	})
}

func TestAnOlderRunDoesNotUndoANewerOne(t *testing.T) {
	b := newGeneratorBed(t, "auto")
	older := b.request(false, site("a", "https://old.example.com"))
	newer := b.request(false, site("a", "https://new.example.com"))
	b.apply(newer, "a=created")
	b.refused(older, "started later")
	// The same run again, as a worker that lost the answer does.
	b.apply(newer, "a=created")
}

func TestGeneratedPipelineIDs(t *testing.T) {
	gen := &models.Pipeline{PipelineID: "sites", Name: "Sites"}
	seen := map[string]string{}
	for _, key := range []string{"north", "a b", "a-b", "a/b", "é", "!", "?"} {
		id := generatedPipelineID(gen, key)
		if other, taken := seen[id]; taken {
			t.Errorf("%q and %q share the pipeline_id %q", key, other, id)
		}
		seen[id] = key
	}
	if got := generatedPipelineID(gen, "north"); got != "sites.north" {
		t.Errorf("pipeline_id = %q", got)
	}
}

// In a deployment with several tenants, a generator reaches its author's
// workspaces only, and for as long as they are the author's.
func TestAGeneratorStaysInItsAuthorsWorkspace(t *testing.T) {
	owned := map[string][]string{}
	multiTenant(t, owned)
	b := &generatorBed{agentBed: newAgentBed(t)}
	eve := b.ids["eve"]
	owned[eve] = []string{wsAlpha}

	var gen models.Pipeline
	data, _ := json.Marshal(b.definition("auto"))
	if err := json.Unmarshal(data, &gen); err != nil {
		t.Fatal(err)
	}
	gen.ID, gen.OrgID, gen.WorkspaceID = "gen", wsOrg, wsAlpha
	if err := b.s.CreatePipeline(&gen); err != nil {
		t.Fatal(err)
	}
	digest, err := definitionDigest(&gen)
	if err != nil {
		t.Fatal(err)
	}
	gs := b.eng.PipelineApplier.(*generators).gs
	if err := gs.setAuthor("gen", generatorAuthor{UserID: eve, Name: "eve", Kind: UserKindPerson, Definition: digest}); err != nil {
		t.Fatal(err)
	}
	b.id = "gen"

	// What a definition says about its tenant is not believed.
	def := string(site("a", "https://a.example.com").Definition)
	def = strings.Replace(def, "{", `{"org_id":"org-other","workspace_id":"`+wsBeta+`",`, 1)
	b.apply(b.request(false, engine.GeneratedPipeline{Key: "a", Definition: json.RawMessage(def)}), "a=created")
	if p := b.made("a"); p.OrgID != wsOrg || p.WorkspaceID != wsAlpha {
		t.Fatalf("made in %s/%s", p.OrgID, p.WorkspaceID)
	}

	owned[eve] = []string{wsBeta}
	b.refused(b.request(false, site("b", "https://b.example.com")), "no longer belongs to its workspace")
}

func TestGeneratorStoreOnPostgres(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	s, err := store.NewPostgresStore(uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	gs, err := NewGeneratorStore(s.RawDB().(*sql.DB))
	if err != nil {
		t.Fatal(err)
	}
	gen, made := common.NewID(), common.NewID()
	if err := gs.setAuthor(gen, generatorAuthor{UserID: "u", Name: "eve", Kind: UserKindPerson, Definition: "d1"}); err != nil {
		t.Fatal(err)
	}
	if err := gs.setAuthor(gen, generatorAuthor{UserID: "v", Name: "ada", Kind: UserKindPerson, Definition: "d2"}); err != nil {
		t.Fatal(err)
	}
	if a, err := gs.author(gen); err != nil || a.UserID != "v" || a.Definition != "d2" {
		t.Fatalf("author = %+v, %v", a, err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, tc := range []struct {
		run  string
		at   time.Time
		want bool
	}{{"r2", now, true}, {"r1", now.Add(-time.Second), false}, {"r2", now, true}, {"r3", now.Add(time.Second), true}} {
		if ok, err := gs.claimRun(gen, tc.run, tc.at); err != nil || ok != tc.want {
			t.Fatalf("claim %s = %v, %v", tc.run, ok, err)
		}
	}
	want := generatedPipeline{PipelineID: made, GeneratorID: gen, Key: "a", Output: "o", UpdatedAt: now, RetiredAt: &now, WasEnabled: true}
	for range 2 {
		if err := gs.save(&want); err != nil {
			t.Fatal(err)
		}
	}
	got, err := gs.origin(made)
	if err != nil || got == nil || got.Key != "a" || !got.WasEnabled || got.RetiredAt == nil || !got.RetiredAt.Equal(now) {
		t.Fatalf("origin = %+v, %v", got, err)
	}
	cs, err := NewChangeRequestStore(s.RawDB().(*sql.DB))
	if err != nil {
		t.Fatal(err)
	}
	change := common.NewID()
	if err := cs.create(&ChangeRequest{ID: change, PipelineID: made, Title: "t", Status: ChangeOpen, Proposed: &models.Pipeline{}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if open, err := cs.openAmong([]string{"", change, "other"}); err != nil || len(open) != 1 || !open[change] {
		t.Fatalf("open = %v, %v", open, err)
	}
	source := &models.Pipeline{ID: gen, Name: "gen", CreatedAt: now, UpdatedAt: now}
	child := &models.Pipeline{ID: made, Name: "child", Enabled: true, CreatedAt: now, UpdatedAt: now, Source: models.PipelineSourceGenerated}
	for _, p := range []*models.Pipeline{source, child} {
		if err := s.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
		defer s.DeletePipeline(p.ID) //nolint:errcheck
	}
	if source, err = s.GetPipeline(gen); err != nil {
		t.Fatal(err)
	}
	if list, err := gs.describe(source); err != nil || len(list) != 1 || list[0].Name != "child" || !list[0].Enabled {
		t.Fatalf("described = %+v, %v", list, err)
	}
	if ids, err := gs.Generators(source.OrgID, source.WorkspaceID); err != nil || !slices.Contains(ids, gen) || slices.Contains(ids, made) {
		t.Fatalf("generators = %v, %v", ids, err)
	}
	if ids, err := gs.Generators(source.OrgID, "another"); err != nil || len(ids) != 0 {
		t.Fatalf("generators of another workspace = %v, %v", ids, err)
	}
	if err := gs.forget(gen); err != nil {
		t.Fatal(err)
	}
	if got, err := gs.origin(made); err != nil || got != nil {
		t.Fatalf("after forgetting: %+v, %v", got, err)
	}
	if p, err := s.GetPipeline(made); err != nil || p.Source != models.PipelineSourceUI {
		t.Fatalf("source after forgetting: %+v, %v", p, err)
	}
}

// A definition compared with itself, as stored, is the same: a field that a
// store fills in or drops would otherwise make a version on every run.
func TestADefinitionIsTheSameOnceStored(t *testing.T) {
	check := func(t *testing.T, s store.Store) {
		t.Helper()
		for name, def := range map[string]string{
			"bare": `{"name":"p","nodes":[{"id":"a","type":"code","name":"A"}]}`,
			"full": `{"name":"p","ir_version":"2.1","description":"d","schedule":"0 * * * *","catchup":true,"max_instances":3,
				"webhook_url":"https://h.example.com","params":{"a":"1"},"tags":["x","y"],
				"parameters":{"since":{"type":{"kind":"string"},"default":"now"}},
				"hooks":{"on_failure":{"type":"webhook","url":"https://h.example.com"}},
				"sla_deadline":"09:00","depends_on":["other"],"dependency_rules":[{"pipeline_id":"third"}],
				"extensions":{"team":{"n":1.0,"big":9007199254740993}},
				"nodes":[
					{"id":"a","type":"source_api","name":"A","config":{"n":1.0,"f":0.1,"big":1e21,"z":null,"list":[]},"capabilities":[]},
					{"id":"g","type":"group","name":"G","collect":"union","config":{"map":{"over":"x"}},"nodes":[{"id":"i","type":"code","name":"I","position":{"x":4,"y":5}}]}],
				"edges":[{"from":"a","to":"g"}]}`,
		} {
			p, err := models.DecodePipelineStrict(strings.NewReader(def))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			p.ID, p.CreatedAt, p.UpdatedAt = common.NewID(), time.Now(), time.Now()
			p.PipelineID = p.ID
			before, err := definitionDigest(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			defer s.DeletePipeline(p.ID) //nolint:errcheck
			stored, err := s.GetPipeline(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after, _ := definitionDigest(stored); after != before {
				x, _ := json.Marshal(p)
				y, _ := json.Marshal(stored)
				t.Errorf("%s differs once stored:\n%s\n%s", name, x, y)
			}
		}
	}
	t.Run("sqlite", func(t *testing.T) { check(t, newWorkspaceAccessStore(t)) })
	t.Run("postgres", func(t *testing.T) {
		uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
		if uri == "" {
			t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
		}
		s, err := store.NewPostgresStore(uri)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		check(t, s)
	})
}
