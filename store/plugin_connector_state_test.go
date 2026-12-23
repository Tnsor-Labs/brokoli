package store

import (
	"os"
	"path/filepath"
	"testing"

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
