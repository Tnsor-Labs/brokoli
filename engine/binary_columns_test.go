package engine

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// everyByte is the 256 bytes there are, in order.
func everyByte() string {
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	return string(all)
}

// textBytes are values a column of text holds too, and binaryBytes ones that
// only a column of bytes does.
var (
	textBytes   = []string{"", "abc", "\xc3\xa9", `\x`, `\x41`, `a\b`, "a\tb\r\nc", `\N`, "0x41", "it's"}
	binaryBytes = []string{"\x00\xffA", "\xff", "a\x00b", everyByte()}
)

// TestBinaryColumnsAreCopied copies bytes between PostgreSQL and MySQL, both
// ways and each into itself, through the engine: with the rows in memory, by
// reference in either format, and written as statements.
func TestBinaryColumnsAreCopied(t *testing.T) {
	type side struct {
		name, uri, bytes, text, literal, hex string
		db                                   *sql.DB
	}
	pgURI := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if pgURI == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	myURI := mysqlTestURI(t)
	pg := side{"postgres", pgURI, "BYTEA", "TEXT", `'\x%x'::bytea`, "encode(%s, 'hex')", openFor(t, pgURI)}
	my := side{"mysql", myURI, "BLOB", "TEXT", "x'%x'", "LOWER(HEX(v))", openMySQLForTest(t, myURI)}
	exec := func(s side, query string) {
		t.Helper()
		if _, err := s.db.Exec(query); err != nil {
			t.Fatalf("%.200s: %v", query, err)
		}
	}
	paths := map[string]map[string]string{
		"in memory":    {},
		"by reference": {"BROKOLI_SPILL_THRESHOLD_BYTES": "1", "BROKOLI_STREAM_THRESHOLD_BYTES": "1"},
		"as JSON":      {"BROKOLI_SPILL_THRESHOLD_BYTES": "1", "BROKOLI_STREAM_THRESHOLD_BYTES": "1", "BROKOLI_STREAM_CODEC": "ndjson"},
		"statements":   {"BROKOLI_SINK_COPY": "false"},
	}
	t.Setenv("BROKOLI_DATA_PLANE", "interpreted")
	for _, from := range []side{pg, my} {
		for _, to := range []side{pg, my} {
			for path, env := range paths {
				for _, target := range []string{"bytes", "text"} {
					for _, mode := range []string{ModeAppend, ModeUpsert} {
						t.Run(fmt.Sprintf("%s to %s/%s/%s/%s", from.name, to.name, path, target, mode), func(t *testing.T) {
							for k, v := range env {
								t.Setenv(k, v)
							}
							values, column, read := textBytes, to.text, to.hex
							if target == "bytes" {
								values, column = append(values[:len(values):len(values)], binaryBytes...), to.bytes
							}
							if to.name == "postgres" {
								value := "v"
								if target == "text" {
									value = "convert_to(v, 'UTF8')"
								}
								read = fmt.Sprintf(to.hex, value)
							}
							exec(from, "DROP TABLE IF EXISTS bin_source")
							exec(from, "CREATE TABLE bin_source (id INT PRIMARY KEY, v "+from.bytes+")")
							exec(from, "INSERT INTO bin_source VALUES (-1, NULL)")
							for i, v := range values {
								exec(from, fmt.Sprintf("INSERT INTO bin_source VALUES (%d, "+from.literal+")", i, v))
							}
							exec(to, "DROP TABLE IF EXISTS bin_target")
							exec(to, "CREATE TABLE bin_target (id INT PRIMARY KEY, v "+column+")")
							defer exec(from, "DROP TABLE bin_source")
							defer exec(to, "DROP TABLE bin_target")

							eng, st := newExecCtxTestEngine(t)
							eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(t.TempDir(), "artifacts"))
							p := &models.Pipeline{ID: "bytes", Name: "bytes", Enabled: true, Nodes: []models.Node{
								{ID: "read", Type: models.NodeTypeSourceDB, Name: "Read", Config: map[string]any{"uri": from.uri, "query": "SELECT id, v FROM bin_source"}},
								{ID: "keep", Type: models.NodeTypeTransform, Name: "Keep", Config: map[string]any{"rules": []any{map[string]any{"type": "filter_rows", "condition": "id < 1000"}}}},
								{ID: "write", Type: models.NodeTypeSinkDB, Name: "Write", Config: map[string]any{"uri": to.uri, "table": "bin_target", "mode": mode, "key_columns": []any{"id"}}},
							}, Edges: []models.Edge{{From: "read", To: "keep"}, {From: "keep", To: "write"}}}
							if err := st.CreatePipeline(p); err != nil {
								t.Fatal(err)
							}
							if _, err := eng.RunPipeline(p.ID); err != nil {
								t.Fatal(err)
							}

							want := map[int]string{-1: "null"}
							for i, v := range values {
								want[i] = hex.EncodeToString([]byte(v))
							}
							got := map[int]string{}
							rows, err := to.db.Query("SELECT id, COALESCE(" + read + ", 'null') FROM bin_target")
							if err != nil {
								t.Fatal(err)
							}
							defer rows.Close()
							for rows.Next() {
								var id int
								var v string
								if err := rows.Scan(&id, &v); err != nil {
									t.Fatal(err)
								}
								got[id] = v
							}
							if err := rows.Err(); err != nil {
								t.Fatal(err)
							}
							if !reflect.DeepEqual(got, want) {
								t.Errorf("stored %v\nwant   %v", got, want)
							}
						})
					}
				}
			}
		}
	}
}

// TestBinaryColumnsOnSQLite: SQLite ends a string literal at a NUL.
func TestBinaryColumnsOnSQLite(t *testing.T) {
	uri := "sqlite://" + filepath.Join(t.TempDir(), "bytes.db")
	db := openFor(t, uri)
	if _, err := db.Exec("CREATE TABLE source (id INT, v BLOB); CREATE TABLE target (id INT, v BLOB)"); err != nil {
		t.Fatal(err)
	}
	values := append(append([]string{}, textBytes...), binaryBytes...)
	for i, v := range values {
		if _, err := db.Exec("INSERT INTO source VALUES (?, ?)", i, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	ds, err := QueryDatabase(uri, "SELECT id, v FROM source ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	statements, err := GenerateSQL(SQLGenConfig{Dialect: "sqlite", Table: "target"}, ds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(statements); err != nil {
		t.Fatal(err)
	}
	for i, want := range values {
		var got []byte
		if err := db.QueryRow("SELECT CAST(v AS BLOB) FROM target WHERE id = ?", i).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("stored %q, want %q", got, want)
		}
	}
}

func TestBinaryKeepsItsTypeInArrow(t *testing.T) {
	want := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": nil}}}
	for _, v := range append(append([]string{}, textBytes...), binaryBytes...) {
		want.Rows = append(want.Rows, common.DataRow{"v": common.Binary(v)})
	}
	var blob bytes.Buffer
	if err := EncodeArrowIPC(&blob, want); err != nil {
		t.Fatal(err)
	}
	rows, _, err := decodeArrowIPCRows(&blob)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rows, want.Rows) {
		t.Errorf("came back as %#v", rows)
	}

	mixed := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": common.Binary("a")}, {"v": "a"}}}
	if err := EncodeArrowIPC(io.Discard, mixed); err == nil {
		t.Error("a column of bytes and text has one Arrow type")
	}
}

// TestBinaryKeepsItsTypeInJSON: rows that Arrow has no type for are stored as
// JSON, whose text cannot hold every byte.
func TestBinaryKeepsItsTypeInJSON(t *testing.T) {
	want := &common.DataSet{Columns: []string{"v", "empty", "object"}}
	for _, v := range append(append([]string{}, textBytes...), binaryBytes...) {
		want.Rows = append(want.Rows, common.DataRow{"v": common.Binary(v), "empty": nil, "object": map[string]any{"a": v == "abc"}})
	}
	disk := NewLocalDiskArtifactStore(t.TempDir())
	t.Run("a stored dataset", func(t *testing.T) {
		ref, err := PutDataset(t.Context(), disk.Blobs(), "run", want)
		if err != nil {
			t.Fatal(err)
		}
		if ref.Format != artifact.FormatNDJSONBytes {
			t.Errorf("format %q", ref.Format)
		}
		outputs := &nodeOutputs{blobs: disk.Blobs()}
		batches, closer, err := outputs.OpenBatches(ref)
		if err != nil {
			t.Fatal(err)
		}
		defer closer.Close()
		if got, err := batches.Next(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("in batches: %#v, %v", got, err)
		}
		r, err := disk.Blobs().Open(t.Context(), &ref.ArtifactRef)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got, err := decodeDatasetRef(r, ref); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("at once: %#v, %v", got, err)
		}

	})
	t.Run("a dataset in the database", func(t *testing.T) {
		db := openFor(t, "sqlite://"+filepath.Join(t.TempDir(), "artifacts.db"))
		s, err := NewSQLArtifactStore(db, "sqlite", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := s.WriteArtifact("run", "node", "", want); err != nil {
			t.Fatal(err)
		}
		if got, err := s.ReadArtifact("run", "node", ""); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("came back as %#v, %v", got, err)
		}
	})
	t.Run("without bytes it is plain JSON", func(t *testing.T) {
		ref, err := PutDataset(t.Context(), disk.Blobs(), "run", &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": nil}}})
		if err != nil || ref.Format != artifact.FormatNDJSON {
			t.Errorf("format %q, %v", ref.Format, err)
		}
	})
	if _, isBytes := want.Rows[0]["v"].(common.Binary); !isBytes {
		t.Error("storing the rows changed them")
	}
}

// TestBinaryIsReadAsItsText: whatever looks at a cell sees the text it saw
// when a binary cell was a string.
func TestBinaryIsReadAsItsText(t *testing.T) {
	for _, s := range append([]string{"12.5", "7", "true", "2026-12-25", "b", "é"}, textBytes...) {
		b := common.Binary(s)
		if valueKey(b) != valueKey(s) {
			t.Errorf("%q has another key than its text", s)
		}
		if cellText(b) != cellText(s) || valueText(b) != valueText(s) || itemValueText(b) != itemValueText(s) || watermarkString(b) != watermarkString(s) {
			t.Errorf("%q does not print as its text", s)
		}
		if !reflect.DeepEqual(sortKeyOf(b), sortKeyOf(s)) {
			t.Errorf("%q does not sort as its text", s)
		}
		bf, bok := toFloat(b)
		if sf, sok := toFloat(s); bf != sf || bok != sok {
			t.Errorf("%q is not the number its text is", s)
		}
		bk, _ := inferKind(b)
		if sk, _ := inferKind(s); bk != sk {
			t.Errorf("%q is of another kind than its text", s)
		}
		inBinary, err := json.Marshal(common.DataRow{"v": b})
		if err != nil {
			t.Fatal(err)
		}
		if inText, _ := json.Marshal(common.DataRow{"v": s}); !bytes.Equal(inBinary, inText) {
			t.Errorf("%q is %s in JSON, its text %s", s, inBinary, inText)
		}
	}
}

// TestScriptsWorkWithBytes: a code node gets a binary cell as bytes and returns
// bytes, however the rows travel.
func TestScriptsWorkWithBytes(t *testing.T) {
	scripts := map[string]string{
		"python": `
for r in rows:
    if r["v"] is not None:
        assert type(r["v"]) is bytes, repr(r)
        r["v"] = r["v"][::-1]
output_data = {"columns": columns, "rows": rows}`,
		"typescript": `
for (const row of rows) {
  if (row.v === null) continue;
  if (!(row.v instanceof Uint8Array)) throw new Error(typeof row.v);
  row.v = row.v.slice().reverse();
}`,
	}
	values := append(append([]string{}, textBytes...), binaryBytes...)
	paths := map[string]struct {
		rows int
		env  map[string]string
	}{
		"in the frame": {rows: 20, env: map[string]string{"BROKOLI_STREAM_THRESHOLD_BYTES": "-1"}},
		"in a file":    {rows: fileModeThreshold, env: map[string]string{"BROKOLI_STREAM_THRESHOLD_BYTES": "-1"}},
		"by reference": {rows: 20, env: map[string]string{"BROKOLI_SPILL_THRESHOLD_BYTES": "1", "BROKOLI_STREAM_THRESHOLD_BYTES": "1"}},
		"as JSON":      {rows: 20, env: map[string]string{"BROKOLI_SPILL_THRESHOLD_BYTES": "1", "BROKOLI_STREAM_THRESHOLD_BYTES": "1", "BROKOLI_STREAM_CODEC": "ndjson"}},
	}
	for language, script := range scripts {
		for _, pool := range []string{"1", "0"} {
			if language == "typescript" {
				if pool == "0" {
					continue // it has no other way to run
				}
				if _, err := exec.LookPath("node"); err != nil {
					t.Log("node is not installed")
					continue
				}
			}
			for path, how := range paths {
				t.Run(fmt.Sprintf("%s/pool=%s/%s", language, pool, path), func(t *testing.T) {
					t.Setenv("BROKOLI_CODE_POOL", pool)
					for k, v := range how.env {
						t.Setenv(k, v)
					}
					uri := "sqlite://" + filepath.Join(t.TempDir(), "bytes.db")
					db := openFor(t, uri)
					if _, err := db.Exec("CREATE TABLE source (id INT, v BLOB); CREATE TABLE target (id INT, v BLOB); INSERT INTO source VALUES (-1, NULL)"); err != nil {
						t.Fatal(err)
					}
					seed, err := db.Begin()
					if err != nil {
						t.Fatal(err)
					}
					for i := range how.rows {
						if _, err := seed.Exec("INSERT INTO source VALUES (?, ?)", i, []byte(values[i%len(values)])); err != nil {
							t.Fatal(err)
						}
					}
					if err := seed.Commit(); err != nil {
						t.Fatal(err)
					}
					eng, st := newExecCtxTestEngine(t)
					eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(t.TempDir(), "artifacts"))
					p := &models.Pipeline{ID: "script", Name: "script", Enabled: true, Nodes: []models.Node{
						{ID: "read", Type: models.NodeTypeSourceDB, Name: "Read", Config: map[string]any{"uri": uri, "query": "SELECT id, v FROM source"}},
						{ID: "code", Type: models.NodeTypeCode, Name: "Code", Config: map[string]any{"language": language, "script": script}},
						{ID: "write", Type: models.NodeTypeSinkDB, Name: "Write", Config: map[string]any{"uri": uri, "table": "target"}},
					}, Edges: []models.Edge{{From: "read", To: "code"}, {From: "code", To: "write"}}}
					if err := st.CreatePipeline(p); err != nil {
						t.Fatal(err)
					}

					preview, err := eng.PreviewPipeline(t.Context(), p, 5)
					if err != nil || preview.Error != "" {
						t.Fatal(preview, err)
					}
					if shown, _ := json.Marshal(preview.Nodes[1].Rows); len(preview.Nodes[1].Rows) != 5 || strings.Contains(string(shown), common.BytesMark) || !strings.Contains(string(shown), `"cba"`) {
						t.Errorf("the preview shows %s", shown)
					}
					if _, err := eng.RunPipeline(p.ID); err != nil {
						t.Fatal(err)
					}
					rows, err := db.Query("SELECT id, CAST(v AS BLOB) FROM target")
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					n := 0
					for ; rows.Next(); n++ {
						var id int
						var got []byte
						if err := rows.Scan(&id, &got); err != nil {
							t.Fatal(err)
						}
						if id < 0 {
							if got != nil {
								t.Errorf("a null became %q", got)
							}
							continue
						}
						slices.Reverse(got)
						if want := values[id%len(values)]; string(got) != want {
							t.Fatalf("row %d: stored the reverse of %q, want of %q", id, got, want)
						}
					}
					if err := rows.Err(); err != nil || n != how.rows+1 {
						t.Errorf("%d rows, %v", n, err)
					}
				})
			}
		}
	}
}

// TestRowCounterFindsBytes: a chunk may end anywhere, also within the mark.
func TestRowCounterFindsBytes(t *testing.T) {
	marked := `{"v":"é"}` + "\n" + `{"v": {"$brokoli:bytes": "YQ=="}}` + "\n" + `{"v":1}`
	for size := 1; size <= len(marked); size++ {
		for text, want := range map[string]bool{marked: true, strings.ReplaceAll(marked, ":bytes", ":byte"): false} {
			c := &ndjsonRowCounter{}
			for chunk := range slices.Chunk([]byte(text), size) {
				if _, err := c.Write(chunk); err != nil {
					t.Fatal(err)
				}
			}
			if c.marked != want || c.finalCount() != 3 {
				t.Errorf("in chunks of %d: marked %v, %d rows", size, c.marked, c.finalCount())
			}
		}
	}
}

func TestSQLServerBulkValueOfBytes(t *testing.T) {
	got, err := sqlServerColumn{typ: "varbinary"}.converter()(common.Binary("\x00\xff"))
	if err != nil || !reflect.DeepEqual(got, []byte("\x00\xff")) {
		t.Errorf("varbinary: %#v, %v", got, err)
	}
	if got, err := (sqlServerColumn{typ: "nvarchar"}).converter()(common.Binary("\x00\xff")); err == nil {
		t.Errorf("bytes that are not text went into an nvarchar as %#v", got)
	}
	if !isBinaryType(strings.ToLower("VARBINARY")) {
		t.Error("SQL Server names its types in lower case")
	}
}

// TestMigrateReplaysBytes: a row the target refuses makes a managed sync write
// the others as statements, which must store the same bytes as a bulk load.
func TestMigrateReplaysBytes(t *testing.T) {
	pgURI := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if pgURI == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	myURI := mysqlTestURI(t)
	pg, my := openFor(t, pgURI), openMySQLForTest(t, myURI)
	exec := func(db *sql.DB, query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%.200s: %v", query, err)
		}
	}
	exec(my, "DROP TABLE IF EXISTS bin_replay")
	exec(my, "CREATE TABLE bin_replay (id INT PRIMARY KEY, v BLOB)")
	defer exec(my, "DROP TABLE bin_replay")
	exec(pg, "DROP TABLE IF EXISTS bin_replay, bin_replay__rejects")
	exec(pg, "CREATE TABLE bin_replay (id INT PRIMARY KEY, v BYTEA NOT NULL)")
	defer exec(pg, "DROP TABLE IF EXISTS bin_replay, bin_replay__rejects")
	exec(my, "INSERT INTO bin_replay VALUES (-1, NULL)")
	values := append(append([]string{}, textBytes...), binaryBytes...)
	for i, v := range values {
		exec(my, fmt.Sprintf("INSERT INTO bin_replay VALUES (%d, x'%x')", i, v))
	}

	eng, st := newExecCtxTestEngine(t)
	p := &models.Pipeline{ID: "replay", Name: "replay", Enabled: true, Nodes: []models.Node{
		{ID: "copy", Type: models.NodeTypeMigrate, Name: "Copy", Config: map[string]any{
			"source_uri": myURI, "source_query": "SELECT id, v FROM bin_replay", "dest_uri": pgURI, "dest_table": "bin_replay",
			"mode": ModeUpsert, "key_columns": []any{"id"}, "route_rejects": true,
		}},
	}}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunPipeline(p.ID); err != nil {
		t.Fatal(err)
	}
	for i, want := range values {
		var got []byte
		if err := pg.QueryRow("SELECT v FROM bin_replay WHERE id = $1", i).Scan(&got); err != nil {
			t.Errorf("row %d: %v", i, err)
		} else if string(got) != want {
			t.Errorf("row %d: stored %x, want %x", i, got, want)
		}
	}
}
