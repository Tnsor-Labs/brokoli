package engine

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

func TestParseMigratePartitionConfig(t *testing.T) {
	config, ranges, err := parseMigratePartitionConfig(map[string]any{
		"column":       "id",
		"strategy":     "numeric",
		"boundaries":   []any{float64(0), float64(10), float64(20)},
		"max_parallel": float64(2),
	})
	if err != nil {
		t.Fatalf("parse partition: %v", err)
	}
	if config.MaxParallel != 2 || len(ranges) != 2 {
		t.Fatalf("config=%+v ranges=%d, want max_parallel=2 and 2 ranges", config, len(ranges))
	}
	if ranges[1].Lower != float64(10) || ranges[1].Upper != float64(20) {
		t.Fatalf("second range=%+v", ranges[1])
	}
}

func TestParseMigratePartitionConfigRejectsInvalidBoundaries(t *testing.T) {
	for name, boundaries := range map[string]any{
		"not increasing": []any{float64(2), float64(2)},
		"too few":        []any{float64(2)},
		"wrong type":     []any{float64(1), "2"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := parseMigratePartitionConfig(map[string]any{
				"column": "id", "strategy": "numeric", "boundaries": boundaries,
			})
			if err == nil {
				t.Fatal("expected invalid partition boundaries to fail")
			}
		})
	}
}

func TestPartitionedMigrateRequiresPartitionColumnInKey(t *testing.T) {
	node := models.Node{Type: models.NodeTypeMigrate, Name: "partitioned", Config: map[string]any{
		"source_uri": "postgres://source/db", "source_query": "SELECT id, payload FROM source",
		"dest_uri": "postgres://dest/db", "dest_table": "dest", "mode": "upsert",
		"key_columns": []any{"id"},
		"partition": map[string]any{
			"column": "created_at", "strategy": "date",
			"boundaries": []any{"2026-01-01T00:00:00Z", "2026-02-01T00:00:00Z"},
		},
	}}
	result := NodeValidationResult{}
	validateNodeConfigDetailed(node, &result)
	for _, issue := range result.Errors {
		if strings.Contains(issue, "must be included in key_columns") {
			return
		}
	}
	t.Fatalf("validation errors=%v, want partition key safety error", result.Errors)
}

func TestMigratePartitionQuery(t *testing.T) {
	partition := migratePartitionConfig{Column: "id", Strategy: "numeric"}
	bounds := migratePartitionRange{Lower: float64(10), Upper: float64(20)}
	for uri, want := range map[string]string{
		"postgres://h/db":     `SELECT * FROM (SELECT 1) brokoli_partition_source WHERE "id" >= $2 AND "id" < $3`,
		"mysql://h/db":        "SELECT * FROM (SELECT 1) brokoli_partition_source WHERE `id` >= ? AND `id` < ?",
		"sqlserver://h/db":    `SELECT * FROM (SELECT 1) brokoli_partition_source WHERE [id] >= @p2 AND [id] < @p3`,
		"oracle://h:1521/svc": `SELECT * FROM (SELECT 1) brokoli_partition_source WHERE "id" >= :2 AND "id" < :3`,
	} {
		query, args, err := migratePartitionQuery("SELECT 1", []any{"the query's own"}, uri, partition, bounds)
		if err != nil || query != want {
			t.Errorf("%s: %q, %v; want %q", uri, query, err, want)
		}
		if !slices.Equal(args, []any{"the query's own", 10.0, 20.0}) {
			t.Errorf("%s: args = %v", uri, args)
		}
	}
}

func TestPartitionedMigrateRefusals(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"source_conn_id": "a", "source_query": "SELECT 1", "dest_conn_id": "b", "dest_table": "t",
			"mode": "upsert", "key_columns": []any{"id"},
			"partition": map[string]any{"column": "id", "strategy": "numeric", "boundaries": []any{1.0, 2.0}},
		}
	}
	if errs := migratePartitionErrors(base()); len(errs) > 0 {
		t.Fatalf("a good node is refused: %v", errs)
	}
	for _, c := range []struct {
		key   string
		value any
		want  string
	}{
		{"mode", "append", "mode=upsert"},
		{"key_columns", nil, "key_columns"},
		{"create_table", true, "create_table"},
		{"incremental", true, "incremental"},
		{"cdc", true, "cdc"},
		{"delete_policy", "soft_delete", "soft_delete"},
	} {
		config := base()
		config[c.key] = c.value
		if errs := migratePartitionErrors(config); len(errs) != 1 || !strings.Contains(errs[0], c.want) {
			t.Errorf("%s=%v: %v, want one error about %s", c.key, c.value, errs, c.want)
		}
	}
}

func TestMigratePartitionsPostgresEndToEnd(t *testing.T) {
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
	sourceTable := "brokoli_partition_src_" + tag
	destTable := "brokoli_partition_dst_" + tag
	if _, err := db.Exec(`CREATE TABLE ` + sourceTable + ` (id bigint PRIMARY KEY, payload text); CREATE TABLE ` + destTable + ` (id bigint PRIMARY KEY, payload text);`); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP TABLE IF EXISTS ` + sourceTable + `; DROP TABLE IF EXISTS ` + destTable)
	})

	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+sourceTable+` (id, payload) VALUES ($1, $2)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 1000; i++ {
		if _, err := stmt.Exec(i, fmt.Sprintf("row-%04d", i)); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("insert source row %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	meta, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	pipeline := &models.Pipeline{
		ID: "partition-e2e-" + tag, Name: "partitioned migration e2e",
		Nodes: []models.Node{{
			ID: "migrate", Type: models.NodeTypeMigrate, Name: "Partitioned migrate",
			Config: map[string]any{
				"source_uri": uri, "source_query": "SELECT id, payload FROM " + sourceTable,
				"dest_uri": uri, "dest_table": destTable, "mode": "upsert",
				"key_columns": []any{"id"}, "create_table": false, "chunk_size": 100,
				"partition": map[string]any{
					"column": "id", "strategy": "numeric",
					"boundaries":   []any{float64(0), float64(250), float64(500), float64(750), float64(1001), float64(2000)},
					"max_parallel": float64(4),
				},
			},
		}},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := meta.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	engine := NewEngine(meta)
	defer engine.Close(ctx)
	first, err := engine.RunPipeline(pipeline.ID)
	if err != nil {
		t.Fatalf("first RunPipeline: %v", err)
	}
	if first.Status != models.RunStatusSuccess {
		t.Fatalf("first run status=%s error=%s", first.Status, first.Error)
	}
	assertPartitionDestination(t, db, destTable, 1000)
	assertPartitionMetadata(t, meta, first.ID, 5)

	second, err := engine.RunPipeline(pipeline.ID)
	if err != nil {
		t.Fatalf("second RunPipeline: %v", err)
	}
	if second.Status != models.RunStatusSuccess {
		t.Fatalf("second run status=%s error=%s", second.Status, second.Error)
	}
	assertPartitionDestination(t, db, destTable, 1000)

	failedPipeline := *pipeline
	failedPipeline.ID = "partition-failure-e2e-" + tag
	failedPipeline.Nodes = []models.Node{pipeline.Nodes[0]}
	failedPipeline.Nodes[0].Config = cloneConfig(pipeline.Nodes[0].Config)
	failedPipeline.Nodes[0].Config["source_query"] = "SELECT id, payload FROM brokoli_partition_missing_table"
	if err := meta.CreatePipeline(&failedPipeline); err != nil {
		t.Fatal(err)
	}
	failedRun, err := engine.RunPipeline(failedPipeline.ID)
	if err != nil && failedRun == nil {
		t.Fatalf("failed RunPipeline returned no run: %v", err)
	}
	if failedRun == nil {
		t.Fatal("failed RunPipeline returned nil run")
	}
	if failedRun.Status != models.RunStatusFailed {
		t.Fatalf("failed run status=%s error=%s, want failed", failedRun.Status, failedRun.Error)
	}
	failedInstances, err := meta.ListExpansionInstancesByRun(failedRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(failedInstances) != 5 {
		t.Fatalf("failed run expansion instances=%d, want 5", len(failedInstances))
	}
	failedCount := 0
	for _, instance := range failedInstances {
		if instance.Status == models.RunStatusFailed {
			failedCount++
		}
	}
	if failedCount != 5 {
		t.Fatalf("failed run has %d failed partitions, want 5", failedCount)
	}
	assertPartitionDestination(t, db, destTable, 1000)
}

// The rows of every partition arrive when the two tables are in different
// databases, which is the path that reads and writes them here.
func TestMigratePartitionsPostgresCrossDatabase(t *testing.T) {
	m := newPartitionedMigration(t, 2000, true)
	for _, partitions := range []int{1, 4} {
		m.run(t, partitions)
	}
}

func BenchmarkMigratePartitionsPostgres(b *testing.B) {
	for _, c := range []struct {
		name          string
		rows          int
		crossDatabase bool
	}{{"one database", 250_000, false}, {"two databases", 100_000, true}} {
		b.Run(c.name, func(b *testing.B) {
			m := newPartitionedMigration(b, c.rows, c.crossDatabase)
			for _, partitions := range []int{1, 2, 4, 8, 16} {
				b.Run(fmt.Sprint(partitions, " partitions"), func(b *testing.B) {
					for b.Loop() {
						m.run(b, partitions)
					}
					b.ReportMetric(float64(c.rows*b.N)/b.Elapsed().Seconds(), "rows/s")
				})
			}
		})
	}
}

// partitionedMigration copies a table of rows rows, with ids from 1.
type partitionedMigration struct {
	rows               int
	sourceURI, destURI string
	dest               *sql.DB
}

func newPartitionedMigration(tb testing.TB, rows int, crossDatabase bool) partitionedMigration {
	tb.Helper()
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		tb.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	admin := openPostgres(tb, uri)
	tag := fmt.Sprint(time.Now().UnixNano())
	database := func(name string) string {
		if _, err := admin.Exec(`CREATE DATABASE ` + name); err != nil {
			tb.Fatalf("create database %s: %v", name, err)
		}
		tb.Cleanup(func() { _, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`) })
		return postgresURIForDatabase(tb, uri, name)
	}
	m := partitionedMigration{rows: rows, sourceURI: database("brokoli_partition_src_" + tag)}
	m.destURI = m.sourceURI
	if crossDatabase {
		m.destURI = database("brokoli_partition_dst_" + tag)
	}
	if same := canMigratePostgresSameServer(m.sourceURI, m.destURI, "postgres", ModeUpsert, "SELECT 1"); same == crossDatabase {
		tb.Fatalf("copied within the server: %v, across databases: %v", same, crossDatabase)
	}
	m.dest = openPostgres(tb, m.destURI)
	source := openPostgres(tb, m.sourceURI)
	if _, err := source.Exec(`CREATE TABLE source_rows (id bigint PRIMARY KEY, payload text)`); err != nil {
		tb.Fatal(err)
	}
	if _, err := source.Exec(`INSERT INTO source_rows (id, payload) SELECT id, 'row-' || id::text FROM generate_series(1, $1) AS id`, rows); err != nil {
		tb.Fatal(err)
	}
	return m
}

func openPostgres(tb testing.TB, uri string) *sql.DB {
	tb.Helper()
	db, err := sql.Open("pgx", uri)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	return db
}

// run copies the table in partitions and checks the copy.
func (m partitionedMigration) run(tb testing.TB, partitions int) {
	tb.Helper()
	if _, err := m.dest.Exec(`DROP TABLE IF EXISTS copied; CREATE TABLE copied (id bigint PRIMARY KEY, payload text)`); err != nil {
		tb.Fatal(err)
	}
	config := map[string]any{
		"source_uri": m.sourceURI, "source_query": "SELECT id, payload FROM source_rows",
		"dest_uri": m.destURI, "dest_table": "copied", "mode": "upsert",
		"key_columns": []any{"id"}, "create_table": false, "chunk_size": 1000,
	}
	if partitions > 1 {
		boundaries := make([]any, partitions+1)
		for i := range boundaries {
			boundaries[i] = float64(i * (m.rows / partitions))
		}
		boundaries[partitions] = float64(m.rows + 1)
		config["partition"] = map[string]any{
			"column": "id", "strategy": "numeric", "boundaries": boundaries, "max_parallel": float64(partitions),
		}
	}
	meta, err := storetest.NewSQLiteStore(filepath.Join(tb.TempDir(), "meta.db"))
	if err != nil {
		tb.Fatal(err)
	}
	defer meta.Close()
	pipeline := &models.Pipeline{ID: "partitioned", Name: "Partitioned",
		Nodes: []models.Node{{ID: "migrate", Type: models.NodeTypeMigrate, Name: "Migrate", Config: config}}}
	if err := meta.CreatePipeline(pipeline); err != nil {
		tb.Fatal(err)
	}
	eng := NewEngine(meta)
	defer func() { _ = eng.Close(context.Background()) }()
	if run, err := eng.RunPipeline(pipeline.ID); err != nil || run == nil || run.Status != models.RunStatusSuccess {
		tb.Fatalf("%d partitions: run=%+v err=%v", partitions, run, err)
	}
	assertPartitionDestination(tb, m.dest, "copied", m.rows)
}

func postgresURIForDatabase(t testing.TB, raw, database string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + database
	parsed.RawPath = ""
	return parsed.String()
}

func assertPartitionDestination(t testing.TB, db *sql.DB, table string, want int) {
	t.Helper()
	var count, distinct, minID, maxID int
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT id), MIN(id), MAX(id) FROM `+table).Scan(&count, &distinct, &minID, &maxID); err != nil {
		t.Fatal(err)
	}
	if count != want || distinct != want || minID != 1 || maxID != want {
		t.Fatalf("destination count=%d distinct=%d range=%d..%d, want %d distinct rows 1..%d", count, distinct, minID, maxID, want, want)
	}
}

func assertPartitionMetadata(t *testing.T, meta *store.SQLiteStore, runID string, want int) {
	t.Helper()
	instances, err := meta.ListExpansionInstancesByRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != want {
		t.Fatalf("expansion instances=%d, want %d", len(instances), want)
	}
	totalRows := 0
	emptyPartitions := 0
	for _, instance := range instances {
		if instance.Status != models.RunStatusSuccess {
			t.Fatalf("partition metadata=%+v, want successful partition", instance)
		}
		totalRows += instance.RowCount
		if instance.RowCount == 0 {
			emptyPartitions++
		}
	}
	if totalRows != 1000 || emptyPartitions != 1 {
		t.Fatalf("partition row counts total=%d empty=%d, want total=1000 and one empty partition", totalRows, emptyPartitions)
	}
	attempts, err := meta.ListExecutionAttemptsByRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != want+1 {
		t.Fatalf("execution attempts=%d, want %d partition attempts plus node attempt", len(attempts), want)
	}
	for _, attempt := range attempts {
		if attempt.Status != models.AttemptStatusCompleted {
			t.Fatalf("execution attempt=%+v, want completed", attempt)
		}
	}
}
