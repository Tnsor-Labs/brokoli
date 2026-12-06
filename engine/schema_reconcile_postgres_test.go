package engine

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// TestReconcileAddsMissingColumnPostgres proves the additive-drift path on a
// real Postgres: a destination table that pre-exists missing a column the
// source has gains that column, and the source's values for it land, when a
// migrate with create_table writes to it. The unit tests cover this on
// SQLite; this is the cross-dialect check (the ALTER TABLE ADD COLUMN and the
// column probe run against Postgres, not SQLite).
//
// Gated on BROKOLI_TEST_POSTGRES_URL so CI and local runs without a Postgres
// skip it.
func TestReconcileAddsMissingColumnPostgres(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}

	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tag := fmt.Sprintf("%d", time.Now().UnixNano())
	src := "brokoli_reconcile_src_" + tag
	dst := "brokoli_reconcile_dst_" + tag
	// The realistic additive-drift flow: the source starts with (id, name),
	// the sync creates the destination and loads it, then the source gains a
	// column (city) and the next run must add it to the existing destination.
	if _, err := db.Exec(`CREATE TABLE ` + src + ` (id bigint PRIMARY KEY, name text)`); err != nil {
		t.Fatalf("create source: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP TABLE IF EXISTS ` + src)
		_, _ = db.Exec(`DROP TABLE IF EXISTS ` + dst)
	})
	if _, err := db.Exec(`INSERT INTO ` + src + ` (id, name) VALUES (1,'ada'),(2,'alan')`); err != nil {
		t.Fatalf("seed source: %v", err)
	}

	meta, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()

	newPipeline := func(query string) *models.Pipeline {
		return &models.Pipeline{
			ID:   "reconcile-e2e-" + tag + "-" + fmt.Sprintf("%d", time.Now().UnixNano()),
			Name: "reconcile additive drift e2e",
			Nodes: []models.Node{{
				ID: "migrate", Type: models.NodeTypeMigrate, Name: "Migrate",
				Config: map[string]interface{}{
					"source_uri": uri, "source_query": query,
					"dest_uri": uri, "dest_table": dst, "mode": "upsert",
					"key_columns": []interface{}{"id"}, "create_table": true,
				},
			}},
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
	}

	engine := NewEngine(meta)
	defer engine.Close(context.Background())

	// Run 1: the sync creates the destination and loads the two columns.
	p1 := newPipeline("SELECT id, name FROM " + src)
	if err := meta.CreatePipeline(p1); err != nil {
		t.Fatal(err)
	}
	if run, err := engine.RunPipeline(p1.ID); err != nil {
		t.Fatalf("first RunPipeline: %v", err)
	} else if run.Status != models.RunStatusSuccess {
		t.Fatalf("first run status=%s error=%s", run.Status, run.Error)
	}

	// The source gains a column.
	if _, err := db.Exec(`ALTER TABLE ` + src + ` ADD COLUMN city text`); err != nil {
		t.Fatalf("add source column: %v", err)
	}
	if _, err := db.Exec(`UPDATE ` + src + ` SET city = 'lisbon' WHERE id = 1`); err != nil {
		t.Fatalf("set source value: %v", err)
	}

	// Run 2: the destination already exists; reconcile must add the column.
	p2 := newPipeline("SELECT id, name, city FROM " + src)
	if err := meta.CreatePipeline(p2); err != nil {
		t.Fatal(err)
	}
	if run, err := engine.RunPipeline(p2.ID); err != nil {
		t.Fatalf("second RunPipeline: %v", err)
	} else if run.Status != models.RunStatusSuccess {
		t.Fatalf("second run status=%s error=%s", run.Status, run.Error)
	}

	// The destination gained the column the source had.
	var hasCity bool
	if err := db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = $1 AND column_name = 'city')`,
		dst,
	).Scan(&hasCity); err != nil {
		t.Fatalf("probe dest columns: %v", err)
	}
	if !hasCity {
		t.Fatal("destination did not gain the city column added at the source")
	}

	// And the source's values for the added column actually landed.
	var city string
	if err := db.QueryRow(`SELECT city FROM ` + dst + ` WHERE id = 1`).Scan(&city); err != nil {
		t.Fatalf("read reconciled value: %v", err)
	}
	if city != "lisbon" {
		t.Fatalf("city for id=1 = %q, want lisbon", city)
	}
}
