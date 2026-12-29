package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// dbtProject is a copy of the fixture project that builds into a schema of its
// own.
type dbtProject struct {
	dir, profiles, schema string
}

func newDBTProject(t *testing.T, schema string) dbtProject {
	t.Helper()
	dir, profiles := dbtFixtureProject(t)
	path := filepath.Join(profiles, "profiles.yml")
	profile, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(profile), "schema: ")
	if err := os.WriteFile(path, []byte(head+"schema: "+schema+"\n      threads: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := openFor(t, os.Getenv("BROKOLI_TEST_POSTGRES_URL"))
	drop := func() { _, _ = db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE") }
	drop()
	t.Cleanup(drop)
	return dbtProject{dir, profiles, schema}
}

func (p dbtProject) write(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// relations is what the project built: each relation of its schema, its kind,
// and its rows.
func (p dbtProject) relations(t *testing.T) map[string]string {
	t.Helper()
	db := openFor(t, os.Getenv("BROKOLI_TEST_POSTGRES_URL"))
	rows, err := db.Query("SELECT table_name, table_type FROM information_schema.tables WHERE table_schema = $1", p.schema)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	built := map[string]string{}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			t.Fatal(err)
		}
		var content string
		if err := db.QueryRow(fmt.Sprintf(
			"SELECT coalesce(string_agg(r::text, E'\n' ORDER BY r::text), '') FROM %s.%s r", p.schema, name)).Scan(&content); err != nil {
			t.Fatal(err)
		}
		built[name] = kind + "\n" + content
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return built
}

// dbtEngine is an engine with one pipeline, of one dbt node.
func dbtEngine(t *testing.T, config map[string]any) (*Engine, *store.SQLiteStore, string) {
	t.Helper()
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pipe := &models.Pipeline{ID: "dbt", Name: "dbt", Enabled: true, Nodes: []models.Node{
		{ID: "build", Type: models.NodeTypeDBT, Name: "Build", Config: config},
	}}
	if err := st.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	return drainEngineOnCleanup(t, NewEngine(st)), st, pipe.ID
}

// modelStatuses is what a run recorded of each dbt node, by unique ID.
func modelStatuses(t *testing.T, st *store.SQLiteStore, runID string) map[string]string {
	t.Helper()
	attempts, err := st.ListExecutionAttemptsByRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]string{}
	for _, a := range attempts {
		if a.InstanceKey != "" {
			statuses[a.InstanceKey] = string(a.Status)
		}
	}
	return statuses
}

// A build by a pipeline and one on the command line leave the same relations,
// and the same models and tests pass (#353). Built twice, with an order more
// and a value that a test refuses, so that the incremental model adds to its
// table and a test fails.
func TestABuildIsWhatDBTBuildsOnTheCommandLine(t *testing.T) {
	t.Parallel()
	ours, theirs := newDBTProject(t, "dbt_same_ours"), newDBTProject(t, "dbt_same_theirs")
	eng, st, pipeline := dbtEngine(t, map[string]any{
		"command": "build", "project_dir": ours.dir, "profiles_dir": ours.profiles, "max_retries": 0.0,
	})
	for _, build := range []struct {
		orders, log string
		failed      string
	}{
		{"id,city,amount\n1,Lisbon,10.5\n2,Porto,99\n3,Faro,100\n4,Lisbon,-3\n", "the first build", "model.brokoli_fixture.always_fails"},
		{"id,city,amount\n1,Lisbon,10.5\n2,Porto,1\n2,,1\n5,Braga,8\n", "a later build", "test.brokoli_fixture.unique_stg_orders_id.beb6e97f2f"},
	} {
		for _, project := range []dbtProject{ours, theirs} {
			project.write(t, "seeds/raw_orders.csv", build.orders)
		}
		run, _ := eng.RunPipeline(pipeline)
		if run == nil || run.Status != models.RunStatusFailed {
			t.Fatalf("run %+v, want it to fail: a model of the fixture does", run)
		}
		cli := exec.CommandContext(t.Context(), "dbt", "build", "--project-dir", theirs.dir, "--profiles-dir", theirs.profiles)
		if output, err := cli.CombinedOutput(); err == nil {
			t.Fatalf("dbt build passed:\n%s", output)
		}
		var results dbtRunResults
		if err := json.Unmarshal(readDBTRunResults(theirs.dir), &results); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{}
		for _, result := range results.Results {
			want[result.UniqueID] = string(models.AttemptStatusFailed)
			if result.Status == "success" || result.Status == "pass" {
				want[result.UniqueID] = string(models.AttemptStatusCompleted)
			}
		}
		got := modelStatuses(t, st, run.ID)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the run recorded\n%v\nand dbt says\n%v", build.log, got, want)
		}
		if got[build.failed] != string(models.AttemptStatusFailed) {
			t.Errorf("%s: %s is recorded as %q", build.log, build.failed, got[build.failed])
		}
		built, expected := ours.relations(t), theirs.relations(t)
		// What the lineage graph reads: every model and seed that was built, by
		// the name that its relation has in the database.
		records, err := st.GetRunProvenance(run.ID)
		if err != nil || len(records) != 1 {
			t.Fatalf("%s: records %+v, error %v", build.log, records, err)
		}
		recorded := map[string]bool{}
		for _, relation := range records[0].Relations {
			recorded[relation.Model] = true
			schema, table, _ := strings.Cut(relation.Name, ".")
			if _, ok := built[table]; !ok || schema != ours.schema {
				t.Errorf("%s: %s is recorded as %s, and the database has no such relation", build.log, relation.Model, relation.Name)
			}
		}
		for model, status := range want {
			if done := status == string(models.AttemptStatusCompleted) && !strings.HasPrefix(model, "test."); recorded[model] != done {
				t.Errorf("%s: %s (%s) is recorded as built: %v", build.log, model, status, recorded[model])
			}
		}
		if !reflect.DeepEqual(built, expected) {
			t.Errorf("%s: the pipeline built\n%v\nand dbt\n%v", build.log, built, expected)
		}
		if !strings.Contains(built["order_log"], build.log) || !strings.Contains(built["order_log"], "the first build") {
			t.Errorf("%s: the incremental model has %q", build.log, built["order_log"])
		}
	}
}

// builtBy is what a run recorded that a dbt node built.
func builtBy(t *testing.T, st *store.SQLiteStore, runID, nodeID string) []models.BuiltRelation {
	t.Helper()
	records, err := st.GetRunProvenance(runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.NodeID == nodeID {
			return record.Relations
		}
	}
	t.Fatalf("node %s has no record", nodeID)
	return nil
}

// A build that passes records what it built, and a test of the same models
// records nothing.
func TestOnlyABuildRecordsRelations(t *testing.T) {
	t.Parallel()
	project := newDBTProject(t, "dbt_only_builds")
	seed := models.BuiltRelation{Name: "dbt_only_builds.raw_orders", Model: "seed.brokoli_fixture.raw_orders"}
	for _, c := range []struct {
		command string
		want    []models.BuiltRelation
	}{{"seed", []models.BuiltRelation{seed}}, {"compile", nil}} {
		eng, st, pipeline := dbtEngine(t, map[string]any{
			"command": c.command, "project_dir": project.dir, "profiles_dir": project.profiles, "select": "raw_orders", "max_retries": 0.0,
		})
		run, err := eng.RunPipeline(pipeline)
		if err != nil {
			t.Fatal(err)
		}
		if got := builtBy(t, st, run.ID, "build"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("dbt %s recorded %+v, want %+v", c.command, got, c.want)
		}
	}
}

// Every attempt of a dbt node keeps what its models did.
func TestARetriedBuildRecordsEveryAttempt(t *testing.T) {
	t.Parallel()
	project := newDBTProject(t, "dbt_retried")
	eng, st, pipeline := dbtEngine(t, map[string]any{
		"command": "build", "project_dir": project.dir, "profiles_dir": project.profiles,
		"select": "always_fails", "max_retries": 1.0, "retry_delay": 10.0,
	})
	run, _ := eng.RunPipeline(pipeline)
	attempts, err := st.ListExecutionAttemptsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var numbers []int
	for _, a := range attempts {
		if a.InstanceKey == "model.brokoli_fixture.always_fails" {
			numbers = append(numbers, a.Attempt)
		}
	}
	if !reflect.DeepEqual(numbers, []int{0, 1}) {
		t.Errorf("attempts %v are recorded, want 0 and 1", numbers)
	}
	logs, err := st.GetLogs(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range logs {
		if strings.Contains(line.Message, "could not record") {
			t.Error(line.Message)
		}
	}
}

// Cancelling a run in the middle of a build stops dbt and the query that it
// waits for, and what was built by then is recorded.
func TestCancellingABuildStopsItsQuery(t *testing.T) {
	t.Parallel()
	project := newDBTProject(t, "dbt_cancelled")
	project.write(t, "models/slow.sql", "select id, pg_sleep(60)::text as slept from {{ ref('stg_orders') }} limit 1\n")
	eng, st, pipeline := dbtEngine(t, map[string]any{
		"command": "build", "project_dir": project.dir, "profiles_dir": project.profiles,
		"select": "raw_orders stg_orders slow", "max_retries": 0.0,
	})
	runID, err := eng.RunPipelineAsync(pipeline)
	if err != nil {
		t.Fatal(err)
	}
	db := openFor(t, os.Getenv("BROKOLI_TEST_POSTGRES_URL"))
	sleeping := func() (n int) {
		if err := db.QueryRow("SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%pg_sleep(60)%' AND query LIKE '%dbt_cancelled%' AND pid <> pg_backend_pid()").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	wait := func(what string, within time.Duration, done func() bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), within)
		defer cancel()
		for !done() {
			select {
			case <-ctx.Done():
				t.Fatalf("still waiting for %s", what)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	wait("the slow model", 90*time.Second, func() bool { return sleeping() == 1 })
	if err := eng.CancelRun(runID); err != nil {
		t.Fatal(err)
	}
	wait("the end of the query, which would take a minute", 30*time.Second, func() bool { return sleeping() == 0 })
	wait("the record of a model that was built before", 30*time.Second, func() bool {
		return modelStatuses(t, st, runID)["model.brokoli_fixture.stg_orders"] == string(models.AttemptStatusCompleted)
	})
	if status, ok := modelStatuses(t, st, runID)["model.brokoli_fixture.slow"]; ok && status == string(models.AttemptStatusCompleted) {
		t.Error("the model that was stopped is recorded as built")
	}
	if run, err := st.GetRun(runID); err != nil || run.Status != models.RunStatusCancelled {
		t.Errorf("run %+v, error %v", run, err)
	}
}
