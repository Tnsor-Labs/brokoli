package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
)

func expandedProfile(strict bool) map[string]any {
	return map[string]any{
		"profile": map[string]any{"name": "public_api_safe", "version": float64(1), "strict": strict},
		"timeout": 30, "max_retries": 3, "retry_backoff": "exponential", "retry_delay": 1,
		"max_concurrency": 2, "requests_per_second": 2, "retry_scope": "page",
		"checkpoint_every": 10, "page_max_retries": 3, "page_retry_backoff": "exponential",
	}
}

func profilePipeline(execution map[string]any, pagination map[string]any) *models.Pipeline {
	config := map[string]any{"url": "https://example.test", "execution": execution,
		"timeout": 30, "max_retries": 3, "retry_backoff": "exponential", "retry_delay": 1}
	if pagination != nil {
		config["pagination"] = pagination
	}
	return &models.Pipeline{
		Name: "profiles", Nodes: []models.Node{{ID: "source", Type: models.NodeTypeSourceAPI, Name: "Source", Config: config}},
	}
}

func TestExecutionProfileRequiresExplicitExpansion(t *testing.T) {
	profile := expandedProfile(false)
	delete(profile, "max_concurrency")
	ve := ValidatePipeline(profilePipeline(profile, map[string]any{"strategy": "offset"}))
	if !ve.HasErrors() {
		t.Fatal("profile without explicit timeout was accepted")
	}
}

func TestExecutionProfileAcceptsVersionedExpansion(t *testing.T) {
	ve := ValidatePipeline(profilePipeline(expandedProfile(false), map[string]any{"strategy": "offset"}))
	if ve.HasErrors() {
		t.Fatalf("expanded profile rejected: %v", ve)
	}
}

// A strict profile fails when a setting has no effect. One request at a time is
// what every strategy can do.
func TestStrictProfileRefusesOnlySettingsWithoutAnEffect(t *testing.T) {
	t.Cleanup(netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("after") + r.URL.Query().Get("offset") {
		case "", "0":
			fmt.Fprint(w, `{"items": [{"id": 1}, {"id": 2}], "next": "2"}`)
		case "2":
			fmt.Fprint(w, `{"items": [{"id": 3}]}`)
		default:
			fmt.Fprint(w, `{"items": []}`)
		}
	}))
	t.Cleanup(server.Close)
	cursor := map[string]any{"strategy": "cursor", "cursor_path": "next", "cursor_param": "after"}
	offset := map[string]any{"strategy": "offset", "page_size": 2}
	for name, c := range map[string]struct {
		strict      bool
		concurrency int
		pagination  map[string]any
		refused     string // by a strict profile, both when it is saved and when it runs
		warned      string // by another profile, in the log of the run
		rows        int
	}{
		"strict, one at a time, cursor":     {strict: true, concurrency: 1, pagination: cursor, rows: 3},
		"strict, one at a time, offset":     {strict: true, concurrency: 1, pagination: offset, rows: 3},
		"strict, several, offset":           {strict: true, concurrency: 4, pagination: offset, rows: 3},
		"strict, several, cursor":           {strict: true, concurrency: 4, pagination: cursor, refused: `max_concurrency=4, which has no effect with the pagination strategy "cursor"`},
		"strict, one at a time, no pages":   {strict: true, concurrency: 1, refused: "checkpoint_every=10"},
		"strict, several, no pages":         {strict: true, concurrency: 4, refused: "max_concurrency=4, which has no effect without a pagination"},
		"not strict, one at a time, cursor": {concurrency: 1, pagination: cursor, rows: 3},
		"not strict, several, cursor":       {concurrency: 4, pagination: cursor, rows: 3, warned: "max_concurrency=4"},
		"not strict, several, no pages":     {concurrency: 4, rows: 2, warned: "max_concurrency=4"},
	} {
		t.Run(name, func(t *testing.T) {
			execution := expandedProfile(c.strict)
			execution["max_concurrency"], execution["requests_per_second"] = c.concurrency, 100
			p := profilePipeline(execution, c.pagination)
			p.ID, p.Enabled = "strict", true
			p.Nodes[0].Config["url"], p.Nodes[0].Config["records"], p.Nodes[0].Config["max_retries"] = server.URL, "items", 0

			problems := strings.Join(ValidatePipeline(p).Errors, "; ")
			if (problems != "") != (c.refused != "") || !strings.Contains(problems, c.refused) {
				t.Errorf("saving it says %q, want %q", problems, c.refused)
			}

			eng, st := newExecCtxTestEngine(t)
			eng.PaginationCheckpointStore = NewLocalDiskPaginationCheckpointStore(t.TempDir())
			if err := st.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			run, err := eng.RunPipeline(p.ID)
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), c.refused) {
					t.Errorf("running it says %v, want %q", err, c.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			run, err = st.GetRun(run.ID)
			if err != nil || len(run.NodeRuns) != 1 || run.NodeRuns[0].RowCount != c.rows {
				t.Fatalf("the run gives %+v, %v; want %d rows", run, err, c.rows)
			}
			logs, err := st.GetLogs(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var warnings strings.Builder
			for _, l := range logs {
				if l.Level == models.LogLevelWarning && strings.Contains(l.Message, "max_concurrency") {
					warnings.WriteString(l.Message)
				}
			}
			if (warnings.String() != "") != (c.warned != "") || !strings.Contains(warnings.String(), c.warned) {
				t.Errorf("the run warns %q, want %q", warnings.String(), c.warned)
			}
		})
	}
}
