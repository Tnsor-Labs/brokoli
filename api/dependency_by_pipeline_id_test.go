package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A pipeline written in a file knows its upstream's pipeline_id. The server's
// own id, which is what a dependency is stored with, it cannot know.

func TestADependencyNamedByPipelineIDIsStoredWithTheID(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	srv := upsertServer(newWorkspaceAccessStore(t), mayCreate, mayEdit)
	orders := decodeSaved(t, putPipeline(srv, wsAlpha, "orders", upsertBody("Orders", "")), http.StatusCreated)
	stock := decodeSaved(t, putPipeline(srv, wsAlpha, "stock", upsertBody("Stock", "")), http.StatusCreated)

	body := upsertBody("Report", `"depends_on":["orders"],"dependency_rules":[{"pipeline_id":"stock","mode":"trigger"}],`)
	// The second save replaces the pipeline, as a second deploy does.
	for _, want := range []int{http.StatusCreated, http.StatusOK} {
		saved := decodeSaved(t, putPipeline(srv, wsAlpha, "report", body), want)
		if len(saved.DependsOn) != 1 || saved.DependsOn[0] != orders.ID {
			t.Errorf("depends_on = %v, want the id of orders, %s", saved.DependsOn, orders.ID)
		}
		if len(saved.DependencyRules) != 1 || saved.DependencyRules[0].PipelineID != stock.ID ||
			saved.DependencyRules[0].Mode != models.DepModeTrigger {
			t.Errorf("dependency_rules = %+v, want a trigger on the id of stock, %s", saved.DependencyRules, stock.ID)
		}
	}
}

func TestADependencyNamedByPipelineIDIsRefused(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha, wsBeta}})
	srv := upsertServer(newWorkspaceAccessStore(t), mayCreate, mayEdit)
	put := func(ws, slug, dependsOn string) (int, string) {
		extra := ""
		if dependsOn != "" {
			extra = `"depends_on":["` + dependsOn + `"],`
		}
		rec := putPipeline(srv, ws, slug, upsertBody(slug, extra))
		return rec.Code, strings.ReplaceAll(rec.Body.String(), `\u003e`, ">")
	}
	for _, p := range [][3]string{{wsBeta, "theirs", ""}, {wsAlpha, "first", ""}, {wsAlpha, "second", "first"}} {
		if code, body := put(p[0], p[1], p[2]); code != http.StatusCreated {
			t.Fatalf("%v: %d %s", p, code, body)
		}
	}
	for name, c := range map[string]struct{ slug, dependsOn, want string }{
		"in another workspace, like one that does not exist": {"report", "theirs", "dependency pipeline not found: theirs"},
		"when none has it":       {"report", "nobody", "dependency pipeline not found: nobody"},
		"on the pipeline itself": {"first", "first", "dependency cycle detected: first -> first"},
		"when it makes a cycle":  {"first", "second", "dependency cycle detected: first -> second -> first"},
	} {
		t.Run(name, func(t *testing.T) {
			if code, body := put(wsAlpha, c.slug, c.dependsOn); code != http.StatusBadRequest || !strings.Contains(body, c.want) {
				t.Errorf("got %d %s, want 400 with %q", code, body, c.want)
			}
		})
	}
}
