package cmd

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

type listFailsStore struct{ store.Store }

func (listFailsStore) ListPipelineOutlines() ([]store.PipelineOutline, error) {
	return nil, errors.New("database unavailable")
}

// A scheduler that failed to start was logged as a warning and the server
// carried on without one, so nothing ran on a schedule. The error ends serve
// now, so the process exits.
func TestServeFailsWhenTheSchedulerCannotStart(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := engine.NewEngine(st)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.Close(ctx)
	})
	served := false
	serve := func() error { served = true; return nil }

	sched, stop := newScheduler(eng, listFailsStore{st})
	defer stop()
	if err := serveWithScheduler(sched, serve); err == nil || !strings.Contains(err.Error(), "scheduler failed to start") {
		t.Fatalf("err = %v, want a scheduler start failure", err)
	}
	if served {
		t.Fatal("the server was started without its scheduler")
	}

	sched, stop = newScheduler(eng, st)
	defer stop()
	if err := serveWithScheduler(sched, serve); err != nil || !served {
		t.Fatalf("served = %v, err = %v with a store that works", served, err)
	}
}
