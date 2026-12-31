package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

type connectorStates interface {
	GetConnectorState(pipelineID, nodeID, stream string) (state, configHash string, ok bool, err error)
	StageConnectorState(runID, pipelineID, nodeID, stream, state, configHash string) error
	CommitConnectorState(runID string) error
	DeleteConnectorState(pipelineID, nodeID, stream string) error
}

func TestConnectorStateSQLite(t *testing.T) {
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "cs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	testConnectorState(t, s)
	testConnectorStateOfAResumedRun(t, s)
}

func TestConnectorStatePostgres(t *testing.T) {
	url := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	s, err := NewPostgresStore(url)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	testConnectorState(t, s)
	testConnectorStateOfAResumedRun(t, s)
}

func testConnectorState(t *testing.T, s connectorStates) {
	pipeline := common.NewID()
	stage := func(run, stream, state, hash string) {
		t.Helper()
		if err := s.StageConnectorState(run+pipeline, pipeline, "src", stream, state, hash); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(run string) {
		t.Helper()
		if err := s.CommitConnectorState(run + pipeline); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when, stream, wantState, wantHash string) {
		t.Helper()
		state, hash, ok, err := s.GetConnectorState(pipeline, "src", stream)
		if err != nil || ok != (wantState != "") || state != wantState || hash != wantHash {
			t.Errorf("%s: %s is %q under %q (%v, %v), want %q under %q", when, stream, state, hash, ok, err, wantState, wantHash)
		}
	}

	stage("one", "orders", "1", "h")
	stage("one", "refunds", "10", "h")
	want("before the run ends", "orders", "", "")
	commit("another")
	want("after another run succeeds", "orders", "", "")
	commit("one")
	want("after the run succeeds", "orders", "1", "h")
	want("after the run succeeds", "refunds", "10", "h")

	stage("two", "orders", "2", "h")
	stage("two", "orders", "3", "changed")
	commit("two")
	want("after a node's second attempt", "orders", "3", "changed")
	commit("two")
	want("after a second commit", "orders", "3", "changed")

	// Two runs that overlap: the later to finish reading holds the place, and
	// the other's cursor is not kept.
	stage("three", "orders", "4", "h")
	stage("four", "orders", "5", "h")
	commit("three")
	want("after the overtaken run succeeds", "orders", "3", "changed")
	commit("four")
	want("after the overtaking run succeeds", "orders", "5", "h")

	// The stream moves while a run holds a cursor over the old place.
	stage("five", "orders", "6", "h")
	if err := s.DeleteConnectorState(pipeline, "src", "orders"); err != nil {
		t.Fatal(err)
	}
	commit("five")
	want("after a reset during the run", "orders", "", "")
	want("after a reset of another stream", "refunds", "10", "h")
	if err := s.DeleteConnectorState(pipeline, "src", "orders"); err != nil {
		t.Errorf("deleting a missing cursor: %v", err)
	}
	if err := s.DeleteConnectorState(pipeline, "src", "refunds"); err != nil {
		t.Error(err)
	}
}

// A resumed run delivers what the runs before it read, so their cursors move
// with it, and those of a run that only failed do not.
func testConnectorStateOfAResumedRun(t *testing.T, s interface {
	connectorStates
	Store
}) {
	t.Helper()
	pipeline := common.NewID()
	first, second, third, other, failed := common.NewID(), common.NewID(), common.NewID(), common.NewID(), common.NewID()
	now := time.Now().UTC()
	if err := s.CreatePipeline(&models.Pipeline{ID: pipeline, Name: pipeline, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, run := range []models.Run{{ID: first}, {ID: second, ResumedFromRunID: first}, {ID: third, ResumedFromRunID: second}, {ID: other}, {ID: failed}} {
		run.PipelineID, run.Status, run.StartedAt = pipeline, models.RunStatusFailed, &now
		if err := s.CreateRun(&run); err != nil {
			t.Fatal(err)
		}
		if run.ID == third {
			continue // it repeats no source
		}
		if err := s.StageConnectorState(run.ID, pipeline, "src", run.ID, `"`+run.ID+`"`, "h"); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(run string, applied map[string]bool) {
		t.Helper()
		if err := s.CommitConnectorState(run); err != nil {
			t.Fatal(err)
		}
		for run, want := range applied {
			if _, _, ok, err := s.GetConnectorState(pipeline, "src", run); err != nil || ok != want {
				t.Errorf("the cursor of run %s is applied = %v (%v), want %v", run, ok, err, want)
			}
		}
	}
	commit(other, map[string]bool{other: true, first: false, second: false, failed: false})
	commit(third, map[string]bool{first: true, second: true, failed: false})
	var pending int
	db, ok := s.RawDB().(*sql.DB)
	if !ok {
		t.Fatalf("the database is a %T", s.RawDB())
	}
	// The ids are this test's own, so no placeholder of either dialect is needed.
	if err := db.QueryRow(`SELECT COUNT(*) FROM plugin_connector_state_pending WHERE pipeline_id = '` + pipeline + `'`).Scan(&pending); err != nil || pending != 1 {
		t.Errorf("%d cursors are kept aside (%v), want the one of the failed run", pending, err)
	}
}
