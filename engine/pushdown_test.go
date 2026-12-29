package engine

import (
	"cmp"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A pipeline must produce the same rows whether the engine moved them or the
// database did. This runs the same pipeline both ways against a live Postgres
// and compares the destination table, because that is the artifact anyone
// actually cares about — and it checks which path each run took, since
// otherwise it passes just as happily when both fall back.
func TestPushdownWritesTheSameRowsAsTheEngine(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	setup := []string{
		`DROP TABLE IF EXISTS brokoli_pd_src`,
		`CREATE TABLE brokoli_pd_src (id bigint, city text, amount numeric, note text)`,
		`INSERT INTO brokoli_pd_src
		 SELECT g, CASE WHEN g % 14 = 0 THEN E'\u2003city0\t ' ELSE 'city' || (g % 7) END, (g % 1000)::numeric / 4,
		        CASE WHEN g % 11 = 0 THEN NULL ELSE 'note ' || g END
		 FROM generate_series(1, 5000) g`,
	}
	for _, s := range setup {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS brokoli_pd_src`) })

	cases := []struct {
		name        string
		rules       []TransformRule
		query       string         // the source's, when it is not the usual one
		filter      map[string]any // a filter node in place of the transform
		wantPushed  bool
		destColumns string
	}{
		{
			name:        "straight copy, no transform",
			wantPushed:  true,
			destColumns: "id bigint, city text, amount numeric, note text",
		},
		{
			name:        "with a compilable filter",
			rules:       []TransformRule{{Type: "filter_rows", Condition: "city != city3"}},
			wantPushed:  true,
			destColumns: "id bigint, city text, amount numeric, note text",
		},
		{
			name:        "with a filter node",
			filter:      map[string]any{"op": "gte", "left": nativeColumn("id"), "right": nativeLiteralExpr(4000)},
			wantPushed:  true,
			destColumns: "id bigint, city text, amount numeric, note text",
		},
		{
			// The compiler refuses a not.
			name: "a filter node that does not compile falls back and still works",
			filter: map[string]any{"op": "not",
				"arg": map[string]any{"op": "gte", "left": nativeColumn("id"), "right": nativeLiteralExpr(4000)}},
			wantPushed:  false,
			destColumns: "id bigint, city text, amount numeric, note text",
		},
		{
			name: "with a drop and a rename",
			rules: []TransformRule{
				{Type: "drop_columns", Columns: []string{"note"}},
				{Type: "rename_columns", Mapping: map[string]string{"city": "town"}},
			},
			wantPushed:  true,
			destColumns: "id bigint, town text, amount numeric",
		},
		{
			name: "with a trim, a filter on it and a count",
			rules: []TransformRule{
				{Type: "apply_function", Column: "city", Function: "trim"},
				{Type: "filter_rows", Condition: "city = city0"},
				{Type: "aggregate", GroupBy: []string{"city"},
					AggFields: []AggField{{Function: "count", Column: "id", Alias: "n"}}},
			},
			wantPushed:  true,
			destColumns: "city text, n bigint",
		},
		{
			name: "with an aggregate",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "count", Column: "id", Alias: "n"}}}},
			wantPushed:  true,
			destColumns: "city text, n bigint",
		},
		{
			// PostgreSQL has no assignment from text to a number. The engine's
			// rows are read by the column's own type, so they fit.
			name:        "text into columns of other types",
			query:       "SELECT id::text AS id, city, amount::text AS amount, '[1]'::text AS note FROM brokoli_pd_src",
			wantPushed:  false,
			destColumns: "id bigint, city text, amount numeric, note jsonb",
		},
		{
			name:        "an average into a double column",
			query:       "SELECT id, city FROM brokoli_pd_src WHERE id < 3000",
			rules:       []TransformRule{{Type: "aggregate", GroupBy: []string{"city"}, AggFields: []AggField{{Function: "avg", Column: "id", Alias: "mean"}}}},
			wantPushed:  true,
			destColumns: "city text, mean double precision",
		},
		{
			// The database's own conversion would keep 15 digits of it.
			name:        "an average into a numeric column",
			query:       "SELECT id, city FROM brokoli_pd_src WHERE id < 3000",
			rules:       []TransformRule{{Type: "aggregate", GroupBy: []string{"city"}, AggFields: []AggField{{Function: "avg", Column: "id", Alias: "mean"}}}},
			wantPushed:  true,
			destColumns: "city text, mean numeric",
		},
		{
			name:  "with computed text",
			query: "SELECT id, city, note FROM brokoli_pd_src",
			rules: []TransformRule{
				{Type: "add_column", Name: "kind", Expression: "if(city = 'city3', 'third', coalesce(note, 'none'))"},
				{Type: "add_column", Name: "label", Expression: "concat(trim(city), ' / ', id)"},
				{Type: "filter_rows", Condition: "kind != none"},
			},
			wantPushed:  true,
			destColumns: "id bigint, city text, note text, kind text, label varchar(80)",
		},
		{
			name:  "with a computed column",
			query: "SELECT id, amount::numeric(12,2) AS amount FROM brokoli_pd_src",
			rules: []TransformRule{
				{Type: "add_column", Name: "total", Expression: "amount * 1.17 / (id - 7)"},
				{Type: "filter_rows", Condition: "total > 0.001"},
			},
			wantPushed:  true,
			destColumns: "id bigint, amount numeric, total double precision",
		},
		{
			// The engine passes a chosen value on as it read it, a whole
			// number past 2^53 or a NaN, and the column makes a double of it.
			name:  "with one of two columns",
			query: "SELECT id + 9007199254740000 AS id, (CASE WHEN id % 9 = 0 THEN 'NaN' WHEN id % 5 = 0 THEN NULL ELSE amount END)::numeric(12,2) AS amount FROM brokoli_pd_src",
			rules: []TransformRule{
				{Type: "add_column", Name: "chosen", Expression: "if(id > 9007199254742000 and amount != null, id, coalesce(amount, 0))"},
				{Type: "add_column", Name: "twice", Expression: "chosen * 2"},
			},
			wantPushed:  true,
			destColumns: "id bigint, amount numeric, chosen double precision, twice double precision",
		},
		{
			name:  "a computed column that is not stored as a double",
			query: "SELECT id, amount::numeric(12,2) AS amount FROM brokoli_pd_src",
			rules: []TransformRule{
				{Type: "add_column", Name: "total", Expression: "amount * 1.17 / (id - 7)"},
				{Type: "filter_rows", Condition: "total > 0.001"},
			},
			wantPushed:  true,
			destColumns: "id bigint, amount numeric, total numeric",
		},
		{
			name:  "with doubles and a numeric of any size",
			query: "SELECT id, amount, amount::float8 / 3 AS part, CASE id % 9 WHEN 0 THEN 'NaN' WHEN 1 THEN '-Infinity' WHEN 2 THEN NULL ELSE id / 7.0 END::float8 AS odd FROM brokoli_pd_src",
			rules: []TransformRule{
				{Type: "add_column", Name: "total", Expression: "round(amount * part, 2) + odd * 2"},
				{Type: "add_column", Name: "smaller", Expression: "if(odd < part, 1, 0)"},
				{Type: "filter_rows", Condition: "smaller = 1"},
			},
			wantPushed:  true,
			destColumns: "id bigint, amount numeric, part double precision, odd double precision, total double precision, smaller double precision",
		},
		{
			// The statement fails, and nothing that it did stays.
			name:  "a number past the largest double is done in the engine",
			query: "SELECT id, city, id::float8 * 1e304 AS large FROM brokoli_pd_src",
			rules: []TransformRule{
				{Type: "add_column", Name: "larger", Expression: "large * 10"},
				{Type: "filter_rows", Condition: "city != city3"},
			},
			wantPushed:  false,
			destColumns: "id bigint, city text, large double precision, larger double precision",
		},
		{
			// sum is refused by the compiler, so the segment must fall back
			// to the engine and still be correct.
			name: "an uncompilable transform falls back and still works",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "sum", Column: "amount", Alias: "total"}}}},
			wantPushed:  false,
			destColumns: "city text, total double precision",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Distinct destinations per case: the cases have different column
			// sets, and a reused name leaves the driver holding a cached plan
			// for the previous shape ("cached plan must not change result
			// type").
			engineDest := fmt.Sprintf("brokoli_pd_engine_%d", i)
			pushedDest := fmt.Sprintf("brokoli_pd_pushed_%d", i)
			run := func(pushdown bool, dest string) (rows []string, pushed bool) {
				t.Helper()
				if pushdown {
					t.Setenv("BROKOLI_DATA_PLANE", "")
				} else {
					t.Setenv("BROKOLI_DATA_PLANE", "interpreted")
				}
				if _, err := db.Exec(`DROP TABLE IF EXISTS ` + dest); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`CREATE TABLE ` + dest + ` (` + tc.destColumns + `)`); err != nil {
					t.Fatal(err)
				}

				eng, st := newExecCtxTestEngine(t)
				eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(t.TempDir(), "artifacts"))

				nodes := []models.Node{
					{ID: "src", Type: models.NodeTypeSourceDB, Name: "Src", Config: map[string]any{
						"uri": uri, "query": cmp.Or(tc.query, "SELECT id, city, amount, note FROM brokoli_pd_src")}},
				}
				edges := []models.Edge{}
				last := "src"
				if len(tc.rules) > 0 {
					raw := make([]any, 0, len(tc.rules))
					for _, r := range tc.rules {
						raw = append(raw, transformRuleToMap(r))
					}
					nodes = append(nodes, models.Node{ID: "xf", Type: models.NodeTypeTransform, Name: "Xf",
						Config: map[string]any{"rules": raw}})
					edges = append(edges, models.Edge{From: "src", To: "xf"})
					last = "xf"
				}
				if tc.filter != nil {
					nodes = append(nodes, models.Node{ID: "f", Type: models.NodeTypeFilter, Name: "F",
						Config: map[string]any{"expression_version": 1, "predicate": tc.filter}})
					edges = append(edges, models.Edge{From: "src", To: "f"})
					last = "f"
				}
				nodes = append(nodes, models.Node{ID: "dst", Type: models.NodeTypeSinkDB, Name: "Dst",
					Config: map[string]any{"uri": uri, "table": dest, "mode": "append"}})
				edges = append(edges, models.Edge{From: last, To: "dst"})

				p := &models.Pipeline{ID: "p-pd-" + dest, Name: dest, Enabled: true, Nodes: nodes, Edges: edges}
				if err := st.CreatePipeline(p); err != nil {
					t.Fatal(err)
				}
				r, err := eng.RunPipeline(p.ID)
				if err != nil {
					t.Fatalf("run: %v", err)
				}
				if r.Status != models.RunStatusSuccess {
					t.Fatalf("run status %s: %s", r.Status, r.Error)
				}

				logs, err := st.GetLogs(r.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, l := range logs {
					if strings.Contains(l.Message, "the engine moved no rows") {
						pushed = true
					}
				}

				out, err := db.Query(`SELECT * FROM ` + dest + ` ORDER BY 1, 2`)
				if err != nil {
					t.Fatal(err)
				}
				defer out.Close()
				cols, _ := out.Columns()
				for out.Next() {
					vals := make([]any, len(cols))
					ptrs := make([]any, len(cols))
					for i := range vals {
						ptrs[i] = &vals[i]
					}
					if err := out.Scan(ptrs...); err != nil {
						t.Fatal(err)
					}
					parts := make([]string, len(cols))
					for i, v := range vals {
						parts[i] = fmt.Sprintf("%v", v)
					}
					rows = append(rows, strings.Join(parts, "|"))
				}
				if err := out.Err(); err != nil {
					t.Fatal(err)
				}
				return rows, pushed
			}

			engineRows, enginePushed := run(false, engineDest)
			pushRows, didPush := run(true, pushedDest)
			t.Cleanup(func() {
				_, _ = db.Exec(`DROP TABLE IF EXISTS ` + engineDest)
				_, _ = db.Exec(`DROP TABLE IF EXISTS ` + pushedDest)
			})

			if enginePushed {
				t.Fatal("the control run pushed down; BROKOLI_DATA_PLANE=interpreted must force the engine path")
			}
			if didPush != tc.wantPushed {
				if tc.wantPushed {
					t.Fatalf("expected this shape to push down and it did not, so the comparison proves nothing")
				}
				t.Fatalf("this shape is not proven equivalent and must not push down")
			}
			if len(engineRows) == 0 {
				t.Fatal("the control run wrote nothing; the comparison would be vacuous")
			}
			if len(pushRows) != len(engineRows) {
				t.Fatalf("row count differs: pushed %d, engine %d", len(pushRows), len(engineRows))
			}
			for i := range engineRows {
				if pushRows[i] != engineRows[i] {
					t.Fatalf("row %d differs:\n  pushed %s\n  engine %s", i, pushRows[i], engineRows[i])
				}
			}
		})
	}
}

// The engine cannot write half of something to an integer column, and says so.
// The database rounds it, so it does not get to write it.
func TestPushdownDoesNotRoundADoubleIntoAnInteger(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS brokoli_pd_whole`) })

	for _, tc := range []struct {
		value, want string // want is empty when the run fails
	}{{"2.0", "2"}, {"2.5", ""}} {
		for _, stmt := range []string{
			`DROP TABLE IF EXISTS brokoli_pd_whole`,
			`CREATE TABLE brokoli_pd_whole (n bigint)`,
		} {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		eng, st := newExecCtxTestEngine(t)
		p := &models.Pipeline{ID: "p-pd-whole", Name: "whole", Enabled: true,
			Nodes: []models.Node{
				{ID: "src", Type: models.NodeTypeSourceDB, Name: "Src", Config: map[string]any{
					"uri": uri, "query": "SELECT " + tc.value + "::double precision AS n"}},
				{ID: "dst", Type: models.NodeTypeSinkDB, Name: "Dst", Config: map[string]any{
					"uri": uri, "table": "brokoli_pd_whole", "mode": "append"}},
			},
			Edges: []models.Edge{{From: "src", To: "dst"}}}
		if err := st.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
		_, runErr := eng.RunPipeline(p.ID)
		var got string
		if err := db.QueryRow(`SELECT COALESCE(string_agg(n::text, ','), '') FROM brokoli_pd_whole`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != tc.want || (runErr == nil) != (tc.want != "") {
			t.Errorf("%s was stored as %q with error %v, want %q", tc.value, got, runErr, tc.want)
		}
	}
}

func transformRuleToMap(r TransformRule) map[string]any {
	m := map[string]any{"type": r.Type}
	if r.Column != "" {
		m["column"] = r.Column
	}
	if r.Function != "" {
		m["function"] = r.Function
	}
	if r.Condition != "" {
		m["condition"] = r.Condition
	}
	if r.Name != "" {
		m["name"] = r.Name
	}
	if r.Expression != "" {
		m["expression"] = r.Expression
	}
	if len(r.Columns) > 0 {
		m["columns"] = toIfaceSlice(r.Columns)
	}
	if len(r.Mapping) > 0 {
		mm := map[string]any{}
		for k, v := range r.Mapping {
			mm[k] = v
		}
		m["mapping"] = mm
	}
	if len(r.GroupBy) > 0 {
		m["group_by"] = toIfaceSlice(r.GroupBy)
	}
	if len(r.AggFields) > 0 {
		af := make([]any, 0, len(r.AggFields))
		for _, a := range r.AggFields {
			af = append(af, map[string]any{
				"column": a.Column, "function": a.Function, "alias": a.Alias})
		}
		m["agg_fields"] = af
	}
	return m
}

func toIfaceSlice(in []string) []any {
	out := make([]any, 0, len(in))
	for _, s := range in {
		out = append(out, s)
	}
	return out
}

// A statement that fails on a computed number leaves the table as it was, and
// the engine then does the work of the whole segment, in memory or from the
// store.
func TestTheEngineDoesWhatTheDatabaseRefuses(t *testing.T) {
	for dialect, uri := range map[string]string{"postgres": os.Getenv("BROKOLI_TEST_POSTGRES_URL"), "mysql": os.Getenv("BROKOLI_TEST_MYSQL_URL")} {
		for _, stored := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, stored is %v", dialect, stored), func(t *testing.T) {
				if uri == "" {
					t.Skip("no database")
				}
				driver, dsn, err := DetectDriver(uri)
				if err != nil {
					t.Fatal(err)
				}
				db, err := sql.Open(driver, dsn)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				for _, stmt := range []string{
					"DROP TABLE IF EXISTS brokoli_refused_in", "DROP TABLE IF EXISTS brokoli_refused_out",
					"CREATE TABLE brokoli_refused_in (id INT, f DOUBLE PRECISION)", "CREATE TABLE brokoli_refused_out (id INT, f DOUBLE PRECISION, x DOUBLE PRECISION, y DOUBLE PRECISION)",
					"INSERT INTO brokoli_refused_in VALUES (1, 1.5), (2, 1e308), (3, NULL), (4, 4), (5, -1e308)", "INSERT INTO brokoli_refused_out VALUES (99, 9, 9, 9)",
				} {
					if _, err := db.Exec(stmt); err != nil {
						t.Fatalf("%s: %v", stmt, err)
					}
				}
				t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS brokoli_refused_in, brokoli_refused_out") })

				eng, st := newExecCtxTestEngine(t)
				eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(t.TempDir(), "artifacts"))
				if !stored {
					eng.StreamThresholdBytes = -1
				}
				add := func(id, name, expression string) models.Node {
					return models.Node{ID: id, Type: models.NodeTypeTransform, Name: id, Config: map[string]any{"rules": []any{
						map[string]any{"type": "add_column", "name": name, "expression": expression}}}}
				}
				p := &models.Pipeline{ID: common.NewID(), Name: "refused", Enabled: true,
					Nodes: []models.Node{
						{ID: "src", Type: models.NodeTypeSourceDB, Name: "src", Config: map[string]any{"uri": uri, "query": "SELECT id, f FROM brokoli_refused_in"}},
						add("first", "x", "f * 10"),
						{ID: "few", Type: models.NodeTypeFilter, Name: "few", Config: map[string]any{"expression_version": 1,
							"predicate": map[string]any{"op": "lt", "left": nativeColumn("id"), "right": nativeLiteralExpr(5)}}},
						add("second", "y", "(x + 1)"),
						{ID: "dst", Type: models.NodeTypeSinkDB, Name: "dst", Config: map[string]any{"uri": uri, "table": "brokoli_refused_out", "mode": "overwrite"}},
					},
					Edges: []models.Edge{{From: "src", To: "first"}, {From: "first", To: "few"}, {From: "few", To: "second"}, {From: "second", To: "dst"}}}
				if err := st.CreatePipeline(p); err != nil {
					t.Fatal(err)
				}
				run, err := eng.RunPipeline(p.ID)
				if err != nil || run.Status != models.RunStatusSuccess {
					t.Fatalf("run: %+v, %v", run, err)
				}

				ds, err := QueryDatabase(uri, "SELECT id, f, x, y FROM brokoli_refused_out ORDER BY id")
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, row := range ds.Rows {
					got = append(got, fmt.Sprint(row["id"], row["f"], row["x"], row["y"]))
				}
				if want := []string{"1 1.5 15 16", "2 1e+308 <nil> <nil>", "3 <nil> <nil> <nil>", "4 4 40 41"}; !slices.Equal(got, want) {
					t.Errorf("the table holds %q, want %q", got, want)
				}
				logs, err := st.GetLogs(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				warned, streamed := 0, false
				for _, l := range logs {
					streamed = streamed || strings.HasPrefix(l.Message, "Streamed 4 rows into brokoli_refused_out")
					if l.Level == models.LogLevelWarning && strings.Contains(l.Message, "the engine read 5 row(s) and did the work of src, first, few, second") {
						warned++
					}
				}
				if warned != 1 {
					t.Errorf("%d lines say what happened, want one: %+v", warned, logs)
				}
				if streamed != stored {
					t.Errorf("a batch at a time is %v, want %v", streamed, stored)
				}
				nodes, err := st.ListNodeRunsByRun(run.ID)
				if err != nil || len(nodes) != 5 {
					t.Fatalf("%d node runs, %v", len(nodes), err)
				}
				for _, n := range nodes {
					if n.RowCount != 4 {
						t.Errorf("%s reports %d rows, want 4", n.NodeID, n.RowCount)
					}
				}
			})
		}
	}
}
